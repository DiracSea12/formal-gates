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

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

func nativeCallSourceFixture(t *testing.T, provider, identity string, binding map[string]any, frames []any) workflow.WorkerSourceRef {
	t.Helper()
	directory, workspace := t.TempDir(), t.TempDir()
	ref := sourceExecutionFixture(directory)
	request := map[string]any{"provider": provider, "workspace": workspace, "read_only": true, "binding": map[string]any{"provider": provider, "files": map[string]any{}}, "engine": map[string]any{"execution": ref}}
	ack := map[string]any{"sessionId": identity}
	switch provider {
	case "claude", "workbuddy", "cursor":
		ack = map[string]any{"type": "system", "subtype": "init", "session_id": identity}
	case "codex":
		ack = map[string]any{"thread": map[string]any{"id": identity, "ephemeral": false}, "cwd": workspace, "sandbox": map[string]any{"type": "readOnly"}, "approvalPolicy": "never", "approvalsReviewer": "user", "model": "fixture-model"}
		if binding["configuration"] == nil {
			const prompt = "Read the original task evidence"
			request["prompt"] = prompt
			turn := map[string]any{"threadId": identity, "input": []any{map[string]any{"type": "text", "text": prompt}}}
			binding["configuration"], binding["turn_request"] = ack, turn
			frames = append([]any{
				map[string]any{"id": 2, "result": ack},
				map[string]any{"request": map[string]any{"id": 3, "method": "turn/start", "params": turn}},
				map[string]any{"id": 3, "result": map[string]any{"turn": binding["turn_ack"]}},
			}, frames...)
		}
	case "zcode":
		ack = map[string]any{"session": map[string]any{"sessionId": identity}, "protocol": map[string]any{"name": "ZCode Protocol", "version": 1}}
		frames = append(zcodeInputFrames(identity, binding["inputId"]), frames...)
	}
	for name, value := range map[string]any{
		"native-request.json": request,
		"identity.json":       map[string]any{"identity": identity, "workspace": workspace, "acknowledgement": ack},
		"native-source.json":  binding,
		"answer.json":         map[string]any{"summary": "private semantic result"},
	} {
		if err := writeAtomicJSON(filepath.Join(directory, name), value); err != nil {
			t.Fatal(err)
		}
	}
	var lines bytes.Buffer
	for _, frame := range frames {
		if err := json.NewEncoder(&lines).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), lines.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	facts, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil {
		t.Fatal(err)
	}
	files, err := nativeEvidenceFiles(directory, facts)
	if err != nil {
		t.Fatal(err)
	}
	proofs := map[string]any{}
	for _, file := range files {
		proofs[file], err = fileProofOf(filepath.Join(directory, file))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writeAtomicJSON(filepath.Join(directory, "source.json"), map[string]any{"provider": provider, "identity": identity, "files": proofs}); err != nil {
		t.Fatal(err)
	}
	return sourceRefFixture(t, directory, ref, workflow.NativeHandle{Provider: provider, Payload: json.RawMessage(`{}`)})
}

func TestRunnerNativeCallsShareQualifiedContextReads(t *testing.T) {
	for _, provider := range []string{"dsh", "devin", "claude", "workbuddy", "cursor", "codex", "zcode"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			identity := provider + "-original-session"
			if provider == "cursor" {
				identity = "88888888-8888-4888-8888-888888888888"
			}
			private := "private context for " + provider
			output := "actual distinct output for " + provider
			binding := map[string]any{"sessionId": identity}
			var frames []any
			switch provider {
			case "dsh", "devin":
				update := func(id, name string, input any, kind string, content any) {
					value := map[string]any{"sessionUpdate": kind, "toolCallId": id, "title": name, "name": name, "_meta": map[string]any{"unknown": "private metadata"}}
					if input != nil {
						value["rawInput"] = input
					}
					if content != nil {
						value["content"] = []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": content}}}
						value["status"] = "failed"
					}
					frames = append(frames, map[string]any{"method": "session/update", "params": map[string]any{"sessionId": identity, "update": value}})
				}
				// DSH registers the task tools natively under their bare names.
				task := map[string]string{"dsh": "workspace", "devin": "mcp__gatetasks__workspace"}[provider]
				update("private", task, map[string]any{"action": "context"}, "tool_call", nil)
				update("private", task, nil, "tool_call_update", private)
				update("public", "execute", map[string]any{"command": "label " + provider}, "tool_call", nil)
				update("public", "execute", nil, "tool_call_update", "earlier output")
				update("public", "execute", nil, "tool_call_update", output)
			case "claude", "workbuddy":
				for _, call := range []struct{ id, name, action, result string }{{"private", "mcp__gatetasks__workspace", "context", private}, {"public", "Bash", "label " + provider, output}} {
					frames = append(frames, map[string]any{"type": "assistant", "session_id": identity, "parent_tool_use_id": nil, "message": map[string]any{"content": []any{map[string]any{"type": "thinking", "thinking": "private metadata"}, map[string]any{"type": "tool_use", "id": call.id, "name": call.name, "input": map[string]any{"action": call.action, "command": call.action}}}}})
					frames = append(frames, map[string]any{"type": "user", "session_id": identity, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": call.id, "content": call.result, "is_error": true}}}})
				}
			case "codex":
				binding = map[string]any{"threadId": identity, "turnId": "original-turn", "turn_ack": map[string]any{"id": "original-turn", "status": "inProgress"}}
				for _, item := range []any{
					map[string]any{"type": "mcpToolCall", "id": "private", "server": "formal-gates", "tool": "workspace", "arguments": map[string]any{"action": "context"}, "result": map[string]any{"content": private}},
					map[string]any{"type": "commandExecution", "id": "public", "command": "label " + provider, "aggregatedOutput": output, "exitCode": 2, "status": "failed", "_meta": map[string]any{"unknown": "private metadata"}},
				} {
					frames = append(frames, map[string]any{"method": "item/completed", "params": map[string]any{"threadId": identity, "turnId": "original-turn", "item": item}})
				}
			case "cursor":
				binding["pluginRoot"] = filepath.Join(t.TempDir(), "owned-plugin")
				for _, call := range []struct {
					id, kind     string
					args, result any
				}{
					{"private", "mcpToolCall", map[string]any{"serverIdentifier": "plugin-owned-plugin-gatetasks", "toolName": "workspace", "args": map[string]any{"action": "context"}}, private},
					{"public", "shellToolCall", map[string]any{"command": "label " + provider}, map[string]any{"error": map[string]any{"errorMessage": output}}},
				} {
					frames = append(frames, map[string]any{"type": "tool_call", "session_id": identity, "call_id": call.id, "subtype": "completed", "tool_call": map[string]any{"toolCallId": call.id, "hookAdditionalContexts": []any{"private metadata"}, call.kind: map[string]any{"args": call.args, "result": call.result}}})
				}
			case "zcode":
				binding["inputId"] = "original-input"
				event := func(kind string, payload any) {
					frames = append(frames, map[string]any{"method": "session/event", "params": map[string]any{"sessionId": identity, "turnId": "original-turn", "seq": len(frames), "eventId": fmt.Sprint(len(frames)), "type": kind, "payload": payload}})
				}
				event("turn.started", map[string]any{"inputId": "original-input"})
				for _, call := range []struct{ id, name, action, result string }{{"private", "mcp__gatetasks__workspace", "context", private}, {"public", "Bash", "label " + provider, output}} {
					event("model.streaming", map[string]any{"kind": "tool_call", "toolCallId": call.id, "toolName": call.name, "input": map[string]any{"action": call.action, "command": call.action}, "reasoning_delta": "private metadata"})
					event("tool.updated", map[string]any{"kind": "result", "toolCallId": call.id, "result": map[string]any{"success": false, "content": call.result, "truncated": true, "originalBytes": 900, "returnedBytes": 40}})
				}
			}
			source := nativeCallSourceFixture(t, provider, identity, binding, frames)
			before := map[string][]byte{}
			for _, name := range []string{"source.json", "native-request.json", "native-source.json", "native-events.jsonl"} {
				before[name], _ = os.ReadFile(filepath.Join(source.Directory, name))
			}
			for range 2 {
				consumer := sourceContextFixture(t, source)
				index := callWorkspace(t, consumer, `{"action":"context","section":"nativeCalls","entry":1,"to":0}`)
				if joined := strings.Join(index["lines"].([]string), "\n"); !strings.Contains(joined, `"record": 2`) || strings.Contains(joined, `"record": 1`) {
					t.Fatal("filtered original records were lost or renumbered", joined)
				}
				value := callWorkspace(t, consumer, `{"action":"context","section":"nativeCalls","entry":1,"record":2,"to":0}`)
				joined := strings.Join(value["lines"].([]string), "\n")
				if !strings.Contains(joined, output) || !strings.Contains(joined, "label "+provider) || strings.Contains(joined, private) || strings.Contains(joined, "private metadata") {
					t.Fatal("original public call/output or disclosure boundary changed", joined)
				}
				failureField := map[string]string{"dsh": `"status": "failed"`, "devin": `"status": "failed"`, "claude": `"is_error": true`, "workbuddy": `"is_error": true`, "codex": `"exitCode": 2`, "cursor": `"errorMessage"`, "zcode": `"truncated": true`}[provider]
				if !strings.Contains(joined, failureField) {
					t.Fatal("original failed/truncated result was changed", joined)
				}
				if _, err := workerSourceRecords(source, "nativeCalls", 1, false); err == nil {
					t.Fatal("typed private original record was readable")
				}
			}
			for name, original := range before {
				body, _ := os.ReadFile(filepath.Join(source.Directory, name))
				if !bytes.Equal(body, original) {
					t.Fatal("context read rewrote frozen source", name)
				}
			}
			denied := source
			denied.ToolCalls = false
			if _, err := workerSourceRecords(denied, "nativeCalls", 2, false); err == nil {
				t.Fatal("source duty without tool permission read original native calls")
			}
			if err := os.WriteFile(filepath.Join(source.Directory, "native-events.jsonl"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := workerSourceRecords(source, "nativeCalls", 2, false); err == nil {
				t.Fatal("changed original file proof was ignored")
			}
		})
	}
}

func TestOriginalRunnerToolSubjectsPreserveProtocolValues(t *testing.T) {
	for _, fixture := range []struct {
		provider, file, identity string
		count                    int
	}{
		{"workbuddy", "stream-tool-events.jsonl", "4239dc3a-472f-418d-8e6e-f415bdce2767", 2},
		{"devin", "acp-tool-events.jsonl", "maze-particle", 3},
		{"cursor", "cursor-tool-events.jsonl", "8057b263-9ca6-43da-9ac1-bcb9c8ec5942", 2},
		{"zcode", "zcode-tool-events.jsonl", "sess_262a42f1-6ac1-4348-831f-bcf2880bf2c7", 2},
	} {
		t.Run(fixture.provider, func(t *testing.T) {
			directory := t.TempDir()
			binding := map[string]any{"sessionId": fixture.identity}
			if fixture.provider == "zcode" {
				binding["inputId"] = "formal-gates-zcode"
			}
			if fixture.provider == "cursor" {
				// The recorded calls name the server of this plugin directory.
				binding["pluginRoot"] = filepath.Join(directory, "cursor-tools")
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), binding); err != nil {
				t.Fatal(err)
			}
			body := readBytes(t, filepath.Join("testdata", fixture.file))
			var journal bytes.Buffer
			if fixture.provider == "zcode" {
				for _, frame := range zcodeInputFrames(fixture.identity, binding["inputId"]) {
					if err := json.NewEncoder(&journal).Encode(frame); err != nil {
						t.Fatal(err)
					}
				}
			}
			journal.Write(body)
			if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), journal.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			implementation, err := nativeImplementationFor(fixture.provider)
			if err != nil {
				t.Fatal(err)
			}
			calls, err := implementation.toolCalls(directory, fixture.identity)
			if err != nil || len(calls) != fixture.count {
				t.Fatalf("original tool subjects=%+v error=%v", calls, err)
			}
			again, err := implementation.toolCalls(directory, fixture.identity)
			if err != nil || !reflect.DeepEqual(calls, again) {
				t.Fatal("original IDs or values changed on repeated read", err)
			}
			for _, call := range calls {
				if call.CallID == "" || call.Arguments == "" || len(call.Output) == 0 {
					t.Fatal("original call lost its identity, input or result", call)
				}
			}
			if !privatePublicCall(calls[len(calls)-1]) {
				t.Fatal("original private MCP operation was not identified", calls[len(calls)-1])
			}
			if privatePublicCall(calls[0]) {
				t.Fatal("original independent public tool was hidden", calls[0])
			}
			frames := []any{}
			for _, line := range bytes.Split(bytes.TrimSpace(body), []byte{'\n'}) {
				value, err := jsondoc.Decode(line)
				if err != nil {
					t.Fatal(err)
				}
				frames = append(frames, value)
			}
			arguments, err := jsondoc.Decode([]byte(calls[0].Arguments))
			if err != nil {
				t.Fatal(err)
			}
			output, err := jsondoc.Decode(calls[0].Output)
			if err != nil {
				t.Fatal(err)
			}
			var wantInput, wantResult, actualResult any
			switch fixture.provider {
			case "workbuddy":
				wantInput = jsondoc.Get(jsondoc.List(jsondoc.Get(jsondoc.Get(frames[0], "message"), "content"))[0], "input")
				wantResult = jsondoc.List(jsondoc.Get(jsondoc.Get(frames[1], "message"), "content"))[0]
				actualResult = output
			case "devin":
				wantInput = jsondoc.Get(jsondoc.Get(jsondoc.Get(frames[0], "params"), "update"), "rawInput")
				wantResult = jsondoc.Get(jsondoc.Get(jsondoc.Get(frames[3], "params"), "update"), "content")
				updates := jsondoc.List(output)
				if len(updates) != 4 {
					t.Fatal("partial ACP lifecycle updates were overwritten", updates)
				}
				actualResult = jsondoc.Get(jsondoc.Get(updates[3], "update"), "content")
			case "cursor":
				wantInput = jsondoc.Get(jsondoc.Get(jsondoc.Get(frames[0], "tool_call"), "readToolCall"), "args")
				wantResult = jsondoc.Get(jsondoc.Get(jsondoc.Get(frames[1], "tool_call"), "readToolCall"), "result")
				actualResult = jsondoc.Get(jsondoc.Get(jsondoc.Get(jsondoc.List(output)[1], "tool_call"), "readToolCall"), "result")
			case "zcode":
				wantInput = jsondoc.Get(jsondoc.Get(jsondoc.Get(frames[1], "params"), "payload"), "input")
				wantResult = jsondoc.Get(jsondoc.Get(jsondoc.Get(frames[4], "params"), "payload"), "result")
				updates := jsondoc.List(output)
				if len(updates) != 4 || jsondoc.Get(jsondoc.Get(updates[1], "payload"), "inputRef") != "model_stream" {
					t.Fatal("original omitted-input reference or lifecycle changed", updates)
				}
				actualResult = jsondoc.Get(jsondoc.Get(updates[3], "payload"), "result")
			}
			if !hostEvidenceEqual(arguments, wantInput) || !hostEvidenceEqual(actualResult, wantResult) {
				t.Fatal("original input/result values changed", arguments, wantInput, actualResult, wantResult)
			}
		})
	}
}
