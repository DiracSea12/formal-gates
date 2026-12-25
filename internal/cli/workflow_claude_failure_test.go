package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func nativeConsumerComplete(t *testing.T, ref host.Invocation, reason string) {
	t.Helper()
	if reason == "answer" {
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": "answer-" + ref.Turn, "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn, "message": map[string]any{"model": "claude-opus-model", "content": "Original native answer", "stop_reason": "end_turn"}})
	}
	terminal := map[string]any{"turnId": ref.Turn, "agentId": ref.Session, "reason": reason, "isAborted": false}
	if reason == "refusal" {
		terminal["refusal"] = map[string]any{"category": "policy", "explanation": "Original native refusal"}
	}
	nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.complete", "event": terminal})
}

func TestClaudeConsumerAdmitsNativeFailure(t *testing.T) {
	for _, reason := range []string{"error", "refusal", "answer"} {
		for _, submitted := range []bool{false, true} {
			if reason == "answer" && submitted {
				continue
			}
			for _, entry := range []string{"drive", "observe", "callback"} {
				name := reason + "/" + entry
				if submitted {
					name += "/submitted"
				}
				t.Run(name, func(t *testing.T) {
					f, root, streams := claudeConsumer(t)
					first, err := consumeWorkflow(streams, f, root, "native-consumer")
					if err != nil {
						t.Fatal(err)
					}
					op := nativeConsumerOperation(t, first)
					ref := nativeConsumerSource(t, op, "native-child", "native-turn")
					nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
					if submitted {
						if _, err := workertest.Tool(op.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
							t.Fatal(err)
						}
					}
					nativeConsumerComplete(t, ref, reason)
					cause := workflow.ExecutionFailed
					if reason == "answer" {
						cause = workflow.ExecutionCompleted
					}
					fact := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, cause)
					original := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
					f, err = streams.Application.Open(root, op.Ref.RunID)
					if err != nil {
						t.Fatal(err)
					}
					var issued []workflow.ExecutionOperation
					switch entry {
					case "observe":
						issued = nativeConsumerObserve(t, streams, root, op, fact).issued()
					case "drive", "callback":
						event, err := f.ExecutionObservation(op.Ref, fact, *streams.nativeCall)
						if err != nil {
							t.Fatal(err)
						}
						var view workflowConsumption
						if entry == "drive" {
							view, err = consumeWorkflow(streams, f, root, op.Ref.RunID, event)
						} else {
							streams.nativeChildAvailable = func(provider string) bool { return provider == host.Claude }
							streams.nativeChild = func(_ context.Context, value any) (json.RawMessage, error) {
								issued := value.(workflow.ExecutionOperation)
								if issued.Ref != op.Ref || issued.Kind != workflow.ExecutionObserve {
									return nil, fmt.Errorf("callback changed exact original observation: %s %s", issued.Kind, issued.Ref.ExecutionID)
								}
								return json.Marshal(fact)
							}
							observe := op
							observe.Kind = workflow.ExecutionObserve
							actual, callErr := workflowSession(streams, f).Perform(context.Background(), observe)
							if callErr != nil {
								t.Fatal(callErr)
							}
							event, callErr = workflow.NewExecutionObservationEvent(actual)
							if callErr != nil {
								t.Fatal(callErr)
							}
							streams.nativeChild = nil
							view, err = consumeWorkflow(streams, f, root, op.Ref.RunID, event)
						}
						if err != nil {
							t.Fatal(err)
						}
						issued = view.Operations
					}
					state := nativeConsumerState(t, f)
					attempt, execution, err := state.Execution(op.Ref)
					if err != nil || execution.Termination() == nil || execution.Termination().Cause != cause {
						t.Fatal("original terminal cause was changed", execution, err)
					}
					wantFailures := 0
					if cause == workflow.ExecutionCompleted && !submitted {
						wantFailures = 1
					}
					if attempt.ID != op.Ref.AttemptID || attempt.ActionID != op.Material.ActionID || attempt.BusinessFailures != wantFailures {
						t.Fatalf("terminal budget=%d want=%d cause=%s", attempt.BusinessFailures, wantFailures, cause)
					}
					if cause == workflow.ExecutionFailed && !submitted && len(issued) != 0 && issued[0].Kind == workflow.ExecutionStart {
						t.Fatal("native failure auto-restarted duty", issued)
					}
					if cause == workflow.ExecutionFailed && !strings.Contains(execution.Termination().Reason, reason) {
						t.Fatal("original native failure reason lost", execution.Termination())
					}
					if reason == "refusal" && !strings.Contains(string(readNativeConsumerFile(t, ref.UsageTranscript)), "Original native refusal") {
						t.Fatal("original refusal payload missing")
					}
					before := nativeConsumerState(t, f)
					for range 2 {
						f, err = streams.Application.Open(root, op.Ref.RunID)
						if err != nil {
							t.Fatal(err)
						}
						nativeConsumerObserve(t, streams, root, op, fact)
						after := nativeConsumerState(t, f)
						if len(after.Attempts[op.Ref.AttemptID].Executions) != len(before.Attempts[op.Ref.AttemptID].Executions) || after.Attempts[op.Ref.AttemptID].BusinessFailures != before.Attempts[op.Ref.AttemptID].BusinessFailures {
							t.Fatal("repeat terminal changed original responsibility")
						}
					}
					if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) {
						t.Fatal("terminal reentry rewrote original request")
					}
				})
			}
		}
	}
}

func TestClaudeFailedCompletionRecoversOriginalLostSubmission(t *testing.T) {
	var originalResult workflow.WorkerResultPayload
	var originalCost any
	for _, online := range []bool{true, false} {
		t.Run(map[bool]string{true: "online", false: "lost callback"}[online], func(t *testing.T) {
			f, root, streams := claudeConsumer(t)
			first, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, first)
			archiveNativeConsumer(t, root, op)
			ref := nativeConsumerSource(t, op, "original-child", "original-turn")
			nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
			services := streams.Services
			if !online {
				services.Observed = func(context.Context, string, ...string) error {
					return errors.New("original callback connection closed")
				}
			}
			_, submitErr := workertest.Tool(op.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), services)
			if online && submitErr != nil || !online && (submitErr == nil || !strings.Contains(submitErr.Error(), "original callback connection closed")) {
				t.Fatal("original callback result", submitErr)
			}
			before := nativeConsumerState(t, f)
			if !online && before.StagedResults[op.Ref.ExecutionID].Execution == op.Ref {
				t.Fatal("disconnected callback was already admitted")
			}
			nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "assistant", "uuid": "original-submit-call", "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "request-" + ref.Turn, "message": map[string]any{"model": "claude-opus-model", "stop_reason": "tool_use", "content": []any{map[string]any{"type": "tool_use", "id": "original-submit", "name": "worker", "input": map[string]any{"operation": "submit", "execution": op.Ref, "arguments": map[string]any{"findings": []any{}}}}}, "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
			nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": ref.Turn, "agentId": ref.Session, "reason": "refusal", "refusal": map[string]any{"explanation": "Original provider refusal after successful submission"}, "usage": map[string]any{"model": "claude-opus-model", "input_tokens": 11, "output_tokens": 3, "cache_read_input_tokens": 2}}})
			fact := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionFailed)
			f, err = streams.Application.Open(root, op.Ref.RunID)
			if err != nil {
				t.Fatal(err)
			}
			nativeConsumerObserve(t, streams, root, op, fact)
			state := nativeConsumerState(t, f)
			attempt, execution, err := state.Execution(op.Ref)
			result := state.Results[op.Material.ActionID]
			if err != nil || attempt.BusinessFailures != 0 || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionFailed || result.Execution != op.Ref || result.Outcome != "PASS" || result.SourceResult != op.SourceResult {
				t.Fatalf("original lost submission not recovered: result=%+v terminal=%+v error=%v", result, execution.Termination(), err)
			}
			source, err := harness.HostWorkerResultSource(op.Directory, streams.Services)
			if err != nil {
				t.Fatal(err)
			}
			evidence, err := harness.NativeWorkerResultEvidence("claude", op.Directory, source, streams.Services)
			if err != nil || result.PayloadDigest != evidence.Digest || evidence.SourceResult != result.SourceResult {
				t.Fatal("live/terminal submission identity diverged", result, evidence, err)
			}
			if state.Cost == nil {
				t.Fatal("original failed execution usage unavailable")
			}
			measured := state.Cost.Dispatches[op.Ref.ExecutionID]
			if measured.InputCacheMissTokens != 11 || measured.InputCacheHitTokens != 2 || measured.OutputTokens != 3 {
				t.Fatal("failed execution lost original usage", measured)
			}
			payload := result.WorkerResultPayload
			payload.Execution, payload.PayloadDigest = workflow.ExecutionRef{}, ""
			if online {
				originalResult, originalCost = payload, measured
			} else if !reflect.DeepEqual(originalResult, payload) || !reflect.DeepEqual(originalCost, measured) {
				t.Fatal("callback loss changed original semantics or cost", originalResult, payload, originalCost, measured)
			}
			for range 2 {
				f, err = streams.Application.Open(root, op.Ref.RunID)
				if err != nil {
					t.Fatal(err)
				}
				nativeConsumerObserve(t, streams, root, op, fact)
				after := nativeConsumerState(t, f)
				if !reflect.DeepEqual(state.Results[op.Material.ActionID], after.Results[op.Material.ActionID]) || !reflect.DeepEqual(state.Cost, after.Cost) || len(after.Attempts) != len(state.Attempts) {
					t.Fatal("reentry changed original result, attempt or metering")
				}
			}
		})
	}
}

func archiveNativeConsumer(t *testing.T, root string, op workflow.ExecutionOperation) {
	t.Helper()
	target := os.Getenv("FORMAL_GATES_NATIVE_CONSUMER_EVIDENCE")
	if target == "" {
		return
	}
	t.Cleanup(func() {
		destination := filepath.Join(target, strings.NewReplacer("/", "_", "\\", "_").Replace(t.Name()))
		if err := os.MkdirAll(destination, 0700); err != nil {
			t.Error(err)
			return
		}
		copyFile := func(source, target string) error {
			body, err := os.ReadFile(source)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return err
			}
			return os.WriteFile(target, body, 0600)
		}
		if err := filepath.WalkDir(op.Directory, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			relative, err := filepath.Rel(op.Directory, path)
			if err != nil {
				return err
			}
			return copyFile(path, filepath.Join(destination, "execution", relative))
		}); err != nil {
			t.Error(err)
		}
		files := map[string]string{"material.json": op.Material.Path}
		for name, source := range map[string]string{"tool-facts.jsonl": filepath.Join(filepath.Dir(op.Directory), "tool-facts.jsonl"), "state.json": filepath.Join(root, ".gates", "engine", op.Ref.RunID, "state.json"), "terminal-summary.json": filepath.Join(root, ".gates", "engine", op.Ref.RunID, "terminal-summary.json")} {
			if _, err := os.Stat(source); err == nil {
				files[name] = source
			} else if !os.IsNotExist(err) {
				t.Error(err)
			}
		}
		for name, source := range files {
			if err := copyFile(source, filepath.Join(destination, name)); err != nil {
				t.Error(err)
			}
		}
	})
}
