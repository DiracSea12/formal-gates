package harness

import (
	"fmt"
	"path/filepath"
)

// Claude's SDK permission response carries behavior and the original input.
// The control envelope binds that response to its original request_id.
var claudePermissionInteraction = nativeInteractionSpec{
	method: "can_use_tool",
	requestID: func(params map[string]any, frameID any) (string, error) {
		id, ok := frameID.(string)
		if !ok || id == "" || nativeSelectionString(params["tool_use_id"]) == "" || nativeSelectionString(params["session_id"]) == "" {
			return "", &bindingError{message: "CLAUDE_INTERACTION: original request, session and tool identities are required"}
		}
		return id, nil
	},
	summary: func(params map[string]any) string { return "Permission for " + textOf(params["tool_name"]) },
	options: func(map[string]any) any {
		return []any{
			map[string]any{"value": "allow", "label": "Allow once", "decision": "accept"},
			map[string]any{"value": "deny", "label": "Deny", "decision": "decline"},
		}
	},
	body: func(params map[string]any) map[string]any {
		return nativePickParams(params, "session_id", "tool_name", "input", "tool_use_id", "agent_id", "blocked_path", "decision_reason")
	},
	reply: func(params map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel {
			return map[string]any{"result": map[string]any{"behavior": "deny", "message": "Permission request cancelled", "interrupt": true}}, nil
		}
		switch choice.OptionID {
		case "allow":
			return map[string]any{"result": map[string]any{"behavior": "allow", "updatedInput": params["input"]}}, nil
		case "deny":
			return map[string]any{"result": map[string]any{"behavior": "deny", "message": "Permission request denied"}}, nil
		default:
			return nil, fmt.Errorf("CLAUDE_INTERACTION: permission requires an original behavior choice")
		}
	},
}

func claudePrepareInput(client *nativeClient, _ any, _ string, prompt string) error {
	if _, err := nativeControlRequest(client, "initialize"); err != nil {
		return err
	}
	return client.send(map[string]any{"type": "user", "session_id": "", "message": map[string]any{"role": "user", "content": prompt}, "parent_tool_use_id": nil})
}

func claudeStreamHooks(_ []string) nativeHooks {
	return nativeHooks{
		transportPrefix: "CLAUDE_NATIVE", closedMessage: "Native output closed",
		envelope: func(frame map[string]any) map[string]any {
			return map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": frame["id"], "response": frame["result"],
			}}
		},
		observes: func(hold *nativePendingHold, message map[string]any) bool {
			return !streamSubagent(message) && message["type"] == "result" && message["session_id"] == hold.params["session_id"]
		},
	}
}

func claudeHoldPermission(client *nativeClient, value any) error {
	switch getOf(value, "type") {
	case "control_cancel_request":
		id := nativeSelectionString(getOf(value, "request_id"))
		if id == "" {
			return &bindingError{message: "CLAUDE_INTERACTION: cancellation requires its original request identity"}
		}
		client.invalidatePendings(id)
		return nil
	case "control_request":
	default:
		return nil
	}
	request := objectOrEmpty(getOf(value, "request"))
	tool := textOf(request["tool_name"])
	if request["subtype"] != "can_use_tool" || tool != "mcp__formal-gates__workspace" && tool != "mcp__formal-gates__submit_semantics" {
		return &blockedError{message: "CLAUDE_INTERACTION_UNAVAILABLE: original request requires its native input contract: " + tool}
	}
	if _, ok := request["input"].(map[string]any); !ok {
		return &bindingError{message: "CLAUDE_INTERACTION: original tool input is required"}
	}
	identity, err := readJSONFile(filepath.Join(client.directory, "identity.json"))
	if err != nil {
		return err
	}
	params := nativePickParams(request, "tool_name", "input", "tool_use_id", "agent_id", "blocked_path", "decision_reason")
	params["session_id"] = getOf(identity, "identity")
	return client.holdInteraction(&claudePermissionInteraction, map[string]any{"id": getOf(value, "request_id"), "method": "can_use_tool"}, params)
}
