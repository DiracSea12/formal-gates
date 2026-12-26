package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

func claudeCommandRequest(t *testing.T, directory, handler string, readOnly, delegated bool) (map[string]any, worker.Material) {
	t.Helper()
	material := worker.Material{Input: workflow.WorkerInput{Handler: handler, Pending: workflow.PendingAction{ActionID: "issued-action"}}, ReadOnly: readOnly}
	path := filepath.Join(directory, "material.json")
	if err := writeAtomicJSON(path, material); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "claude", "workspace": directory, "prompt": "Original worker prompt", "read_only": readOnly,
		"engine":         map[string]any{"execution": map[string]any{"executionId": "original-execution"}, "workerMaterial": map[string]any{"actionId": "issued-action", "path": path}},
		"nativeCommands": worker.NativeCommands(handler),
	}
	if delegated {
		signTestHandoff(request, map[string]any{"provider": "codex", "parent": "original-controller"})
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	return request, material
}

func TestClaudeDelegatedCommandPermissionUsesOriginalConnection(t *testing.T) {
	const tool = taskToolPrefix + nativeCommandTool
	input := map[string]any{"command": "echo original"}
	frame := map[string]any{"type": "control_request", "request_id": "original-permission", "request": map[string]any{
		"subtype": "can_use_tool", "tool_name": tool, "tool_use_id": "original-tool", "input": input,
	}}
	for _, check := range []struct {
		name, handler, response string
		readOnly, delegated     bool
	}{
		{"allow", definition.HandlerDevelopmentBatch, "allow", false, true},
		{"deny", definition.HandlerDevelopmentBatch, "deny", false, true},
		{"cancel", definition.HandlerDevelopmentBatch, "cancel", false, true},
		{"no-controller", definition.HandlerDevelopmentBatch, "", false, false},
		{"read-only-preparation", definition.HandlerDevelopmentBatch, "allow", true, true},
		{"review", definition.HandlerReviewWorker, "", false, true},
	} {
		t.Run(check.name, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "claude")
			f.client.hooks = claudeStreamHooks(nil)
			claudeCommandRequest(t, f.job, check.handler, check.readOnly, check.delegated)
			if err := writeAtomicJSON(filepath.Join(f.job, "identity.json"), map[string]any{"identity": "original-session"}); err != nil {
				t.Fatal(err)
			}
			err := claudeHoldPermission(f.client, frame)
			pending, readErr := readNativePendings(f.job)
			if check.response == "" {
				if err == nil || !strings.Contains(err.Error(), "INTERACTION_UNAVAILABLE") || readErr != nil || len(pending) != 0 || f.sent.Len() != 0 {
					t.Fatal("unoffered command reached a permission exchange", err, pending, readErr)
				}
				return
			}
			if err != nil || readErr != nil || len(pending) != 1 || f.sent.Len() != 0 {
				t.Fatal("offered command was lost or answered before the original host", err, pending, readErr)
			}
			p := pending[0]
			if jsondoc.Get(p, "request_id") != "original-permission" || jsondoc.Get(p, "session_id") != "original-session" || jsondoc.Get(p, "tool_use_id") != "original-tool" ||
				jsondoc.Get(p, "tool_name") != tool || !reflect.DeepEqual(jsondoc.Get(p, "input"), input) {
				t.Fatal("permission changed the original Claude operation", p)
			}
			switch check.response {
			case "cancel":
				if err := claudeHoldPermission(f.client, map[string]any{"type": "control_cancel_request", "request_id": "original-permission"}); err != nil {
					t.Fatal(err)
				}
				pending, err := readNativePendings(f.job)
				if err != nil || len(pending) != 1 || jsondoc.Get(pending[0], "status") != "invalidated" || f.client.deliverOneAnswer() || f.sent.Len() != 0 {
					t.Fatal("original permission cancellation produced an answer", pending, err)
				}
				return
			case "deny":
				path, candidate := f.prepare(1, 2, 1)
				f.submit(path, candidate)
			case "allow":
				refused := errors.New("original host did not grant permission")
				changed, err := RelayNativeInteractions(f.run, "original-host-permission", func(any) error { return refused }, nil, nil)
				if changed || !errors.Is(err, refused) || f.sent.Len() != 0 || f.client.deliverOneAnswer() {
					t.Fatal("refusing original host allowed the request", changed, err)
				}
				changed, err = RelayNativeInteractions(f.run, "original-host-permission", func(value any) error {
					candidate := value.(NativeAnswerCandidate)
					if !reflect.DeepEqual(jsondoc.Get(candidate.Pending, "input"), input) {
						t.Fatal("original host lost the command input", candidate)
					}
					return nil
				}, nil, nil)
				if err != nil || !changed {
					t.Fatal("original host did not receive the permission", changed, err)
				}
			}
			if !f.client.deliverOneAnswer() || f.client.deliverOneAnswer() {
				t.Fatal("original permission answer did not travel exactly once")
			}
			var wire any
			if err := json.Unmarshal(f.sent.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			response := jsondoc.Get(wire, "response")
			answer := jsondoc.Get(response, "response")
			if jsondoc.Get(wire, "type") != "control_response" || jsondoc.Get(response, "request_id") != "original-permission" || jsondoc.Get(answer, "behavior") != check.response ||
				check.response == "allow" && !reflect.DeepEqual(jsondoc.Get(answer, "updatedInput"), input) {
				t.Fatal("original permission returned a different response", wire)
			}
		})
	}
}

func writeClaudeCommandJournal(t *testing.T, directory string, request map[string]any, uses ...any) {
	t.Helper()
	const session = "219d9f72-109f-466f-8198-aafbe604c41a"
	input := claudeContinuationInputID(request)
	events := []any{
		map[string]any{"request": claudeUserInput(request["prompt"].(string), "", input)},
		map[string]any{"type": "command_lifecycle", "session_id": session, "command_uuid": input, "state": "started"},
		map[string]any{"type": "system", "subtype": "init", "session_id": session, "model": "original-model", "cwd": request["workspace"],
			"tools":       []string{"AskUserQuestion", "EndConversation", taskToolPrefix + nativeWorkspaceTool, taskToolPrefix + nativeSemanticTool, taskToolPrefix + nativeCommandTool},
			"mcp_servers": []map[string]string{{"name": "gatetasks", "status": "connected"}}, "capabilities": []string{"msg_lifecycle_v1"}},
		map[string]any{"type": "assistant", "session_id": session, "user_message_uuid": input, "message": map[string]any{"content": uses}},
	}
	var journal bytes.Buffer
	for _, frame := range events {
		if err := json.NewEncoder(&journal).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), journal.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

func callManagedNativeMCP(t *testing.T, directory, name string, arguments, metadata map[string]any, services ExecutionServices) string {
	t.Helper()
	wire := mustJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": name, "arguments": arguments, "_meta": metadata,
	}})
	original, peer := io.Pipe()
	defer peer.Close()
	responses, done := make(chan string, 1), make(chan int, 1)
	output := immediateReplyWriter{write: func(body []byte) (int, error) { responses <- string(body); return len(body), nil }}
	var errout bytes.Buffer
	go func() { done <- NativeTools(directory, original, output, &errout, services) }()
	if _, err := peer.Write(append(wire, '\n')); err != nil {
		t.Fatal(err)
	}
	var reply string
	select {
	case reply = <-responses:
	case <-time.After(5 * time.Second):
		t.Fatal("no reply on the original MCP connection")
	}
	peer.Close()
	if code := <-done; code != 0 {
		t.Fatalf("native managed tools exited %d: %s", code, &errout)
	}
	return reply
}

func TestClaudeDelegatedCommandUsesOriginalMCPToolIdentity(t *testing.T) {
	const toolID, command = "toolu_original_command", "echo original"
	directory := t.TempDir()
	request, material := claudeCommandRequest(t, directory, definition.HandlerDevelopmentBatch, false, true)
	writeClaudeCommandJournal(t, directory, request,
		map[string]any{"type": "tool_use", "id": toolID, "name": taskToolPrefix + nativeCommandTool, "input": map[string]any{"command": command}},
		map[string]any{"type": "tool_use", "id": "toolu_workspace", "name": taskToolPrefix + nativeWorkspaceTool})
	launch := map[string]any{"executable": "unused-claude-fixture"}
	environment := map[string]string{"CLAUDE_CONFIG_DIR": directory}
	argv, _, err := claudeArguments(request, directory, launch, directory, environment, "")
	index := slices.Index(argv, "--tools")
	if err != nil || index < 0 || argv[index+1] != "AskUserQuestion" || !slices.Contains(argv, "--strict-mcp-config") || environment["FORMAL_GATES_CLAUDE_RUNNER"] != "1" {
		t.Fatal("delegation changed Claude's native tool or permission launch", argv, err)
	}
	config, err := readJSONFile(filepath.Join(directory, "mcp-config.json"))
	server := jsondoc.Get(jsondoc.Get(config, "mcpServers"), "gatetasks")
	if err != nil || !reflect.DeepEqual(jsondoc.Get(server, "args"), []any{"harness", "native-tools", directory}) || jsondoc.Get(server, "alwaysLoad") != true {
		t.Fatal("Claude did not launch its original managed tool server", config, err)
	}
	var calls []string
	const originalResult = `{"replies":[{"exit_code":7,"output":"original controller output"}]}`
	services := ExecutionServices{AdmitWorkspace: func(path string, payload map[string]any) (worker.WorkspaceAccess, error) {
		if path != directory || jsondoc.Get(payload, "workspace") != directory || jsondoc.Get(payload, "provider") != "claude" {
			t.Fatal("admission received a different signed workspace", path, payload)
		}
		return worker.WorkspaceAccess{Context: func() (worker.Material, *workflow.WorkerInput, error) { return material, nil, nil }, Release: func() {},
			NativeCommand: func(callID, shell string) (func() (json.RawMessage, error), error) {
				calls = append(calls, callID)
				if shell != command {
					t.Fatal("relay altered the command", shell)
				}
				return func() (json.RawMessage, error) { return json.RawMessage(originalResult), nil }, nil
			}}, nil
	}}
	for _, test := range []struct {
		metadata map[string]any
		allowed  bool
		readOnly bool
	}{
		{map[string]any{"claudecode/toolUseId": toolID}, true, false},
		{map[string]any{"claudecode/toolUseId": toolID, "formal-gates/native-call": "foreign-id"}, true, false},
		{map[string]any{"claudecode/toolUseId": "toolu_workspace", "formal-gates/native-call": toolID}, false, false},
		{map[string]any{"formal-gates/native-call": toolID}, false, false},
		{map[string]any{"claudecode/toolUseId": toolID}, false, true},
	} {
		if test.readOnly {
			_, material = claudeCommandRequest(t, directory, definition.HandlerDevelopmentBatch, true, true)
		}
		reply := callManagedNativeMCP(t, directory, nativeCommandTool, map[string]any{"command": command}, test.metadata, services)
		if strings.Contains(reply, `"isError":true`) == test.allowed || test.allowed && !strings.Contains(reply, "original controller output") {
			t.Fatalf("wrong original tool reply for %v: %s", test.metadata, reply)
		}
	}
	if !slices.Equal(calls, []string{toolID, toolID}) {
		t.Fatal("the original Claude tool ID was not the issued identity", calls)
	}
}

func TestClaudeDelegatedEditCheckUsesOriginalWorkspaceToolIdentity(t *testing.T) {
	const toolID = "toolu_original_edit"
	tools, workspace := nativeEditCheckFixture(t)
	directory := tools.directory
	path := filepath.Join(directory, "native-request.json")
	original, err := readJSONFile(path)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(original)
	request["provider"], request["prompt"], request["nativeCommands"] = "claude", "Original editable responsibility", true
	jsondoc.Object(request["engine"])["execution"] = map[string]any{"executionId": "original-delegated-edit"}
	signTestHandoff(request, map[string]any{"provider": "deepseek-harness", "parent": "original-controller", "editChecks": true})
	if err := writeAtomicJSON(path, request); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"action": "create", "name": "created.txt", "content": "Original edit"}
	writeClaudeCommandJournal(t, directory, request, map[string]any{"type": "tool_use", "id": toolID, "name": taskToolPrefix + nativeWorkspaceTool, "input": input})
	const withheld = "the original controller did not publish a receipt"
	var checkID string
	var observed workflow.NativeEditCheck
	services := ExecutionServices{AdmitWorkspace: func(path string, payload map[string]any) (worker.WorkspaceAccess, error) {
		access, err := nativeToolAdmission(path, payload)
		access.NativeEditCheck = func(id string, check workflow.NativeEditCheck) (func() (json.RawMessage, error), error) {
			checkID, observed = id, check
			return nil, errors.New(withheld)
		}
		return access, err
	}}
	metadata := map[string]any{"claudecode/toolUseId": toolID, "formal-gates/native-call": "unrelated-call"}
	if reply := callManagedNativeMCP(t, directory, nativeWorkspaceTool, input, metadata, services); !strings.Contains(reply, withheld) {
		t.Fatal("edit did not reach its original source without falling back to a local check", reply)
	}
	if checkID != toolID+":edit:1:1" || observed.Edit != 1 || observed.Check != 1 || len(observed.Argv) == 0 || observed.SourceDigest == "" ||
		observed.RequestDigest == "" || !vcs.SamePath(observed.Environment["FORMAL_GATES_WORKSPACE"], workspace) {
		t.Fatal("typed edit check lost its original workspace or native tool identity", checkID, observed)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "created.txt")); err != nil || string(body) != "Original edit" {
		t.Fatal("original workspace edit was not applied exactly", string(body), err)
	}
	var fact nativeToolFact
	if err := json.Unmarshal([]byte(readTestFile(t, tools.evidence)), &fact); err != nil || fact.Kind != "edit" || fact.CallID != toolID {
		t.Fatal("persisted edit fact lost the original Claude call", fact, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "check-count")); !os.IsNotExist(err) {
		t.Fatal("the target runner launched the source edit check", err)
	}
}

func TestClaudeDelegatedCommandRequiresOriginalToolConfiguration(t *testing.T) {
	const session = "219d9f72-109f-466f-8198-aafbe604c41a"
	managed := []any{taskToolPrefix + nativeWorkspaceTool, taskToolPrefix + nativeSemanticTool}
	command := taskToolPrefix + nativeCommandTool
	server := map[string]any{"name": "gatetasks", "status": "connected"}
	for _, check := range []struct {
		name, handler string
		tools         []any
		servers       []any
		allowed       bool
	}{
		{"preparation", definition.HandlerDevelopmentBatch, append(slices.Clone(managed), command, "AskUserQuestion", "EndConversation"), []any{server}, true},
		{"review", definition.HandlerReviewWorker, managed, []any{server}, true},
		{"unoffered-command", definition.HandlerReviewWorker, append(slices.Clone(managed), command), []any{server}, false},
		{"missing-command", definition.HandlerDevelopmentBatch, managed, []any{server}, false},
		{"local-shell", definition.HandlerDevelopmentBatch, append(slices.Clone(managed), command, "Bash"), []any{server}, false},
		{"local-edit", definition.HandlerDevelopmentBatch, append(slices.Clone(managed), command, "Edit"), []any{server}, false},
		{"other-mcp", definition.HandlerDevelopmentBatch, append(slices.Clone(managed), command), []any{server, map[string]any{"name": "other", "status": "connected"}}, false},
	} {
		t.Run(check.name, func(t *testing.T) {
			request, _ := claudeCommandRequest(t, t.TempDir(), check.handler, true, true)
			ack := map[string]any{"type": "system", "subtype": "init", "session_id": session, "tools": check.tools, "mcp_servers": check.servers}
			if err := claudeVerifyStart(request, ack, session); (err == nil) != check.allowed {
				t.Fatalf("unexpected outcome for the original Claude init: %v", err)
			}
			delete(jsondoc.Object(request["binding"]), "execution_grant")
			if err := claudeVerifyStart(request, ack, session); err != nil {
				t.Fatal("delegated command restrictions changed an ordinary invocation", err)
			}
		})
	}
}
