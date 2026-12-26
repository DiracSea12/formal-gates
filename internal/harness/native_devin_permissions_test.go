package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func devinPermissionFixture(t *testing.T, handler string, readOnly bool) (string, string, string) {
	t.Helper()
	directory, workspace := nativeToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["provider"] = "devin"
	jsondoc.Object(request)["options"] = map[string]any{"permission_mode": "bypass"}
	jsondoc.Object(request)["read_only"] = readOnly
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	material.Input.Handler = handler
	material.ReadOnly = readOnly
	if err := writeAtomicJSON(path, material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{"identity": "original-session", "workspace": workspace}); err != nil {
		t.Fatal(err)
	}
	server, err := nativeToolServer(directory)
	if err != nil {
		t.Fatal(err)
	}
	return directory, workspace, jsondoc.Text(server["name"])
}

func devinPermissionInput(tool string, input map[string]any) map[string]any {
	return map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": input, "tool_use_id": "mcp_call_tool:0#original-call", "session_id": "original-session", "prompt_id": "original-prompt"}
}

func TestDevinHookUsesActualServerAndRole(t *testing.T) {
	for _, role := range []struct {
		handler  string
		readOnly bool
		commands bool
	}{
		{definition.HandlerDevelopmentBatch, false, true},
		{definition.HandlerDevelopmentBatch, true, true},
		{definition.HandlerRepair, false, true},
		{definition.HandlerRepair, true, true},
		{definition.HandlerMergeResolve, false, true},
		{definition.HandlerMergeResolve, true, true},
		{definition.HandlerGate, false, false},
		{definition.HandlerGate, true, false},
	} {
		t.Run(fmt.Sprintf("%s/readOnly=%t", role.handler, role.readOnly), func(t *testing.T) {
			t.Parallel()
			directory, workspace, server := devinPermissionFixture(t, role.handler, role.readOnly)
			for _, input := range []struct {
				tool              string
				args              map[string]any
				allowed, recorded bool
			}{
				{"mcp__" + server + "__workspace", map[string]any{"action": "list"}, true, false},
				{"mcp__" + server + "__submit_semantics", map[string]any{"summary": "original"}, true, false},
				{"mcp__unrelated__workspace", nil, false, false},
				{"mcp__formal-gates__workspace", nil, false, false},
				{"mcp__" + server + "__unrelated", nil, false, false},
				{"mcp_list_tools", map[string]any{"server_name": server}, true, false},
				{"mcp_list_tools", map[string]any{"server_name": "unrelated"}, false, false},
				{"mcp_list_tools", map[string]any{"server_name": "formal-gates"}, false, false},
				{"mcp_list_tools", nil, false, false},
				{"mcp_call_tool", map[string]any{"server_name": "unrelated", "tool_name": "workspace"}, false, false},
				{"mcp_read_resource", map[string]any{"server_name": server}, false, false},
				{"mcp_list_servers", nil, false, false},
				{"exec", map[string]any{"command": "pwd", "shell_id": "main"}, role.commands, role.commands},
				{"write", map[string]any{"file_path": "guide.csv", "content": "original bytes"}, role.commands, role.commands},
			} {
				payload, _ := json.Marshal(devinPermissionInput(input.tool, input.args))
				recorded := false
				admitted := false
				services := ExecutionServices{
					AdmitWorkspace: func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
						if job != directory || request["workspace"] != workspace {
							t.Fatal("hook changed original admission")
						}
						admitted = true
						return worker.WorkspaceAccess{Release: func() { admitted = false }}, nil
					},
					RecordToolWrite: func(job string, request, value map[string]any) error {
						if !admitted || job != directory || request["provider"] != "devin" || value["cwd"] != resolveNativePath(workspace) || value["tool_name"] != input.tool || !jsondoc.ValuesEqual(value["tool_input"], input.args) || value["tool_use_id"] != "mcp_call_tool:0#original-call" {
							t.Fatal("write observer lost original hook facts", value)
						}
						recorded = true
						return nil
					},
				}
				for range 2 {
					recorded = false
					var out, errout bytes.Buffer
					code := RunCommand([]string{"devin-tool-permission", directory, "127.0.0.1:1"}, bytes.NewReader(payload), &out, &errout, services)
					t.Logf("hook input=%s exit=%d stdout=%s stderr=%s", payload, code, out.String(), errout.String())
					if input.allowed {
						if code != 0 || strings.TrimSpace(out.String()) != "{}" || errout.Len() != 0 {
							t.Fatalf("qualified tool %s did not retain native permission decision: %d %s %s", input.tool, code, &out, &errout)
						}
					} else if code != 2 || jsondoc.Get(decodeTestJSON(t, out.String()), "decision") != "block" {
						t.Fatalf("tool %s was not blocked natively: %d %s %s", input.tool, code, &out, &errout)
					}
					if admitted || recorded != input.recorded {
						t.Fatalf("tool %s admission/observation=%t/%t", input.tool, admitted, recorded)
					}
				}
			}
		})
	}
}

func TestDevinHookBlocksUnavailableAdmissionAndWriteObservation(t *testing.T) {
	directory, _, server := devinPermissionFixture(t, definition.HandlerDevelopmentBatch, false)
	for _, test := range []struct {
		name     string
		payload  map[string]any
		services ExecutionServices
	}{
		{"withdrawn", devinPermissionInput("mcp__"+server+"__workspace", nil), ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) {
			return worker.WorkspaceAccess{}, fmt.Errorf("original action withdrawn")
		}}},
		{"write observer unavailable", devinPermissionInput("exec", nil), ExecutionServices{AdmitWorkspace: nativeToolAdmission}},
		{"wrong session", func() map[string]any {
			v := devinPermissionInput("mcp__"+server+"__workspace", nil)
			v["session_id"] = "another-session"
			return v
		}(), ExecutionServices{AdmitWorkspace: nativeToolAdmission}},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, _ := json.Marshal(test.payload)
			var out, errout bytes.Buffer
			if code := devinToolPermission([]string{directory, ""}, bytes.NewReader(body), &out, &errout, test.services); code != 2 || jsondoc.Get(decodeTestJSON(t, out.String()), "decision") != "block" {
				t.Fatalf("original hook failure was not a native block: %d %s %s", code, &out, &errout)
			}
		})
	}
}

func TestDevinBypassKeepsWorkspaceReadOnly(t *testing.T) {
	// A developer edits once its checks are prepared. A gate is never offered a write.
	for handler, refusal := range map[string]string{definition.HandlerDevelopmentBatch: "issued action is read-only", definition.HandlerGate: "action 从 list、read、search、context 中选一个"} {
		t.Run(handler, func(t *testing.T) {
			directory, workspace, server := devinPermissionFixture(t, handler, true)
			payload, _ := json.Marshal(devinPermissionInput("mcp__"+server+"__workspace", map[string]any{"action": "create"}))
			services := ExecutionServices{AdmitWorkspace: nativeToolAdmission}
			var out, errout bytes.Buffer
			if code := devinToolPermission([]string{directory, ""}, bytes.NewReader(payload), &out, &errout, services); code != 0 {
				t.Fatal(code, &errout)
			}
			tools, err := newNativeWorkspaceTools(directory, services)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"forbidden.txt","content":"forbidden"}`)); err == nil || !strings.Contains(err.Error(), refusal) {
				t.Fatal("native mode bypassed workspace read-only admission", err)
			}
			if _, err := os.Stat(filepath.Join(workspace, "forbidden.txt")); !os.IsNotExist(err) {
				t.Fatal("read-only operation created its target", err)
			}
		})
	}
}

func TestDevinStandaloneCommandsFollowReadOnlyPolicy(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		t.Run(fmt.Sprint(readOnly), func(t *testing.T) {
			directory, _, _ := devinPermissionFixture(t, definition.HandlerDevelopmentBatch, readOnly)
			request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			delete(jsondoc.Object(request), "engine")
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(devinPermissionInput("exec", map[string]any{"command": "pwd", "shell_id": "main"}))
			var out, errout bytes.Buffer
			code := RunCommand([]string{"devin-tool-permission", directory, "127.0.0.1:1"}, bytes.NewReader(payload), &out, &errout, ExecutionServices{})
			if readOnly {
				if code != 2 || jsondoc.Get(decodeTestJSON(t, out.String()), "decision") != "block" {
					t.Fatalf("standalone read-only command was admitted: %d %s %s", code, &out, &errout)
				}
			} else if code != 0 || strings.TrimSpace(out.String()) != "{}" || errout.Len() != 0 {
				t.Fatalf("standalone writable command was rejected: %d %s %s", code, &out, &errout)
			}
		})
	}
}

func TestDevinPermissionConfigLaunchesPluginCommand(t *testing.T) {
	directory, workspace, server := devinPermissionFixture(t, definition.HandlerGate, true)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	delete(jsondoc.Object(request), "engine")
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	binary := supervisorBinary(t)
	nativeServer, err := nativeToolServer(directory)
	if err != nil {
		t.Fatal(err)
	}
	nativeServer["command"] = binary
	const endpoint = "127.0.0.1:12345"
	configPath, err := devinToolConfiguration(directory, nativeServer, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	config, err := readJSONFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	groups := jsondoc.List(jsondoc.Get(jsondoc.Get(config, "hooks"), "PreToolUse"))
	if len(groups) != 1 || jsondoc.Get(groups[0], "matcher") != "" || !jsondoc.ValuesEqual(jsondoc.Get(config, "version"), 1) {
		t.Fatal("native hook config malformed", config)
	}
	hooks := jsondoc.List(jsondoc.Get(groups[0], "hooks"))
	if len(hooks) != 1 || jsondoc.Get(hooks[0], "type") != "command" || !jsondoc.ValuesEqual(jsondoc.Get(hooks[0], "timeout"), 86400) {
		t.Fatal("native command hook must preserve its 24-hour timeout", hooks)
	}
	for _, tool := range []string{"mcp__" + server + "__workspace", "mcp__unrelated__workspace"} {
		body, _ := json.Marshal(devinPermissionInput(tool, map[string]any{"action": "list"}))
		cmd := exec.Command(binary, "harness", "devin-tool-permission", directory, endpoint)
		cmd.Dir = workspace
		cmd.Stdin = bytes.NewReader(body)
		output, err := cmd.Output()
		t.Logf("plugin hook input=%s stdout=%s error=%v", body, output, err)
		if tool == "mcp__"+server+"__workspace" {
			if err != nil || strings.TrimSpace(string(output)) != "{}" {
				t.Fatalf("plugin native hook failed: %s %v", output, err)
			}
		} else if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || jsondoc.Get(decodeTestJSON(t, string(output)), "decision") != "block" {
			t.Fatalf("plugin native hook did not block unrelated MCP: %s %v", output, err)
		}
	}
	expected := commandline.QuoteArg(binary) + " harness devin-tool-permission " + commandline.QuoteArg(directory) + " " + commandline.QuoteArg(endpoint)
	if jsondoc.Get(hooks[0], "command") != expected {
		t.Fatal("config did not reference original plugin command", expected, hooks)
	}
}

func TestDevinCatalogueOffersNativePermissionModesWithoutSelectingThem(t *testing.T) {
	workspace := resolveNativePath(t.TempDir())
	executable, _ := startPeer(t, peerScript{Args: []string{"models", "list", "--format", "json"}, Workspace: workspace, Steps: []peerStep{{Send: `{"families":[{"model_uid":"native-model","label":"Native model"}]}`, Close: true}}})
	result, err := devinSelectionOptions(executable, workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalogue := result["selection_options"].(host.SelectionCatalogue)
	var choices []string
	for _, option := range catalogue.Options {
		if option.ID == "permission_mode" {
			for _, choice := range option.Choices {
				choices = append(choices, choice.Value)
			}
			if option.Current != "" {
				t.Fatal("catalogue invented current permission mode", option)
			}
		}
	}
	if !reflect.DeepEqual(choices, []string{"accept-edits", "ask", "plan", "bypass"}) || catalogue.Current.Options != nil || catalogue.Default.Options != nil {
		t.Fatal("catalogue selected a native mode", catalogue)
	}
}

func devinModeSteps(t *testing.T, available []string, readback, setModeError string) func(string, string) []peerStep {
	t.Helper()
	return func(workspace, directory string) []peerStep {
		steps := devinSuccessSteps(t)(workspace, directory)
		var modes []any
		for _, mode := range available {
			modes = append(modes, map[string]any{"id": mode})
		}
		created := map[string]any{"sessionId": "d-1", "modes": map[string]any{"currentModeId": "ask", "availableModes": modes}, "configOptions": []any{
			map[string]any{"id": "model", "currentValue": "test-model", "options": []any{map[string]any{"value": "test-model"}}},
			map[string]any{"id": "reasoning_effort", "currentValue": "high", "options": []any{map[string]any{"value": "high"}}},
			map[string]any{"id": "mode", "currentValue": "ask", "options": []any{map[string]any{"value": "ask"}, map[string]any{"value": "bypass"}}},
		}}
		raw, _ := json.Marshal(map[string]any{"id": "@ID@", "result": created})
		steps[1].Send = string(raw)
		setMode := peerStep{On: `"method":"session/set_mode"`, Params: map[string]any{"sessionId": "d-1", "modeId": "bypass"}, Send: `{"id":"@ID@","result":{}}`}
		if setModeError != "" {
			setMode.Send = `{"id":"@ID@","error":{"code":-32602,"message":"` + setModeError + `"}}`
		}
		config := peerStep{On: `"method":"session/set_config_option"`, Params: map[string]any{"sessionId": "d-1", "configId": "mode", "value": "bypass"}, Send: `{"id":"@ID@","result":{"configOptions":[{"id":"model","currentValue":"test-model"},{"id":"reasoning_effort","currentValue":"high"},{"id":"mode","currentValue":"` + readback + `"}]}}`}
		return append(append(steps[:2], setMode, config), steps[2])
	}
}

func TestDevinSelectedModeUsesOriginalReadbackAndRecovery(t *testing.T) {
	scenario := newDevinScenario(t, devinModeSteps(t, []string{"ask", "bypass"}, "bypass", ""), func(request map[string]any) { request["options"] = map[string]any{"permission_mode": "bypass"} })
	requestBytes := readTestFile(t, filepath.Join(scenario.directory, "native-request.json"))
	source, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(jsondoc.Get(source, "selection"), "mode") != "bypass" {
		t.Fatal("native mode readback missing", source)
	}
	for _, name := range []string{"identity.json", "native-source.json"} {
		record, err := readJSONFile(filepath.Join(scenario.directory, name))
		if err != nil || jsondoc.Get(jsondoc.Get(record, "selection"), "mode") != "bypass" {
			t.Fatal("native mode evidence not persisted", name, record, err)
		}
	}
	wire := readTestFile(t, scenario.echoPath)
	t.Logf("original mode protocol=%s identity=%s native-source=%s", wire, readTestFile(t, filepath.Join(scenario.directory, "identity.json")), readTestFile(t, filepath.Join(scenario.directory, "native-source.json")))
	if strings.Count(wire, `"method":"session/prompt"`) != 1 || strings.Count(wire, `"method":"session/set_mode"`) != 1 || strings.Count(wire, `"method":"session/set_config_option"`) != 1 {
		t.Fatal("native selection or prompt repeated", wire)
	}
	for range 2 {
		recovered, err := devinNative.reconcile(scenario.directory, map[string]any{"exit_code": 0}, ExecutionServices{})
		if err != nil || !jsondoc.ValuesEqual(source, recovered) {
			t.Fatal("recovery changed original mode or result", recovered, err)
		}
	}
	if readTestFile(t, scenario.echoPath) != wire || readTestFile(t, filepath.Join(scenario.directory, "native-request.json")) != requestBytes {
		t.Fatal("recovery reissued prompt or rewrote native request")
	}
}

func TestDevinSelectedModeRefusesMissingAdvertisementAndUnappliedReadback(t *testing.T) {
	for _, test := range []struct {
		name                     string
		available                []string
		readback, setError, want string
		set                      bool
	}{
		{"not offered", []string{"ask"}, "bypass", "", "host does not offer session mode bypass", false},
		{"missing modes", nil, "bypass", "", "host does not offer session mode bypass", false},
		{"native mode rejected", []string{"ask", "bypass"}, "bypass", "native mode denied", "native mode denied", true},
		{"wrong native readback", []string{"ask", "bypass"}, "ask", "", "permission_mode selection was not applied", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := newDevinScenario(t, devinModeSteps(t, test.available, test.readback, test.setError), func(request map[string]any) { request["options"] = map[string]any{"permission_mode": "bypass"} })
			source, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{})
			if source != nil || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("native selection failure lost: %v %v", source, err)
			}
			wire := readTestFile(t, scenario.echoPath)
			t.Logf("refused mode protocol=%s error=%v", wire, err)
			if strings.Contains(wire, `"method":"session/prompt"`) || strings.Contains(wire, `"method":"session/set_mode"`) != test.set {
				t.Fatal("refused mode started a prompt or bypassed advertisement", wire)
			}
			if _, err := os.Stat(filepath.Join(scenario.directory, "native-source.json")); !os.IsNotExist(err) {
				t.Fatal("refused selection produced turn evidence", err)
			}
		})
	}
}

func TestDevinSelectedModeProbeReportsNativeModeWithoutPrompt(t *testing.T) {
	scenario := newDevinScenario(t, devinModeSteps(t, []string{"ask", "bypass"}, "bypass", ""), func(request map[string]any) {
		request["options"] = map[string]any{"permission_mode": "bypass"}
		request["probe"] = true
	})
	result, err := devinExecute(scenario.request, scenario.directory, true, ExecutionServices{})
	if err != nil || jsondoc.Get(jsondoc.Get(result, "selection"), "mode") != "bypass" || jsondoc.Get(result, "model_calls") != 0 {
		t.Fatal("probe did not retain original mode readback", result, err)
	}
	wire := readTestFile(t, scenario.echoPath)
	if strings.Contains(wire, `"method":"session/prompt"`) {
		t.Fatal("mode probe invoked model", wire)
	}
	for _, name := range []string{"devin-config.json", "native-source.json", "source.json", "answer.json"} {
		if _, err := os.Stat(filepath.Join(scenario.directory, name)); !os.IsNotExist(err) {
			t.Fatal("probe produced execution payload", name, err)
		}
	}
}

func TestDevinModeReadbackPreservesRequestedModelBeforePrompt(t *testing.T) {
	stepsFor := func(workspace, directory string) []peerStep {
		steps := devinModeSteps(t, []string{"ask", "bypass"}, "bypass", "")(workspace, directory)
		steps[3].Send = strings.ReplaceAll(steps[3].Send, `"currentValue":"test-model"`, `"currentValue":"other-model"`)
		return steps
	}
	scenario := newDevinScenario(t, stepsFor, func(request map[string]any) {
		request["options"] = map[string]any{"permission_mode": "bypass"}
		request["model"] = "test-model"
	})
	if source, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{}); source != nil || err == nil || !strings.Contains(err.Error(), "native model selection differs after mode") {
		t.Fatalf("mode readback discarded original model binding: %v %v", source, err)
	}
	if wire := readTestFile(t, scenario.echoPath); strings.Contains(wire, `"method":"session/prompt"`) {
		t.Fatal("wrong original model reached a prompt", wire)
	}
}

func TestDevinBypassKeepsBusinessFormPendingForOriginalAnswer(t *testing.T) {
	for _, action := range []string{"accept", "decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			params := map[string]any{"sessionId": "d-1", "toolCallId": "original-tool", "requestId": 72, "mode": "form", "message": "Original business choice", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}}
			stepsFor := func(workspace, directory string) []peerStep {
				steps := devinModeSteps(t, []string{"ask", "bypass"}, "bypass", "")(workspace, directory)
				steps[4] = peerStep{On: `"method":"session/prompt"`, Params: map[string]any{"sessionId": "d-1", "prompt": []any{map[string]any{"type": "text", "text": devinTestPrompt}}}, Send: `{"jsonrpc":"2.0","id":"original-business-form","method":"elicitation/create","params":` + mustCanonical(t, params) + `}`}
				steps = append(steps, peerStep{On: `"id":"original-business-form"`, Semantics: devinTestAnswer, Send: `{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn"}}`})
				return steps
			}
			scenario := newDevinScenario(t, stepsFor, func(request map[string]any) { request["options"] = map[string]any{"permission_mode": "bypass"} })
			done := make(chan error, 1)
			go func() {
				_, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{})
				done <- err
			}()
			finished := false
			cleanupNativePermissionPeer(t, scenario.directory, done, &finished)
			pending := awaitRunnerQuestion(t, scenario.directory, done, &finished)
			if jsondoc.Get(pending, "method") != "elicitation/create" || jsondoc.Get(pending, "request_id") != "original-business-form" || jsondoc.Get(pending, "sessionId") != "d-1" || jsondoc.Get(pending, "toolCallId") != "original-tool" || !jsondoc.ValuesEqual(jsondoc.Get(pending, "requestId"), 72) {
				t.Fatal("native mode changed original business identity", pending)
			}
			if strings.Contains(readTestFile(t, scenario.echoPath), `"id":"original-business-form"`) {
				t.Fatal("native permission mode automatically answered a business form")
			}
			selection, err := nativeFormActionSelection(pending, nativeTestProjection(t, scenario.directory, pending), action)
			if err != nil {
				t.Fatal(err)
			}
			if action == "accept" {
				selection.Values = []any{"original answer"}
			}
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{scenario.directory, pending}, selection)
			if err != nil {
				t.Fatal(err)
			}
			if err := submitNativeAnswer(candidate, "original-test-host"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				finished = true
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("original business answer was not consumed")
			}
			wire := readTestFile(t, scenario.echoPath)
			t.Logf("original business form protocol=%s", wire)
			reply := devinFrameByID(t, wire, "original-business-form")
			if jsondoc.Get(jsondoc.Get(reply, "result"), "action") != action {
				t.Fatal("native mode changed business answer", reply)
			}
			for range 2 {
				if _, err := devinNative.reconcile(scenario.directory, map[string]any{"exit_code": 0}, ExecutionServices{}); err != nil {
					t.Fatal(err)
				}
			}
			if readTestFile(t, scenario.echoPath) != wire {
				t.Fatal("business form recovery repeated a prompt or answer")
			}
		})
	}
}
