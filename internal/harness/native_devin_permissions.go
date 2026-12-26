package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/commandline"
	"formal-gates/internal/jsondoc"
)

var devinPermissionModes = []string{"accept-edits", "ask", "plan", "bypass"}

func devinConfigurePermission(session *acpSession) error {
	mode := requestOption(session.dispatch.request, "permission_mode")
	if mode == "" {
		return nil
	}
	available := jsondoc.Strings(jsondoc.Get(jsondoc.Get(session.created, "modes"), "availableModes"), "id")
	if !slices.Contains(available, mode) {
		return &blockedError{message: "DEVIN_CONFIG: host does not offer session mode " + mode}
	}
	if _, err := session.client.request("session/set_mode", map[string]any{"sessionId": session.identity, "modeId": mode}); err != nil {
		return err
	}
	// set_mode accepts unknown values; the native config answer proves the mode.
	changed, err := session.client.request("session/set_config_option", map[string]any{"sessionId": session.identity, "configId": "mode", "value": mode})
	if err != nil {
		return err
	}
	selection, err := acpSelection(changed)
	if err != nil {
		return err
	}
	if selection["mode"] != mode {
		return &blockedError{message: "DEVIN_CONFIG: permission_mode selection was not applied"}
	}
	if err := checkACPSelection(session.dispatch.request, selection, "DEVIN_CONFIG: native model selection differs after mode"); err != nil {
		return err
	}
	session.options, session.configured = changed, selection
	return session.persistIdentity()
}

func devinToolConfiguration(directory string, server map[string]any, endpoint string) (string, error) {
	command := commandline.QuoteArg(jsondoc.Text(server["command"])) + " harness devin-tool-permission " + commandline.QuoteArg(directory) + " " + commandline.QuoteArg(endpoint)
	path := filepath.Join(directory, "devin-config.json")
	config := map[string]any{"version": 1, "hooks": map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": "", "hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 86400}},
	}}}}
	return path, writeAtomicJSON(path, config)
}

// devinToolPermission preserves the host's permission decision for qualified
// tools. A native block and exit 2 are both required to stop other tools.
func devinToolPermission(args []string, in io.Reader, out, errout io.Writer, services ExecutionServices) int {
	directory, endpoint := args[0], args[1]
	block := func(reason any) int {
		fmt.Fprintln(errout, reason)
		_ = json.NewEncoder(out).Encode(map[string]any{"decision": "block", "reason": fmt.Sprint(reason)})
		return 2
	}
	var input map[string]any
	if err := json.NewDecoder(in).Decode(&input); err != nil {
		return block(err)
	}
	request, err := devinHookRequest(directory, input)
	if err != nil {
		return block(err)
	}
	tools, err := newNativeWorkspaceTools(directory, services)
	if err != nil {
		return block(err)
	}
	if err := tools.enterExecutionWindow(); err != nil {
		return block(err)
	}
	defer tools.leaveExecutionWindow()
	tool := nativeSelectionString(input["tool_name"])
	arguments := jsondoc.Object(input["tool_input"])
	if tool == "ask_user_question" {
		tools.leaveExecutionWindow()
		code := 0
		written := false
		err := answerNativeInteraction(endpoint, input, func(response map[string]any) error {
			if _, err := devinHookRequest(directory, input); err != nil {
				return err
			}
			if err := tools.enterExecutionWindow(); err != nil {
				return err
			}
			tools.leaveExecutionWindow()
			if response["decision"] == "block" {
				code = 2
				fmt.Fprintln(errout, response["reason"])
			}
			err := json.NewEncoder(out).Encode(response)
			written = err == nil
			return err
		})
		if err != nil {
			if written {
				fmt.Fprintln(errout, err)
				return 2
			}
			return block(err)
		}
		return code
	}
	allowed := false
	commands := false
	controllerTool := false
	switch {
	case tool == taskToolPrefix+nativeCommandTool:
		allowed = tools.offersControllerCommand()
		controllerTool = allowed && tools.handsOffCommands()
	case tool == taskToolPrefix+nativeWorkspaceTool:
		controllerTool = tools.offersControllerCommand() && tools.controllerEditChecks
		allowed = true
	case tool == taskToolPrefix+nativeSemanticTool:
		allowed = true
	case tool == "mcp_list_tools":
		allowed = arguments["server_name"] == taskToolServer
	case strings.HasPrefix(tool, "mcp_"):
		// Native MCP wrappers cannot inherit ordinary command eligibility.
	default:
		commands = tool != "" && nativeCommands(request)
		allowed = commands
	}
	if !allowed {
		return block("DEVIN_PERMISSION: tool is outside the issued execution: " + tool)
	}
	if commands {
		payload := map[string]any{"tool_name": tool, "tool_input": input["tool_input"], "tool_use_id": input["tool_use_id"], "cwd": tools.workspace}
		if err := recordNativeToolWrite(directory, jsondoc.Object(request), payload, services); err != nil {
			return block(err)
		}
	}
	reply := map[string]any{}
	if controllerTool {
		call := nativeSelectionString(input["tool_use_id"])
		if call == "" || nativeSelectionString(input["prompt_id"]) == "" {
			return block("DEVIN_BINDING: controlled tool requires the original prompt and tool identity")
		}
		reply["hookSpecificOutput"] = map[string]any{
			"hookEventName": "PreToolUse", "updatedInput": map[string]any{devinNativeCallField: call},
		}
	}
	if err := json.NewEncoder(out).Encode(reply); err != nil {
		return block(err)
	}
	return 0
}

func devinHookRequest(directory string, input map[string]any) (any, error) {
	if input["hook_event_name"] != "PreToolUse" {
		return nil, fmt.Errorf("DEVIN_PERMISSION: expected PreToolUse")
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, err
	}
	identity, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return nil, err
	}
	session := nativeSelectionString(input["session_id"])
	if jsondoc.Get(request, "provider") != "devin" || session == "" || jsondoc.Get(identity, "identity") != session {
		return nil, fmt.Errorf("DEVIN_PERMISSION: original provider and session are required")
	}
	return request, nil
}
