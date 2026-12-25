package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
)

func TestHostWorkerRepeatedInterruptionRetainsOriginalDuty(t *testing.T) {
	for _, delivery := range []string{"registered", "lost-ack"} {
		t.Run(delivery, func(t *testing.T) {
			f, root, streams := claudeConsumer(t)
			view, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, view)
			original := op
			material := readNativeConsumerFile(t, op.Material.Path)
			seen := map[string]bool{}
			for iteration := range 4 {
				if op.Kind != workflow.ExecutionStart || op.Ref.AttemptID != original.Ref.AttemptID || op.Ref.Task != original.Ref.Task || op.Material != original.Material || seen[op.Ref.ExecutionID] {
					t.Fatal("replacement lost original duty or reused physical execution", op.Ref)
				}
				seen[op.Ref.ExecutionID] = true
				if delivery == "lost-ack" {
					nativeConsumerObserve(t, streams, root, op, harness.ExecutionOperationErrorFact(op, errors.New("original create reply unavailable")))
					f, err = streams.Application.Open(root, op.Ref.RunID)
					if err != nil {
						t.Fatal(err)
					}
					pending := claimWorkerOperations(t, streams, root, op.Ref.RunID)
					current := nativeConsumerOperation(t, pending)
					if current.Ref != op.Ref || current.Kind != workflow.ExecutionObserve {
						t.Fatal("unknown create reissued native work", current.Ref, current.Kind)
					}
				}
				ref := nativeConsumerSource(t, op, fmt.Sprintf("native-child-%d", iteration), fmt.Sprintf("native-turn-%d", iteration))
				nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
				if iteration == 3 {
					if _, err := workertest.Tool(op.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
						t.Fatal(err)
					}
					nativeConsumerComplete(t, ref, "answer")
					final := nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionCompleted))
					if len(currentRun(t, f).ReviewVerifications) != 1 || len(final.Operations) != 0 {
						t.Fatal("original final result was not admitted", final.text)
					}
					break
				}
				nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "reason": "aborted", "isAborted": true}})
				terminal := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
				replacement := nativeConsumerOperation(t, nativeConsumerObserve(t, streams, root, op, terminal))
				state := nativeConsumerState(t, f)
				attempt, ended, err := state.Execution(op.Ref)
				if err != nil || ended.Termination() == nil || ended.Termination().Cause != workflow.ExecutionInterrupted || attempt.BusinessFailures != 0 || len(attempt.Executions) != iteration+2 {
					t.Fatal("physical interruption changed business allowance", attempt.BusinessFailures, len(attempt.Executions), err)
				}
				nativeConsumerObserve(t, streams, root, op, terminal)
				f, err = streams.Application.Open(root, op.Ref.RunID)
				if err != nil {
					t.Fatal(err)
				}
				duplicate := claimWorkerOperations(t, streams, root, op.Ref.RunID)
				current := nativeConsumerOperation(t, duplicate)
				if current.Ref != replacement.Ref || current.Kind != workflow.ExecutionObserve || current.Directory != replacement.Directory {
					t.Fatal("reentry issued another physical execution", current.Ref, replacement.Ref)
				}
				if string(op.Request) != string(readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) || string(material) != string(readNativeConsumerFile(t, op.Material.Path)) {
					t.Fatal("replacement rewrote immutable original material/request")
				}
				op = replacement
			}
		})
	}
}
