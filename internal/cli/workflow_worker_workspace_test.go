package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestDSHWorkerUsesItsIssuedWorkspace(t *testing.T) {
	f, root, streams, operation, child := workerBindingFixture(t, host.DeepSeek)
	caller := host.Call{Provider: host.DeepSeek, Session: child.Parent}
	publish := func(kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause, native map[string]string) workflow.ExecutionObservation {
		t.Helper()
		fact := nativeConsumerFact(t, operation, child, kind, cause)
		fact.Source = filepath.Join(operation.Directory, "native-observation-"+string(kind)+".json")
		native["childId"], native["runId"] = child.Session, child.RunID
		mustWriteCLI(t, fact.Source, string(mustJSON(t, struct {
			workflow.ExecutionObservation
			Native any `json:"native"`
		}{fact, native})))
		return fact
	}
	running := publish(workflow.ExecutionRunning, "", map[string]string{"status": "running"})
	observe := func(fact workflow.ExecutionObservation) (app.AdvanceResult, error) {
		return observeExecution(f, context.Background(), app.Session{ObserveOnly: true}, operation.Ref, fact, caller)
	}
	call := func(id, operationJSON string) error {
		arguments := json.RawMessage(operationJSON)
		current := workerBindingCall(t, streams, operation, child, id, arguments)
		_, err := callConfirmationTool("worker", arguments, current, nil, root, "")
		return err
	}
	list := `{"operation":"workspace","arguments":{"action":"list"}}`
	assertQualified := func(id string) {
		t.Helper()
		if _, err := observe(running); err != nil {
			t.Fatal("issued workspace did not qualify as running", err)
		}
		if err := call(id, list); err != nil {
			t.Fatal("issued workspace could not be listed", err)
		}
	}
	sequence := 5
	event := func(kind string, data any) {
		nativeConsumerRecord(t, child.Transcript, map[string]any{"sessionId": child.Session, "event": map[string]any{"seq": sequence, "type": kind, "data": data}})
		sequence++
	}
	changeDirectory := func(path string) {
		t.Helper()
		event("working-directory/change", map[string]string{"cwd": path})
		thread, _, err := child.Observe()
		if err != nil || !vcs.SamePath(thread.Workspace, path) {
			t.Fatal("original DSH record did not change the observed workspace", thread.Workspace, err)
		}
	}
	assertQualified("original-directory")
	different := t.TempDir()
	changeDirectory(different)
	if _, err := observe(running); err == nil || !strings.Contains(err.Error(), "native child workspace differs") {
		t.Fatal("replayed Running qualified another workspace", err)
	}
	if err := call("different-directory", list); err == nil || !strings.Contains(err.Error(), "native child workspace differs") {
		t.Fatal("workspace list qualified another workspace", err)
	}
	changeDirectory(operation.Workspace)
	assertQualified("restored-directory")
	changeDirectory(different)
	if err := call("different-directory-submit", `{"operation":"submit","arguments":{"findings":[]}}`); err == nil || !strings.Contains(err.Error(), "native child workspace differs") {
		t.Fatal("semantic submission qualified another workspace", err)
	}
	event("turn/end", map[string]any{"turn": 0, "reason": map[string]string{"kind": "aborted"}})
	ended := publish(workflow.ExecutionEnded, workflow.ExecutionInterrupted, map[string]string{"stopReason": "aborted"})
	if _, err := observe(ended); err != nil {
		t.Fatal("workspace mismatch discarded the original terminal", err)
	}
	_, execution, err := nativeConsumerState(t, f).Execution(operation.Ref)
	terminal := execution.Termination()
	if err != nil || terminal == nil || terminal.Cause != workflow.ExecutionInterrupted || terminal.SourceResult != "" || !strings.Contains(terminal.Reason, "native child workspace differs") {
		t.Fatal("persisted terminal qualified a result or lost the native stop", terminal, err)
	}
	if _, err := os.Stat(filepath.Join(operation.Directory, "source.json")); !os.IsNotExist(err) {
		t.Fatal("wrong workspace published a result source", err)
	}
}

// observeExecution admits an observed native fact and advances the run, as the
// worker entry does.
func observeExecution(f *app.Application, ctx context.Context, session app.Session, ref workflow.ExecutionRef, fact workflow.ExecutionObservation, caller host.Call) (app.AdvanceResult, error) {
	event, err := f.ExecutionObservation(ref, fact, caller)
	if err != nil {
		return app.AdvanceResult{}, err
	}
	return f.AdmitAndAdvance(ctx, session, event)
}
