package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func TestCodexUnavailableNativeWorkerUsesOriginalRecovery(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, reference)
	operation.Kind = workflow.ExecutionObserve
	unknown := harness.ExecutionOperationErrorFact(operation, errors.New("original native connection unavailable"))
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, unknown, host.Call{Provider: host.Codex, Session: operation.Parent}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f, err = f.dependencies.Open(root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		same, err := fixtureExecution(t, f, material.ActionID)
		snapshot, _ := f.engine.Load()
		attempt, execution, stateErr := snapshot.State.Execution(operation.Ref)
		if err != nil || stateErr != nil || same.Ref != operation.Ref || same.Kind != workflow.ExecutionObserve || attempt.BusinessFailures != 0 || execution.Termination() != nil {
			t.Fatal("unobservable execution was replaced without original stop evidence", err, stateErr)
		}
	}
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	recordedHostWorker(t, f, operation, reference)
	replacement, err := fixtureExecution(t, f, material.ActionID)
	if err != nil || replacement.Ref.ExecutionID == operation.Ref.ExecutionID || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Material != material {
		t.Fatal("original interrupted duty lost its same-attempt replacement", err)
	}
	ref := codexWorkerSource(t, replacement, "66666666-aaaa-4666-8666-666666666666", "replacement-turn")
	recordedHostWorker(t, f, replacement, ref)
	if _, err := workertest.Tool(replacement.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, ref.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": "replacement-turn"})
	recordedHostWorker(t, f, replacement, ref)
	snapshot, _ := f.engine.Load()
	if snapshot.State.Results[material.ActionID].Execution != replacement.Ref || snapshot.State.Attempts[operation.Ref.AttemptID].BusinessFailures != 0 {
		t.Fatal("replacement lost normal result admission or spent business retry")
	}
}

func TestHostWorkerToolFailureDoesNotDeclareInterruption(t *testing.T) {
	requireEndToEnd(t)
	f, _, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, reference)
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "item_completed", "thread_id": messageChild, "turn_id": messageTurn, "item": map[string]any{"type": "McpToolCall", "id": "cancelled-read", "server": "formal-gates", "tool": "worker", "arguments": map[string]any{"operation": "workspace", "execution": operation.Ref}, "status": "failed", "error": map[string]any{"message": "context canceled"}}})
	recordedHostWorker(t, f, operation, reference)
	snapshot, _ := f.engine.Load()
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	current, _ := attempt.CurrentExecution()
	if err != nil || execution.Observed.Kind != workflow.ExecutionRunning || execution.Termination() != nil || current.ID != operation.Ref.ExecutionID || attempt.BusinessFailures != 0 {
		t.Fatal("a failed tool call declared native interruption", err)
	}
}

func TestCodexWorkerInstallationFenceUsesOriginalRecovery(t *testing.T) {
	requireEndToEnd(t)
	const fence = "STALE_FENCING_TOKEN: owning installation is no longer active"
	for _, scenario := range []struct {
		name       string
		operation  string
		recovered  bool
		otherRun   bool
		otherMCP   bool
		wantResume bool
	}{
		{name: "context interrupted", operation: "workspace", wantResume: true},
		{name: "submit interrupted after context", operation: "submit", wantResume: true},
		{name: "context restored before normal completion", operation: "workspace", recovered: true},
		{name: "other server", operation: "workspace", otherMCP: true},
		{name: "mismatched run", operation: "workspace", otherRun: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f, _, material := hostWorkerFacade(t, messageParent)
			operation, err := fixtureExecution(t, f, material.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			reference := codexWorkerSource(t, operation, messageChild, messageTurn)
			recordedHostWorker(t, f, operation, reference)
			appendCall := func(id, server, status string, arguments map[string]any, response string, failed bool) {
				item := map[string]any{"type": "McpToolCall", "id": id, "server": server, "tool": "worker", "status": status,
					"arguments": arguments, "result": map[string]any{"content": []map[string]string{{"type": "text", "text": response}}, "isError": failed}}
				appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "item_completed", "thread_id": reference.Session, "turn_id": messageTurn, "item": item})
			}
			readContext := func() {
				appendCall("read-context", "formal-gates", "completed", map[string]any{"operation": "workspace", "arguments": map[string]any{"action": "context"}},
					`{"lines":["# findings，共 0 项\\n"],"from":1,"to":1,"total":1}`, false)
			}
			arguments := map[string]any{"operation": scenario.operation}
			if scenario.operation == "submit" {
				readContext()
				arguments["execution"] = operation.Ref
				arguments["arguments"] = map[string]any{"findings": []string{}}
			}
			server := "formal-gates"
			if scenario.otherMCP {
				server = "other-server"
			}
			if scenario.otherRun {
				arguments["runId"] = "different-run"
			}
			appendCall("inactive-installation", server, "failed", arguments, fence, true)
			if scenario.recovered {
				readContext()
			}
			appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": messageTurn})
			recordedHostWorker(t, f, operation, reference)
			snapshot, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			attempt, execution, err := snapshot.State.Execution(operation.Ref)
			if err != nil || execution.Termination() == nil {
				t.Fatal("original native completion missing", err)
			}
			end := execution.Termination()
			if !scenario.wantResume {
				if end.FailureClass == definition.FailureTransientEngine || attempt.BusinessFailures != 1 {
					t.Fatal("ordinary missing result did not spend its business retry", end.FailureClass, attempt.BusinessFailures)
				}
				return
			}
			if end.FailureClass != definition.FailureTransientEngine || end.Source != reference.Transcript || attempt.BusinessFailures != 0 {
				t.Fatal("original installation fence spent a business retry", end.FailureClass, attempt.BusinessFailures, end.Reason)
			}
			replacement, err := fixtureExecution(t, f, material.ActionID)
			if err != nil || replacement.Ref.ExecutionID == operation.Ref.ExecutionID || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Material != material {
				t.Fatal("replacement differs from the original obligation", err)
			}
		})
	}
}

func TestCodexWorkerInterruptionKeepsValidSubmittedResult(t *testing.T) {
	requireEndToEnd(t)
	for _, failure := range []string{
		"native caller has no current registered worker execution",
		"STALE_FENCING_TOKEN: owning installation is no longer active",
	} {
		t.Run(failure, func(t *testing.T) {
			verifyCodexWorkerInterruptedResult(t, failure)
		})
	}
}

func verifyCodexWorkerInterruptedResult(t *testing.T, failure string) {
	t.Helper()
	f, _, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	item := map[string]any{"type": "McpToolCall", "id": "context-call", "server": "formal-gates", "tool": "worker", "status": "failed",
		"arguments": map[string]any{"operation": "workspace", "arguments": map[string]any{"action": "context"}},
		"result":    map[string]any{"content": []map[string]string{{"type": "text", "text": failure}}, "isError": true},
	}
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "item_completed", "thread_id": reference.Session, "turn_id": messageTurn, "item": item})
	recordedHostWorker(t, f, operation, reference)
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": messageTurn})
	recordedHostWorker(t, f, operation, reference)
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	finish := execution.Termination()
	if err != nil || finish == nil || finish.Cause != workflow.ExecutionCompleted || finish.FailureClass != definition.FailureTransientEngine || finish.Source != reference.Transcript || finish.SourceResult == "" ||
		snapshot.State.Results[material.ActionID].Execution != operation.Ref || attempt.BusinessFailures != 0 || execution.RetiredReason != "" || len(attempt.Executions) != 1 {
		t.Fatal("verified semantic delivery did not settle the original duty", finish, attempt.BusinessFailures, execution.RetiredReason, err)
	}
}
