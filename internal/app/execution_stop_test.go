package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
)

func TestFinishedAbortRetainsOriginalEvidenceAcrossAnInFlightStopReply(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek)
	original := onlyExecution(t, executionAdvance(t, f, session))
	running := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, running))

	request := testkit.RequestEvent("stop-run", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	if _, _, _, err := f.submit(request, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	token, err := f.Freshness(string(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	approve, err := testkit.NewDecideEvent("approve-stop", workflow.RequestID(request.ID), token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.submit(approve, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	issued, reply := make(chan workflow.ExecutionOperation, 1), make(chan workflow.ExecutionObservation, 1)
	f.dependencies.PerformExecution = func(ctx context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if op.Ref != original.Ref || op.RequestDigest != original.RequestDigest {
			return workflow.ExecutionObservation{}, errors.New("native operation replaced the original execution")
		}
		switch op.Kind {
		case workflow.ExecutionObserve:
			return running, nil
		case workflow.ExecutionStop:
			issued <- op
			select {
			case fact := <-reply:
				return fact, nil
			case <-ctx.Done():
				return workflow.ExecutionObservation{}, ctx.Err()
			}
		default:
			return workflow.ExecutionObservation{}, fmt.Errorf("unexpected native operation %s", op.Kind)
		}
	}
	type response struct {
		result AdvanceResult
		err    error
	}
	done := make(chan response, 1)
	go func() {
		result, err := f.AdmitAndAdvance(ctx, session)
		done <- response{result, err}
	}()
	var stop workflow.ExecutionOperation
	select {
	case stop = <-issued:
	case <-ctx.Done():
		t.Fatal("the original Stop was not issued", ctx.Err())
	}
	if stop.StopDelivery == 0 || stop.ControlRequestID == "" {
		t.Fatal("original Stop was not claimed", stop)
	}

	ended := running
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionCancelled, "original-supervisor-ended"
	ended.Source = filepath.Join(original.Directory, "exit.json")
	completion := executionEvent(t, ended)
	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	accepted, terminal, err := reopened.Submit(completion)
	if err != nil || terminal.Status != "ABORTED" {
		t.Fatal("supervisor completion did not settle the original abort", terminal.Status, err)
	}
	summaryPath := terminalSummaryPath(f.stateDir)
	before, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	ack := running
	ack.Kind, ack.EventID, ack.ControlRequestID, ack.StopDelivery = workflow.ExecutionStopAccepted, "original-stop-delivery", stop.ControlRequestID, stop.StopDelivery
	ack.Source = filepath.Join(original.Directory, "original-stop-delivery.json")
	event := executionEvent(t, ack)
	reply <- ack
	select {
	case answer := <-done:
		if answer.err != nil || answer.result.Run.Status != "ABORTED" || len(answer.result.Blocked) != 0 || len(answer.result.Operations) != 0 {
			t.Fatal("the in-flight Stop response did not return the settled abort", answer.result.Run.Status, answer.result.Blocked, answer.err)
		}
	case <-ctx.Done():
		t.Fatal("the in-flight Stop response did not finish", ctx.Err())
	}
	if replayed, _, err := reopened.Submit(completion); err != nil || replayed.EventID != accepted.EventID || replayed.Revision != accepted.Revision {
		t.Fatal("the original supervisor completion did not replay", replayed, err)
	}
	conflict := completion
	changedEnding := ended
	changedEnding.Reason = "different ending under the same event identity"
	conflict.Execution = &changedEnding
	var rejection *workflow.RejectedError
	if _, _, err := reopened.Submit(conflict); !errors.As(err, &rejection) || rejection.Code != workflow.CodeDuplicateEventMismatch {
		t.Fatal("the recorded event accepted a conflicting ending", err)
	}
	if _, _, err := reopened.Submit(event); err == nil {
		t.Fatal("an unrecorded submitted event obtained a terminal receipt")
	}
	after, err := os.ReadFile(summaryPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("the late Stop changed the original terminal summary", err)
	}
}

func TestAbortSettledElsewhereLeavesNoStopToClaim(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
	original := onlyExecution(t, executionAdvance(t, f, session))
	running := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, running))

	request := testkit.RequestEvent("stop-run", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	if _, _, _, err := f.submit(request, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	token, err := f.Freshness(string(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	approve, err := testkit.NewDecideEvent("approve-stop", workflow.RequestID(request.ID), token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.submit(approve, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}

	ended := running
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionCancelled, "original-supervisor-ended"
	ended.Source = filepath.Join(original.Directory, "exit.json")
	completion := executionEvent(t, ended)
	other, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	// A consumer asks whether the parent still receives operations before it
	// claims the stop. The other consumer settles the abort in between.
	settled := false
	session.ReceiveOperations = func() bool {
		if !settled {
			settled = true
			if _, terminal, err := other.Submit(completion); err != nil || terminal.Status != "ABORTED" {
				t.Fatal("the other consumer did not settle the original abort", terminal.Status, err)
			}
		}
		return true
	}
	result := executionAdvance(t, f, session)
	if !settled || result.Run.Status != "ABORTED" {
		t.Fatal("the settled abort was not reported", settled, result.Run.Status)
	}
	for _, operation := range result.Operations {
		if operation.Kind == workflow.ExecutionStop {
			t.Fatal("the settled abort still issued its stop", operation)
		}
	}
}

func TestAbortRetriesOnlyUndeliveredOriginalStop(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek, host.DeepSeek)
	original := onlyExecution(t, executionAdvance(t, f, session))
	running := executionStarted(t, original)
	const epoch = "original-activation"
	var ref host.Invocation
	if err := json.Unmarshal(running.Reference.Payload, &ref); err != nil {
		t.Fatal(err)
	}
	ref.Session, ref.RunID = original.Locator, epoch
	running.Reference.Payload, _ = json.Marshal(ref)
	running.Kind = workflow.ExecutionRunning
	executionAdvance(t, f, session, executionEvent(t, running))

	request := testkit.RequestEvent("original-abort", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	if _, _, _, err := f.submit(request, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	freshness, err := f.Freshness(string(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	choice, err := testkit.NewDecideEvent("original-abort-confirmed", workflow.RequestID(request.ID), freshness, "abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.submit(choice, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	var stopID string
	for id, intent := range snapshot.State.PendingHostActions {
		if intent.Terminate != nil && intent.Terminate.Execution == original.Ref {
			stopID = id
		}
	}
	if stopID == "" {
		t.Fatal("confirmed abort did not retain the original control intent")
	}

	var calls atomic.Int32
	var observations atomic.Int32
	session.Perform = func(ctx context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if op.Ref != original.Ref || op.RequestDigest != original.RequestDigest || op.Parent != original.Parent {
			return workflow.ExecutionObservation{}, fmt.Errorf("unexpected operation %s for %v", op.Kind, op.Ref)
		}
		if op.Kind == workflow.ExecutionObserve {
			observations.Add(1)
			return running, nil
		}
		if op.Kind != workflow.ExecutionStop || op.ControlRequestID != stopID || op.StopDelivery == 0 ||
			!jsonValuesEqual(op.Reference.Payload, running.Reference.Payload) {
			return workflow.ExecutionObservation{}, fmt.Errorf("unexpected stop delivery: %+v", op)
		}
		count := calls.Add(1)
		caller := host.Call{Provider: op.Provider, Session: op.Parent}
		if count <= 2 {
			var disconnected mcp.HostChannel
			_, err := disconnected.NativeChild(ctx, op)
			return harness.VerifyExecutionObservation(op, harness.ExecutionOperationErrorFact(op, err), caller, harness.ExecutionServices{})
		}
		ended := running
		ended.Kind, ended.Cause = workflow.ExecutionEnded, workflow.ExecutionInterrupted
		ended.EventID, ended.Source = "original-activation-ended", filepath.Join(op.Directory, "native-observation-ended.json")
		evidence := struct {
			workflow.ExecutionObservation
			Native map[string]any `json:"native"`
		}{ended, map[string]any{"id": op.Locator, "runId": epoch, "stopReason": "aborted"}}
		body, err := json.Marshal(evidence)
		if err != nil {
			return workflow.ExecutionObservation{}, err
		}
		if err := os.WriteFile(ended.Source, body, 0600); err != nil {
			return workflow.ExecutionObservation{}, err
		}
		return harness.VerifyExecutionObservation(op, ended, caller, harness.ExecutionServices{})
	}
	requests := make(chan AdvanceRequest)
	responses := make(chan AdvanceResult, 2)
	session.Requests, session.Subscribe = requests, true
	session.Respond = func(result AdvanceResult, _ error) { responses <- result }
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.AdmitAndAdvance(ctx, session)
		done <- err
	}()
	waitReceipt := func(previous uint64) workflow.HostActionReceipt {
		t.Helper()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			snapshot, err := f.engine.Load()
			if err == nil {
				if receipt := snapshot.State.HostActionReceipts[stopID]; receipt.StopDelivery > previous && receipt.Status == workflow.HostActionStatusFailed {
					if receipt.Source == "" || receipt.Reason == "" || snapshot.State.PendingHostActions[stopID].Terminate.Execution != original.Ref {
						t.Fatalf("original failed delivery lost its evidence or control: %+v", receipt)
					}
					return receipt
				}
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatal("undelivered original stop did not settle", calls.Load(), err)
			}
		}
	}
	first := waitReceipt(0)
	before := observations.Load()
	for observations.Load() <= before {
		select {
		case <-ctx.Done():
			t.Fatal("the original observation did not continue")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if calls.Load() != 1 {
		t.Fatal("passive observation repeated stop", calls.Load())
	}
	explicit := session
	explicit.Subscribe, explicit.Requests = false, nil
	select {
	case requests <- AdvanceRequest{Owner: f, Session: explicit}:
	case <-ctx.Done():
		t.Fatal("could not reach the original connection")
	}
	second := waitReceipt(first.StopDelivery)
	if calls.Load() != 2 {
		t.Fatal("explicit request did not retry the same stop once", calls.Load())
	}
	cancel()
	<-done

	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	explicit.Respond = nil
	result, err := reopened.AdmitAndAdvance(context.Background(), explicit)
	snapshot, loadErr := reopened.currentOrTerminalState()
	if err != nil || loadErr != nil || calls.Load() != 3 || result.Run.Status != "ABORTED" ||
		snapshot.State.ReconciledEffects[stopID].Status != "FULFILLED" {
		t.Fatalf("same effect not fulfilled after reconnect: calls=%d second=%d status=%s err=%v load=%v", calls.Load(), second.StopDelivery, result.Run.Status, err, loadErr)
	}
}

func TestEndedConsumptionLeavesNoStepRunning(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var working atomic.Bool
	session.Subscribe = true
	session.Interact = func(ctx context.Context, _ *Application, _ Run, _ func()) (bool, error) {
		working.Store(true)
		cancel()
		<-ctx.Done()
		// The step still has a file of its run to write.
		time.Sleep(50 * time.Millisecond)
		working.Store(false)
		return false, ctx.Err()
	}
	if _, err := f.AdmitAndAdvance(ctx, session); !errors.Is(err, context.Canceled) {
		t.Fatal("the closed connection did not end its consumption", err)
	}
	if working.Load() {
		t.Fatal("a step outlived its consumption")
	}
}

// A drive that stops at a pending decision leaves no later call to start what
// it issued.
func TestAnsweredCallFinishesItsStarts(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek)
	question := testkit.RequestEvent("original-user-question", workflow.ControlAbort, testkit.AbortOrKeepRunningOptions()...)
	if _, _, _, err := f.submit(question, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	answered := make(chan struct{})
	session.Respond = func(result AdvanceResult, err error) {
		if err != nil || result.Boundary() != string(workflow.KindAsk) {
			t.Error("expected the pending decision", result.Boundary(), err)
		}
		close(answered)
	}
	var started atomic.Bool
	f.dependencies.PerformExecution = func(ctx context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if op.Kind != workflow.ExecutionStart {
			t.Error("unexpected operation", op.Kind)
		}
		<-answered
		select {
		case <-ctx.Done():
			return workflow.ExecutionObservation{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		started.Store(true)
		return executionStarted(t, op), nil
	}
	if _, err := f.AdmitAndAdvance(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	if !started.Load() {
		t.Fatal("the answered call dropped the execution it was starting")
	}
	run, err := f.Show()
	if err != nil || RunningWorkerCount(run.Attempts) != 1 {
		t.Fatal("the started execution was not recorded", run.Attempts, err)
	}
}
