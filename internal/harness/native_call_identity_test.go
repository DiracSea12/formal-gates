package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestACPToolSubjectsPreservePartialAndMissingResults(t *testing.T) {
	frames := []any{}
	update := func(value any) {
		frames = append(frames, map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "original", "update": value}})
	}
	update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "first", "title": "bash", "rawInput": nil, "kind": "execute"})
	update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "first", "rawOutput": nil, "status": "in_progress"})
	update(map[string]any{"sessionUpdate": "tool_call_content_chunk", "toolCallId": "first", "content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "original partial"}}}})
	update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "second", "title": "bash", "rawInput": nil, "kind": "execute"})
	update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "thought", "title": "think", "kind": "think", "rawInput": map[string]any{"thought": "not a public tool result"}})
	source := nativeCallSourceFixture(t, "dsh", "original", map[string]any{"sessionId": "original"}, frames)
	implementation, _ := nativeImplementationFor("dsh")
	calls, err := implementation.toolCalls(source.Directory, "original")
	if err != nil || len(calls) != 3 || calls[0].CallID != "first" || calls[1].CallID != "second" || calls[0].Arguments != "null" || !calls[2].Private {
		t.Fatal("optional fields or distinct native identities changed", calls, err)
	}
	for _, forbidden := range []string{"stdout", "exitCode", "completed"} {
		if strings.Contains(string(calls[0].Output), forbidden) || strings.Contains(string(calls[1].Output), forbidden) {
			t.Fatal("missing native result fields were invented", calls)
		}
	}
	if !strings.Contains(string(calls[0].Output), `"rawOutput":null`) || !strings.Contains(string(calls[0].Output), "original partial") {
		t.Fatal("explicit null or partial original output was lost", calls[0])
	}
	if _, err := workerSourceRecords(source, "nativeCalls", 3, false); err == nil {
		t.Fatal("thought tool was disclosed as public evidence")
	}
}

func TestDSHNativeCallVisibilityUsesRegisteredToolTitles(t *testing.T) {
	const session = "original"
	var frames []any
	update := func(fields map[string]any) {
		frames = append(frames, map[string]any{"method": "session/update", "params": map[string]any{"sessionId": session, "update": fields}})
	}
	for _, call := range []struct {
		id, title string
		input     any
	}{
		{"context", "workspace", map[string]any{"action": "context"}},
		{"command", "run_command", map[string]any{"command": "echo sample"}},
		{"requirement", "workspace", map[string]any{"action": "requirement"}},
		{"message", "workspace", map[string]any{"action": "message"}},
		{"payload", "workspace", map[string]any{"action": "payload", "read": 1}},
		{"list", "workspace", map[string]any{"action": "list"}},
		{"result", "submit_semantics", map[string]any{"findings": []any{}}},
	} {
		update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": call.id, "title": call.title, "kind": "other", "status": "in_progress", "rawInput": call.input})
		update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call.id, "status": "completed",
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": call.id + " output"}}}})
	}
	source := nativeCallSourceFixture(t, "dsh", session, map[string]any{"sessionId": session}, frames)
	index, err := workerSourceRecords(source, "nativeCalls", 0, false)
	records := jsondoc.List(jsondoc.Get(index, "records"))
	if err != nil || len(records) != 2 || jsondoc.Get(records[0], "record") != 2 || jsondoc.Get(records[1], "record") != 6 {
		t.Errorf("DSH index exposed private calls or renumbered public evidence: %v %v", index, err)
	}
	for _, ordinal := range []int{1, 3, 4, 5, 7} {
		if _, err := workerSourceRecords(source, "nativeCalls", ordinal, false); err == nil {
			t.Errorf("private DSH record %d was readable", ordinal)
		}
	}
	for ordinal, id := range map[int]string{2: "command", 6: "list"} {
		value, err := workerSourceRecords(source, "nativeCalls", ordinal, false)
		call, ok := value.(host.InvocationToolCall)
		if err != nil || !ok || call.CallID != id || !bytes.Contains(call.Output, []byte(id+" output")) || bytes.Contains(call.Output, []byte(`"name"`)) {
			t.Fatal("lost or rewrote the original DSH updates", value, err)
		}
	}
	if privatePublicCall(host.InvocationToolCall{Name: "workspace", Arguments: `{"action":"context"}`}) {
		t.Fatal("unqualified tools from other runners inherited DSH ownership")
	}
}

func TestDSHFrozenWriteRequiresItsTerminalPromptAndOriginalCall(t *testing.T) {
	const identity = "original"
	workspace := t.TempDir()
	block := &workflow.FrozenWrite{Target: filepath.Join(workspace, "delivery.go"), Material: "delivery.go", RunID: "material-owner", Revision: "original"}
	prompt := func(id string) any {
		return map[string]any{"request": map[string]any{"method": "session/prompt", "id": id}}
	}
	reply := func(id string) any {
		return map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn"}}
	}
	update := func(fields map[string]any) any {
		return map[string]any{"method": "session/update", "params": map[string]any{"sessionId": identity, "update": fields}}
	}
	call := func(id, path string) any {
		return update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": "edit", "rawInput": map[string]any{"file_path": path}})
	}
	result := func(id, status, text string) any {
		return update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status,
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": text}}}})
	}
	failure := result("blocked", "failed", "Error: "+block.Error()+"\n")
	for _, test := range []struct {
		name   string
		frames []any
		prove  bool
	}{
		{"matching", []any{prompt("terminal"), call("blocked", block.Target), failure, reply("terminal")}, true},
		{"different prompt", []any{prompt("prior"), call("blocked", block.Target), failure, reply("prior"), prompt("terminal"), reply("terminal")}, false},
		{"different path", []any{prompt("terminal"), call("blocked", "elsewhere.go"), failure, reply("terminal")}, false},
		{"different result", []any{prompt("terminal"), call("blocked", block.Target), result("blocked", "failed", "native editor found no matching lines"), reply("terminal")}, false},
		{"later delivery", []any{prompt("terminal"), call("blocked", block.Target), failure, call("delivery", block.Target), result("delivery", "completed", "updated"), reply("terminal")}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := nativeCallSourceFixture(t, "dsh", identity, map[string]any{"sessionId": identity}, test.frames)
			calls, err := acpNativeCalls(source.Directory, identity, dshNativeCallName, "terminal")
			if err != nil {
				t.Fatal(err)
			}
			if got := dshFrozenWriteInCalls(calls, workspace, nativeToolFact{CallID: "blocked", FrozenWrite: block}); got != test.prove {
				t.Fatalf("verified refusal = %v, want %v: %+v", got, test.prove, calls)
			}
		})
	}
}

func TestFrozenWriteObservationUsesProgramAndNativeReceiptsWithoutSubmission(t *testing.T) {
	const session, prompt, callID = "native-session", "Produce its original delivery", "native-edit"
	workspace := t.TempDir()
	operation := fixtureOperation(t.TempDir())
	operation.Provider, operation.Workspace = host.DeepSeek, workspace
	block := &workflow.FrozenWrite{Target: filepath.Join(workspace, "delivery.go"), Material: "delivery.go", RunID: "material-owner", Revision: "original"}
	operation.Material = workflow.WorkerMaterial{Path: filepath.Join(operation.Directory, "material.json"), ActionID: "delivery", AttemptID: operation.Ref.AttemptID}
	input := workflow.WorkerInput{Handler: definition.HandlerDevelopmentBatch, Pending: workflow.PendingAction{ActionID: operation.Material.ActionID, AttemptID: operation.Ref.AttemptID},
		Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{Artifacts: []string{"delivery.go"}}}}}
	body := mustJSON(t, worker.Material{Input: input})
	operation.Material.Digest = definition.Digest(body)
	if err := os.WriteFile(operation.Material.Path, body, 0600); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "dsh", "workspace": workspace, "prompt": prompt, "read_only": false,
		"engine": map[string]any{"execution": operation.Ref, "workerMaterial": operation.Material}}
	operation.Request = mustJSON(t, request)
	operation.RequestDigest = definition.Digest(operation.Request)
	ack := map[string]any{"sessionId": session}
	params := acpPromptParams(session, prompt)
	for name, value := range map[string]any{
		"identity.json":      map[string]any{"identity": session, "workspace": workspace, "acknowledgement": ack},
		"native-source.json": map[string]any{"sessionId": session, "inputId": "original-input", "turn": 1, "content": params["prompt"]},
	} {
		if err := writeAtomicJSON(filepath.Join(operation.Directory, name), value); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(operation.Directory, "native-request.json"), operation.Request, 0600); err != nil {
		t.Fatal(err)
	}
	var frames bytes.Buffer
	update := func(value map[string]any) any {
		return map[string]any{"method": "session/update", "params": map[string]any{"sessionId": session, "update": value}}
	}
	for _, frame := range []any{
		map[string]any{"id": "new", "result": ack},
		map[string]any{"request": map[string]any{"id": "prompt", "method": "session/prompt", "params": params}},
		update(map[string]any{"sessionUpdate": "tool_call", "title": "edit", "toolCallId": callID, "rawInput": map[string]any{"file_path": block.Target}}),
		update(map[string]any{"sessionUpdate": "tool_call_update", "status": "failed", "toolCallId": callID,
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "Error: " + block.Error()}}}}),
		map[string]any{"id": "prompt", "result": map[string]any{"stopReason": "end_turn"}},
	} {
		if err := json.NewEncoder(&frames).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(operation.Directory, "native-events.jsonl"), frames.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	sessionEvents := peerEvent(session, "agent/inbox/claimed", map[string]any{"turn": 1, "inputId": "original-input", "content": params["prompt"]}) + "\n" +
		peerEvent(session, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}) + "\n"
	if err := os.WriteFile(filepath.Join(operation.Directory, nativeSessionEventsFile), []byte(sessionEvents), 0600); err != nil {
		t.Fatal(err)
	}
	services := ExecutionServices{
		AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
			if directory != operation.Directory || jsondoc.Get(request, "workspace") != workspace {
				t.Fatal("write reached a different issued execution")
			}
			return worker.WorkspaceAccess{Release: func() {}}, nil
		},
		RecordToolWrite: func(directory string, request, payload map[string]any) error {
			if directory != operation.Directory || jsondoc.Get(payload, "tool_use_id") != callID || jsondoc.Get(jsondoc.Get(payload, "tool_input"), "file_path") != block.Target {
				t.Fatal("wrong original write")
			}
			return block
		},
		WorkspacePaths: func(request map[string]any) ([]string, error) {
			if jsondoc.Get(request, "workspace") != workspace {
				t.Fatal("workspace check used different original input")
			}
			return []string{}, nil
		},
	}
	ended := workflow.ExecutionObservation{Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionCompleted}
	observeFrozenWrite(&ended, operation, nil, services)
	if ended.FrozenWrite != nil {
		t.Fatal("native denial text supplied an absent program receipt")
	}
	var out, stderr bytes.Buffer
	call := map[string]any{"tool_name": "edit", "tool_use_id": callID, "tool_input": map[string]any{"file_path": block.Target}}
	if code := NativeWrite(operation.Directory, bytes.NewReader(mustJSON(t, call)), &out, &stderr, services); code != 2 || strings.TrimSpace(stderr.String()) != block.Error() {
		t.Fatalf("write was not denied by the original guard: %d %s", code, stderr.String())
	}
	for range 2 {
		fact := ended
		observeFrozenWrite(&fact, operation, nil, services)
		if fact.FrozenWrite == nil || *fact.FrozenWrite != *block {
			t.Fatalf("original write proof did not survive rereading: %+v", fact)
		}
	}
}

func TestStreamToolSubjectsExcludeOtherMessagesAndSessions(t *testing.T) {
	frames := []any{
		map[string]any{"type": "assistant", "session_id": "other", "parent_tool_use_id": "child", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "child", "name": "Bash", "input": map[string]any{"command": "private child"}}}}},
		map[string]any{"type": "assistant", "session_id": "original", "message": map[string]any{"content": []any{map[string]any{"type": "thinking", "thinking": "private reasoning"}, map[string]any{"type": "tool_use", "id": "first", "name": "Bash", "input": map[string]any{"command": "same input"}}, map[string]any{"type": "tool_use", "id": "second", "name": "Bash", "input": map[string]any{"command": "same input"}}}}},
		map[string]any{"type": "user", "session_id": "original", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "private user text"}, map[string]any{"type": "tool_result", "tool_use_id": "first", "is_error": true, "content": "original failure"}}}},
	}
	source := nativeCallSourceFixture(t, "claude", "original", map[string]any{"sessionId": "original"}, frames)
	implementation, _ := nativeImplementationFor("claude")
	calls, err := implementation.toolCalls(source.Directory, "original")
	if err != nil || len(calls) != 2 || calls[0].CallID != "first" || calls[1].CallID != "second" || len(calls[1].Output) != 0 || !strings.Contains(string(calls[0].Output), "original failure") {
		t.Fatal("same-value IDs, missing result or original error changed", calls, err)
	}
	for _, call := range calls {
		if strings.Contains(string(call.Output), "private") {
			t.Fatal("non-tool message was published", call)
		}
	}
	frames = append(frames, map[string]any{"type": "user", "session_id": "other", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "second", "content": "wrong session"}}}})
	wrong := nativeCallSourceFixture(t, "claude", "original", map[string]any{"sessionId": "original"}, frames)
	if _, err := implementation.toolCalls(wrong.Directory, "original"); err == nil {
		t.Fatal("another root session supplied the tool result")
	}
}

func TestCodexNativeCallsKeepOriginalAcknowledgedItemIdentities(t *testing.T) {
	event := func(thread, turn, id, output string) any {
		return map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"type": "commandExecution", "id": id, "command": "label original", "aggregatedOutput": output, "exitCode": 0}}}
	}
	configuration := map[string]any{"thread": map[string]any{"id": "original"}}
	ack := map[string]any{"id": "selected", "status": "inProgress"}
	input := map[string]any{"threadId": "original"}
	frames := []any{map[string]any{"id": 2, "result": configuration}, map[string]any{"request": map[string]any{"id": 3, "method": "turn/start", "params": input}}, map[string]any{"id": 3, "result": map[string]any{"turn": ack}},
		event("other", "selected", "wrong-thread", "private thread"), event("original", "other", "wrong-turn", "private turn"), event("original", "selected", "first", "same output"), event("original", "selected", "first", "same output"), event("original", "selected", "second", "same output")}
	binding := map[string]any{"threadId": "original", "turnId": "selected", "configuration": configuration, "turn_ack": ack, "turn_request": input}
	source := nativeCallSourceFixture(t, "codex", "original", binding, frames)
	implementation, _ := nativeImplementationFor("codex")
	calls, err := implementation.toolCalls(source.Directory, "original")
	if err != nil || len(calls) != 2 || calls[0].ItemID != "first" || calls[1].ItemID != "second" || calls[0].CallID != "" {
		t.Fatal("canonical item identities changed or outer call identity invented", calls, err)
	}
	conflict := nativeCallSourceFixture(t, "codex", "original", binding, append(frames, event("original", "selected", "first", "different output")))
	if _, err := implementation.toolCalls(conflict.Directory, "original"); err == nil {
		t.Fatal("conflicting original completion was silently replaced")
	}
}

func TestCursorToolUpdatesRetainOriginalArgumentsAndPrivateIdentity(t *testing.T) {
	const identity = "88888888-8888-4888-8888-888888888888"
	frames := []any{}
	event := func(id, kind, subtype string, branch any) {
		frames = append(frames, map[string]any{"type": "tool_call", "session_id": identity, "call_id": id, "subtype": subtype, "tool_call": map[string]any{"toolCallId": id, kind: branch}})
	}
	event("private", "mcpToolCall", "started", map[string]any{"args": map[string]any{"serverIdentifier": "plugin-owned-gatetasks", "toolName": "workspace", "args": map[string]any{"action": "context"}}})
	event("private", "mcpToolCall", "completed", map[string]any{"result": map[string]any{"success": map[string]any{"content": "private context"}}})
	event("public", "shellToolCall", "started", map[string]any{"args": map[string]any{"command": "label Cursor"}})
	event("public", "shellToolCall", "completed", map[string]any{"result": map[string]any{"success": map[string]any{"output": "CURSOR original output", "exitCode": 0}}})
	source := nativeCallSourceFixture(t, "cursor", identity, map[string]any{"sessionId": identity, "pluginRoot": filepath.Join(t.TempDir(), "owned")}, frames)
	implementation, _ := nativeImplementationFor("cursor")
	calls, err := implementation.toolCalls(source.Directory, identity)
	if err != nil || len(calls) != 2 || calls[0].Namespace != "formal-gates" || calls[0].Name != "workspace" || calls[0].Arguments != `{"action":"context"}` || calls[1].Arguments != `{"command":"label Cursor"}` {
		t.Fatal("partial original update replaced the call identity or input", calls, err)
	}
	if _, err := workerSourceRecords(source, "nativeCalls", 1, false); err == nil {
		t.Fatal("partial completion exposed the original private context call")
	}
	if !strings.Contains(string(calls[1].Output), "CURSOR original output") {
		t.Fatal("original public completion was lost", calls[1])
	}
	tool := jsondoc.Object(jsondoc.Get(frames[0], "tool_call"))
	tool["toolCallId"] = "other-original-call"
	wrong := nativeCallSourceFixture(t, "cursor", identity, map[string]any{"sessionId": identity, "pluginRoot": filepath.Join(t.TempDir(), "owned")}, frames)
	if _, err := implementation.toolCalls(wrong.Directory, identity); err == nil {
		t.Fatal("outer and original inner tool identities were joined despite mismatch")
	}
}

func TestCursorToolNamespacesRemainBoundToParallelJobs(t *testing.T) {
	servers := []string{"plugin-north-gatetasks", "plugin-south-gatetasks"}
	for i, root := range []string{"north", "south"} {
		t.Run(root, func(t *testing.T) {
			t.Parallel()
			identity := root + "-session"
			frames := []any{}
			for j, server := range servers {
				id := root + "-" + server
				frames = append(frames, map[string]any{
					"type": "tool_call", "session_id": identity, "call_id": id, "subtype": "completed",
					"tool_call": map[string]any{
						"toolCallId": id,
						"mcpToolCall": map[string]any{
							"args": map[string]any{
								"serverIdentifier": server, "toolName": nativeWorkspaceTool,
								"args": map[string]any{"action": "context", "entry": j + 1},
							},
							"result": root + " result from " + server,
						},
					},
				})
			}
			source := nativeCallSourceFixture(t, "cursor", identity, map[string]any{"sessionId": identity, "pluginRoot": filepath.Join(t.TempDir(), root)}, frames)
			for range 2 {
				calls, err := registeredNativeImplementation(t, "cursor").toolCalls(source.Directory, identity)
				if err != nil || len(calls) != len(servers) {
					t.Fatal("parallel native calls changed", calls, err)
				}
				for j, call := range calls {
					wantNamespace := servers[j]
					if i == j {
						wantNamespace = "formal-gates"
					}
					if call.Namespace != wantNamespace || call.Name != nativeWorkspaceTool || call.CallID != root+"-"+servers[j] || call.Arguments != fmt.Sprintf(`{"action":"context","entry":%d}`, j+1) || !strings.Contains(string(call.Output), root+" result from "+servers[j]) {
						t.Fatal("parallel plugin identity or original values crossed", call)
					}
				}
			}
			if _, err := registeredNativeImplementation(t, "cursor").toolCalls(source.Directory, "another-session"); err == nil {
				t.Fatal("another session read the original native calls")
			}
		})
	}
}

func TestZcodeNativeCallsKeepOriginalInputAndTurnBoundaries(t *testing.T) {
	body := readBytes(t, "testdata/zcode-tool-events.jsonl")
	directory := t.TempDir()
	identity := "sess_262a42f1-6ac1-4348-831f-bcf2880bf2c7"
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": identity, "inputId": "formal-gates-zcode"}); err != nil {
		t.Fatal(err)
	}
	for _, payload := range []any{
		map[string]any{"kind": "result", "toolCallId": "unknown", "result": map[string]any{"content": "unrelated result"}},
		map[string]any{"kind": "tool_call", "toolCallId": "wrong-turn", "toolName": "Bash", "input": map[string]any{"command": "private turn"}},
	} {
		turn, kind := "turn_bb71fa82-8754-4195-ac51-bb728aaeaaf4", "tool.updated"
		if jsondoc.Get(payload, "toolCallId") == "wrong-turn" {
			turn, kind = "other", "model.streaming"
		}
		line, _ := json.Marshal(map[string]any{"method": "session/event", "params": map[string]any{"sessionId": identity, "turnId": turn, "seq": 80 + len(body), "type": kind, "payload": payload}})
		body = append(append(body, line...), '\n')
	}
	var input []byte
	for _, frame := range zcodeInputFrames(identity, "formal-gates-zcode") {
		input = append(append(input, mustJSON(t, frame)...), '\n')
	}
	body = append(input, body...)
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), body, 0600); err != nil {
		t.Fatal(err)
	}
	implementation, _ := nativeImplementationFor("zcode")
	calls, err := implementation.toolCalls(directory, identity)
	if err != nil || len(calls) != 2 || strings.Contains(string(calls[0].Output), "unrelated result") || strings.Contains(string(calls[0].Output), "private turn") {
		t.Fatal("unbound tool event was attributed to an original call", calls, err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), map[string]any{"sessionId": identity, "inputId": "other-input"}); err != nil {
		t.Fatal(err)
	}
	if calls, err := implementation.toolCalls(directory, identity); err == nil || len(calls) != 0 {
		t.Fatal("a different input borrowed the saved turn", calls, err)
	}
}
