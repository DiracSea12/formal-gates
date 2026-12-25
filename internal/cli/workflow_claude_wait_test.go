package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func claudeConsumer(t *testing.T) (*app.Application, string, IO) {
	t.Helper()
	return claudeConsumerAt(t, t.TempDir())
}

func claudeConsumerAt(t *testing.T, root string) (*app.Application, string, IO) {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "PROGRAMDATA", "TEMP", "TMP", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, home)
	}
	testkit.ConfigureNativePaths(t, root, host.Claude)
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.Claude, Model: "opus", ReasoningEffort: "max"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receipt := writerIntakeReceipt(t, root)
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-runtime", "sha256:package", host.Claude)
	for _, suffix := range []string{"", ".bootstrap.json"} {
		body, err := os.ReadFile(registry + suffix)
		if err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, filepath.Join(home, ".formal-gates", "registry.json"+suffix), string(body))
	}
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "prompts", "reviewer-base.md"), catalog.Base)
	for _, p := range catalog.Actions {
		mustWriteCLI(t, filepath.Join(target, "prompts", "actions", p.ID+".md"), p.Content)
	}
	for _, p := range catalog.Gates {
		mustWriteCLI(t, filepath.Join(target, "gates", p.ID+".md"), p.Content)
	}
	owner := app.OwnerBinding{Session: "native-parent"}
	f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Owner: owner, Request: app.StartRequest{RunID: "native-consumer", Provider: host.Claude, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: host.Claude, PackageDigest: "sha256:package", InstalledTargetIdentity: "native-runtime", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	return f, root, IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), owner: &owner, nativeCall: &host.Call{Provider: host.Claude, Session: owner.Session}, nativeSource: &workflowNativeSource{Session: owner.Session}}
}

func TestClaudeConsumerAdmitsCompletionAfterLongNativeTurn(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	operation := nativeConsumerOperation(t, first)
	reference := nativeConsumerSource(t, operation, "native-child", "native-turn")
	nativeConsumerObserve(t, streams, root, operation, nativeConsumerFact(t, operation, reference, workflow.ExecutionRunning, ""))
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	original := readNativeConsumerFile(t, filepath.Join(operation.Directory, "native-request.json"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var consumers sync.WaitGroup
	defer func() {
		cancel()
		consumers.Wait()
	}()
	streams.Context, streams.consumerContext, streams.consumerWaits, streams.consumerRuns = ctx, ctx, &consumers, &sync.Map{}
	drive := streams
	drive.nativeTool = "drive"
	done := make(chan workflowOutcome, 1)
	go func() {
		view, err := consumeWorkflow(drive, f, root, operation.Ref.RunID)
		done <- workflowOutcome{view, err}
	}()
	select {
	case result := <-done:
		t.Fatal("running native turn returned before its terminal event", result.result.Boundary, result.err)
	case <-time.After(10200 * time.Millisecond):
	}
	nativeConsumerComplete(t, reference, "answer")
	nativeConsumerObserve(t, streams, root, operation, nativeConsumerFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	select {
	case reply := <-done:
		view := reply.result
		if reply.err != nil || view.Boundary != workflowBlocked || len(view.Run.ReviewVerifications) != 1 || view.Run.ReviewVerifications[0].ActionID != operation.Material.ActionID || len(view.Operations) != 0 {
			t.Fatal("long native result did not reach its original verification boundary", view, reply.err)
		}
	case <-ctx.Done():
		t.Fatal("real terminal event did not release the original drive", ctx.Err())
	}
	if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(operation.Directory, "native-request.json"))) {
		t.Fatal("observation changed original invocation bytes")
	}
}

func connectNativeConsumer(t *testing.T, streams IO) IO {
	t.Helper()
	ctx := testWaitContext(t, t.Context())
	var consumers sync.WaitGroup
	t.Cleanup(consumers.Wait)
	streams.Context, streams.consumerContext, streams.consumerWaits, streams.consumerRuns = ctx, ctx, &consumers, &sync.Map{}
	return streams
}

func TestClaudeConfirmationContinuesUntilWorkerQuestion(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := t.TempDir()
	owner := app.OwnerBinding{Session: "native-parent"}
	f := startAdmittedEngineRunForOwner(t, root, host.Claude, owner, []string{host.Claude})
	caller := runController(t, f)
	streams := IO{Application: f.Dependencies(), Services: testExecutionServices(), Context: t.Context(),
		owner: &owner, nativeCall: &caller, nativeSource: &workflowNativeSource{Session: owner.Session}}
	first, err := consumeWorkflow(streams, f, root, f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	if _, _, err := f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, pending, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	keep, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, pending, workflow.ControlAbort), Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, f.RunID(), "control"), keep)
	if err != nil {
		t.Fatal(err)
	}
	question := startWorkerQuestionJob(t, root, f.RunID(), true)
	streams = connectNativeConsumer(t, streams)
	streams.nativeTool = "confirm_conversation"
	arguments := mustJSON(t, map[string]any{"root": root, "candidate": position})
	var reply any
	done := make(chan error, 1)
	go func() {
		reply, err = callConfirmationTool(streams.nativeTool, arguments, streams, func(any) error {
			return errors.New("unexpected confirmation form")
		}, root, "")
		done <- err
	}()
	publishLateWorkerQuestion(t, f, question)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	shown := reply.(harness.MCPToolResult)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	facts := shown.Program.(workflowHostFacts)
	if askIndex(t, run, workflow.ControlAbort) != 0 || len(facts.Operations) != 0 || len(facts.FeedbackDeliveries) != 1 ||
		!strings.Contains(facts.FeedbackDeliveries[0].Feedback, "Choose actual content") {
		t.Fatal("confirmation did not wait for the worker question", shown.Text)
	}
}

func TestWorkerReportsRunningWhileDriveWaitsForCompletion(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	reference := nativeConsumerSource(t, op, "native-child", "native-turn")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var consumers sync.WaitGroup
	defer func() {
		cancel()
		consumers.Wait()
	}()
	streams.Context, streams.consumerContext, streams.consumerWaits, streams.consumerRuns = ctx, ctx, &consumers, &sync.Map{}
	drive := streams
	drive.nativeTool = "drive"
	started := make(chan struct{})
	drive.consumerOwner = func(key string, _ uint64, released bool) {
		if !released && key == f.Root()+"\x00"+op.Ref.RunID {
			close(started)
		}
	}
	done := make(chan workflowOutcome, 1)
	go func() {
		result, err := consumeWorkflow(drive, f, root, op.Ref.RunID)
		done <- workflowOutcome{result, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("drive did not subscribe to the native execution")
	}
	streams.nativeTool = "worker"
	operations := receiveOriginalOperations(t, streams, root, op.Parent)
	if len(operations) != 1 || operations[0].Ref != op.Ref || operations[0].Kind != workflow.ExecutionObserve || operations[0].RequestDigest != op.RequestDigest {
		t.Fatal("the parent hook did not receive the original observation while drive waited", len(operations))
	}
	value, err := callWorkflowWorker(workflowWorkerInput{Operation: "observe", ObserveOnly: true, Root: root, Execution: op.Ref,
		Observation: nativeConsumerFact(t, op, reference, workflow.ExecutionRunning, "")}, streams)
	running := hostAnswer(t, value, err)
	binding := running.Binding
	if running.Acceptance != "ACCEPTED" || binding == nil || !binding.Running || len(running.Operations) != 0 {
		t.Fatal("running report did not return its original acceptance", running)
	}
	checkIndependentWorkerRecovery(t, streams, root, op)
	select {
	case early := <-done:
		t.Fatal("the running report ended the waiting drive", early.result.Boundary, early.err)
	default:
	}
	if _, err := workertest.Tool(op.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerComplete(t, reference, "answer")
	ended := nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	if ended.Acceptance != "ACCEPTED" || ended.Binding == nil || !ended.Binding.Released || !bytes.Equal(ended.Binding.Reference.Payload, binding.Reference.Payload) {
		t.Fatal("end report did not return its original execution", ended.Acceptance, ended.Binding)
	}
	if ended.text != "" {
		t.Fatal("the end report repeats what the waiting drive returns", ended.text)
	}
	reply := <-done
	if reply.err != nil || reply.result.Silent || len(reply.result.Run.ReviewVerifications) != 1 || reply.result.Run.ReviewVerifications[0].ActionID != op.Material.ActionID {
		t.Fatal("drive lost the verification after the last report", reply.result.Boundary, reply.err)
	}
}

// A drive observing another run cannot receive this worker's recovery question.
func checkIndependentWorkerRecovery(t *testing.T, streams IO, root string, busy workflow.ExecutionOperation) {
	t.Helper()
	binding, err := app.UnfinishedRunAdmission(root, busy.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	other, run, err := streams.Application.Start(app.StartOptions{
		Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root,
		Owner: *streams.owner, Admission: binding,
		Request: app.StartRequest{RunID: "independent", Provider: busy.Provider, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)},
	})
	if err != nil {
		t.Fatal(err)
	}
	streams.nativeForm = func(any) error {
		return errors.New("recovery opened before its original presentation")
	}
	first, err := consumeWorkflow(streams, other, root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	if op.Ref.RunID != run.RunID || op.Parent != busy.Parent || op.Kind != workflow.ExecutionStart {
		t.Fatal("independent start changed its owner", op.Ref, op.Parent)
	}
	ref := nativeConsumerSource(t, op, "other-child", "other-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	nativeConsumerComplete(t, ref, "error")
	reply := nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionFailed))
	records := currentRun(t, other).RecoveryRecords
	if len(records) != 1 || records[0].AttemptID != op.Ref.AttemptID || len(reply.FeedbackDeliveries) != 1 || reply.FeedbackDeliveries[0].FeedbackSources[0]["runId"] != run.RunID {
		t.Fatal("last report lost its own recovery decision", records, reply.text)
	}
}

func TestClaudeSourcePreservesOriginalEnvelope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	raw := json.RawMessage(`{"root":"original-root","source":{"session":"native-parent"}}`)
	metadata := json.RawMessage(`{"claudecode/toolUseId":"original-call"}`)
	if _, _, _, err := workflowRequestSource(context.Background(), "drive", raw, metadata); err == nil {
		t.Fatal("missing original source was accepted")
	}
	mustWriteCLI(t, filepath.Join(home, "projects", "workspace", "native-parent.jsonl"), `{"type":"user","sessionId":"native-parent","cwd":"original-root","message":{"content":"original"}}`+"\n")
	body, source, owner, err := workflowRequestSource(context.Background(), "drive", raw, metadata)
	if err != nil || string(body) != `{"root":"original-root"}` || source.Session != "native-parent" || owner.Session != "native-parent" {
		t.Fatal("original source or input changed", source, owner, err)
	}
	if string(raw) != `{"root":"original-root","source":{"session":"native-parent"}}` || string(metadata) != `{"claudecode/toolUseId":"original-call"}` {
		t.Fatal("source projection rewrote original envelope")
	}
}
