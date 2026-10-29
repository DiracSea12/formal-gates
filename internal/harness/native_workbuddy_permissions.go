package harness

import "fmt"

// WorkBuddy's bundled SdkPermissionClient emits control_request/can_use_tool
// with request_id, tool_name, input and tool_use_id. Its handleResponse reads
// response.allowed, reason, interrupt and updatedInput from a success reply.
// The allowed boolean supplies the protocol's two permission choices; it is
// separate from AskUserQuestion's required structured updatedInput answers.
var workbuddyPermissionInteraction = nativeInteractionSpec{
	method: "can_use_tool",
	requestID: func(params map[string]any, frameID any) (string, error) {
		id, ok := frameID.(string)
		if !ok || id == "" || textOf(params["tool_use_id"]) == "null" || textOf(params["tool_use_id"]) == "" {
			return "", &bindingError{message: "WORKBUDDY_INTERACTION: original request and tool identities are required"}
		}
		return id, nil
	},
	summary: func(params map[string]any) string { return "Permission for " + textOf(params["tool_name"]) },
	options: func(map[string]any) any {
		return []any{
			map[string]any{"value": "true", "label": "Allow once", "decision": "accept"},
			map[string]any{"value": "false", "label": "Deny", "decision": "decline"},
		}
	},
	body: func(params map[string]any) map[string]any {
		return nativePickParams(params, "tool_name", "input", "tool_use_id", "agent_id", "blocked_path", "decision_reason")
	},
	reply: func(_ map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel {
			return map[string]any{"result": map[string]any{"allowed": false, "interrupt": true, "reason": "Permission request cancelled"}}, nil
		}
		switch choice.OptionID {
		case "true", "false":
			return map[string]any{"result": map[string]any{"allowed": choice.OptionID == "true"}}, nil
		default:
			return nil, fmt.Errorf("WORKBUDDY_INTERACTION: permission requires the original allowed boolean")
		}
	},
}

func workbuddyStreamHooks(argv []string) nativeHooks {
	identity := workbuddyIdentity(argv)
	return nativeHooks{
		transportPrefix: "WORKBUDDY_NATIVE", closedMessage: "Native output closed",
		envelope: func(frame map[string]any) map[string]any {
			return map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": frame["id"], "response": frame["result"],
			}}
		},
		observes: func(_ *nativePendingHold, message map[string]any) bool {
			return identity != "" && !streamSubagent(message) && message["type"] == "result" && message["session_id"] == identity
		},
	}
}

func workbuddyHoldPermission(client *nativeClient, value any) error {
	if getOf(value, "type") != "control_request" {
		return nil
	}
	request := objectOrEmpty(getOf(value, "request"))
	if request["subtype"] != "can_use_tool" {
		return &blockedError{message: "WORKBUDDY_INTERACTION_UNAVAILABLE: unsupported original control request"}
	}
	tool := textOf(request["tool_name"])
	if tool != "mcp__formal-gates__workspace" && tool != "mcp__formal-gates__submit_semantics" {
		return &blockedError{message: "WORKBUDDY_INTERACTION_UNAVAILABLE: original tool requires its native input contract: " + tool}
	}
	return client.holdInteraction(&workbuddyPermissionInteraction, map[string]any{
		"id": getOf(value, "request_id"), "method": request["subtype"],
	}, request)
}
