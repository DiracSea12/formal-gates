package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

const (
	creationRoot   = "11111111-1111-4111-8111-111111111111"
	creationParent = "22222222-2222-4222-8222-222222222222"
	creationChild  = "33333333-3333-4333-8333-333333333333"
)

func creationRecord(kind string, payload any) string {
	body, _ := json.Marshal(map[string]any{"type": kind, "payload": payload})
	return string(body) + "\n"
}

func creationIdentity(id, parent, path string) string {
	var source any = "cli"
	if parent != "" {
		source = map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": parent, "agent_path": path}}}
	}
	return creationRecord("session_meta", map[string]any{"id": id, "session_id": creationRoot, "source": source})
}

func creationActivity(parent, path, child string) string {
	return creationRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": "parent-turn", "item": map[string]string{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": path}})
}

func creationRollout(t *testing.T, home, id, body string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "11", "15", "rollout-original-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func creationOperation(t *testing.T, home, parent, locator string) workflow.ExecutionOperation {
	t.Helper()
	op := fixtureOperation(t.TempDir())
	op.Provider, op.Parent, op.Locator = host.Codex, parent, locator
	op.Ref.Task.Step = definition.StepID(locator)
	op.Ref.AttemptID, op.Ref.ExecutionID = "attempt:"+locator, "execution:"+locator
	op.Choice.Model, op.Choice.ReasoningEffort = "worker-model", "high"
	op.Request = mustJSON(t, map[string]any{"engine": map[string]any{"execution": op.Ref}, "model": op.Choice.Model, "reasoning_effort": op.Choice.ReasoningEffort, "binding": map[string]any{"environment": map[string]string{"CODEX_HOME": home}}})
	op.RequestDigest = definition.Digest(op.Request)
	if err := os.WriteFile(filepath.Join(op.Directory, "native-request.json"), op.Request, 0600); err != nil {
		t.Fatal(err)
	}
	return op
}

func TestCodexCreationObservationRecoversOriginalNativeChild(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(map[bool]string{false: "root", true: "nested"}[nested], func(t *testing.T) {
			home, parent, path := t.TempDir(), creationRoot, "/root/worker"
			parentBody := creationIdentity(parent, "", "")
			if nested {
				parent, path = creationParent, "/root/branch/worker"
				parentBody = creationIdentity(parent, creationRoot, "/root/branch")
			}
			parentBody += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "parent-turn"})
			creationRollout(t, home, parent, parentBody)
			op := creationOperation(t, home, parent, "worker")
			caller := host.Call{Provider: host.Codex, Session: parent}
			if _, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{}); !errors.Is(err, host.ErrInvocationPending) {
				t.Fatal("absent creation did not remain pending", err)
			}
			parentBody += creationActivity(parent, path, creationChild)
			creationRollout(t, home, parent, parentBody)
			if _, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{}); !errors.Is(err, host.ErrInvocationPending) {
				t.Fatal("unpublished child did not remain pending", err)
			}
			creationRollout(t, home, creationChild, "")
			if _, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{}); !errors.Is(err, host.ErrInvocationPending) {
				t.Fatal("unwritten child identity did not remain pending", err)
			}
			childBody := creationIdentity(creationChild, parent, path)
			transcript := creationRollout(t, home, creationChild, childBody)
			started, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
			if err != nil || started.Kind != workflow.ExecutionStarted {
				t.Fatal("original creation unavailable before turn context", started, err)
			}
			thread, err := host.ReadCodexThread(transcript)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := thread.Registration(parent, op.Locator)
			if err != nil || !hostEvidenceEqual(started.Reference, workflow.NativeHandle{Provider: host.Codex, Payload: mustJSON(t, ref)}) {
				t.Fatal("creation changed original identity", started, err)
			}
			hook := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Reference: started.Reference}
			registered, err := VerifyExecutionObservation(op, hook, caller, ExecutionServices{})
			if err != nil || !hostEvidenceEqual(registered, started) {
				t.Fatal("hook-first and ACK-first changed original fact", err)
			}
			op.Reference = started.Reference
			childBody += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "child-turn"})
			creationRollout(t, home, creationChild, childBody)
			partial, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
			if err != nil || partial.Kind != workflow.ExecutionStarted {
				t.Fatal("missing selection became running", partial, err)
			}
			childBody += creationRecord("turn_context", map[string]any{"turn_id": "child-turn", "model": "worker-model", "effort": "high", "approval_policy": map[string]any{"granular": map[string]bool{"rules": true, "sandbox_approval": false}}})
			creationRollout(t, home, creationChild, childBody)
			running, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
			if err != nil || running.Kind != workflow.ExecutionRunning || !hostEvidenceEqual(running.Reference, started.Reference) {
				t.Fatal("qualified original child did not run", running, err)
			}
			again, err := VerifyExecutionObservation(op, running, caller, ExecutionServices{})
			if err != nil || !hostEvidenceEqual(again, running) {
				t.Fatal("reopen changed original observation", err)
			}
			childBody += creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "child-turn"})
			creationRollout(t, home, creationChild, childBody)
			ended, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
			if err != nil || ended.Kind != workflow.ExecutionEnded || ended.Cause != workflow.ExecutionCompleted || ended.SourceResult != "" {
				t.Fatal("native completion fabricated semantic success or interruption", ended, err)
			}
			if _, err := os.Stat(filepath.Join(op.Directory, "source.json")); !os.IsNotExist(err) {
				t.Fatal("missing semantics fabricated source", err)
			}
		})
	}
}

func TestCodexObservationQualifiesInheritedContextForIndependentReview(t *testing.T) {
	home := t.TempDir()
	parentBody := creationIdentity(creationRoot, "", "") +
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "parent-turn"}) +
		creationActivity(creationRoot, "/root/worker", creationChild)
	creationRollout(t, home, creationRoot, parentBody)
	op := creationOperation(t, home, creationRoot, "worker")
	caller := host.Call{Provider: host.Codex, Session: creationRoot}
	childBody := creationIdentity(creationChild, creationRoot, "/root/worker") +
		`{"type":"response_item","payload":{"type":"function_call_output","output":"prior conversation"},"metadata":{"inherited_user_message":true}}` + "\n" +
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "child-turn"}) +
		creationRecord("turn_context", map[string]string{"turn_id": "child-turn", "model": "worker-model", "effort": "high"})
	creationRollout(t, home, creationChild, childBody)
	verified, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{InheritedReviewContext: true}, caller, ExecutionServices{})
	if err != nil || verified.InheritedReviewContext {
		t.Fatalf("an unrelated duty or an unverified caller field set the context failure: %+v, %v", verified, err)
	}
	op.IndependentReview = true
	verified, err = VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
	if err != nil || verified.Kind != workflow.ExecutionRunning || !verified.InheritedReviewContext {
		t.Fatalf("qualified review did not observe the native inherited input: %+v, %v", verified, err)
	}
	childBody += creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "child-turn"})
	creationRollout(t, home, creationChild, childBody)
	op.Reference = verified.Reference
	verified, err = VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
	if err != nil || verified.Kind != workflow.ExecutionEnded || verified.Cause != workflow.ExecutionCompleted || !verified.InheritedReviewContext {
		t.Fatalf("terminal reread changed the context failure or native lifetime: %+v, %v", verified, err)
	}
}

func TestCodexCreationObservationKeepsConcurrentLocatorsDistinct(t *testing.T) {
	home := t.TempDir()
	const other = "44444444-4444-4444-8444-444444444444"
	parent := creationIdentity(creationRoot, "", "") + creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "parent-turn"})
	parent += creationActivity(creationRoot, "/root/worker", creationChild) + creationActivity(creationRoot, "/root/observer", other) + creationActivity(creationRoot, "/root/worker", creationChild)
	creationRollout(t, home, creationRoot, parent)
	creationRollout(t, home, creationChild, creationIdentity(creationChild, creationRoot, "/root/worker"))
	creationRollout(t, home, other, creationIdentity(other, creationRoot, "/root/observer"))
	operations := []workflow.ExecutionOperation{creationOperation(t, home, creationRoot, "worker"), creationOperation(t, home, creationRoot, "observer")}
	var group sync.WaitGroup
	for index, op := range operations {
		group.Add(1)
		go func(index int, op workflow.ExecutionOperation) {
			defer group.Done()
			for range 3 {
				fact, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{Provider: host.Codex, Session: creationRoot}, ExecutionServices{})
				var ref host.Invocation
				if err != nil || json.Unmarshal(fact.Reference.Payload, &ref) != nil || ref.Session != []string{creationChild, other}[index] || ref.AgentPath != "/root/"+op.Locator {
					t.Errorf("concurrent original locator changed identity: %+v %v", ref, err)
					return
				}
			}
		}(index, op)
	}
	group.Wait()
}

func TestCodexCreationObservationRejectsDifferentNativeIdentity(t *testing.T) {
	for _, changed := range []string{"child", "parent", "path", "model", "effort", "provider", "supplied parent", "supplied child", "supplied path", "supplied transcript", "untyped payload"} {
		t.Run(changed, func(t *testing.T) {
			home := t.TempDir()
			creationRollout(t, home, creationRoot, creationIdentity(creationRoot, "", "")+creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "parent-turn"})+creationActivity(creationRoot, "/root/worker", creationChild))
			child, parent, path, model, effort := creationChild, creationRoot, "/root/worker", "worker-model", "high"
			switch changed {
			case "child":
				child = creationParent
			case "parent":
				parent = creationParent
			case "path":
				path = "/root/other"
			case "model":
				model = "other-model"
			case "effort":
				effort = "low"
			}
			body := creationIdentity(child, parent, path) + creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "child-turn"}) + creationRecord("turn_context", map[string]string{"turn_id": "child-turn", "model": model, "effort": effort})
			transcript := creationRollout(t, home, creationChild, body)
			op := creationOperation(t, home, creationRoot, "worker")
			fact := workflow.ExecutionObservation{}
			switch changed {
			case "provider", "supplied parent", "supplied child", "supplied path", "supplied transcript", "untyped payload":
				ref := host.Invocation{Provider: host.Codex, Session: creationChild, Parent: creationRoot, Transcript: transcript, AgentPath: path}
				fact.Reference.Provider = host.Codex
				switch changed {
				case "provider":
					ref.Provider = host.Claude
				case "supplied parent":
					ref.Parent = creationParent
				case "supplied child":
					ref.Session = creationParent
				case "supplied path":
					ref.AgentPath = "/root/other"
				case "supplied transcript":
					op.Reference = workflow.NativeHandle{Provider: host.Codex, Payload: mustJSON(t, ref)}
					ref.Transcript = creationRollout(t, t.TempDir(), creationChild, body)
				case "untyped payload":
					fact.Reference.Provider = ""
				}
				fact.Reference.Payload = mustJSON(t, ref)
			}
			if _, err := VerifyExecutionObservation(op, fact, host.Call{Provider: host.Codex, Session: creationRoot}, ExecutionServices{}); err == nil {
				t.Fatal("different original identity accepted", changed)
			}
			if changed == "supplied transcript" {
				caller := host.Call{Provider: host.Codex, Session: creationChild}
				if _, err := VerifyExecutionObservation(op, fact, caller, ExecutionServices{}); err == nil {
					t.Fatal("the registered caller authorized a different transcript")
				}
			}
		})
	}
}

func TestCodexCreationObservationRequiresAnOriginalRegistrationFailureReceipt(t *testing.T) {
	const message = "native caller has no current registered worker execution"
	result := func(text string, failed any) map[string]any {
		value := map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}
		if failed != nil {
			value["isError"] = failed
		}
		return value
	}
	for _, scenario := range []struct {
		name, field string
		value       any
		want        definition.FailureClass
	}{
		{name: "native failure", want: definition.FailureTransientEngine},
		{name: "receipt after completion", want: definition.FailureTransientEngine},
		{name: "different server", field: "server", value: "other-server"},
		{name: "different tool", field: "tool", value: "other-tool"},
		{name: "different operation", field: "arguments", value: map[string]string{"operation": "unknown"}},
		{name: "explicit different root", field: "arguments", value: map[string]string{"operation": "workspace", "root": "another-root"}},
		{name: "missing status", field: "status"},
		{name: "missing error flag", field: "result", value: result(message, nil)},
		{name: "successful envelope", field: "result", value: result(message, false)},
		{name: "different error", field: "result", value: result("unrelated: "+message, true)},
		{name: "later successful call"},
		{name: "later successful call without flag"},
		{name: "successful return for another execution", want: definition.FailureTransientEngine},
		{name: "previous turn receipt"},
		{name: "model and Code Mode text"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			home := t.TempDir()
			creationRollout(t, home, creationRoot, creationIdentity(creationRoot, "", ""))
			op := creationOperation(t, home, creationRoot, "worker")
			caller := host.Call{Provider: host.Codex, Session: creationRoot}
			const turn = "worker-turn"
			body := creationIdentity(creationChild, creationRoot, "/root/worker") + creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn}) + creationRecord("turn_context", map[string]string{"turn_id": turn, "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort})
			item := map[string]any{"type": "McpToolCall", "id": "first-call", "server": "formal-gates", "tool": "worker", "arguments": map[string]string{"operation": "workspace"}, "status": "failed", "result": result(message, true)}
			if scenario.field != "" {
				if scenario.value == nil {
					delete(item, scenario.field)
				} else {
					item[scenario.field] = scenario.value
				}
			}
			receipt := func() string {
				return creationRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": creationChild, "turn_id": turn, "item": item})
			}
			completion := creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": turn})
			switch scenario.name {
			case "model and Code Mode text":
				meta := map[string]string{"turn_id": turn}
				body += creationRecord("response_item", map[string]any{"type": "custom_tool_call", "name": "exec", "call_id": "wrapped-call", "input": `await tools.mcp__formal_gates__worker({operation:"workspace"});`, "internal_chat_message_metadata_passthrough": meta})
				body += creationRecord("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": "wrapped-call", "output": message, "internal_chat_message_metadata_passthrough": meta})
				body += creationRecord("response_item", map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": message}}}) + completion
			case "later successful call", "later successful call without flag", "successful return for another execution":
				body += receipt()
				var failed any = false
				if scenario.name == "later successful call without flag" {
					failed = nil
				}
				if scenario.name == "successful return for another execution" {
					ref := op.Ref
					ref.ExecutionID = "other-execution"
					item["arguments"] = map[string]any{"operation": "workspace", "execution": ref}
				}
				item["id"], item["status"], item["result"] = "successful-call", "completed", result(`{"from":1,"lines":["issued material"],"to":1,"total":1}`, failed)
				body += receipt() + completion
			case "previous turn receipt":
				body += receipt() + completion
				body += creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "next-turn"}) + creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "next-turn"})
			case "receipt after completion":
				body += completion + receipt()
			default:
				body += receipt() + completion
			}
			transcript := creationRollout(t, home, creationChild, body)
			fact, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
			if err != nil || fact.Cause != workflow.ExecutionCompleted || fact.Source != transcript || fact.FailureClass != scenario.want {
				t.Fatal("observed failure classification differs from the original terminal receipt", fact.Cause, fact.FailureClass, err)
			}
			if scenario.name == "native failure" {
				op.Reference = fact.Reference
				op.Kind, op.MessageID, op.Message = workflow.ExecutionSend, "original-message", "continue original work"
				send := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionMessageAccepted, MessageID: op.MessageID, Source: `{"method":"send_message","arguments":{"target":"/root/worker","message":"continue original work"},"returned":true,"result":""}`}
				op.ControlRequestID, op.StopDelivery = "original-stop", 1
				stop := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionStopAccepted, ControlRequestID: op.ControlRequestID, StopDelivery: op.StopDelivery, Source: `{"method":"interrupt_agent","arguments":{"target":"/root/worker"},"returned":true,"result":{"previous_status":"running"},"controlRequestId":"original-stop","stopDelivery":1}`}
				for _, receipt := range []workflow.ExecutionObservation{send, stop} {
					if receipt.Kind == workflow.ExecutionStopAccepted {
						op.Kind = workflow.ExecutionStop
					}
					got, err := VerifyExecutionObservation(op, receipt, caller, ExecutionServices{})
					if err != nil || got.Kind != receipt.Kind || got.FailureClass != "" || got.TurnID != "" || got.Cause != "" {
						t.Fatal("operation acceptance inherited the child terminal facts", got.Kind, got.FailureClass, got.TurnID, err)
					}
				}
			}
		})
	}
}

func TestCodexResultSourceRetainsNativeApprovalType(t *testing.T) {
	for _, policy := range []string{"", `"on-request"`, `{"granular":{"rules":true,"sandbox_approval":false}}`} {
		t.Run(policy, func(t *testing.T) {
			directory := nativeSemanticToolFixture(t)
			value, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			request := jsondoc.Object(value)
			request["provider"], request["model"], request["reasoning_effort"] = "codex", "worker-model", "high"
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			context := map[string]any{"turn_id": "child-turn", "model": "worker-model", "effort": "high"}
			if policy != "" {
				context["approval_policy"] = json.RawMessage(policy)
			}
			body := creationIdentity(creationChild, creationRoot, "/root/worker") + creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "child-turn"}) + creationRecord("turn_context", context)
			transcript := creationRollout(t, t.TempDir(), creationChild, body)
			ref := host.Invocation{Provider: host.Codex, Session: creationChild, Parent: creationRoot, Transcript: transcript, Turn: "child-turn", AgentPath: "/root/worker"}
			services := referenceServices(ref)
			if _, err := InvokeHostWorkerTool(directory, "submit", creationChild, json.RawMessage(`{"findings":[]}`), services); err != nil {
				t.Fatal(err)
			}
			body += creationRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "child-turn"})
			if err := os.WriteFile(transcript, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			source, err := HostWorkerResultSource(directory, services)
			if err != nil {
				t.Fatal(err)
			}
			var expected any = ""
			if policy != "" {
				if err := json.Unmarshal([]byte(policy), &expected); err != nil {
					t.Fatal(err)
				}
			}
			if !hostEvidenceEqual(source["turn"].(map[string]any)["ApprovalPolicy"], expected) {
				t.Fatal("result source changed native approval type", source["turn"])
			}
			if _, err := NativeWorkerResultEvidence("codex", directory, source, services); err != nil {
				t.Fatal("original result source refused", err)
			}
			source["turn"].(map[string]any)["ApprovalPolicy"] = "different native policy"
			if _, err := NativeWorkerResultEvidence("codex", directory, source, services); err == nil {
				t.Fatal("changed native approval source accepted")
			}
		})
	}
}

func TestCodexWorkerToolsWaitForNativeSelection(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	value, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	request["provider"], request["model"], request["reasoning_effort"] = "codex", "", ""
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	body := creationIdentity(creationChild, creationRoot, "/root/worker") + creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "child-turn"})
	transcript := creationRollout(t, t.TempDir(), creationChild, body)
	ref := host.Invocation{Provider: host.Codex, Session: creationChild, Parent: creationRoot, Transcript: transcript, Turn: "child-turn", AgentPath: "/root/worker"}
	services := referenceServices(ref)
	if _, err := InvokeHostWorkerTool(directory, "submit", creationChild, json.RawMessage(`{"findings":[]}`), services); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("host defaults qualified a child before original native context", err)
	}
	if _, err := InvokeHostWorkerTool(directory, "workspace", creationChild, json.RawMessage(`{"action":"context"}`), services); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("reading the material qualified a child before original native context", err)
	}
	body += creationRecord("turn_context", map[string]any{"turn_id": "child-turn", "model": "native-model", "effort": "high", "approval_policy": map[string]any{"granular": map[string]bool{"rules": true}}})
	if err := os.WriteFile(transcript, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InvokeHostWorkerTool(directory, "submit", creationChild, json.RawMessage(`{"findings":[]}`), services); err != nil {
		t.Fatal("actual native selection could not qualify original default choice", err)
	}
}
