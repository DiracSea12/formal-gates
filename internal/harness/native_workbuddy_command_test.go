package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

const workbuddyCommandTestSession = "9dafe8d8-cc63-4ec9-b39c-15926b4ea315"
const workbuddyCommandTestMessage = "01a1f592-2f14-779d-b8a9-7699887ae233"

func workbuddyCommandTestRequest(t *testing.T, directory, workspace, nativeCWD string, edits bool) map[string]any {
	t.Helper()
	path := filepath.Join(directory, "native-request.json")
	value, err := readJSONFile(path)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	request["provider"], request["prompt"] = "workbuddy", "Original development task"
	jsondoc.Object(request["engine"])["execution"] = map[string]any{"executionId": "original-job"}
	signTestHandoff(request, map[string]any{"provider": "deepseek-harness", "parent": "original-controller", "editChecks": edits})
	if err := writeAtomicJSON(path, request); err != nil {
		t.Fatal(err)
	}
	source := map[string]any{"sessionId": workbuddyCommandTestSession, "nativeWorkspace": nativeCWD, "workspace": workspace}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		t.Fatal(err)
	}
	return request
}

func writeWorkbuddyCommandEvents(t *testing.T, directory string, frames ...any) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(directory, "native-events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, frame := range frames {
		if err := json.NewEncoder(file).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
}

func startWorkbuddyCommandTurn(t *testing.T, directory, nativeCWD string, request map[string]any, turn string) {
	t.Helper()
	writeWorkbuddyCommandEvents(t, directory,
		map[string]any{"request": workbuddyInputFrame(request["prompt"].(string), workbuddyCommandTestSession, turn)},
		map[string]any{"type": "system", "subtype": "init", "session_id": workbuddyCommandTestSession, "cwd": nativeCWD,
			"mcp_servers": []any{map[string]any{"name": "gatetasks", "status": "connected"}},
			"tools":       []string{"Bash", "PowerShell", "mcp__gatetasks__" + nativeWorkspaceTool, "mcp__gatetasks__" + nativeSemanticTool, "mcp__gatetasks__" + nativeCommandTool}},
		map[string]any{"type": "system", "subtype": "status", "session_id": workbuddyCommandTestSession, "_requestId": turn})
}

func workbuddyCommandTestHook(cwd, id, call, tool string, input map[string]any) map[string]any {
	return map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": "hook_callback", "callback_id": workbuddyCommandCallback,
		"tool_use_id": call, "input": map[string]any{"hook_event_name": "PreToolUse", "session_id": workbuddyCommandTestSession, "tool_use_id": call,
			"tool_name": "mcp__gatetasks__" + tool, "cwd": cwd, "tool_input": input}}}
}

func workbuddyCommandTestUse(turn, call, tool string, input map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "session_id": workbuddyCommandTestSession, "_requestId": turn, "_messageId": workbuddyCommandTestMessage,
		"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": call, "name": taskToolPrefix + tool, "input": input}}}}
}

func workbuddyCommandTestMeta(turn string) map[string]any {
	return map[string]any{"workbuddy.ai/conversationId": workbuddyCommandTestSession, "workbuddy.ai/requestId": turn, "workbuddy.ai/messageId": workbuddyCommandTestMessage}
}

func TestWorkBuddyDelegatesOnlyOriginalNativeCommands(t *testing.T) {
	const command, first, second = "echo original", "call_first", "call_second"
	job, workspace := nativeToolFixtureFor(t, definition.HandlerDevelopmentBatch)
	nativeCWD := t.TempDir()
	request := workbuddyCommandTestRequest(t, job, workspace, nativeCWD, false)
	declaration, _, err := loadNativeWorkspaceTools(job, ExecutionServices{}, true)
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := declaration.projectedSchemas(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range schemas {
		if bytes.Contains(mustJSON(t, tool), []byte(workbuddyHookRequestField)) != (jsondoc.Get(tool, "name") == nativeCommandTool) {
			t.Fatal("transport field escaped its issued command schema", jsondoc.Get(tool, "name"))
		}
	}
	turn := workbuddyTurnInputID(request, "", workbuddyResultClock(workbuddyCommandTestMessage))
	startWorkbuddyCommandTurn(t, job, nativeCWD, request, turn)
	input := map[string]any{"command": command}
	firstHook := workbuddyCommandTestHook(nativeCWD, "first-hook", first, nativeCommandTool, input)
	writeWorkbuddyCommandEvents(t, job, firstHook)
	metadata := workbuddyCommandTestMeta(turn)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	firstInput := mustJSON(t, map[string]any{"command": command, workbuddyHookRequestField: "first-hook"})
	if _, _, _, err := workbuddyCommandToolCall(ctx, job, nativeCommandTool, mustJSON(t, metadata), firstInput); !errors.Is(err, context.Canceled) {
		t.Fatal("the SDK hook emitted before the assistant did not wait on the original MCP call", err)
	}
	journal, err := readWorkbuddyTurnJournal(job, request, true)
	if err != nil {
		t.Fatal(err)
	}
	var hookReply bytes.Buffer
	client := &nativeClient{stdin: immediateReplyWriter{write: hookReply.Write}}
	live := workbuddyLiveTurns{journal: journal}
	if err := live.receive(client, firstHook); err != nil {
		t.Fatal(err)
	}
	parsed, err := jsondoc.Decode(hookReply.Bytes())
	output := jsondoc.Get(jsondoc.Get(jsondoc.Get(parsed, "response"), "response"), "hookSpecificOutput")
	if err != nil || jsondoc.Get(jsondoc.Get(parsed, "response"), "request_id") != "first-hook" || jsondoc.Get(output, "hookEventName") != "PreToolUse" ||
		!reflect.DeepEqual(jsondoc.Get(output, "updatedInput"), map[string]any{"command": command, workbuddyHookRequestField: "first-hook"}) || jsondoc.Get(output, "permissionDecision") != nil {
		t.Fatal("hook changed the original permission or command", hookReply.String(), err)
	}
	writeWorkbuddyCommandEvents(t, job,
		workbuddyCommandTestUse(turn, first, nativeCommandTool, input), workbuddyCommandTestUse(turn, second, nativeCommandTool, input),
		workbuddyCommandTestHook(nativeCWD, "repeated-hook", first, nativeCommandTool, input), workbuddyCommandTestHook(nativeCWD, "second-hook", second, nativeCommandTool, input),
		workbuddyCommandTestHook(t.TempDir(), "wrong-directory", second, nativeCommandTool, input))
	var callIDs []string
	services := ExecutionServices{AdmitWorkspace: func(directory string, payload map[string]any) (worker.WorkspaceAccess, error) {
		if directory != job || payload["workspace"] != workspace {
			return worker.WorkspaceAccess{}, errors.New("original workspace changed")
		}
		access, err := nativeToolAdmission(directory, payload)
		access.NativeCommand = func(call, shell string) (func() (json.RawMessage, error), error) {
			if shell != command {
				return nil, errors.New("original command changed")
			}
			callIDs = append(callIDs, call)
			return func() (json.RawMessage, error) { return json.Marshal(map[string]string{"originalCall": call}) }, nil
		}
		return access, err
	}}
	for _, entry := range []struct{ hook, call string }{{"first-hook", first}, {"repeated-hook", first}, {"second-hook", second}, {"", ""}, {"wrong-directory", ""}} {
		params := map[string]any{"command": command}
		if entry.hook != "" {
			params[workbuddyHookRequestField] = entry.hook
		}
		reply := callManagedNativeMCP(t, job, nativeCommandTool, params, metadata, services)
		if entry.call != "" && !strings.Contains(reply, entry.call) || entry.call == "" && !strings.Contains(reply, `"isError":true`) {
			t.Fatal("original MCP call used a different command identity", entry, reply)
		}
	}
	if !reflect.DeepEqual(callIDs, []string{first, first, second}) {
		t.Fatal("multiple SDK callbacks or same-name calls changed their original business identities", callIDs)
	}
	wrong := workbuddyCommandTestMeta(turn)
	wrong["workbuddy.ai/messageId"] = "another-message"
	if _, _, _, err := workbuddyCommandToolCall(t.Context(), job, nativeCommandTool, mustJSON(t, wrong), firstInput); err == nil {
		t.Fatal("another assistant message borrowed the original call")
	}
	changedArgs := mustJSON(t, map[string]any{"command": "changed", workbuddyHookRequestField: "first-hook"})
	if _, _, _, err := workbuddyCommandToolCall(t.Context(), job, nativeCommandTool, mustJSON(t, metadata), changedArgs); err == nil {
		t.Fatal("different arguments borrowed the original call")
	}
	const result = "01a1f592-2f61-7167-8196-92b1f8979dee"
	writeWorkbuddyCommandEvents(t, job, map[string]any{"type": "result", "is_error": false, "uuid": result, "session_id": workbuddyCommandTestSession,
		"_requestId": turn, "_meta": map[string]any{"codebuddy.ai/requestId": turn}})
	next := workbuddyTurnInputID(request, turn, workbuddyResultClock(result))
	startWorkbuddyCommandTurn(t, job, nativeCWD, request, next)
	if _, _, _, err := workbuddyCommandToolCall(t.Context(), job, nativeCommandTool, mustJSON(t, workbuddyCommandTestMeta(next)), firstInput); err == nil {
		t.Fatal("a prior native turn's command receipt reached the current turn")
	}
}

func TestWorkBuddyDelegatedEditCheckUsesOriginalWorkspaceCall(t *testing.T) {
	const call = "call_edit"
	tools, workspace := nativeEditCheckFixture(t)
	job, nativeCWD := tools.directory, t.TempDir()
	request := workbuddyCommandTestRequest(t, job, workspace, nativeCWD, true)
	declaration, _, err := loadNativeWorkspaceTools(job, ExecutionServices{}, true)
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := declaration.projectedSchemas(nil)
	if err != nil || jsondoc.Get(jsondoc.Get(jsondoc.Get(schemas[0], "inputSchema"), "properties"), workbuddyHookRequestField) == nil {
		t.Fatal("typed workspace schema cannot carry its original SDK callback", err)
	}
	turn := workbuddyTurnInputID(request, "", workbuddyResultClock(workbuddyCommandTestMessage))
	startWorkbuddyCommandTurn(t, job, nativeCWD, request, turn)
	input := map[string]any{"action": "create", "name": "created.txt", "content": "Original edit"}
	writeWorkbuddyCommandEvents(t, job, workbuddyCommandTestUse(turn, call, nativeWorkspaceTool, input), workbuddyCommandTestHook(nativeCWD, "edit-hook", call, nativeWorkspaceTool, input))
	input[workbuddyHookRequestField] = "edit-hook"
	const withheld = "original check source receipt unavailable"
	var checkID string
	var originalCheck workflow.NativeEditCheck
	checkCalls := 0
	services := ExecutionServices{AdmitWorkspace: func(directory string, payload map[string]any) (worker.WorkspaceAccess, error) {
		access, err := nativeToolAdmission(directory, payload)
		access.NativeEditCheck = func(id string, check workflow.NativeEditCheck) (func() (json.RawMessage, error), error) {
			if check.Edit != 1 || check.Check != 1 || len(check.Argv) == 0 || check.SourceDigest == "" || check.RequestDigest == "" ||
				!vcs.SamePath(check.Environment["FORMAL_GATES_WORKSPACE"], workspace) {
				return nil, errors.New("altered original check parameters")
			}
			checkID = id
			checkCalls++
			if checkCalls == 1 {
				originalCheck = check
				return nil, errors.New(withheld)
			}
			if !reflect.DeepEqual(originalCheck, check) || id != call+":edit:1:1" {
				return nil, errors.New("typed relay changed its original request on recovery")
			}
			return func() (json.RawMessage, error) {
				directory := workflow.NativeEditCheckDirectory(job, check.Edit, check.Check)
				streams := map[string]any{}
				for _, name := range []string{"stdout.log", "stderr.log"} {
					path := filepath.Join(directory, name)
					if err := os.WriteFile(path, nil, 0600); err != nil {
						return nil, err
					}
					proof, err := fileProofOf(path)
					if err != nil {
						return nil, err
					}
					streams[name] = proof
				}
				return json.Marshal(map[string]any{"exit_code": 127, "error": "original permission denied", "dispatched": false,
					"request_digest": check.RequestDigest, "source_digest": check.SourceDigest, "environment_digest": "source-host-environment", "streams": streams})
			}, nil
		}
		return access, err
	}}
	if reply := callManagedNativeMCP(t, job, nativeWorkspaceTool, input, workbuddyCommandTestMeta(turn), services); !strings.Contains(reply, withheld) || checkID != call+":edit:1:1" {
		t.Fatal("original edit did not use the shared typed relay", reply, checkID)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "created.txt")); err != nil || string(body) != "Original edit" {
		t.Fatal("original edit not applied", string(body), err)
	}
	var fact nativeToolFact
	if err := json.Unmarshal([]byte(readTestFile(t, tools.evidence)), &fact); err != nil || fact.CallID != call || strings.Contains(string(fact.Content), workbuddyHookRequestField) {
		t.Fatal("edit recovery fact changed its original ID or input", fact, err)
	}
	list := map[string]any{"action": "list"}
	writeWorkbuddyCommandEvents(t, job, workbuddyCommandTestUse(turn, "call_list", nativeWorkspaceTool, list), workbuddyCommandTestHook(nativeCWD, "list-hook", "call_list", nativeWorkspaceTool, list))
	list[workbuddyHookRequestField] = "list-hook"
	if reply := callManagedNativeMCP(t, job, nativeWorkspaceTool, list, workbuddyCommandTestMeta(turn), services); !strings.Contains(reply, `"isError":false`) || checkCalls != 2 {
		t.Fatal("next workspace call did not consume the original typed check result", reply, checkCalls)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "check-count")); !os.IsNotExist(err) {
		t.Fatal("target runner executed the typed check locally", err)
	}
}

func TestWorkBuddyDelegatedCommandKeepsOriginalPermission(t *testing.T) {
	const requestID, call = "perm-original", "call-original"
	input := map[string]any{"command": "echo original", workbuddyHookRequestField: "original-hook"}
	for _, action := range []string{"allow", "deny", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "workbuddy")
			f.client.hooks = workbuddyStreamHooks(nil)
			material := filepath.Join(f.job, "material.json")
			if err := writeAtomicJSON(material, worker.Material{Input: workflow.WorkerInput{Handler: definition.HandlerDevelopmentBatch,
				Pending: workflow.PendingAction{ActionID: "issued-action"}}}); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"provider": "workbuddy", "workspace": f.job, "read_only": false, "nativeCommands": true,
				"engine": map[string]any{"workerMaterial": map[string]any{"actionId": "issued-action", "path": material}}}
			signTestHandoff(request, map[string]any{"provider": "codex", "parent": "original-controller"})
			if err := writeAtomicJSON(filepath.Join(f.job, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			frame := map[string]any{"type": "control_request", "request_id": requestID, "request": map[string]any{"subtype": "can_use_tool", "tool_name": taskToolPrefix + nativeCommandTool, "tool_use_id": call, "input": input}}
			if err := workbuddyHoldInteraction(f.client, frame); err != nil {
				t.Fatal(err)
			}
			pending, err := readNativePendings(f.job)
			if err != nil || len(pending) != 1 || jsondoc.Get(pending[0], "tool_use_id") != call ||
				!reflect.DeepEqual(jsondoc.Get(pending[0], "input"), input) || f.client.deliverOneAnswer() || f.sent.Len() != 0 {
				t.Fatal("original permission was changed or granted by the hook", pending, err)
			}
			if action == "cancel" {
				cancel := map[string]any{"type": "control_notification", "channel": "permission", "data": map[string]any{"requestId": requestID, "toolCallId": call}}
				if err := workbuddyHoldInteraction(f.client, cancel); err != nil {
					t.Fatal(err)
				}
				pending, err := readNativePendings(f.job)
				if err != nil || len(pending) != 1 || jsondoc.Get(pending[0], "status") != "invalidated" || f.sent.Len() != 0 {
					t.Fatal("native withdrawal changed the issued request", pending, err)
				}
				return
			}
			choice := 1
			if action == "deny" {
				choice = 2
			}
			path, candidate := f.prepare(1, choice, 1)
			f.submit(path, candidate)
			if !f.client.deliverOneAnswer() || f.client.deliverOneAnswer() {
				t.Fatal("native response was not delivered exactly once")
			}
			response, err := jsondoc.Decode(f.sent.Bytes())
			message := jsondoc.Get(response, "response")
			if err != nil || jsondoc.Get(message, "request_id") != requestID || jsondoc.Get(jsondoc.Get(message, "response"), "allowed") != (action == "allow") ||
				jsondoc.Get(jsondoc.Get(message, "response"), "updatedInput") != nil {
				t.Fatal("native permission reply was changed", f.sent.String(), err)
			}
		})
	}
}
