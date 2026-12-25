package cli

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestNativeStartupInterruptionRetiresOnlyOriginalWriterAcrossReentry(t *testing.T) {
	// The caller receives the issued start; DSH starts need its parent's
	// foreground authority and are performed through that call instead.
	for _, provider := range []string{host.Codex, host.Claude} {
		t.Run(provider, func(t *testing.T) {
			f, root, streams := nativeConsumer(t, provider, "worker-model", "high")
			first, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, first)
			ref := host.Invocation{Provider: provider, Session: "33333333-3333-4333-8333-333333333333", Parent: op.Parent,
				Transcript: filepath.Join(op.Directory, "native-session.jsonl"), Turn: "original-turn"}
			switch provider {
			case host.Codex:
				ref.AgentPath = "/root/" + op.Locator
				for _, row := range []any{
					map[string]any{"type": "session_meta", "payload": map[string]any{"id": ref.Session, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": op.Parent, "agent_path": ref.AgentPath}}}}},
					map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": ref.Turn}},
					map[string]any{"type": "event_msg", "payload": map[string]any{"type": "turn_aborted", "turn_id": ref.Turn, "reason": "interrupted"}},
				} {
					nativeConsumerRecord(t, ref.Transcript, row)
				}
				ref.Turn = ""
			case host.Claude:
				ref.AgentType, ref.UsageTranscript = "formal-gates:"+op.Locator, filepath.Join(op.Directory, "native-events.jsonl")
				nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "user", "sessionId": op.Parent, "agentId": ref.Session, "isSidechain": true, "cwd": op.Workspace})
				for _, event := range []map[string]any{
					{"type": "turn.start", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn}},
					{"type": "turn.complete", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "reason": "aborted"}},
				} {
					nativeConsumerRecord(t, ref.UsageTranscript, event)
				}
			}
			fact := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
			for repeat := range 3 {
				view := nativeConsumerObserve(t, streams, root, op, fact)
				state := nativeConsumerState(t, f)
				attempt, execution, err := state.Execution(op.Ref)
				if err != nil || attempt.ID != op.Ref.AttemptID || attempt.Generation != op.Ref.Generation || len(attempt.Executions) != 2 || attempt.BusinessFailures != 0 || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted || execution.RetiredReason == "" || execution.Termination().SourceResult != "" {
					t.Fatal("startup interruption changed the original duty or fabricated its result", attempt, execution, err)
				}
				if _, err := f.WorkerExecution(op.Ref, host.Call{Provider: provider, Session: ref.Session}); err == nil {
					t.Fatal("terminated original writer retained workflow tool qualification")
				}
				current := nativeConsumerOperation(t, view)
				if current.Ref.ExecutionID == op.Ref.ExecutionID || current.Ref.AttemptID != op.Ref.AttemptID || current.Ref.Generation != op.Ref.Generation || current.Material != op.Material || current.SourceResult != op.SourceResult || repeat == 0 && current.Kind != workflow.ExecutionStart || repeat != 0 && current.Kind != workflow.ExecutionObserve {
					t.Fatal("automatic replacement lost original material or repeated its creation", current)
				}
				var native host.Invocation
				if err := json.Unmarshal(execution.Reference.Payload, &native); err != nil || native != ref {
					t.Fatal("terminal admission changed the original native identity", native, err)
				}
				f, err = streams.Application.Open(root, op.Ref.RunID)
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
