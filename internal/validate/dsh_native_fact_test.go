package validate_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
)

// SDK request errors settle an attempt before request-error can retry the same turn.
func TestDSHUnmeteredAttemptKeepsWorkerQualification(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(map[bool]string{false: "transport-failure", true: "retry-submit"}[retry], func(t *testing.T) {
			run := t.TempDir()
			directory := filepath.Join(run, "jobs", "child")
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			ref := host.Invocation{Provider: host.DeepSeek, Session: "child", Parent: "parent", Turn: "1", RunID: "activation",
				Transcript: filepath.Join(directory, "native-session.jsonl"), UsageTranscript: filepath.Join(directory, "native-events.jsonl")}
			marshal := func(value any) []byte {
				t.Helper()
				body, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return body
			}
			write := func(path string, body []byte) {
				t.Helper()
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			handle := workflow.NativeHandle{Provider: host.DeepSeek, Payload: marshal(ref)}
			services := harness.ExecutionServices{Reference: func(path string) (workflow.NativeHandle, error) {
				if path != directory {
					t.Fatalf("reference requested for another execution: %s", path)
				}
				return handle, nil
			}}
			selection := `["deepseek-official","deepseek-flash"]`
			execution := workflow.ExecutionRef{RunID: "run", Task: workflow.TaskKey{Node: "work", Step: "agent"}, Generation: 1, AttemptID: "attempt", ExecutionID: "execution"}
			op := workflow.ExecutionOperation{Ref: execution, Provider: host.DeepSeek, Parent: ref.Parent, Locator: ref.Session, Directory: directory, Workspace: directory, ReadOnly: true, Reference: handle}
			op.Choice = workflow.ExecutionChoice{Provider: host.DeepSeek, Model: selection, ReasoningEffort: "high"}
			input := workflow.WorkerInput{
				InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: definition.HandlerGate,
				RunID: execution.RunID, Provider: "dsh", Execution: op.Choice,
				Pending:    workflow.PendingAction{ActionID: "review", AttemptID: execution.AttemptID},
				Validation: &workflow.ValidationInput{Gate: &workflow.GateInput{Gate: "implementation-quality-gate"}},
			}
			material := worker.Material{Input: input, ReadOnly: true, Prompt: "Report findings."}
			issued := marshal(material)
			op.Material = workflow.WorkerMaterial{ActionID: input.Pending.ActionID, AttemptID: execution.AttemptID, Path: filepath.Join(directory, "material.json"), Digest: definition.Digest(issued), ReadOnly: true}
			write(op.Material.Path, issued)
			request := map[string]any{
				"provider": input.Provider, "workspace": directory, "read_only": op.ReadOnly,
				"model": selection, "reasoning_effort": op.Choice.ReasoningEffort, "prompt": material.Prompt,
				"engine": map[string]any{"execution": execution, "workerMaterial": op.Material},
			}
			requestPath := filepath.Join(directory, "native-request.json")
			op.Request = marshal(request)
			op.RequestDigest = definition.Digest(op.Request)
			write(requestPath, op.Request)
			var signed map[string]any
			if err := json.Unmarshal(op.Request, &signed); err != nil {
				t.Fatal(err)
			}
			signedRequest := marshal(signed)
			services.AdmitWorkspace = func(path string, original map[string]any) (worker.WorkspaceAccess, error) {
				if path != directory || !bytes.Equal(marshal(original), signedRequest) {
					t.Fatal("workspace lost original read-only request")
				}
				return worker.WorkspaceAccess{Release: func() {}, Context: func() (worker.Material, *workflow.WorkerInput, error) {
					value, _, err := worker.ReadMaterialFile(op.Material.Path, op.Material.Digest)
					return value, nil, err
				}, CheckSubmission: func(input workflow.WorkerInput, body []byte, facts []worker.LocationFact) ([]string, error) {
					_, err := worker.DecodeSubmission(input, body, nil, facts)
					return nil, err
				}}, nil
			}
			var body, usage []byte
			body = append(marshal(map[string]any{"header": map[string]any{"id": ref.Session, "parentSession": ref.Parent, "origin": "subagent", "isSeeded": false, "cwd": directory}, "inheritedEventCount": 0}), '\n')
			seq := 0
			event := func(kind string, data any) {
				line := append(marshal(map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": seq, "type": kind, "data": data}}), '\n')
				body = append(body, line...)
				if kind == "assistant/message" || kind == "assistant/attempt" {
					usage = append(usage, line...)
				}
				seq++
			}
			publish := func() {
				write(ref.Transcript, body)
				write(ref.UsageTranscript, usage)
			}
			event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
			event("turn/start", map[string]any{"turn": 1})
			event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash", "reasoningEffort": "high"}}})
			event("assistant/message", map[string]any{"turn": 1, "step": 1, "usage": map[string]any{"inputTokens": 8, "cacheReadTokens": 3, "outputTokens": 2}})
			failure := map[string]any{"message": "DeepSeek Messages transport failed", "code": "TRANSPORT"}
			event("assistant/attempt", map[string]any{"turn": 1, "step": 2, "stream": []any{map[string]any{"type": "chunk", "chunk": map[string]any{"type": "finish", "reason": map[string]any{"kind": "error", "failure": failure}}}}})
			if retry {
				event("assistant/message", map[string]any{"turn": 1, "step": 3, "usage": map[string]any{"inputTokens": 5, "cacheReadTokens": 4, "outputTokens": 1}})
				publish()
				request["model"] = `["deepseek-official","different-model"]`
				write(requestPath, marshal(request))
				if _, err := workertest.Tool(directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), services); err == nil || !strings.Contains(err.Error(), "issued selection") {
					t.Fatal("unmetered attempt bypassed frozen model selection", err)
				}
				if path, err := harness.NativeUsageSource("dsh", directory, handle, marshal(request)); path != "" || err == nil || !strings.Contains(err.Error(), "issued selection") {
					t.Fatal("usage lookup bypassed frozen host selection", path, err)
				}
				request["model"] = selection
				write(requestPath, marshal(request))
				services.Messages = func(path, session string, entry int) ([]workflow.TaskMessage, error) {
					if path != directory || session != ref.Session || entry < 0 || entry > 1 {
						t.Fatal("message lookup lost original caller", path, session, entry)
					}
					return []workflow.TaskMessage{{ID: "supplementary", Text: "original supplementary text", Status: "PENDING"}}, nil
				}
				readReceipts := 0
				services.ReadMessage = func(path, session, message, digest string) error {
					if path != directory || session != ref.Session || message != "supplementary" || digest == "" {
						t.Fatal("message receipt lost original binding", path, session, message, digest)
					}
					readReceipts++
					return nil
				}
				first, err := workertest.Tool(directory, "workspace", ref.Session, json.RawMessage(`{"action":"context"}`), services)
				if err != nil || !bytes.Contains(marshal(first), []byte(`"summary":"original supplementary text"`)) {
					t.Fatal("retry lost message index qualification", first, err)
				}
				event("tool/call", map[string]any{"turn": 1, "step": 3, "callId": "message-read", "name": "worker", "arguments": `{"operation":"workspace","arguments":{"action":"message","entry":1}}`})
				publish()
				message, err := workertest.Tool(directory, "workspace", ref.Session, json.RawMessage(`{"action":"message","entry":1}`), services)
				if err != nil || !bytes.Contains(marshal(message), []byte("original supplementary text")) || readReceipts != 1 {
					t.Fatal("retry lost original message or receipt", message, readReceipts, err)
				}
				event("tool/result", map[string]any{"turn": 1, "step": 3, "message": map[string]any{"toolCallId": "message-read", "content": string(marshal(message)), "isError": false}})
				question := json.RawMessage(`{"message":"Choose the original label","requestedSchema":{"type":"object","properties":{"label":{"type":"string","title":"Label","enum":["DSH"]}},"required":["label"]}}`)
				event("tool/call", map[string]any{"turn": 1, "step": 3, "callId": "original-input", "name": "worker", "arguments": string(marshal(map[string]any{"operation": "input", "arguments": question}))})
				publish()
				answers := 0
				input, err := workertest.Input(t.Context(), run, directory, host.Call{Session: ref.Session, CallID: "original-input"}, question, func(value any) error {
					answers++
					form := value.(*mcp.Form)
					form.RequestID, form.Action, form.HostAction = "original-question", "accept", "accept"
					form.Content, form.RawContent = json.RawMessage(`{"label":"DSH"}`), json.RawMessage(`{"label":"DSH"}`)
					return nil
				}, nil, services)
				if err != nil || answers != 1 || !bytes.Contains(marshal(input), []byte(`"label":"DSH"`)) {
					t.Fatal("retry lost its original input connection", input, answers, err)
				}
				event("tool/result", map[string]any{"turn": 1, "step": 3, "message": map[string]any{"toolCallId": "original-input", "content": string(marshal(input)), "isError": false}})
				event("tool/call", map[string]any{"turn": 1, "step": 3, "callId": "semantic-submit", "name": "worker", "arguments": `{"operation":"submit","arguments":{"findings":[]}}`})
				publish()
				if _, err := workertest.Tool(directory, "submit", ref.Parent, json.RawMessage(`{"findings":[]}`), services); err == nil {
					t.Fatal("parent submitted another child's semantics")
				}
				for range 2 {
					if _, err := workertest.Tool(directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), services); err != nil {
						t.Fatal("retry discarded original running qualification", err)
					}
				}
				event("tool/result", map[string]any{"turn": 1, "step": 3, "message": map[string]any{"toolCallId": "semantic-submit", "content": []any{map[string]any{"type": "text", "text": "accepted"}}, "isError": false}})
			}
			reason := "error"
			cause := workflow.ExecutionFailed
			if retry {
				reason, cause = "completed", workflow.ExecutionCompleted
			}
			terminal := map[string]any{"kind": reason}
			if !retry {
				terminal["error"] = failure
			}
			event("turn/end", map[string]any{"turn": 1, "reason": terminal})
			publish()
			for range 2 {
				thread, turn, err := ref.Observe()
				if err != nil || thread.ID != ref.Session || thread.ParentThreadID != ref.Parent || turn.ID != ref.Turn || turn.UsageAvailable || turn.Usage != (host.Usage{}) || turn.Model != selection {
					t.Fatal("original identity or availability changed", thread, turn, err)
				}
				if !retry && (turn.State != "failed" || turn.Reason != "error" || !strings.Contains(string(turn.Failure), "TRANSPORT")) {
					t.Fatal("transport terminal was replaced", turn)
				}
				if retry && (turn.State != "completed" || len(thread.NativeCalls) != 3 || thread.NativeCalls[0].CallID != "message-read" || thread.NativeCalls[1].CallID != "original-input" || thread.NativeCalls[2].CallID != "semantic-submit" || !strings.Contains(string(thread.NativeCalls[2].Output), "accepted")) {
					t.Fatal("original retry submit call or result was lost", thread, turn)
				}
				path, err := harness.NativeUsageSource("dsh", directory, handle, marshal(request))
				if err != nil || path != ref.UsageTranscript {
					t.Fatal("metering lost its original stream", path, err)
				}
				descriptor, _ := host.Lookup(host.DeepSeek)
				if _, err := descriptor.ReadUsage(bytes.NewReader(usage)); err == nil || !strings.Contains(err.Error(), "no committed usage") {
					t.Fatal("unknown attempt cost became a complete subtotal", err)
				}
			}
			fact := workflow.ExecutionObservation{Ref: execution, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionEnded, Cause: cause, Reference: handle, Source: filepath.Join(directory, "native-observation-terminal.json")}
			write(fact.Source, marshal(map[string]any{"execution": execution, "requestDigest": op.RequestDigest, "kind": fact.Kind, "cause": cause, "reference": handle, "source": fact.Source,
				"native": map[string]any{"id": ref.Session, "runId": ref.RunID, "stopReason": reason}}))
			for range 2 {
				observed, err := harness.VerifyExecutionObservation(op, fact, host.Call{Provider: host.DeepSeek, Session: ref.Parent}, services)
				if err != nil || observed.Kind != workflow.ExecutionEnded || observed.Cause != cause {
					t.Fatal("original terminal was not admitted", observed, err)
				}
				if !retry && (!strings.Contains(observed.Reason, "TRANSPORT") || strings.Contains(observed.Reason, "no committed usage") || observed.SourceResult != "") {
					t.Fatal("missing submit or metering replaced native failure", observed)
				}
				if retry && observed.SourceResult != filepath.Join(directory, "source.json") {
					t.Fatal("retry submit lost its original source", observed)
				}
				t.Logf("native terminal: kind=%s cause=%s reason=%q semanticSource=%t", observed.Kind, observed.Cause, observed.Reason, observed.SourceResult != "")
			}
			source, err := harness.HostWorkerResultSource(directory, services)
			if !retry {
				if !errors.Is(err, harness.ErrSemanticSubmissionMissing) {
					t.Fatal("unsubmitted failure became a result", source, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				result, err := harness.NativeWorkerResultEvidence("dsh", directory, source, services)
				if err != nil || result.Identity != ref.Session || string(result.Answer) != `{"findings":[]}` {
					t.Fatal("reopened original source lost submitted semantics", result, err)
				}
				if _, err := workertest.Tool(directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), services); err == nil {
					t.Fatal("stopped turn retained running tool qualification")
				}
			}
			for _, wrong := range []host.Invocation{{Provider: host.DeepSeek, Session: "other", Parent: ref.Parent, Transcript: ref.Transcript}, {Provider: host.DeepSeek, Session: ref.Session, Parent: "other", Transcript: ref.Transcript}, {Provider: host.DeepSeek, Session: ref.Session, Parent: ref.Parent, Turn: "2", Transcript: ref.Transcript}} {
				if _, _, err := wrong.Observe(); err == nil {
					t.Fatal("foreign identity became qualified", wrong)
				}
			}
			write(ref.Transcript, bytes.Replace(body, []byte(`"seq":1`), []byte(`"seq":9`), 1))
			if _, _, err := ref.Observe(); err == nil {
				t.Fatal("non-original sequence became qualified")
			}
		})
	}
}
