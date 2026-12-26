package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func fixtureExecutionParent(ctx context.Context, root, stateDir string, choice settings.ExecutionChoice, prior string, _ func() (map[string]any, error)) (string, error) {
	if ctx.Err() != nil || !filepath.IsAbs(root) || !filepath.IsAbs(stateDir) || choice.Provider != host.Codex || prior != "" && prior != messageParent {
		return "", errors.New("unexpected Codex execution parent")
	}
	return messageParent, nil
}

func TestExecutionParentPreservesIndependentReviewAtStartAndObservation(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(f.root, home, "project", "execution", nil, func(config *settings.Configuration) error {
		config.Execution["product-review"] = settings.ExecutionChoice{Provider: host.Codex, ReasoningEffort: "low"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil || len(run.PendingActions) != 1 {
		t.Fatal("missing product review", err)
	}
	f.dependencies.ExecutionParent = fixtureExecutionParent
	for action := range run.PendingActions {
		start, err := f.prepareExecution(t.Context(), action, session)
		if err != nil || start == nil || start.Parent != messageParent {
			t.Fatal("missing dispatched review", err)
		}
		read, err := f.ExecutionOperation(start.Ref)
		if err != nil || !start.IndependentReview || !read.IndependentReview {
			t.Fatalf("independent review differs between start and recovery: %t, %t, %v", start.IndependentReview, read.IndependentReview, err)
		}
	}
}

func TestExecutionParentRetainsControllerAndIssuedChildren(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false, "blackbox")
	f := d.f
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	selection := settings.ExecutionChoice{Provider: host.Codex, Model: "chosen-model", ReasoningEffort: "low"}
	if _, err := settings.EditConfiguration(f.root, home, "project", driverState(t, d).ConfigurationName(), nil, func(config *settings.Configuration) error {
		config.Execution["development"], config.Execution["qa-blackbox"] = selection, selection
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.drive()
	development, _ := d.action(definition.HandlerDevelopmentBatch)
	design, _ := d.action(definition.HandlerQADesign)
	const parent = "native-dispatch-parent"
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller, NativeStart: func() bool { return false }}
	session.ReceiveOperations = func() bool {
		t.Error("a child was handed to the controller's native receiver")
		return false
	}
	var previous []string
	var parentBindings []map[string]any
	bind := f.dependencies.NativeExecutionBinding
	var captures int
	f.dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		captures++
		if provider != host.Codex || values.Model != selection.Model || values.ReasoningEffort != selection.ReasoningEffort || values.Native["codexConfigRoot"] == "" {
			t.Fatal("parent lost the frozen native configuration")
		}
		return bind(provider, values)
	}
	f.dependencies.ExecutionParent = func(ctx context.Context, root, stateDir string, choice settings.ExecutionChoice, prior string, capture func() (map[string]any, error)) (string, error) {
		if ctx.Err() != nil || root != f.root || stateDir != f.stateDir || !choice.Equal(selection) {
			t.Error("parent lost the original run or execution choice")
		}
		binding, err := capture()
		if err != nil {
			return "", err
		}
		parentBindings = append(parentBindings, binding)
		previous = append(previous, prior)
		return parent, nil
	}
	var starts, observes atomic.Int32
	f.dependencies.PerformExecution = func(_ context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if op.Provider != host.Codex || op.Parent != parent || op.StartDelivery == 0 || !op.Choice.Equal(selection) {
			return workflow.ExecutionObservation{}, errors.New("task did not use the signed native parent")
		}
		switch op.Kind {
		case workflow.ExecutionStart:
			starts.Add(1)
		case workflow.ExecutionObserve:
			observes.Add(1)
		default:
			return workflow.ExecutionObservation{}, errors.New("unexpected native operation")
		}
		return executionStarted(t, op), nil
	}
	first, err := f.prepareExecution(t.Context(), development, session)
	if err != nil || first == nil || first.Parent != parent || first.Kind != workflow.ExecutionStart || first.StartDelivery == 0 {
		t.Fatalf("development parent was not signed: %v (opens=%v)", err, previous)
	}
	if grant := signedRequestGrant(fixtureNativeRequest(t, *first)); grant["method"] != host.GrantHandoff {
		t.Fatal("development lost the original command handoff")
	}
	if captures != 1 || len(parentBindings) != 1 || parentBindings[0][host.ExecutionGrantField] != nil {
		t.Fatalf("expected one frozen binding with only the worker receiving the grant, got %d captures", captures)
	}
	if f.OriginalController(host.Call{Session: parent, Provider: host.Codex}) || !f.OriginalController(caller) {
		t.Fatal("the dispatch parent changed control of the run")
	}
	if changed, err := f.unmeteredController(); err != nil || changed {
		t.Fatalf("the dispatch parent counted as another controller: %v", err)
	}
	unregistered := host.Call{Provider: host.Codex, Session: "unregistered-child", Parent: parent}
	if _, err := f.WorkerExecution(first.Ref, unregistered); !errors.Is(err, host.ErrUnregisteredWorkerExecution) {
		t.Fatal("an unregistered execution could ask the user", err)
	}
	if got := controllers(driverState(t, d)); !slices.Equal(got, []ownerIdentity{{transcript: owner.Transcript, session: owner.Session}}) {
		t.Fatal("the dispatch parent counted as a controlling conversation", got)
	}
	if runs, err := f.dependencies.ParentRuns(f.root, parent, ""); err != nil || len(runs) != 0 {
		t.Fatalf("the dispatch parent acquired controller work: %v", err)
	}
	if pending, err := f.dependencies.parentOperations([]string{f.root}, "", parent, ParentRun{}); err != nil || len(pending) != 1 || pending[0].Ref != first.Ref {
		t.Fatalf("the registered parent lost its child lookup: %v", err)
	}
	changed := f.dependencies
	changed.ExecutionParent = func(context.Context, string, string, settings.ExecutionChoice, string, func() (map[string]any, error)) (string, error) {
		return "another-parent", nil
	}
	wrong, err := changed.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if op, err := wrong.prepareExecution(t.Context(), design, session); op != nil || err == nil || !strings.Contains(err.Error(), "original execution parent") {
		t.Fatal("a replacement parent was allowed to receive QA", err)
	}
	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	result := executionAdvance(t, reopened, session)
	if len(result.Operations) != 0 || len(previous) != 2 || previous[0] != "" || previous[1] != parent || starts.Load() != 1 || observes.Load() < 1 {
		t.Fatalf("reopen did not observe development and start QA under the original parent: %d operations, opens=%v starts=%d observes=%d", len(result.Operations), previous, starts.Load(), observes.Load())
	}
	if captures != 2 || parentBindings[1][host.ExecutionGrantField] != nil {
		t.Fatalf("second dispatch did not keep its own unprivileged parent binding, got %d captures", captures)
	}
	for _, action := range []string{development, design} {
		attempt, ok := driverState(t, d).AttemptForAction(action)
		if !ok || len(attempt.Executions) != 1 || attempt.Executions[0].Parent != parent || attempt.Executions[0].Reference.Provider != host.Codex {
			t.Fatalf("missing registered child for %s", action)
		}
		child, err := host.ReadChildInvocation(host.Codex, attempt.Executions[0].Reference.Payload)
		if err != nil {
			t.Fatal(err)
		}
		ref := executionRef(reopened.runID, attempt, attempt.Executions[0])
		if _, err := reopened.WorkerExecution(ref, host.Call{Provider: host.Codex, Session: child.Session, Parent: parent}); err != nil {
			t.Fatalf("the registered worker could not ask under its own execution: %v", err)
		}
	}
}

func TestExecutionParentKeepsIndependentDesignProgressWithoutItsThread(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false, "blackbox")
	action, input := d.action(definition.HandlerQADesign)
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller}
	first, err := d.f.prepareExecution(t.Context(), action, session)
	if err != nil || first == nil || first.Parent != "" {
		t.Fatal("missing independent design execution", err)
	}
	d.submit(executionEvent(t, executionStarted(t, *first)))
	d.f.dependencies.ExecutionParent = fixtureExecutionParent
	d.reopen()
	live, err := d.f.prepareExecution(t.Context(), action, session)
	if err != nil || live == nil || live.Ref != first.Ref || live.Parent != "" || live.Kind != workflow.ExecutionObserve {
		t.Fatal("the active independent runner was replaced", err)
	}
	manifest := simpleManifest(input)
	accepted := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{
		ActionID: action, Execution: first.Ref, Provider: first.Provider, Outcome: workflow.OutcomePass,
		PayloadDigest: "original design", Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Checkpoint: true},
	}})
	if accepted.Status != "ACCEPTED" {
		t.Fatal("design checkpoint was not accepted", accepted)
	}
	d.submit(fixtureExecutionFact(t, d.f, *first, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	d.reopen()
	d.drive()
	d.f.dependencies.WorkerResultEvidence = func(string, string, map[string]any) (worker.ResultSource, error) {
		return worker.ResultSource{}, errors.New("a native child cannot resume the independent runner")
	}
	next, err := d.f.prepareExecution(t.Context(), action, session)
	if err != nil || next == nil || next.Parent != messageParent || next.Ref == first.Ref || next.Ref.AttemptID != first.Ref.AttemptID || next.Material != first.Material {
		t.Fatal("new child lost the original design duty", err)
	}
	request := fixtureNativeRequest(t, *next)
	current, err := d.f.dependencies.ExecutionContext(next.Directory)
	if err != nil || current.Validation == nil || current.Validation.SourceResult == "" || current.Validation.SourceResult != next.SourceResult ||
		!jsonValuesEqual(current.Validation.Manifest, manifest) || request["continuation"] != nil || request["sourceResult"] != next.SourceResult {
		t.Fatal("worker did not inherit exactly the accepted checkpoint", err)
	}
	d.submit(executionEvent(t, workflow.ExecutionObservation{
		Ref: next.Ref, RequestDigest: next.RequestDigest, EventID: "refused-dispatch", Source: filepath.Join(next.Directory, "refusal.json"),
		Kind: workflow.ExecutionStartFailed, Operation: workflow.ExecutionStart, StartDelivery: next.StartDelivery,
		Reason: "original loader refusal", FailureClass: definition.FailureUserActionRequired,
	}))
	d.reopen()
	state := driverState(t, d)
	var requestID string
	for id, ask := range state.PendingAsks {
		if ask.Execution != nil && *ask.Execution == next.Ref && ask.Control == workflow.ControlRecovery && !ask.Resolved {
			requestID = id
		}
	}
	token, err := d.f.Freshness(requestID)
	if err != nil || requestID == "" {
		t.Fatal("the refused design launch has no recovery choice", err)
	}
	choice, err := testkit.NewDecideEvent(d.eventID(), workflow.RequestID(requestID), token, "fresh")
	if err != nil {
		t.Fatal(err)
	}
	d.submit(choice)
	d.reopen()
	replacement, err := d.f.prepareExecution(t.Context(), action, session)
	if err != nil || replacement == nil || replacement.Parent != next.Parent || replacement.Kind != workflow.ExecutionStart ||
		replacement.Ref == next.Ref || replacement.Ref.AttemptID != next.Ref.AttemptID || replacement.Material != first.Material ||
		replacement.SourceResult != next.SourceResult || !replacement.Choice.Equal(next.Choice) {
		t.Fatal("explicit recovery changed the signed parent, role or accepted checkpoint", err)
	}
	restored, err := d.f.dependencies.ExecutionContext(replacement.Directory)
	if err != nil || restored.Validation == nil || restored.Validation.SourceResult != next.SourceResult || !jsonValuesEqual(restored.Validation.Manifest, manifest) {
		t.Fatal("the replacement lost the last accepted case set", err)
	}
}

func TestExecutionParentKeepsConfinedWorkerMessagesAndStop(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false)
	f := d.f
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	input, _ := driverState(t, d).WorkerInput(action, f.definition)
	lendDSHSandbox(t, &caller, "workspace-write", materialWorkspace(f.root, input))
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller}
	f.dependencies.ExecutionParent = fixtureExecutionParent
	op, err := f.prepareExecution(t.Context(), action, session)
	if err != nil || op == nil {
		t.Fatal("missing confined execution", err)
	}
	grant := signedRequestGrant(fixtureNativeRequest(t, *op))
	if grant["method"] != host.GrantConfinement || !signedConfinement(t, grant).Equal(caller.Sandbox) {
		t.Fatal("dispatch lost the original DSH sandbox")
	}
	child := codexWorkerSource(t, *op, messageChild, messageTurn)
	started := executionStarted(t, *op)
	started.Reference.Payload = mustJSONBytes(t, child)
	d.submit(executionEvent(t, started))
	asking := host.Call{Provider: host.Codex, Session: child.Session, Parent: child.Parent}
	if _, err := f.WorkerExecution(op.Ref, asking); err != nil {
		t.Fatal("a running worker could not ask the user", err)
	}
	message, err := f.QueueWorkerMessage(1, "Preserve the existing workspace")
	if err != nil {
		t.Fatal(err)
	}
	var sends, stops atomic.Int32
	f.dependencies.PerformExecution = func(_ context.Context, next workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if next.Ref != op.Ref || next.Parent != op.Parent || next.RequestDigest != op.RequestDigest || string(next.Reference.Payload) != string(started.Reference.Payload) {
			return workflow.ExecutionObservation{}, errors.New("operation lost the signed child")
		}
		if next.Kind != workflow.ExecutionObserve {
			return workflow.ExecutionObservation{}, errors.New("unexpected native operation")
		}
		return started, nil
	}
	f.dependencies.DeliverExecution = func(_ context.Context, next workflow.ExecutionOperation, accept func(workflow.ExecutionObservation) error) error {
		if next.Ref != op.Ref || next.Parent != op.Parent || next.RequestDigest != op.RequestDigest || string(next.Reference.Payload) != string(started.Reference.Payload) {
			return errors.New("delivery lost the signed child")
		}
		if err := CheckDispatch(f.root, next); err != nil {
			return err
		}
		fact := started
		switch next.Kind {
		case workflow.ExecutionSend:
			if next.MessageID != message.ID || next.Message != message.Text {
				return errors.New("message changed in transit")
			}
			sends.Add(1)
			fact.Kind, fact.EventID, fact.MessageID = workflow.ExecutionMessageAccepted, "message-accepted", next.MessageID
		case workflow.ExecutionStop:
			if next.StopDelivery == 0 || next.ControlRequestID == "" {
				return errors.New("stop was not issued")
			}
			stops.Add(1)
			fact.Kind, fact.EventID, fact.ControlRequestID = workflow.ExecutionStopAccepted, "stop-accepted", next.ControlRequestID
		default:
			return errors.New("original child was started again")
		}
		if err := accept(fact); err != nil {
			return err
		}
		if CheckDispatch(f.root, next) == nil {
			return errors.New("confirmed delivery was still dispatchable")
		}
		return nil
	}
	executionAdvance(t, f, session)
	abortHostWorker(t, f)
	executionAdvance(t, f, session)
	if sends.Load() != 1 || stops.Load() != 1 {
		t.Fatalf("message and stop were not delivered exactly once: %d, %d", sends.Load(), stops.Load())
	}
	if _, err := f.WorkerExecution(op.Ref, asking); err == nil {
		t.Fatal("a stopped worker could ask the user")
	}
}

func TestManagedStopRetryFollowsOnlyTheOriginalActiveTurn(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false)
	f := d.f
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller}
	f.dependencies.ExecutionParent = fixtureExecutionParent
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	op, err := f.prepareExecution(t.Context(), action, session)
	if err != nil || op == nil {
		t.Fatal("missing issued execution", err)
	}
	child := codexWorkerSource(t, *op, messageChild, messageTurn)
	started := executionStarted(t, *op)
	started.Reference.Payload = mustJSONBytes(t, child)
	d.submit(executionEvent(t, started))
	abortHostWorker(t, f)
	claim := func() workflow.ExecutionOperation {
		t.Helper()
		operations, failures, _, _ := f.prepareExecutions(t.Context(), session, nil)
		for _, stop := range operations {
			if stop.Kind != workflow.ExecutionStop || stop.Ref != op.Ref {
				continue
			}
			delivery, err := f.claimExecutionStop(stop)
			if err != nil || delivery == 0 {
				t.Fatal("stop not claimed", err)
			}
			stop.StopDelivery = delivery
			if err := CheckDispatch(f.root, stop); err != nil {
				t.Fatal(err)
			}
			return stop
		}
		t.Fatal("original stop was not available", failures)
		return workflow.ExecutionOperation{}
	}
	first := claim()
	var disconnected harness.CodexParents
	disconnected.Close()
	err = disconnected.Deliver(t.Context(), first, func(fact workflow.ExecutionObservation) error {
		if !fact.StopNotSent || fact.ControlRequestID != first.ControlRequestID || fact.StopDelivery != first.StopDelivery {
			return errors.New("missing evidence of an unsent stop")
		}
		return f.acceptDelivery(first, fact)
	})
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	f = d.f
	retry := claim()
	if retry.ControlRequestID != first.ControlRequestID || retry.StopDelivery <= first.StopDelivery || CheckDispatch(f.root, first) == nil {
		t.Fatal("stop did not retain the original control with a fresh delivery")
	}
	operations, _, _, _ := f.prepareExecutions(t.Context(), session, nil)
	var observe workflow.ExecutionOperation
	for _, next := range operations {
		if next.Kind == workflow.ExecutionStop {
			t.Fatal("unconfirmed stop was reissued")
		}
		if next.Kind == workflow.ExecutionObserve && next.Ref == op.Ref {
			observe = next
		}
	}
	appendHostWorkerRecord(t, child.Transcript, "event_msg", map[string]string{"type": "task_complete", "turn_id": messageTurn})
	if CheckDispatch(f.root, retry) == nil {
		t.Fatal("finished original turn received an interrupt")
	}
	appendHostWorkerRecord(t, child.Transcript, "event_msg", map[string]string{"type": "task_started", "turn_id": "another-turn"})
	if CheckDispatch(f.root, retry) == nil {
		t.Fatal("another turn received the original interrupt")
	}
	end, err := harness.VerifyExecutionObservation(observe, workflow.ExecutionObservation{}, host.Call{Provider: op.Provider, Session: op.Parent}, harness.ExecutionServices{})
	if err != nil || end.Ref != op.Ref || end.Kind != workflow.ExecutionEnded || end.Cause != workflow.ExecutionCompleted {
		t.Fatal("stop lost the original terminal observation", end.Kind, end.Cause, err)
	}
}

func TestExecutionMessageRecoveryUsesOriginalRecipientAndMessageID(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false)
	f := d.f
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller}
	f.dependencies.ExecutionParent = fixtureExecutionParent
	f.dependencies.VerifyExecutionObservation = func(op workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		return harness.VerifyExecutionObservation(op, fact, caller, harness.ExecutionServices{})
	}
	op, err := f.prepareExecution(t.Context(), action, session)
	if err != nil || op == nil {
		t.Fatal("missing issued execution", err)
	}
	if err := CheckDispatch(f.root, *op); err != nil {
		t.Fatal(err)
	}
	child := codexWorkerSource(t, *op, messageChild, messageTurn)
	started := executionStarted(t, *op)
	started.Reference.Payload = mustJSONBytes(t, child)
	d.submit(executionEvent(t, started))
	if CheckDispatch(f.root, *op) == nil {
		t.Fatal("registered child allowed a second launch")
	}
	op.Reference = started.Reference
	var messages []workflow.TaskMessage
	for range 2 {
		message, err := f.QueueWorkerMessage(1, "Same original text")
		if err != nil {
			t.Fatal(err)
		}
		sent, err := f.engine.ClaimTaskMessage(op.Ref, runstate.Observation{}, true, "", nil)
		if err != nil || sent == nil || sent.ID != message.ID {
			t.Fatal("missing original delivery", err)
		}
		messages = append(messages, message)
	}
	var paths []string
	for index, message := range messages {
		op.Kind, op.MessageID, op.Message = workflow.ExecutionSend, message.ID, message.Text
		raw := mustJSONBytes(t, map[string]any{"method": "send_message", "arguments": map[string]string{"target": child.AgentPath, "message": message.Text}, "returned": true, "result": "", "messageId": message.ID})
		fact := started
		fact.Kind, fact.MessageID, fact.Source = workflow.ExecutionMessageAccepted, message.ID, string(raw)
		verified, err := harness.VerifyExecutionObservation(*op, fact, host.Call{Provider: op.Provider, Session: op.Parent}, harness.ExecutionServices{})
		if err != nil || !bytes.Equal(readWorkerFile(t, verified.Source), raw) {
			t.Fatal("original acknowledgement changed", err)
		}
		paths = append(paths, verified.Source)
		if index == 0 {
			other := *op
			other.MessageID = messages[1].ID
			if found, err := harness.VerifyExecutionObservation(other, workflow.ExecutionObservation{}, host.Call{}, harness.ExecutionServices{}); err != nil || found.Kind != "" {
				t.Fatal("same text reused an unconfirmed delivery", err)
			}
			fact.MessageID = other.MessageID
			if _, err := harness.VerifyExecutionObservation(other, fact, host.Call{Provider: op.Provider, Session: op.Parent}, harness.ExecutionServices{}); err == nil {
				t.Fatal("a native acknowledgement for another message was accepted")
			}
		}
	}
	if paths[0] == paths[1] {
		t.Fatal("different messages shared a receipt")
	}
	abortHostWorker(t, f)
	if CheckDispatch(f.root, *op) == nil {
		t.Fatal("cancelled recipient retained send qualification")
	}
	d.reopen()
	_, failures, _, _ := d.f.prepareExecutions(t.Context(), session, nil)
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for i, message := range messages {
		got := snapshot.State.TaskMessages[message.ID]
		if got.Execution != op.Ref || got.Status != "ACCEPTED" || got.Source != paths[i] || got.Reason != "" || failures[message.ID] != nil {
			t.Fatalf("lost original delivery %+v, %v", got, failures[message.ID])
		}
	}
	d.f.prepareExecutions(t.Context(), session, nil)
	if again, err := d.f.engine.Load(); err != nil || again.Revision != snapshot.Revision {
		t.Fatal("receipt replay changed state", err)
	}
}

func TestMessageRecoveryAfterRecipientReplacement(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, messageParent)
	op, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	child := codexWorkerSource(t, op, messageChild, messageTurn)
	recordedHostWorker(t, f, op, child)
	message, err := f.QueueWorkerMessage(1, "Original supplementary text")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.ClaimTaskMessage(op.Ref, runstate.Observation{}, false, message.ID, nil); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, child.Transcript, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	recordedHostWorker(t, f, op, child)
	replacement, err := fixtureExecution(t, f, material.ActionID)
	if err != nil || replacement.Ref == op.Ref {
		t.Fatal("missing replacement", err)
	}
	next := codexWorkerSource(t, replacement, "66666666-aaaa-4666-8666-666666666666", "replacement-turn")
	recordedHostWorker(t, f, replacement, next)
	if _, err := f.engine.ClaimTaskMessage(replacement.Ref, runstate.Observation{}, true, message.ID, nil); err != nil {
		t.Fatal(err)
	}
	raw := mustJSONBytes(t, map[string]any{"method": "send_message", "arguments": map[string]string{"target": child.AgentPath, "message": message.Text}, "returned": true, "result": "", "messageId": message.ID})
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionMessageAccepted, MessageID: message.ID, Source: string(raw)}
	event, err := f.ExecutionObservation(op.Ref, fact, host.Call{Provider: host.Codex, Session: op.Parent})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	reopened.prepareExecutions(t.Context(), Session{}, nil)
	snapshot, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	current := snapshot.State.TaskMessages[message.ID]
	prior, ok := current.Delivery(op.Ref)
	if !ok || prior.Source != event.Execution.Source || prior.Status != "ACCEPTED" || current.Execution != replacement.Ref || current.Status != "SENDING" || current.Read {
		t.Fatalf("original delivery changed the replacement: %+v", current)
	}
}

func TestExecutionParentFailureLeavesTheOriginalDutyPending(t *testing.T) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false)
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller}
	d.f.dependencies.ExecutionParent = func(context.Context, string, string, settings.ExecutionChoice, string, func() (map[string]any, error)) (string, error) {
		return "", errors.New("native parent offline")
	}
	op, err := d.f.prepareExecution(t.Context(), action, session)
	if err == nil || !strings.Contains(err.Error(), "native parent offline") || op != nil {
		t.Fatalf("a failed parent open did not block issuance: %v", err)
	}
	if attempt, _ := driverState(t, d).AttemptForAction(action); len(attempt.Executions) != 0 {
		t.Fatal("an independent runner was reserved after parent failure")
	}
}

func TestExecutionParentUsageCountsRefusedStartWithoutAChild(t *testing.T) {
	for _, control := range []workflow.ControlKind{"", workflow.ControlAbort, workflow.ControlReset} {
		t.Run("control="+string(control), func(t *testing.T) {
			checkRefusedParentUsage(t, control)
		})
	}
}

func checkRefusedParentUsage(t *testing.T, control workflow.ControlKind) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false)
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	d.f.dependencies.ExecutionParent = fixtureExecutionParent
	d.f.dependencies.ExecutionParentUsage = harness.CodexParentUsage
	op, err := d.f.prepareExecution(t.Context(), action, Session{Caller: caller, Provider: owner.Provider, Parent: owner.Session})
	if err != nil || op == nil || op.StartDelivery == 0 {
		t.Fatal("missing signed parent operation", err)
	}
	otherUsage := d.f.dependencies.NativeUsageSource
	d.f.dependencies.NativeUsageSource = func(provider, dir string, handle workflow.NativeHandle, request []byte) (string, error) {
		if dir == op.Directory {
			t.Fatal("an undelivered launch cannot have a child usage source")
		}
		if otherUsage == nil {
			return "", errors.New("usage is unavailable for this earlier fixture")
		}
		return otherUsage(provider, dir, handle, request)
	}
	transcript := filepath.Join(t.TempDir(), "parent.jsonl")
	identity := map[string]string{"id": op.Parent, "session_id": op.Parent, "source": "vscode"}
	if err := os.WriteFile(transcript, append(mustJSONBytes(t, map[string]any{"type": "session_meta", "payload": identity}), '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, transcript, "event_msg", map[string]string{"type": "task_started", "turn_id": "loader"})
	appendHostWorkerRecord(t, transcript, "token_usage_record", map[string]any{
		"thread_id": op.Parent, "turn_id": "loader", "response_id": "loader-response",
		"usage": map[string]int{"input_tokens": 28, "cached_input_tokens": 9, "output_tokens": 3},
	})
	appendHostWorkerRecord(t, transcript, "event_msg", map[string]string{"type": "task_complete", "turn_id": "loader"})
	receipt := map[string]any{"threadId": op.Parent, "turn": map[string]string{"id": "loader"}, "operation": op.Kind, "requestDigest": op.RequestDigest, "transcript": transcript}
	if err := writeJSONAtomic(filepath.Join(op.Directory, "native-parent-loader.json"), receipt); err != nil {
		t.Fatal(err)
	}
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, EventID: "loader-refused", Source: transcript,
		Kind: workflow.ExecutionStartFailed, Operation: op.Kind, StartDelivery: op.StartDelivery, Reason: "load refused",
		FailureClass: definition.FailureUserActionRequired}
	prefix := readWorkerFile(t, transcript)
	event, err := workflow.NewExecutionObservationEvent(fact.WithSourcePrefix(transcript, len(prefix), definition.Digest(prefix)))
	if err != nil {
		t.Fatal(err)
	}
	switch control {
	case workflow.ControlAbort:
		abortRun(t, d)
	case workflow.ControlReset:
		resetControl(t, d)
	}
	if control != "" {
		d.reopen()
		pending, err := d.f.ExecutionOperation(op.Ref)
		if err != nil || !pending.ObservesStop() || pending.StartDelivery != op.StartDelivery {
			t.Fatal("missing original start under control", err)
		}
	}
	for range 2 {
		if _, _, _, err := d.f.submit(event, "", false); err != nil {
			t.Fatal(err)
		}
	}
	d.reopen()
	if pending, err := d.f.prepareExecution(t.Context(), action, Session{Caller: caller, Provider: owner.Provider, Parent: owner.Session}); err != nil || pending != nil {
		t.Fatal("the parent was reentered without a recovery decision", err)
	}
	if control != "" {
		d.run, err = d.f.Drive()
		if err != nil {
			t.Fatal(err)
		}
	}
	saved := driverState(t, d)
	if saved.Cost == nil {
		t.Fatal("no usage recorded for the denied parent turn")
	}
	if control != "" {
		if control == workflow.ControlAbort && saved.Phase != workflow.PhaseTerminal || control == workflow.ControlReset && d.run.PendingRequirementAsk == nil {
			t.Fatal("the refused launch held the original control open", d.run.Status)
		}
		attempt, execution, err := saved.Execution(op.Ref)
		if err != nil || !execution.Stopped() || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 || len(saved.PendingHostActions) != 0 {
			t.Fatal("refused start did not settle its original stop", err)
		}
		for _, ask := range saved.PendingAsks {
			if ask.Control == workflow.ControlRecovery && ask.Execution != nil && *ask.Execution == op.Ref {
				t.Fatal("a stopped start requested recovery")
			}
		}
	}
	cost := saved.Cost.Dispatches[op.Ref.ExecutionID]
	if cost.Source != workflow.CostTranscript || cost.InputCacheMissTokens != 19 ||
		cost.InputCacheHitTokens != 9 || cost.OutputTokens != 3 {
		t.Fatalf("expected exactly the original parent usage, got %+v", cost)
	}
	operations, err := d.f.appendIssuedOperations(saved, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, pending := range operations {
		if pending.Ref == op.Ref {
			t.Fatal("an explicitly refused launch still needs observation")
		}
	}
}

func issuedParentUsage(t *testing.T) (*validationDriver, *workflow.ExecutionOperation, host.Invocation, workflow.ExecutionObservation, string) {
	d, owner, caller := dshControlledDevelopment(t, commandPlan(), false)
	f := d.f
	action, _ := d.action(definition.HandlerDevelopmentBatch)
	f.dependencies.ExecutionParent = fixtureExecutionParent
	f.dependencies.ExecutionParentUsage = harness.CodexParentUsage
	op, err := f.prepareExecution(t.Context(), action, Session{Caller: caller, Provider: owner.Provider, Parent: owner.Session})
	if err != nil || op == nil {
		t.Fatal("missing issued execution", err)
	}
	child := codexWorkerSource(t, *op, messageChild, messageTurn)
	started := executionStarted(t, *op)
	started.Reference.Payload = mustJSONBytes(t, child)
	d.submit(executionEvent(t, started))
	f.dependencies.NativeUsageSource = func(provider, dir string, handle workflow.NativeHandle, body []byte) (string, error) {
		if provider != host.Codex || dir != op.Directory || definition.Digest(body) != op.RequestDigest || string(handle.Payload) != string(started.Reference.Payload) {
			return "", errors.New("different execution")
		}
		return child.Transcript, nil
	}
	transcript := filepath.Join(t.TempDir(), "parent.jsonl")
	identity := map[string]string{"id": messageParent, "session_id": messageParent, "source": "vscode"}
	if err := os.WriteFile(transcript, append(mustJSONBytes(t, map[string]any{"type": "session_meta", "payload": identity}), '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	return d, op, child, started, transcript
}

func TestExecutionParentUsageCompletesAfterChildAndReopen(t *testing.T) {
	d, op, _, started, transcript := issuedParentUsage(t)
	appendHostWorkerRecord(t, transcript, "event_msg", map[string]string{"type": "task_started", "turn_id": "spawn"})
	receipt := map[string]any{"threadId": messageParent, "turn": map[string]string{"id": "spawn"}, "operation": workflow.ExecutionStart, "requestDigest": op.RequestDigest, "transcript": transcript}
	if err := writeJSONAtomic(filepath.Join(op.Directory, "native-parent-spawn.json"), receipt); err != nil {
		t.Fatal(err)
	}
	ended := started
	ended.EventID, ended.Kind, ended.Cause = "child-ended", workflow.ExecutionEnded, workflow.ExecutionInterrupted

	d.submit(executionEvent(t, ended))
	entry := driverState(t, d).Cost.Dispatches[op.Ref.ExecutionID]
	if entry.Source != workflow.CostUnavailable || entry.TotalInputTokens != 13 || entry.OutputTokens != 3 {
		t.Fatal("unfinished parent erased child usage", entry)
	}
	appendHostWorkerRecord(t, transcript, "token_usage_record", map[string]any{
		"thread_id": messageParent, "turn_id": "spawn", "response_id": "response-spawn",
		"usage": map[string]int{"input_tokens": 11, "cached_input_tokens": 4, "output_tokens": 3},
	})
	appendHostWorkerRecord(t, transcript, "event_msg", map[string]string{"type": "task_complete", "turn_id": "spawn"})
	for range 2 {
		d.reopen()
		if _, err := d.f.Drive(); err != nil {
			t.Fatal(err)
		}
		entry = driverState(t, d).Cost.Dispatches[op.Ref.ExecutionID]
		if entry.Source != workflow.CostTranscript || entry.TotalInputTokens != 24 || entry.InputCacheHitTokens != 9 || entry.OutputTokens != 6 {
			t.Fatal("parent usage was not settled once", entry)
		}
	}
}

func TestExecutionParentUsageCountsOnlyTheSignedDispatchTurns(t *testing.T) {
	d, op, child, started, transcript := issuedParentUsage(t)
	f := d.f
	for _, turn := range []string{"spawn", "another-child", "message"} {
		appendHostWorkerRecord(t, transcript, "event_msg", map[string]string{"type": "task_started", "turn_id": turn})
		appendHostWorkerRecord(t, transcript, "token_usage_record", map[string]any{
			"thread_id": messageParent, "turn_id": turn, "response_id": "response-" + turn,
			"usage": map[string]int{"input_tokens": 11, "cached_input_tokens": 4, "output_tokens": 3},
		})
		appendHostWorkerRecord(t, transcript, "event_msg", map[string]string{"type": "task_complete", "turn_id": turn})
	}
	ended := started
	ended.Kind, ended.Cause = workflow.ExecutionEnded, workflow.ExecutionInterrupted
	check := func(status string, want workflow.TokenUsage) {
		t.Helper()
		samples, err := f.executionSamples([]workflow.ExecutionObservation{ended})
		if err != nil {
			t.Fatal(err)
		}
		for ref, value := range samples.Costs {
			if ref.Execution == op.Ref {
				if value.State != status || value.Usage != want || (status == workflow.CostSourceReady) != (value.Reason == "") {
					t.Fatalf("execution usage = %+v, want %s %+v", value, status, want)
				}
				return
			}
		}
		t.Fatal("missing original execution usage")
	}
	check(workflow.CostSourceUnavailable, workflow.TokenUsage{InputCacheMissTokens: 8, InputCacheHitTokens: 5, OutputTokens: 3})
	for turn, kind := range map[string]workflow.ExecutionOperationKind{"spawn": workflow.ExecutionStart, "message": workflow.ExecutionSend} {
		receipt := map[string]any{"threadId": messageParent, "turn": map[string]string{"id": turn}, "operation": kind, "requestDigest": op.RequestDigest, "transcript": transcript}
		if err := writeJSONAtomic(filepath.Join(op.Directory, "native-parent-"+turn+".json"), receipt); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		check(workflow.CostSourceReady, workflow.TokenUsage{InputCacheMissTokens: 22, InputCacheHitTokens: 13, OutputTokens: 9})
	}
	ended.EventID = "child-ended"
	event := executionEvent(t, ended)
	original := readWorkerFile(t, transcript)
	receipt := filepath.Join(op.Directory, "native-parent-spawn.json")
	for _, change := range []struct {
		path string
		body []byte
	}{
		{transcript, bytes.Replace(original, []byte("response-spawn"), []byte("response-other"), 1)},
		{transcript, original[:len(original)-1]},
		{receipt, append(readWorkerFile(t, receipt), '\n')},
		{child.Transcript, append(readWorkerFile(t, child.Transcript), '\n')},
	} {
		before := readWorkerFile(t, change.path)
		_, _, changed, err := f.submitBound(event, "", false, func() (workflow.Event, error) {
			return event, os.WriteFile(change.path, change.body, 0600)
		}, nil)
		var fingerprint *persistence.FingerprintChangedError
		if !errors.As(err, &fingerprint) || changed {
			t.Fatal("changed dispatch evidence reached the cost ledger", change.path, err)
		}
		if err := os.WriteFile(change.path, before, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Another dispatch can already be writing the shared rollout when this
	// child ends. Only complete records participated in its measurement.
	whole, err := f.executionSamples([]workflow.ExecutionObservation{ended}, transcript)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, append(original, []byte(`{"type":"event_msg","payload":`)...), 0600); err != nil {
		t.Fatal(err)
	}
	expected, err := whole.Facts.Digest()
	current, readErr := whole.Fingerprint()
	if err != nil || readErr != nil || current == expected {
		t.Fatal("an explicit full-file read ignored the append", err, readErr)
	}
	sampled, err := f.executionSamples([]workflow.ExecutionObservation{ended})
	if err != nil {
		t.Fatal(err)
	}
	var parentDigest string
	for _, fact := range sampled.Facts.Facts {
		if fact.Key == transcript {
			parentDigest = fact.Value
		}
	}
	if parentDigest != definition.Digest(original) {
		t.Fatal("shared parent sampling did not bind exactly the complete records")
	}
	accepted, _, changed, err := f.submitBound(event, "", false, func() (workflow.Event, error) {
		next := []byte(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"sibling"}}` + "\n")
		return event, os.WriteFile(transcript, append(original, next...), 0600)
	}, nil)
	if err != nil || !changed || accepted.Status != "ACCEPTED" {
		t.Fatal("an unrelated dispatch blocked settlement of the original child", err)
	}
	d.reopen()
	cost := driverState(t, d).Cost.Dispatches[op.Ref.ExecutionID]
	if cost.Source != workflow.CostTranscript || cost.InputCacheMissTokens != 22 || cost.InputCacheHitTokens != 13 || cost.OutputTokens != 9 {
		t.Fatalf("reopened dispatch cost lost its original turn usage: %+v", cost)
	}
}
