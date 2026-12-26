package harness

import (
	"bytes"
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

const cursorCommandTestSession = "9dafe8d8-cc63-4ec9-b39c-15926b4ea315"

func cursorCommandTestSource(t *testing.T, directory, workspace string, editChecks bool) string {
	t.Helper()
	requestPath := filepath.Join(directory, "native-request.json")
	value, err := readJSONFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	request["provider"] = "cursor"
	request["options"] = map[string]any{"force": "true", "trust": "true"}
	signTestHandoff(request, map[string]any{"provider": "deepseek-harness", "parent": "original-controller", "editChecks": editChecks})
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "formal-gates-cursor-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cursorPluginCleanup(root); err != nil {
			t.Error(err)
		}
	})
	source := map[string]any{"sessionId": cursorCommandTestSession, "workspace": workspace, "pluginRoot": root}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		t.Fatal(err)
	}
	return root
}

func cursorCommandTestHook(t *testing.T, directory string, hook cursorToolHook, services ExecutionServices) (map[string]any, error) {
	t.Helper()
	var out, errout bytes.Buffer
	wire := struct {
		cursorToolHook
		Generation string `json:"generation_id"`
	}{cursorToolHook: hook, Generation: hook.Session}
	if code := cursorToolPermission([]string{directory}, bytes.NewReader(mustJSON(t, wire)), &out, &errout, services); code != 0 {
		return nil, errors.New(errout.String())
	}
	value, err := jsondoc.Decode(out.Bytes())
	return jsondoc.Object(value), err
}

func cursorCommandTestBefore(t *testing.T, directory, root, workspace, tool, call string, arguments map[string]any, services ExecutionServices) (cursorToolHook, map[string]any) {
	t.Helper()
	pre := cursorToolHook{Event: "preToolUse", Session: cursorCommandTestSession, Workspaces: []string{workspace}, CallID: call,
		Tool: "MCP:" + tool, Input: arguments}
	output, err := cursorCommandTestHook(t, directory, pre, services)
	if err != nil || output["permission"] != "allow" || jsondoc.Get(output["updated_input"], cursorHookCallField) != call {
		t.Fatalf("original pre tool hook: %v %v", output, err)
	}
	updated := map[string]any{}
	for key, value := range arguments {
		updated[key] = value
	}
	updated[cursorHookCallField] = jsondoc.Get(output["updated_input"], cursorHookCallField)
	before := cursorToolHook{Event: "beforeMCPExecution", Session: pre.Session, Workspaces: pre.Workspaces, CallID: call,
		Tool: tool, Server: cursorPluginQualifier(root) + taskToolServer, Input: string(mustJSON(t, updated))}
	return before, updated
}

func TestCursorDelegatesOnlyCommandsFromItsOriginalToolHooks(t *testing.T) {
	const first, second = "12f4083e-d7f4-400f-8fbb-5c1f2788a7ff", "a324d652-5f3d-4a65-8a2c-fb6fac477ec3"
	const command = "echo original"
	job, workspace := nativeToolFixtureFor(t, definition.HandlerDevelopmentBatch)
	root := cursorCommandTestSource(t, job, workspace, false)
	var calls []string
	services := ExecutionServices{AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		if directory != job || request["workspace"] != workspace {
			return worker.WorkspaceAccess{}, errors.New("original workspace changed")
		}
		access, err := nativeToolAdmission(directory, request)
		access.NativeCommand = func(call, shell string) (func() (json.RawMessage, error), error) {
			if shell != command {
				return nil, errors.New("original command changed")
			}
			calls = append(calls, call)
			return func() (json.RawMessage, error) { return json.Marshal(map[string]string{"hostReceipt": call}) }, nil
		}
		return access, err
	}}
	for _, tool := range []string{"Shell", "Write", "Task", "MCP:other", nativeCommandTool} {
		hook := cursorToolHook{Event: "preToolUse", Tool: tool, Session: cursorCommandTestSession, Workspaces: []string{workspace}, CallID: first}
		if output, err := cursorCommandTestHook(t, job, hook, services); err != nil || output["permission"] != "deny" {
			t.Fatalf("controlled runner allowed %s: %v %v", tool, output, err)
		}
	}
	raw := map[string]any{"command": command, cursorHookCallField: "model supplied"}
	beforeFirst, inputFirst := cursorCommandTestBefore(t, job, root, workspace, nativeCommandTool, first, raw, services)
	beforeSecond, inputSecond := cursorCommandTestBefore(t, job, root, workspace, nativeCommandTool, second, raw, services)
	try := func(input map[string]any, want string) {
		t.Helper()
		reply := callManagedNativeMCP(t, job, nativeCommandTool, input, nil, services)
		if want == "" && !strings.Contains(reply, `"isError":true`) || want != "" && !strings.Contains(reply, want) {
			t.Fatal("unexpected command receipt", want, reply)
		}
	}
	try(inputFirst, "")
	wrongServer := beforeFirst
	wrongServer.Server = "another-server"
	if output, err := cursorCommandTestHook(t, job, wrongServer, services); err != nil || output["permission"] != "deny" {
		t.Fatal("another MCP server was allowed", output, err)
	}
	wrongSession := beforeFirst
	wrongSession.Session = "another-session"
	if _, err := cursorCommandTestHook(t, job, wrongSession, services); err == nil {
		t.Fatal("another native session supplied proof")
	}
	wrongWorkspace := beforeFirst
	wrongWorkspace.Workspaces = []string{t.TempDir()}
	if _, err := cursorCommandTestHook(t, job, wrongWorkspace, services); err == nil {
		t.Fatal("another native workspace supplied proof")
	}
	try(inputFirst, "")
	for _, hook := range []cursorToolHook{beforeSecond, beforeFirst, beforeFirst} {
		if output, err := cursorCommandTestHook(t, job, hook, services); err != nil || output["permission"] != "allow" {
			t.Fatal("original server hook was rejected", output, err)
		}
	}
	if _, turn, call, err := cursorCommandToolCall(t.Context(), job, nativeCommandTool, nil, mustJSON(t, inputFirst)); err != nil || turn != "" || call != first {
		t.Fatal("print hook must prove the original call without assigning a native turn", turn, call, err)
	}
	changed := map[string]any{"command": "echo changed", cursorHookCallField: first}
	changedHook := beforeFirst
	changedHook.Input = string(mustJSON(t, changed))
	if _, err := cursorCommandTestHook(t, job, changedHook, services); err == nil {
		t.Fatal("different arguments replaced existing proof")
	}
	try(changed, "")
	try(inputFirst, first)
	try(inputSecond, second)
	try(inputFirst, first) // A fresh connection presents the same original tool request.
	if !reflect.DeepEqual(calls, []string{first, second, first}) {
		t.Fatal("same-name calls lost or shared their original identities", calls)
	}
	if err := cursorInvocationCleanup(job); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("original invocation did not clean its hook evidence", err)
	}
}

func TestCursorDelegatedEditCheckUsesOriginalWorkspaceHook(t *testing.T) {
	const call, readCall = "c36c102b-7385-4ea8-8803-f8eca7911972", "638f51bb-cf1b-4300-8714-087d382c5def"
	const unavailable = "original host receipt unavailable"
	const refused = "original host permission denied"
	tools, workspace := nativeEditCheckFixture(t)
	job := tools.directory
	root := cursorCommandTestSource(t, job, workspace, true)
	declaration, _, err := loadNativeWorkspaceTools(job, ExecutionServices{}, true)
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := declaration.projectedSchemas(nil)
	if err != nil || jsondoc.Get(jsondoc.Get(jsondoc.Get(schemas[0], "inputSchema"), "properties"), cursorHookCallField) == nil {
		t.Fatal("workspace schema cannot carry its original tool hook identity", err)
	}
	var checkID string
	var originalCheck workflow.NativeEditCheck
	checkCalls := 0
	services := ExecutionServices{AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		access, err := nativeToolAdmission(directory, request)
		access.NativeEditCheck = func(id string, check workflow.NativeEditCheck) (func() (json.RawMessage, error), error) {
			if id != call+":edit:1:1" || check.Edit != 1 || check.Check != 1 || len(check.Argv) == 0 ||
				check.SourceDigest == "" || check.RequestDigest == "" || !vcs.SamePath(check.Environment["FORMAL_GATES_WORKSPACE"], workspace) {
				return nil, errors.New("altered original typed check")
			}
			checkID = id
			checkCalls++
			if checkCalls == 1 {
				originalCheck = check
				return nil, errors.New(unavailable)
			}
			if !reflect.DeepEqual(check, originalCheck) {
				return nil, errors.New("recovery changed its original typed check")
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
				receipt := map[string]any{"exit_code": 127, "error": refused, "dispatched": false,
					"request_digest": check.RequestDigest, "source_digest": check.SourceDigest, "environment_digest": "host-environment", "streams": streams}
				if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"session": "original-controller",
					"turn": "controller-turn", "callId": id, "marker": "original-check-receipt", "result": receipt}); err != nil {
					return nil, err
				}
				return json.Marshal(receipt)
			}, nil
		}
		return access, err
	}}
	before, input := cursorCommandTestBefore(t, job, root, workspace, nativeWorkspaceTool, call,
		map[string]any{"action": "create", "name": "created.txt", "content": "Original edit"}, services)
	if output, err := cursorCommandTestHook(t, job, before, services); err != nil || output["permission"] != "allow" {
		t.Fatal("original workspace hook was rejected", output, err)
	}
	reply := callManagedNativeMCP(t, job, nativeWorkspaceTool, input, nil, services)
	if checkID != call+":edit:1:1" || !strings.Contains(reply, unavailable) {
		t.Fatal("typed check did not await the original host", checkID, reply)
	}
	var fact nativeToolFact
	if err := json.Unmarshal([]byte(readTestFile(t, tools.evidence)), &fact); err != nil || fact.CallID != call ||
		strings.Contains(string(fact.Content), cursorHookCallField) {
		t.Fatal("edit recovery lost the original hook identity or exposed its transport field", fact, err)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "created.txt")); err != nil || string(body) != "Original edit" {
		t.Fatal("signed workspace edit differs", string(body), err)
	}
	beforeRead, read := cursorCommandTestBefore(t, job, root, workspace, nativeWorkspaceTool, readCall,
		map[string]any{"action": "list"}, services)
	if output, err := cursorCommandTestHook(t, job, beforeRead, services); err != nil || output["permission"] != "allow" {
		t.Fatal("follow-up workspace hook was rejected", output, err)
	}
	if reply := callManagedNativeMCP(t, job, nativeWorkspaceTool, read, nil, services); checkCalls != 2 || !strings.Contains(reply, `"isError":false`) {
		t.Fatal("follow-up did not recover the original typed check", checkCalls, reply)
	}
	receipt, err := readJSONFile(filepath.Join(workflow.NativeEditCheckDirectory(job, 1, 1), "exit.json"))
	if err != nil || jsondoc.Get(receipt, "callId") != checkID || jsondoc.Get(jsondoc.Get(receipt, "result"), "error") != refused ||
		jsondoc.Get(jsondoc.Get(receipt, "result"), "dispatched") != false {
		t.Fatal("original typed denial was lost", receipt, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "check-count")); !os.IsNotExist(err) {
		t.Fatal("typed check ran in the Cursor execution process", err)
	}
}
