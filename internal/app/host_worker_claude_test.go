package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func appendNativeRecord(t *testing.T, path string, record any) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewEncoder(file).Encode(record)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
}

func claudeWorkerSource(t *testing.T, operation workflow.ExecutionOperation, child, turn string) host.Invocation {
	t.Helper()
	reference := host.Invocation{Provider: host.Claude, Session: child, Parent: operation.Parent, AgentType: "formal-gates:" + operation.Locator, Transcript: filepath.Join(operation.Directory, "original-session.jsonl"), UsageTranscript: filepath.Join(operation.Directory, "native-events.jsonl"), Turn: turn}
	appendNativeRecord(t, reference.Transcript, map[string]any{"type": "user", "uuid": "input-" + turn, "sessionId": reference.Parent, "agentId": child, "isSidechain": true, "cwd": operation.Workspace, "message": map[string]any{"content": "original issued prompt"}})
	appendNativeRecord(t, reference.Transcript, map[string]any{"type": "api-request", "id": "request-" + turn, "sessionId": reference.Parent, "agentId": child, "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
	appendNativeRecord(t, reference.UsageTranscript, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": turn, "agentId": child, "index": 0, "model": "claude-opus-model", "effort": "max"}})
	return reference
}

func claudeNativeFact(t *testing.T, operation workflow.ExecutionOperation, reference host.Invocation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause, status string) workflow.ExecutionObservation {
	t.Helper()
	return nativeChildFact(t, operation, reference, kind, cause, map[string]any{"session": reference.Parent, "agent": map[string]any{"id": reference.Session, "type": reference.AgentType, "status": status, "spawnedBy": "formal-gates", "parentId": ""}, "event": map[string]any{"agentId": reference.Session, "turnId": reference.Turn}})
}

func claudeNativeCompletion(t *testing.T, reference host.Invocation) {
	t.Helper()
	appendNativeRecord(t, reference.Transcript, map[string]any{"type": "assistant", "uuid": "response-" + reference.Turn, "sessionId": reference.Parent, "agentId": reference.Session, "isSidechain": true, "requestRef": "request-" + reference.Turn, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "text", "text": "complete"}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
}

func TestClaudeHostWorkerReservationRecoveryAndManagedResult(t *testing.T) {
	requireEndToEnd(t)
	f, operation := nativeChildApplication(t, "claude", "opus", "max")
	statePath := filepath.Join(f.root, EngineNamespace, f.runID, "state.json")
	stateBytes := readWorkerFile(t, statePath)
	workers, err := InstallationPendingWorkers(InstallationRun{Root: f.root, RunID: f.runID})
	run, showErr := f.Show()
	if err != nil || showErr != nil || len(workers) == 0 || len(workers) != len(run.PendingActions) {
		t.Fatal("installation diagnostics lost issued workers", workers, err, showErr)
	}
	if !bytes.Equal(stateBytes, readWorkerFile(t, statePath)) {
		t.Fatal("installation diagnostics advanced the run")
	}
	original := readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))
	reference := claudeWorkerSource(t, operation, "native-child", "native-turn")
	running := claudeNativeFact(t, operation, reference, workflow.ExecutionRunning, "", "running")
	admitNativeChild(t, f, operation, running)
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	same, err := fixtureExecution(t, f, operation.Material.ActionID)
	if err != nil || same.Ref != operation.Ref || same.Kind != workflow.ExecutionObserve {
		t.Fatal("reopen dispatched a second native child", err)
	}
	before, _ := f.engine.Load()
	native := readWorkerFile(t, reference.Transcript)
	wrong := bytes.Replace(native, []byte(`"effort":"max"`), []byte(`"effort":"high"`), 1)
	if err := os.WriteFile(reference.Transcript, wrong, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, running, host.Call{Provider: operation.Provider, Session: operation.Parent}); err == nil {
		t.Fatal("native request selection mismatch accepted")
	}
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err == nil {
		t.Fatal("native selection mismatch acquired write qualification")
	}
	after, _ := f.engine.Load()
	if before.Revision != after.Revision {
		t.Fatal("rejected original selection changed state")
	}
	if err := os.WriteFile(reference.Transcript, native, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	before, _ = f.engine.Load()
	submitted, staged := before.State.StagedResults[operation.Ref.ExecutionID]
	if !staged || submitted.Execution != operation.Ref || submitted.Outcome != workflow.OutcomePass {
		t.Fatal("original live submission lost its execution binding", submitted)
	}
	paths, err := filepath.Glob(filepath.Join(operation.Directory, "source-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatal("original submission source unavailable", paths, err)
	}
	submissionBody := readWorkerFile(t, paths[0])
	var submissionSource map[string]any
	if err := json.Unmarshal(submissionBody, &submissionSource); err != nil {
		t.Fatal(err)
	}
	verified, err := harness.NativeWorkerResultEvidence("claude", operation.Directory, submissionSource, hostWorkerServices(f))
	if err != nil || verified.Identity != reference.Session || verified.Digest != submitted.PayloadDigest || string(verified.Answer) != `{"findings":[]}` {
		t.Fatal("live submission lacks its original source proof", verified, err)
	}
	appendNativeRecord(t, reference.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": reference.Turn, "agentId": reference.Session, "reason": "answer", "usage": map[string]any{"model": "claude-opus-model", "input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	ended := claudeNativeFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed")
	for index := range 2 {
		admitNativeChild(t, f, operation, ended)
		after, _ = f.engine.Load()
		attempt, execution, err := after.State.Execution(operation.Ref)
		issued := before.State.Attempts[operation.Ref.AttemptID]
		if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionCompleted || len(attempt.Executions) != len(issued.Executions) || attempt.BusinessFailures != issued.BusinessFailures {
			t.Fatal("native end changed the original execution or business budget", attempt, execution, err)
		}
		if !reflect.DeepEqual(after.State.Results[operation.Material.ActionID], submitted) || len(after.State.ReviewSeries.ProductReview.RawCandidates) != 0 {
			t.Fatal("native end did not retain only the verified original submission")
		}
		if _, err := harness.HostWorkerResultSource(operation.Directory, hostWorkerServices(f)); !errors.Is(err, host.ErrInvocationPending) {
			t.Fatal("incomplete host source did not retain its original pending cause", err)
		}
		if index == 0 {
			stateBytes = readWorkerFile(t, statePath)
		} else if !bytes.Equal(stateBytes, readWorkerFile(t, statePath)) {
			t.Fatal("repeated native end changed original state")
		}
	}
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	admitNativeChild(t, f, operation, ended)
	if !bytes.Equal(stateBytes, readWorkerFile(t, statePath)) || !bytes.Equal(submissionBody, readWorkerFile(t, paths[0])) {
		t.Fatal("reopening native end changed original state or submission evidence")
	}
	claudeNativeCompletion(t, reference)
	admitNativeChild(t, f, operation, ended)
	before, _ = f.engine.Load()
	admitNativeChild(t, f, operation, ended)
	after, err = f.engine.Load()
	if err != nil || before.Revision != after.Revision || after.State.Results[operation.Material.ActionID].Execution != operation.Ref {
		t.Fatal("original result lost its identity or replay stability", err)
	}
	source, err := harness.HostWorkerResultSource(operation.Directory, hostWorkerServices(f))
	if err != nil || source["provider"] != "claude" || source["identity"] != reference.Session {
		t.Fatal("native source identity lost", source, err)
	}
	assertHostWorkerCost(t, f, after.State, operation.Ref, host.Usage{InputCacheMissTokens: 11, InputCacheHitTokens: 2, OutputTokens: 3})
	if !bytes.Equal(original, readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))) {
		t.Fatal("registration or completion rewrote signed request")
	}
	if !bytes.Equal(submissionBody, readWorkerFile(t, paths[0])) {
		t.Fatal("completion rewrote original submission evidence")
	}
	for _, name := range []string{"owner", "identity.json", "process.json", "exit.json"} {
		if _, err := os.Stat(filepath.Join(operation.Directory, name)); !os.IsNotExist(err) {
			t.Fatal("native child fabricated runner evidence", name, err)
		}
	}
}

func abortHostWorker(t *testing.T, f *Application) Run {
	t.Helper()
	return controlHostWorker(t, f, workflow.ControlAbort, "abort")
}

func controlHostWorker(t *testing.T, f *Application, control workflow.ControlKind, choice string) Run {
	t.Helper()
	request, err := f.PrepareControl(ControlInput{Request: control})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, control), Choice: choice, Reason: "Stop the original native duty"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = f.SubmitUserControl(host.Call{}, decision, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestClaudeHostWorkerTerminationWaitsForOriginalEvidence(t *testing.T) {
	requireEndToEnd(t)
	f, operation := nativeChildApplication(t, "claude", "opus", "max")
	reference := claudeWorkerSource(t, operation, "native-child", "native-turn")
	running := claudeNativeFact(t, operation, reference, workflow.ExecutionRunning, "", "running")
	admitNativeChild(t, f, operation, running)
	run := abortHostWorker(t, f)
	var control workflow.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
			control = intent
		}
	}
	if control.ActionID == "" {
		t.Fatal("abort lost exact original child target")
	}
	admitNativeChild(t, f, operation, running)
	snapshot, _ := f.engine.Load()
	if snapshot.State.HostActionReceipts[control.ActionID].Status == workflow.HostActionStatusExecuted {
		t.Fatal("stop request was mistaken for native end")
	}
	appendNativeRecord(t, reference.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": reference.Turn, "agentId": reference.Session, "reason": "answer", "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	answered := claudeNativeFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted, "running")
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, answered, host.Call{Provider: operation.Provider, Session: operation.Parent}); err == nil {
		t.Fatal("an answer without a native terminal released the original writer")
	}
	ended := claudeNativeFact(t, operation, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed")
	admitNativeChild(t, f, operation, ended)
	terminated, err := f.currentOrTerminalState()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := terminated.State.Execution(operation.Ref)
	if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionCompleted || execution.Termination().SourceResult != "" {
		t.Fatal("the original native terminal required unavailable semantic evidence", execution, err)
	}
	if result, exists := terminated.State.Results[operation.Material.ActionID]; exists && result.Outcome == workflow.OutcomePass {
		t.Fatal("native completion invented a successful semantic result", result)
	}
	if _, err := f.WorkerExecution(operation.Ref, host.Call{Provider: operation.Provider, Session: reference.Session}); err == nil {
		t.Fatal("the ended original child retained write qualification")
	}
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	admitNativeChild(t, f, operation, ended)
	run, err = f.Drive()
	snapshot, loadErr := f.currentOrTerminalState()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if err != nil || run.Status != "ABORTED" || snapshot.State.ReconciledEffects[control.ActionID].Status != "FULFILLED" {
		t.Fatal("original terminal did not finish abort", run.Status, err)
	}
}

func TestAbortUndispatchedHostReservation(t *testing.T) {
	requireEndToEnd(t)
	f, _ := workerMaterialHostFacade(t, "claude", OwnerBinding{Session: "native-parent"})
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	for action := range run.WorkerMaterials {
		if _, _, err := f.engine.ReserveExecution(action, "native-parent", runstate.Observation{}); err != nil {
			t.Fatal(err)
		}
	}
	run = abortHostWorker(t, f)
	for range 2 {
		f, err = f.dependencies.Open(f.root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		run, err = f.Drive()
		if err != nil || run.Status != "ABORTED" || len(run.PendingActions) != 0 {
			t.Fatal("unclaimed reservation blocked abort", run.Status, err)
		}
	}
}

// hostedClaudeCreation creates one original child under a separate host process
// until the returned function ends that process. The child has recorded its
// first events and its creation has not reached the workflow.
func hostedClaudeCreation(t *testing.T) (*Application, workflow.ExecutionOperation, func()) {
	t.Helper()
	f, operation := nativeChildApplication(t, "claude", "opus", "max")
	process := exec.Command(os.Args[0], "-test.run=^TestClaimedWorkerProcess$")
	process.Env = append(os.Environ(), "FORMAL_GATES_CLAIMED_PROCESS=1")
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	end := func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	}
	t.Cleanup(end)
	services := hostWorkerServices(f)
	services.HostProcess = process.Process.Pid
	var offset int64
	for _, event := range []string{
		`{"type":"classic.SubagentStart","event":{"agentId":"native-child"}}`,
		`{"type":"agent.spawn","event":{"agentId":"native-child"}}`,
		`{"type":"turn.start","event":{"turnId":"native-turn","agentId":"native-child"}}`,
	} {
		record := harness.NativeEvidenceRecord{RequestDigest: operation.RequestDigest, Event: json.RawMessage(event), Offset: &offset}
		saved, err := harness.RecordNativeEvidence(operation, host.Call{Provider: operation.Provider, Session: operation.Parent}, record, services)
		if err != nil {
			t.Fatal(err)
		}
		offset = saved["offset"].(int64)
	}
	return f, operation, end
}

// hostedClaudeChild runs one original child under a separate host process until
// the returned function ends that process.
func hostedClaudeChild(t *testing.T) (*Application, workflow.ExecutionOperation, host.Invocation, func()) {
	t.Helper()
	f, operation, end := hostedClaudeCreation(t)
	reference := claudeWorkerSource(t, operation, "native-child", "native-turn")
	admitNativeChild(t, f, operation, claudeNativeFact(t, operation, reference, workflow.ExecutionRunning, "", "running"))
	return f, operation, reference, end
}

func claudeSession(t *testing.T, f *Application, parent string) Session {
	t.Helper()
	return controlledBy(t, f, Session{Provider: host.Claude, Parent: parent, ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return true }})
}

func TestClaudeHostExitReplacesItsChild(t *testing.T) {
	requireEndToEnd(t)
	running := func(t *testing.T) (*Application, workflow.ExecutionOperation, func()) {
		f, operation, _, end := hostedClaudeChild(t)
		return f, operation, end
	}
	for name, test := range map[string]struct {
		parent string
		child  func(*testing.T) (*Application, workflow.ExecutionOperation, func())
	}{
		"running child in the reopened session": {"native-parent", running},
		"running child in another session":      {"another-parent", running},
		"creation that was never reported":      {"native-parent", hostedClaudeCreation},
	} {
		t.Run(name, func(t *testing.T) {
			parent := test.parent
			f, operation, end := test.child(t)
			advance := func() (AdvanceResult, workflow.Attempt, workflow.Execution) {
				t.Helper()
				result, err := f.AdmitAndAdvance(t.Context(), claudeSession(t, f, parent))
				if err != nil {
					t.Fatal(err)
				}
				snapshot, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				attempt, execution, err := snapshot.State.Execution(operation.Ref)
				if err != nil {
					t.Fatal(err)
				}
				return result, attempt, execution
			}
			if _, attempt, execution := advance(); execution.Stopped() || len(attempt.Executions) != 1 {
				t.Fatal("a child was replaced while its host was running", execution)
			}
			end()
			result, attempt, execution := advance()
			next := onlyExecution(t, result)
			if next.Kind != workflow.ExecutionStart || next.Parent != parent || next.Ref.ExecutionID == operation.Ref.ExecutionID || next.Ref.AttemptID != operation.Ref.AttemptID || next.Material != operation.Material {
				t.Fatal("the original duty was not issued to a new child of the current session", next)
			}
			if termination := execution.Termination(); termination == nil || termination.Cause != workflow.ExecutionInterrupted || execution.RetiredReason == "" || attempt.BusinessFailures != 0 || len(attempt.Executions) != 2 {
				t.Fatal("the ended host did not retire its child without a business failure", attempt, execution)
			}
			result, attempt, _ = advance()
			if repeated := onlyExecution(t, result); repeated.Kind != workflow.ExecutionObserve || repeated.Ref != next.Ref || len(attempt.Executions) != 2 {
				t.Fatal("the same ended host produced another child", repeated)
			}
		})
	}
}

func TestClaudeHostExitKeepsSubmittedResult(t *testing.T) {
	requireEndToEnd(t)
	f, operation, reference, end := hostedClaudeChild(t)
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	end()
	for range 2 {
		result, err := f.AdmitAndAdvance(t.Context(), claudeSession(t, f, operation.Parent))
		if err != nil || len(result.Operations) != 0 {
			t.Fatal("submitted work was issued again", result.Operations, err)
		}
		snapshot, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		attempt, _, err := snapshot.State.Execution(operation.Ref)
		accepted := snapshot.State.Results[operation.Material.ActionID]
		if err != nil || accepted.Execution != operation.Ref || accepted.Outcome != workflow.OutcomePass || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 {
			t.Fatal("the ended host lost the submitted result or counted a failure", accepted, attempt, err)
		}
	}
}

func TestClaudeHostExitSettlesRequestedStop(t *testing.T) {
	requireEndToEnd(t)
	for control, choice := range map[workflow.ControlKind]string{workflow.ControlAbort: "abort", workflow.ControlReset: "proceed"} {
		t.Run(string(control), func(t *testing.T) {
			f, operation, _, end := hostedClaudeChild(t)
			controlHostWorker(t, f, control, choice)
			result, err := f.AdmitAndAdvance(t.Context(), claudeSession(t, f, operation.Parent))
			if err != nil || !slices.ContainsFunc(result.Operations, func(issued workflow.ExecutionOperation) bool {
				return issued.Kind == workflow.ExecutionStop && issued.Ref == operation.Ref
			}) {
				t.Fatal("the running child did not receive its stop", result.Operations, err)
			}
			end()
			for range 2 {
				result, err = f.AdmitAndAdvance(t.Context(), claudeSession(t, f, operation.Parent))
				if err != nil || len(result.Operations) != 0 {
					t.Fatal("the ended child was still issued work", result.Operations, err)
				}
			}
			if control == workflow.ControlAbort && result.Run.Status != "ABORTED" {
				t.Fatal("the ended host did not complete the abort", result.Run.Status)
			}
			if control == workflow.ControlReset && (len(result.Run.PendingAsks) != 1 || result.Run.PendingAsks[0].Control != workflow.ControlRequestRequirementChange) {
				t.Fatal("the ended host did not bring the reset to its confirmation", result.Run.PendingAsks)
			}
		})
	}
}
