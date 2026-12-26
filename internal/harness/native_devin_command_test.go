package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

const devinCommandSession = "original-session"

func issueDevinController(t *testing.T, directory, workspace, provider string, editChecks bool) {
	t.Helper()
	path := filepath.Join(directory, "native-request.json")
	value, err := readJSONFile(path)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	request["provider"] = "devin"
	request["nativeCommands"] = true
	signTestHandoff(request, map[string]any{"provider": provider, "parent": "original-controller", "editChecks": editChecks})
	for file, body := range map[string]any{
		"native-request.json": request,
		"identity.json":       map[string]any{"identity": devinCommandSession, "workspace": workspace},
		"native-source.json":  map[string]any{"sessionId": devinCommandSession, "workspace": workspace},
	} {
		if err := writeAtomicJSON(filepath.Join(directory, file), body); err != nil {
			t.Fatal(err)
		}
	}
}

func devinCommandPrompt(id int, session string) map[string]any {
	return map[string]any{"request": acpEnvelope(map[string]any{"id": id, "method": "session/prompt",
		"params": acpPromptParams(session, "Use the issued workspace")})}
}

func devinMCPToolEvent(session, qualified, call, eventType string, input map[string]any) map[string]any {
	return acpEnvelope(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": session,
		"update": map[string]any{"sessionUpdate": "tool_call", "toolCallId": call, "rawInput": input,
			"_meta": map[string]any{"cognition.ai/toolName": qualified, "cognition.ai/eventType": eventType}}}})
}

func saveDevinCommandJournal(t *testing.T, directory string, events ...any) {
	t.Helper()
	var journal bytes.Buffer
	encoder := json.NewEncoder(&journal)
	for _, event := range events {
		if err := encoder.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), journal.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

func devinControllerHookInput(t *testing.T, directory, tool, call string, arguments map[string]any, services ExecutionServices) map[string]any {
	t.Helper()
	input := devinPermissionInput(tool, arguments)
	input["tool_use_id"] = call
	var out, errout bytes.Buffer
	code := RunCommand([]string{"devin-tool-permission", directory, "127.0.0.1:1"}, bytes.NewReader(mustJSON(t, input)), &out, &errout, services)
	want := map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "updatedInput": map[string]any{devinNativeCallField: call}}}
	if code != 0 || errout.Len() != 0 || !jsondoc.ValuesEqual(decodeTestJSON(t, out.String()), want) {
		t.Fatalf("hook changed the original permission decision or tool identity: %d %s %s", code, &out, &errout)
	}
	updated := jsondoc.Object(jsondoc.Get(jsondoc.Get(decodeTestJSON(t, out.String()), "hookSpecificOutput"), "updatedInput"))
	arguments[devinNativeCallField] = updated[devinNativeCallField]
	return arguments
}

func TestDevinDelegatedCommandUsesOriginalACPToolCalls(t *testing.T) {
	directory, workspace, server := devinPermissionFixture(t, definition.HandlerDevelopmentBatch, false)
	issueDevinController(t, directory, workspace, "codex", false)
	provider, err := host.Lookup(host.Devin)
	if err != nil || !provider.DelegateNativeCommands {
		t.Fatal("Devin did not offer the routed execution capability", err)
	}
	name := "mcp__" + server + "__" + nativeCommandTool
	const command = "echo original"
	var issued []string
	services := ExecutionServices{AdmitWorkspace: func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
		if job != directory || request["workspace"] != workspace || request["provider"] != "devin" {
			t.Errorf("admission changed the original invocation or workspace: %s %+v", job, request)
		}
		access, err := nativeToolAdmission(job, request)
		access.NativeCommand = func(call, shell string) (func() (json.RawMessage, error), error) {
			issued = append(issued, call)
			if shell != command {
				t.Errorf("the original command changed: %q", shell)
			}
			return func() (json.RawMessage, error) {
				return mustJSON(t, map[string]any{"exit_code": 7, "output": call}), nil
			}, nil
		}
		return access, err
	}}
	var frames []any
	frames = append(frames, devinCommandPrompt(3, devinCommandSession), devinMCPToolEvent(devinCommandSession, "", "hook-status", "hook_execution", nil))
	var payloads []map[string]any
	for _, call := range []string{"original-one", "original-two"} {
		args := devinControllerHookInput(t, directory, name, call, map[string]any{"command": command, devinNativeCallField: "model-supplied"}, services)
		payloads = append(payloads, args)
		frames = append(frames, devinMCPToolEvent(devinCommandSession, name, call, "mcp_tool_call", args))
	}
	saveDevinCommandJournal(t, directory, frames...)
	for i, args := range payloads {
		call := args[devinNativeCallField].(string)
		reply := callManagedNativeMCP(t, directory, nativeCommandTool, args, map[string]any{"progressToken": i + 1}, services)
		result := jsondoc.Get(decodeTestJSON(t, reply), "result")
		content := jsondoc.List(jsondoc.Get(result, "content"))
		if jsondoc.Get(result, "isError") != false || len(content) != 1 {
			t.Fatalf("the original command result was not returned to %s: %s", call, reply)
		}
		body := decodeTestJSON(t, jsondoc.Text(jsondoc.Get(content[0], "text")))
		if jsondoc.Get(body, "output") != call || !jsondoc.ValuesEqual(jsondoc.Get(body, "exit_code"), 7) {
			t.Fatalf("the original exit and output were not returned to %s: %s", call, reply)
		}
	}
	if strings.Join(issued, ",") != "original-one,original-two" {
		t.Fatal("identical inputs lost their separate original identities", issued)
	}
	for _, unrelated := range []string{"mcp__other__run_command", "exec", "write"} {
		var out, errout bytes.Buffer
		input := devinPermissionInput(unrelated, map[string]any{"command": command})
		code := RunCommand([]string{"devin-tool-permission", directory, "127.0.0.1:1"}, bytes.NewReader(mustJSON(t, input)), &out, &errout, services)
		if code != 2 || jsondoc.Get(decodeTestJSON(t, out.String()), "decision") != "block" {
			t.Fatalf("the target host could execute outside the issued controller: %d %s", code, &out)
		}
	}
}

func TestDevinDelegatedCommandRejectsOtherOriginalBoundaries(t *testing.T) {
	directory, workspace, server := devinPermissionFixture(t, definition.HandlerDevelopmentBatch, false)
	issueDevinController(t, directory, workspace, "codex", false)
	name := "mcp__" + server + "__" + nativeCommandTool
	const call = "original-call"
	input := map[string]any{"command": "echo original", devinNativeCallField: call}
	matched := devinMCPToolEvent(devinCommandSession, name, call, "mcp_tool_call", input)
	prompt := devinCommandPrompt(3, devinCommandSession)
	for _, test := range []struct {
		name   string
		input  map[string]any
		frames []any
		want   string
	}{
		{"no-id", map[string]any{"command": "echo original"}, []any{prompt, matched}, "requires its original native call"},
		{"wrong-input", map[string]any{"command": "echo altered", devinNativeCallField: call}, []any{prompt, matched}, "differs from its original ACP tool call or input"},
		{"wrong-session", input, []any{prompt, devinMCPToolEvent("different", name, call, "mcp_tool_call", input)}, "differs from its original ACP tool call or input"},
		{"wrong-service", input, []any{prompt, devinMCPToolEvent(devinCommandSession, "mcp__other__run_command", call, "mcp_tool_call", input)}, "differs from its original ACP tool call or input"},
		{"other-tool", input, []any{prompt, devinMCPToolEvent(devinCommandSession, "mcp__"+server+"__workspace", call, "mcp_tool_call", input)}, "differs from its original ACP tool call or input"},
		{"hook-diagnostic", input, []any{prompt, devinMCPToolEvent(devinCommandSession, name, call, "hook_execution", input)}, "differs from its original ACP tool call or input"},
		{"no-prompt", input, []any{matched}, "original session prompt has not been issued"},
		{"other-prompt", input, []any{devinCommandPrompt(3, "different"), matched}, "requires the single original session prompt"},
		{"second-prompt", input, []any{prompt, matched, devinCommandPrompt(4, devinCommandSession)}, "requires the single original session prompt"},
		{"ended-prompt", input, []any{prompt, matched, map[string]any{"id": 3, "result": map[string]any{"stopReason": "end_turn"}}}, "the original prompt is no longer active"},
	} {
		t.Run(test.name, func(t *testing.T) {
			saveDevinCommandJournal(t, directory, test.frames...)
			reply := callManagedNativeMCP(t, directory, nativeCommandTool, test.input, map[string]any{"formal-gates/native-call": call}, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if !strings.Contains(reply, test.want) {
				t.Fatalf("unexpected admission: %s", reply)
			}
		})
	}
}

func TestDevinDelegatedCommandWaitsForItsACPFrame(t *testing.T) {
	directory, workspace, server := devinPermissionFixture(t, definition.HandlerDevelopmentBatch, false)
	issueDevinController(t, directory, workspace, "codex", false)
	name := "mcp__" + server + "__" + nativeCommandTool
	input := map[string]any{"command": "echo unchanged", devinNativeCallField: "original"}
	path := filepath.Join(directory, "native-events.jsonl")
	saveDevinCommandJournal(t, directory, devinCommandPrompt(3, devinCommandSession))
	frame := mustJSON(t, devinMCPToolEvent(devinCommandSession, name, "original", "mcp_tool_call", input))
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(frame[:len(frame)/2]); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		arguments, turn, call, err := devinControllerToolCall(ctx, directory, nativeCommandTool, nil, mustJSON(t, input))
		if err == nil && (string(arguments) != `{"command":"echo unchanged"}` || turn != "3" || call != "original") {
			err = errors.New("late ACP frame did not preserve its exact command and identity")
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("incomplete journal was settled: %v", err)
	case <-time.After(2 * nativeAnswerPollInterval):
	}
	if _, err := file.Write(append(frame[len(frame)/2:], '\n')); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDevinDelegatedEditCheckUsesOriginalWorkspaceTool(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	directory := tools.directory
	issueDevinController(t, directory, workspace, "deepseek-harness", true)
	server, err := nativeToolServer(directory)
	if err != nil {
		t.Fatal(err)
	}
	const call = "original-edit"
	name := "mcp__" + jsondoc.Text(server["name"]) + "__workspace"
	input := devinControllerHookInput(t, directory, name, call, map[string]any{"action": "create", "name": "created.txt", "content": "Original edit"},
		ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	saveDevinCommandJournal(t, directory, devinCommandPrompt(3, devinCommandSession),
		devinMCPToolEvent(devinCommandSession, name, call, "mcp_tool_call", input))
	const withheld = "original controller has not returned an edit check receipt"
	var checkID string
	var observed workflow.NativeEditCheck
	services := ExecutionServices{AdmitWorkspace: func(path string, request map[string]any) (worker.WorkspaceAccess, error) {
		access, err := nativeToolAdmission(path, request)
		access.NativeEditCheck = func(id string, check workflow.NativeEditCheck) (func() (json.RawMessage, error), error) {
			checkID, observed = id, check
			return nil, errors.New(withheld)
		}
		return access, err
	}}
	reply := callManagedNativeMCP(t, directory, nativeWorkspaceTool, input, map[string]any{"progressToken": 1}, services)
	if !strings.Contains(reply, withheld) || checkID != call+":edit:1:1" || observed.SourceDigest == "" || observed.RequestDigest == "" ||
		!vcs.SamePath(observed.Environment["FORMAL_GATES_WORKSPACE"], workspace) {
		t.Fatal("typed edit check lost its original source or proposed check", reply, checkID, observed)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "created.txt")); err != nil || string(body) != "Original edit" {
		t.Fatal("the original workspace edit was not used", string(body), err)
	}
	var fact nativeToolFact
	if err := json.Unmarshal(readTestFileBytes(t, tools.evidence), &fact); err != nil || fact.Kind != "edit" || fact.CallID != call || bytes.Contains(fact.Content, []byte(devinNativeCallField)) {
		t.Fatal("persisted edit evidence lost the original call or contains transport parameters", fact, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "check-count")); !os.IsNotExist(err) {
		t.Fatal("the target runner launched the typed source check", err)
	}
}

func TestDevinDelegatedPromptIsRecordedByNativeExecution(t *testing.T) {
	scenario := newDevinScenario(t, devinSuccessSteps(t), func(request map[string]any) {
		signTestHandoff(request, map[string]any{"provider": "codex", "parent": "original-controller"})
	})
	var errout bytes.Buffer
	code := 0
	_ = captureNativeStdout(t, func() { code = RunNative(scenario.directory, &errout, ExecutionServices{}) })
	if code != 0 {
		t.Fatal("native execution did not finish", code, errout.String())
	}
	echo := devinFrameByID(t, readTestFile(t, scenario.echoPath), 3)
	count := 0
	if err := forEachNativeEvent(scenario.directory, func(value any) error {
		if request := jsondoc.Get(value, "request"); request != nil {
			count++
			if !jsondoc.ValuesEqual(request, echo) {
				t.Errorf("the journal did not retain the exact issued request: %v", request)
			}
		}
		return nil
	}); err != nil || count != 1 {
		t.Fatal("the original prompt was not recorded exactly once", count, err)
	}
}
