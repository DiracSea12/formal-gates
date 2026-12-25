package cli

import (
	"encoding/json"
	"errors"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"strings"
	"testing"
)

func testClaudeWorkerRecovery(t *testing.T, operation string) {
	t.Helper()
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	ref := nativeConsumerSource(t, op, "native-child", "native-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	if operation == "unobservable" {
		observed, err := f.ExecutionOperation(op.Ref)
		if err != nil {
			t.Fatal(err)
		}
		nativeConsumerObserve(t, streams, root, op, harness.ExecutionOperationErrorFact(observed, errors.New("original native connection unavailable")))
	} else {
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": "tool", "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "tool_use", "id": "worker-call", "name": "mcp__plugin_formal-gates_formal-gates__worker", "input": map[string]any{"operation": operation, "execution": op.Ref}}}}})
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "user", "uuid": "cancelled", "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "worker-call", "is_error": true, "content": "context canceled"}}}})
	}
	for range 2 {
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		view := claimWorkerOperations(t, streams, root, op.Ref.RunID)
		same := nativeConsumerOperation(t, view)
		attempt, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || same.Ref != op.Ref || same.Kind != workflow.ExecutionObserve || execution.Termination() != nil || attempt.BusinessFailures != 0 {
			t.Fatal("tool cancellation or missing transport replaced live native duty", view, err)
		}
		if operation == "unobservable" && !strings.Contains(view.text, "original native connection unavailable") {
			t.Fatal("reopen lost original unavailable reason", view.text)
		}
	}
	if strings.Contains(string(readNativeConsumerFile(t, ref.UsageTranscript)), "turn.complete") {
		t.Fatal("cancelled tool fabricated native end")
	}
	nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": ref.Turn, "agentId": ref.Session, "reason": "aborted", "isAborted": true}})
	replaced := nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted))
	next := nativeConsumerOperation(t, replaced)
	if next.Kind != workflow.ExecutionStart || next.Ref.AttemptID != op.Ref.AttemptID || next.Ref.ExecutionID == op.Ref.ExecutionID || next.Material != op.Material {
		t.Fatal("actual original interruption lost same attempt replacement", next)
	}
	nextRef := nativeConsumerSource(t, next, "replacement-child", "replacement-turn")
	nativeConsumerObserve(t, streams, root, next, nativeConsumerFact(t, next, nextRef, workflow.ExecutionRunning, ""))
	if _, err := workertest.Tool(next.Directory, "submit", nextRef.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerComplete(t, nextRef, "answer")
	nativeConsumerObserve(t, streams, root, next, nativeConsumerFact(t, next, nextRef, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	state := nativeConsumerState(t, f)
	if state.Results[next.Material.ActionID].Execution != next.Ref || state.Attempts[next.Ref.AttemptID].BusinessFailures != 0 {
		t.Fatal("replacement result lost normal admission or retry accounting")
	}
}
func TestClaudeCancelledToolRetainsNativeWriter(t *testing.T) {
	for _, op := range []string{"workspace", "submit"} {
		t.Run(op, func(t *testing.T) { testClaudeWorkerRecovery(t, op) })
	}
}
