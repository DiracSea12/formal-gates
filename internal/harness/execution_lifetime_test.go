package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestNativeTerminationPreservesLifetimeWithoutModelQualification(t *testing.T) {
	for _, provider := range []string{host.Codex, host.Claude, host.DeepSeek} {
		for _, selection := range []string{"absent", "different", "issued"} {
			for _, cause := range []workflow.ExecutionEndCause{workflow.ExecutionInterrupted, workflow.ExecutionCompleted, workflow.ExecutionFailed} {
				if provider == host.Codex && cause == workflow.ExecutionFailed {
					continue
				}
				t.Run(provider+"/"+selection+"/"+string(cause), func(t *testing.T) {
					op := fixtureOperation(t.TempDir())
					op.Provider, op.Parent, op.Locator = provider, creationParent, "worker"
					op.Workspace = t.TempDir()
					op.Choice.Model, op.Choice.ReasoningEffort = "worker-model", "high"
					op.Request = mustJSON(t, map[string]any{"provider": provider, "workspace": op.Workspace, "model": op.Choice.Model, "reasoning_effort": op.Choice.ReasoningEffort})
					if err := os.WriteFile(filepath.Join(op.Directory, "native-request.json"), op.Request, 0600); err != nil {
						t.Fatal(err)
					}
					ref := host.Invocation{Provider: provider, Parent: op.Parent, Session: creationChild, Turn: "original-turn", Transcript: filepath.Join(op.Directory, "native-session.jsonl")}
					model := "worker-model"
					if selection == "different" {
						model = "another-model"
					}
					var rows []byte
					appendRow := func(value any) {
						rows = append(append(rows, mustJSON(t, value)...), '\n')
					}
					var terminal any
					var native any
					switch provider {
					case host.Codex:
						ref.AgentPath = "/root/" + op.Locator
						rows = []byte(creationIdentity(ref.Session, ref.Parent, ref.AgentPath) + creationRecord("event_msg", map[string]any{"type": "task_started", "turn_id": ref.Turn}))
						if selection != "absent" {
							rows = append(rows, creationRecord("turn_context", map[string]any{"turn_id": ref.Turn, "model": model, "effort": "high"})...)
						}
						kind := "turn_aborted"
						if cause == workflow.ExecutionCompleted {
							kind = "task_complete"
						}
						payload := map[string]any{"type": kind, "turn_id": ref.Turn}
						if cause == workflow.ExecutionInterrupted {
							payload["reason"] = "interrupted"
						}
						terminal = map[string]any{"type": "event_msg", "payload": payload}
					case host.Claude:
						ref.AgentType, ref.UsageTranscript = "formal-gates:"+op.Locator, filepath.Join(op.Directory, "native-events.jsonl")
						transcript := mustJSON(t, map[string]any{"type": "user", "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "cwd": op.Workspace})
						if selection != "absent" {
							transcript = append(append(transcript, '\n'), mustJSON(t, map[string]any{"type": "api-request", "id": "original-request", "sessionId": ref.Parent, "agentId": ref.Session, "params": map[string]any{"model": model, "output_config": map[string]any{"effort": "high"}}})...)
						}
						if err := os.WriteFile(ref.Transcript, append(transcript, '\n'), 0600); err != nil {
							t.Fatal(err)
						}
						appendRow(map[string]any{"type": "turn.start", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn}})
						if selection != "absent" {
							appendRow(map[string]any{"type": "turn.step", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "model": model, "effort": "high"}})
						}
						reason := map[workflow.ExecutionEndCause]string{workflow.ExecutionInterrupted: "aborted", workflow.ExecutionCompleted: "answer", workflow.ExecutionFailed: "error"}[cause]
						terminal = map[string]any{"type": "turn.complete", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "reason": reason, "refusal": map[string]any{"message": "original failure"}}}
						status := map[workflow.ExecutionEndCause]string{workflow.ExecutionInterrupted: "killed", workflow.ExecutionCompleted: "completed", workflow.ExecutionFailed: "failed"}[cause]
						native = map[string]any{"session": op.Parent, "agent": map[string]any{"id": ref.Session, "type": ref.AgentType, "status": status, "spawnedBy": "formal-gates"}}
					case host.DeepSeek:
						ref.Turn, ref.RunID, op.Locator = "0", "original-activation", ref.Session
						appendRow(map[string]any{"header": map[string]any{"id": ref.Session, "parentSession": ref.Parent, "origin": "subagent", "isSeeded": false, "cwd": op.Workspace}, "inheritedEventCount": 0})
						appendRow(map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": 0, "type": "subagent/descriptor", "data": map[string]any{"version": 3, "mode": "continuable"}}})
						appendRow(map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": 1, "type": "turn/start", "data": map[string]any{"turn": 0}}})
						seq := 2
						if selection != "absent" {
							appendRow(map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": seq, "type": "request/header", "data": map[string]any{"header": map[string]any{"config": map[string]any{"provider": "native-provider", "model": model, "reasoningEffort": "high"}}}}})
							seq++
						}
						op.Choice.Model = `["native-provider","worker-model"]`
						request := map[string]any{"provider": provider, "workspace": op.Workspace, "model": op.Choice.Model, "reasoning_effort": op.Choice.ReasoningEffort}
						if err := os.WriteFile(filepath.Join(op.Directory, "native-request.json"), mustJSON(t, request), 0600); err != nil {
							t.Fatal(err)
						}
						reason := map[workflow.ExecutionEndCause]string{workflow.ExecutionInterrupted: "aborted", workflow.ExecutionCompleted: "completed", workflow.ExecutionFailed: "error"}[cause]
						terminal = map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": seq, "type": "turn/end", "data": map[string]any{"turn": 0, "reason": map[string]any{"kind": reason, "error": map[string]any{"message": "original failure"}}}}}
						native = map[string]any{"id": ref.Session, "runId": ref.RunID, "stopReason": reason}
					}
					path := ref.Transcript
					if provider == host.Claude {
						path = ref.UsageTranscript
					}
					if err := os.WriteFile(path, rows, 0600); err != nil {
						t.Fatal(err)
					}
					services := referenceServices(ref)
					if selection != "issued" {
						_, err := InvokeHostWorkerTool(op.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), services)
						if err == nil || selection == "different" && !strings.Contains(err.Error(), "issued selection") {
							t.Fatal("unqualified model acquired managed write eligibility")
						}
					}
					appendRow(terminal)
					if err := os.WriteFile(path, rows, 0600); err != nil {
						t.Fatal(err)
					}
					if provider == host.Claude && cause == workflow.ExecutionCompleted && selection != "absent" {
						transcript := readBytes(t, ref.Transcript)
						response := mustJSON(t, map[string]any{"type": "assistant", "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "requestRef": "original-request", "message": map[string]any{"model": model, "stop_reason": "end_turn"}})
						if err := os.WriteFile(ref.Transcript, append(append(transcript, response...), '\n'), 0600); err != nil {
							t.Fatal(err)
						}
					}
					op.Request = readBytes(t, filepath.Join(op.Directory, "native-request.json"))
					op.RequestDigest = definition.Digest(op.Request)
					fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionEnded, Cause: cause, Reference: workflow.NativeHandle{Provider: provider, Payload: mustJSON(t, ref)}}
					if provider != host.Codex {
						fact.Source = filepath.Join(op.Directory, "native-observation-terminal.json")
						if err := os.WriteFile(fact.Source, mustJSON(t, struct {
							workflow.ExecutionObservation
							Native any `json:"native"`
						}{fact, native}), 0600); err != nil {
							t.Fatal(err)
						}
					}
					op.Reference = fact.Reference
					got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: provider, Session: op.Parent}, ExecutionServices{})
					if err != nil || got.Kind != workflow.ExecutionEnded || got.Cause != cause || got.SourceResult != "" || !strings.Contains(got.Reason, "native source:") {
						t.Fatal("native terminal was gated by result qualification or lost its error", got, err)
					}
					if selection == "different" && !strings.Contains(got.Reason, "issued selection") {
						t.Fatal("native terminal lost the original model mismatch", got)
					}
					if cause == workflow.ExecutionFailed && !strings.Contains(got.Reason, "original failure") {
						t.Fatal("native failure lost its structured cause", got)
					}
					usagePath, usageError := got.UsageSource()
					if selection == "issued" && provider != host.DeepSeek {
						if usagePath != path || usageError != "" {
							t.Fatal("verified terminal lost its original usage source", usagePath, usageError)
						}
					} else if usagePath != "" || usageError == "" || selection != "issued" && !strings.Contains(got.Reason, usageError) {
						t.Fatal("unverified native usage fabricated a source or lost its error", usagePath, usageError)
					}
					for range 2 {
						repeated, err := VerifyExecutionObservation(op, fact, host.Call{Provider: provider, Session: op.Parent}, ExecutionServices{})
						if err != nil || !hostEvidenceEqual(got, repeated) {
							t.Fatal("reopened native terminal changed its original fact", repeated, err)
						}
					}
					if string(readBytes(t, path)) != string(rows) {
						t.Fatal("native terminal fabricated or rewrote model evidence")
					}
					if _, err := os.Stat(filepath.Join(op.Directory, "source.json")); !os.IsNotExist(err) {
						t.Fatal("native terminal fabricated a result source", err)
					}
				})
			}
		}
	}
}

func TestNativeTerminalCallbackWithoutTurnRetainsStoppedChild(t *testing.T) {
	for _, provider := range []string{host.Claude, host.DeepSeek} {
		for _, changed := range []string{"", "child", "parent", "cause", "activation"} {
			if provider == host.Claude && changed == "activation" {
				continue
			}
			t.Run(provider+"/"+changed, func(t *testing.T) {
				op := fixtureOperation(t.TempDir())
				op.Provider, op.Parent, op.Locator = provider, "original-parent", "original-child"
				ref := host.Invocation{Provider: provider, Parent: op.Parent, Session: op.Locator, RunID: "original-activation", AgentType: "formal-gates:" + op.Locator,
					Transcript: filepath.Join(op.Directory, "native-session.jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
				fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionInterrupted,
					Reference: workflow.NativeHandle{Provider: provider, Payload: mustJSON(t, ref)}, Source: filepath.Join(op.Directory, "native-observation-terminal.json")}
				native := map[string]any{"id": ref.Session, "runId": ref.RunID, "stopReason": "aborted"}
				if provider == host.Claude {
					native = map[string]any{"session": op.Parent, "agent": map[string]any{"id": ref.Session, "type": ref.AgentType, "status": "killed", "spawnedBy": "formal-gates"}}
				}
				switch changed {
				case "child":
					if provider == host.Claude {
						native["agent"].(map[string]any)["id"] = "another-child"
					} else {
						native["id"] = "another-child"
					}
				case "parent":
					ref.Parent = "another-parent"
					fact.Reference.Payload = mustJSON(t, ref)
				case "cause":
					fact.Cause = workflow.ExecutionCompleted
				case "activation":
					native["runId"] = "another-activation"
				}
				body := mustJSON(t, struct {
					workflow.ExecutionObservation
					Native any `json:"native"`
				}{fact, native})
				if err := os.WriteFile(fact.Source, body, 0600); err != nil {
					t.Fatal(err)
				}
				got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: provider, Session: op.Parent}, ExecutionServices{})
				if changed != "" {
					if err == nil {
						t.Fatal("foreign native terminal acquired the original execution", got)
					}
					return
				}
				if err != nil || got.Kind != workflow.ExecutionEnded || got.Cause != workflow.ExecutionInterrupted || got.SourceResult != "" || !strings.Contains(got.Reason, "native source:") {
					t.Fatal("original native terminal required an uncreated model turn", got, err)
				}
				for _, name := range []string{"native-session.jsonl", "native-events.jsonl", "source.json"} {
					if _, err := os.Stat(filepath.Join(op.Directory, name)); !os.IsNotExist(err) {
						t.Fatal("native terminal fabricated missing model or result evidence", name, err)
					}
				}
				if string(readBytes(t, fact.Source)) != string(body) {
					t.Fatal("native terminal rewrote its original source")
				}
			})
		}
	}
}
