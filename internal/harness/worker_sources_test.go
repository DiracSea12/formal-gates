package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func sourceExecutionFixture(directory string) workflow.ExecutionRef {
	return workflow.ExecutionRef{RunID: "source-run", Task: workflow.TaskKey{Node: "development", Step: "development.worker", Scope: filepath.Base(directory)}, Generation: 1, AttemptID: "original-attempt", ExecutionID: "original-execution"}
}

func sourceRefFixture(t *testing.T, directory string, ref workflow.ExecutionRef, handle workflow.NativeHandle) workflow.WorkerSourceRef {
	t.Helper()
	proof, err := fileProofOf(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	return workflow.WorkerSourceRef{Execution: ref, Directory: directory, RequestDigest: "sha256:" + jsondoc.Text(proof["sha256"]), Reference: handle, ToolCalls: true}
}

func sourceContextFixture(t *testing.T, refs ...workflow.WorkerSourceRef) *nativeWorkspaceTools {
	t.Helper()
	directory, _ := nativeToolFixture(t)
	requestPath := filepath.Join(directory, "native-request.json")
	value, err := readJSONFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	reference := jsondoc.Object(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"))
	materialPath := jsondoc.Text(reference["path"])
	var material worker.Material
	if err := json.Unmarshal(readBytes(t, materialPath), &material); err != nil {
		t.Fatal(err)
	}
	material.Input.Handler = definition.HandlerGate
	material.Input.SourceRefs = refs
	material.Input.Validation.Gate = &workflow.GateInput{}
	material.ReadOnly = true
	body, err := worker.MarshalMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(materialPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	reference["digest"] = definition.Digest(body)
	request["read_only"] = true
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	return tools
}

func TestWorkerContextReadsOriginalInputAndPublicCallRecords(t *testing.T) {
	directory := nativeSemanticToolFixture(t)
	ref := sourceExecutionFixture(directory)
	const session = "01a1e412-4ebf-7c83-8799-b6dd454090d3"
	const parent = "22222222-2222-4222-8222-222222222222"
	const turn = "01a1e412-4f29-7653-ae2b-89a3c98296ca"
	path := filepath.Join(t.TempDir(), "public.jsonl")
	appendRecord := func(kind string, payload any) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"type": kind, "payload": payload})
		_, err = file.Write(append(body, '\n'))
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	appendRecord("session_meta", map[string]any{"id": session, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent}}}})
	appendRecord("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	appendRecord("turn_context", map[string]any{"turn_id": turn, "model": "fixture-model", "effort": "high"})
	appendCall := func(id, command, output string) {
		appendRecord("response_item", map[string]any{"type": "function_call", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}, "call_id": id, "name": "exec_command", "arguments": command})
		appendRecord("response_item", map[string]any{"type": "function_call_output", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}, "call_id": id, "output": output})
	}
	commandBytes, err := os.ReadFile(filepath.Join("..", "host", "testdata", "codex_command_events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	commandEvents := bytes.Split(bytes.TrimSpace(commandBytes), []byte{'\n'})
	appendCommand := func(index int) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.Write(append(commandEvents[index], '\n'))
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	appendCall("before-input", `{"cmd":"check original"}`, "tests=5 pass=5 exit=0")
	appendCommand(0)
	requestValue, _ := readJSONFile(filepath.Join(directory, "native-request.json"))
	request := jsondoc.Object(requestValue)
	request["provider"] = "codex"
	materialPath := filepath.Join(directory, "material.json")
	material := worker.Material{Input: workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Provider: "codex", Pending: workflow.PendingAction{ActionID: "source-action", AttemptID: ref.AttemptID}, Review: &workflow.WorkerReviewInput{Action: review.ProductReview, RequirementRevision: "confirmed"}}, ReadOnly: true}
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	request["engine"] = map[string]any{"execution": ref, "workerMaterial": map[string]any{"path": materialPath, "actionId": "source-action"}}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	invocation := host.Invocation{Provider: host.Codex, Transcript: path, Session: session, Parent: parent, Turn: turn}
	services := referenceServices(invocation)
	services.AdmitWorkspace = nativeToolAdmission
	question := json.RawMessage(`{"message":"Choose the demo label","requestedSchema":{"type":"object","properties":{"demoText":{"type":"string","title":"Demo label","enum":["North dock","Blue box"]},"note":{"type":"string","title":"Note"}},"required":["demoText"]}}`)
	answerCalls := 0
	if _, err := InvokeHostWorkerInput(t.Context(), directory, host.Call{Session: session, CallID: "question"}, question, func(value any) error {
		answerCalls++
		form := value.(*mcp.Form)
		form.RequestID, form.Action, form.HostAction = "original-question", "accept", "accept"
		form.Content, form.RawContent = json.RawMessage(`{"demoText":"North dock"}`), json.RawMessage(`{"demoText":"North dock"}`)
		return nil
	}, nil, services); err != nil {
		t.Fatal(err)
	}
	if _, err := InvokeHostWorkerTool(directory, "workspace", session, json.RawMessage(`{"action":"read","listing":99,"entry":1}`), services); err == nil {
		t.Fatal("read without a published listing succeeded")
	}
	appendCall("after-input", `{"cmd":"demonstrate original"}`, "outer exit=0, nested exit=7, stderr=actual failure")
	appendCommand(1)
	privateResult := map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"section":"facts","entry":1,"lines":["PRIVATE QA ORACLE"]}`}}, "structuredContent": map[string]any{"privateFacts": []string{"STRUCTURED PRIVATE ORACLE"}, "entry": 2}, "isError": false}
	appendRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": session, "turn_id": turn, "item": map[string]any{"type": "McpToolCall", "id": "private-context", "server": "formal-gates", "tool": "worker", "arguments": map[string]any{"operation": "workspace", "arguments": map[string]any{"action": "context", "section": "facts"}}, "status": "completed", "result": privateResult}})
	appendWrapper := func(id, input string, output any) {
		appendRecord("response_item", map[string]any{"type": "custom_tool_call", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}, "call_id": id, "name": "exec", "input": input})
		appendRecord("response_item", map[string]any{"type": "custom_tool_call_output", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}, "call_id": id, "output": output})
	}
	privateJSON, _ := json.Marshal(map[string]any{"status": "fulfilled", "value": privateResult})
	structuredJSON, _ := json.Marshal(privateResult["structuredContent"])
	for i, text := range []string{string(privateJSON), "Original context reply:\n" + string(privateJSON), "Context body:\n" + jsondoc.Get(jsondoc.List(privateResult["content"])[0], "text").(string) + "\nEnd of context", string(structuredJSON), "Original structured reply:\n" + string(structuredJSON)} {
		appendWrapper(fmt.Sprintf("private-wrapper-%d", i+1), "await tools.worker(...)", []any{map[string]any{"type": "input_text", "text": text}})
	}
	ack := map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"fact":63,"submitted":true}`}}, "isError": false}
	appendRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": session, "turn_id": turn, "item": map[string]any{"type": "McpToolCall", "id": "private-submit", "server": "formal-gates", "tool": "worker", "arguments": map[string]any{"operation": "submit", "arguments": map[string]any{"summary": "PRIVATE SUBMISSION"}}, "status": "completed", "result": ack}})
	ackJSON, _ := json.Marshal(ack)
	appendWrapper("public-command-with-ack", "await tools.exec_command(...)", []any{map[string]any{"type": "input_text", "text": `{"exit_code":7,"output":"distinct original public command output"}`}, map[string]any{"type": "input_text", "text": string(ackJSON)}})
	handle, _ := services.Reference(directory)
	source := sourceRefFixture(t, directory, ref, handle)
	consumer := sourceContextFixture(t, source)
	required := callWorkspace(t, consumer, `{"action":"context"}`)
	if !reflect.DeepEqual(required["onDemand"], []string{"inputs", "nativeCalls", "toolCalls"}) || worker.NativeCommands(definition.HandlerGate) {
		t.Fatal("gate omitted dynamic original sources or gained native commands", required)
	}
	originalRequest, _ := os.ReadFile(filepath.Join(directory, "native-request.json"))
	readInput := func() map[string]any {
		t.Helper()
		value := callWorkspace(t, consumer, `{"action":"context","section":"inputs","entry":1,"record":1,"from":1,"to":0}`)
		joined := nativeContextBody(t, value, "inputs", 1)
		if !strings.Contains(joined, "North dock") || !strings.Contains(joined, "Blue box") || !strings.Contains(joined, "original-question") {
			t.Fatal("original question identities or options were lost", joined)
		}
		var original map[string]any
		if err := json.Unmarshal([]byte(joined), &original); err != nil {
			t.Fatal(err)
		}
		form := jsondoc.Get(original["result"], "form")
		if jsondoc.Get(form, "Action") != "accept" || jsondoc.Get(form, "HostAction") != "accept" || jsondoc.Get(jsondoc.Get(form, "Content"), "note") != nil {
			t.Fatal("answer action or absent optional note changed", original)
		}
		return original
	}
	originalInput := readInput()
	managed, err := workerSourceRecords(source, "toolCalls", 0, false)
	if err != nil || mustCanonical(t, managed) != `{"records":[{"isError":true,"method":"workflow/worker","operation":"workspace","record":2}]}` {
		t.Fatal("managed worker index lost the original operation or included the input", managed, err)
	}
	index := callWorkspace(t, consumer, `{"action":"context","section":"toolCalls","entry":2,"to":0}`)
	if strings.Contains(strings.Join(index["lines"].([]string), "\n"), "nested exit") {
		t.Fatal("public index copied the original tool body")
	}
	for _, record := range []int{3, 4, 5, 6, 7, 8, 9, 10} {
		if _, err := consumer.invoke(nativeWorkspaceTool, json.RawMessage(fmt.Sprintf(`{"action":"context","section":"toolCalls","entry":2,"record":%d}`, record))); err == nil {
			t.Fatal("private original native context or semantic call was published", record)
		}
	}
	public := callWorkspace(t, consumer, `{"action":"context","section":"nativeCalls","entry":1,"record":2,"to":0}`)
	var native host.InvocationToolCall
	if err := json.Unmarshal([]byte(nativeContextBody(t, public, "nativeCalls", 1)), &native); err != nil {
		t.Fatal(err)
	}
	var originalCommand struct {
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(commandEvents[1], &originalCommand); err != nil {
		t.Fatal(err)
	}
	if native.Type != "CommandExecution" || native.ItemID != "exec-ba774ef3-51e7-4e48-92ca-11ec302b0d00" || native.CallID != "" || !hostEvidenceEqual(native.Output, originalCommand.Payload) {
		t.Fatal("canonical command identity or complete original payload changed", native)
	}
	if joined := strings.Join(public["lines"].([]string), "\n"); !strings.Contains(joined, "NORTH DOCK") || !strings.Contains(joined, "aggregated_output") || strings.Contains(joined, "PRIVATE") {
		t.Fatal("canonical actual command observation was lost or polluted", joined)
	}
	call := callWorkspace(t, consumer, `{"action":"context","section":"toolCalls","entry":2,"record":2,"from":1,"to":0}`)
	if joined := strings.Join(call["lines"].([]string), "\n"); !strings.Contains(joined, "nested exit=7") || !strings.Contains(joined, "actual failure") || strings.Contains(joined, `"passed": true`) {
		t.Fatal("original failing wrapper facts were rewritten", joined)
	}
	var originalCall host.InvocationToolCall
	if err := json.Unmarshal([]byte(nativeContextBody(t, call, "toolCalls", 2)), &originalCall); err != nil || originalCall.Arguments != `{"cmd":"demonstrate original"}` || string(originalCall.Output) != `"outer exit=0, nested exit=7, stderr=actual failure"` {
		t.Fatal("public call input or output bytes changed", originalCall, err)
	}
	if _, err := InvokeHostWorkerTool(directory, "submit", session, json.RawMessage(`{"interruptionReason":"Native source inspection completed"}`), services); err != nil {
		t.Fatal(err)
	}
	appendRecord("event_msg", map[string]any{"type": "task_complete", "turn_id": turn})
	if _, err := HostWorkerResultSource(directory, services); err != nil {
		t.Fatal(err)
	}
	frozenSource, _ := os.ReadFile(filepath.Join(directory, "source.json"))
	appendCommand(2)
	late := callWorkspace(t, consumer, `{"action":"context","section":"nativeCalls","entry":1,"record":3,"to":0}`)
	if !strings.Contains(strings.Join(late["lines"].([]string), "\n"), "git diff --stat") {
		t.Fatal("late original native call was lost")
	}
	for range 2 {
		if got := readInput(); !reflect.DeepEqual(got, originalInput) {
			t.Fatal("repeated source read changed the original input")
		}
	}
	if body, _ := os.ReadFile(filepath.Join(directory, "source.json")); !bytes.Equal(body, frozenSource) {
		t.Fatal("source read changed its frozen original source")
	}
	var invalidSource map[string]any
	if err := json.Unmarshal(frozenSource, &invalidSource); err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(jsondoc.Get(invalidSource, "files"))[worker.ToolCallsFile] = map[string]any{"sha256": "different-original-proof", "bytes": 1}
	if err := writeAtomicJSON(filepath.Join(directory, "source.json"), invalidSource); err != nil {
		t.Fatal(err)
	}
	if _, err := consumer.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"context","section":"nativeCalls","entry":1,"record":1}`)); err == nil {
		t.Fatal("native facts bypassed the original source file proof")
	}
	if err := os.WriteFile(filepath.Join(directory, "source.json"), frozenSource, 0600); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(filepath.Join(directory, "native-request.json")); !bytes.Equal(body, originalRequest) || answerCalls != 1 {
		t.Fatal("source read rewrote or repeated the original input")
	}
	if _, err := InvokeHostWorkerInput(t.Context(), directory, host.Call{Session: session, CallID: "question"}, question, nil, nil, services); err == nil {
		t.Fatal("source evidence revived an ended caller")
	}
	encoded, _ := json.Marshal(consumer.material.Input)
	if strings.Contains(string(encoded), "nested exit") || strings.Contains(string(encoded), "Choose the demo label") {
		t.Fatal("material copied original question or public tool bodies")
	}
	broken := source
	broken.RequestDigest = "sha256:different"
	if _, err := workerSourceRecords(broken, "inputs", 1, false); err == nil {
		t.Fatal("different registered request read original evidence")
	}
}

func TestWorkerContextReadsRunnerManagedCallAndDeliveredAnswer(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	directory := tools.directory
	ref := sourceExecutionFixture(directory)
	requestValue, _ := readJSONFile(filepath.Join(directory, "native-request.json"))
	request := jsondoc.Object(requestValue)
	request["provider"] = "claude"
	request["binding"] = map[string]any{"provider": "claude", "files": map[string]any{}}
	jsondoc.Object(request["engine"])["execution"] = ref
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"identity": "runner-session", "workspace": workspace, "acknowledgement": map[string]any{"type": "system", "subtype": "init", "session_id": "runner-session"}}); err != nil {
		t.Fatal(err)
	}
	var sent bytes.Buffer
	client := &nativeClient{directory: directory, generation: 3, messages: newNativeQueue(), stdin: immediateReplyWriter{write: sent.Write}, hooks: claudeStreamHooks(nil)}
	client.answerPoller.Do(func() {})
	for _, frame := range []string{
		`{"type":"control_request","request_id":"runner-permission","request":{"subtype":"can_use_tool","tool_name":"mcp__gatetasks__` + nativeWorkspaceTool + `","tool_use_id":"permission-call","input":{}}}`,
		`{"type":"control_request","request_id":"runner-question","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","tool_use_id":"question-call","input":{"questions":[{"question":"Runner label?","options":[{"label":"East pier"},{"label":"Red box"}]}]}}}`,
	} {
		if err := claudeHoldPermission(client, decodeTestJSON(t, frame)); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := readNativePendings(directory)
	if err != nil || len(pending) != 2 {
		t.Fatal("missing original permission or input", pending, err)
	}
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{Directory: directory, Record: jsondoc.Object(pending[1])}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "original-runner"); err != nil || !client.deliverOneAnswer() {
		t.Fatal("runner answer was not actually sent", err)
	}
	if reply := jsondoc.Get(jsondoc.Get(decodeTestJSON(t, sent.String()), "response"), "response"); jsondoc.Get(reply, "behavior") != "allow" || jsondoc.Get(jsondoc.Get(jsondoc.Get(reply, "updatedInput"), "answers"), "Runner label?") != "East pier" {
		t.Fatal("sender did not preserve this runner's distinct answer", sent.String())
	}
	raw := json.RawMessage(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"workspace","arguments":{"action":"create","name":"runner.txt","content":"runner payload"}}}`)
	var output, diagnostics bytes.Buffer
	if code := NativeTools(directory, bytes.NewReader(append(raw, '\n')), &output, &diagnostics, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 || strings.Contains(output.String(), `"isError":true`) {
		t.Fatal("managed runner call failed", code, output.String(), diagnostics.String())
	}
	source := sourceRefFixture(t, directory, ref, workflow.NativeHandle{Provider: "claude", Payload: json.RawMessage(`{"identity":"runner-session"}`)})
	index, err := workerSourceRecords(source, "inputs", 0, false)
	if err != nil || mustCanonical(t, index) != `{"records":[{"method":"can_use_tool","record":2,"requestId":"runner-question","status":"delivered"}]}` {
		t.Fatal("input evidence included the permission or changed the original ordinal", index, err)
	}
	consumer := sourceContextFixture(t, source)
	for range 2 {
		answer := callWorkspace(t, consumer, `{"action":"context","section":"inputs","entry":1,"record":2,"to":0}`)
		if joined := strings.Join(answer["lines"].([]string), "\n"); !strings.Contains(joined, "East pier") || !strings.Contains(joined, "runner-question") || strings.Contains(joined, "North dock") {
			t.Fatal("runner source selected another original answer", joined)
		}
		call := callWorkspace(t, consumer, `{"action":"context","section":"toolCalls","entry":1,"record":1,"to":0}`)
		if joined := strings.Join(call["lines"].([]string), "\n"); !strings.Contains(joined, "runner payload") || !strings.Contains(joined, "diagnostic") || !strings.Contains(joined, "edit") {
			t.Fatal("runner managed original call or actual command output was lost", joined)
		}
	}
	if count, _ := os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count")); string(count) != "x" {
		t.Fatal("reading original runner evidence repeated the local check", fmt.Sprintf("%q", count))
	}
}

func TestManagedCallIndexRetainsProtocolNamesAndOriginalRecords(t *testing.T) {
	directory, _ := nativeToolFixture(t)
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	source := workflow.WorkerSourceRef{Directory: directory, Execution: tools.execution, ToolCalls: true}
	const command = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run_command","arguments":{"command":"go test ./internal/engine/worker"}}}`
	for _, call := range []struct{ request, output string }{
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"workspace","arguments":{"action":"context","section":"facts"}}}`, `{"section":"facts","lines":["private context"]}`},
		{command, `{"exitCode":0,"output":"ok formal-gates/internal/engine/worker"}`},
	} {
		content := []map[string]string{{"type": "text", "text": call.output}}
		if err := tools.recordCall(json.RawMessage(call.request), map[string]any{"isError": false, "content": content}); err != nil {
			t.Fatal(err)
		}
	}
	index, err := workerManagedRecords(source, 0, false)
	want := `{"records":[{"isError":false,"method":"tools/call","name":"run_command","operation":"","record":2}]}`
	if err != nil || mustCanonical(t, index) != want {
		t.Fatal("tool index lost the original method, operation, name or ordinal, or exposed private content", index, err)
	}
	if _, err := workerManagedRecords(source, 1, false); err == nil {
		t.Fatal("private context exposed through the original ordinal")
	}
	record, err := workerManagedRecords(source, 2, false)
	fields, _ := record.(map[string]json.RawMessage)
	if err != nil || string(fields["request"]) != command {
		t.Fatal("tool index did not select the original call", record, err)
	}
}

// The private filter reads each recorded call shape the hosts write: MCP
// tools/call, Codex item/tool/call and the managed workflow/worker operation.
func TestManagedContextCallRecognisesEveryRecordedCallShape(t *testing.T) {
	directory := t.TempDir()
	calls := []struct {
		request string
		private bool
	}{
		{`{"method":"tools/call","params":{"name":"workspace","arguments":{"action":"context","section":"facts"}}}`, true},
		{`{"method":"tools/call","params":{"name":"submit_semantics","arguments":{"findings":[]}}}`, true},
		{`{"method":"tools/call","params":{"name":"run_command","arguments":{"command":"go test ./internal/engine/worker"}}}`, false},
		{`{"method":"item/tool/call","params":{"tool":"submit_semantics","arguments":{"findings":[]}}}`, true},
		{`{"method":"item/tool/call","params":{"tool":"workspace","arguments":{"action":"requirement"}}}`, true},
		{`{"method":"item/tool/call","params":{"tool":"workspace","arguments":{"action":"read","path":"app.go"}}}`, false},
		{`{"method":"workflow/worker","params":{"operation":"submit","arguments":{"findings":[]}}}`, true},
		{`{"method":"workflow/worker","params":{"operation":"workspace","arguments":{"action":"payload"}}}`, true},
		{`{"method":"workflow/worker","params":{"operation":"workspace","arguments":{"action":"read","path":"app.go"}}}`, false},
	}
	var log strings.Builder
	for _, call := range calls {
		log.WriteString(`{"request":` + call.request + `,"result":{"isError":false}}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(directory, worker.ToolCallsFile), []byte(log.String()), 0600); err != nil {
		t.Fatal(err)
	}
	index := 0
	for call, err := range worker.ToolCalls(directory, 0) {
		if err != nil {
			t.Fatal(err)
		}
		if managedContextCall(call) != calls[index].private {
			t.Fatal("private call filter misjudged a recorded call", calls[index].request)
		}
		index++
	}
	if index != len(calls) {
		t.Fatal("recorded calls were not all read", index)
	}
}

func TestPublicToolDisclosureUsesOriginalMCPIdentity(t *testing.T) {
	for _, call := range []host.InvocationToolCall{
		{Namespace: "formal-gates", Name: "worker"},
		{Name: "mcp__plugin_formal-gates_formal-gates__worker"},
		{Name: "mcp__formal-gates__worker"},
		{Name: "mcp__formal_gates__worker"},
	} {
		call.Arguments = `{"operation":"workspace","arguments":{"action":"context","section":"facts"}}`
		if !privatePublicCall(call) {
			t.Fatal("registered MCP name lost its private context duty", call.Name)
		}
	}
}
