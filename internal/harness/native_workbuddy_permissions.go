package harness

import (
	"fmt"
	"maps"

	"formal-gates/internal/jsondoc"
)

func workbuddyInteractionSpec(method string, record map[string]any) *nativeInteractionSpec {
	switch method {
	case workbuddyElicitationInteraction.method:
		return &workbuddyElicitationInteraction
	case workbuddyPermissionInteraction.method:
		if record["tool_name"] == "AskUserQuestion" {
			return &workbuddyQuestionInteraction
		}
		return &workbuddyPermissionInteraction
	default:
		return nil
	}
}

// WorkBuddy's bundled SdkPermissionClient emits control_request/can_use_tool
// with request_id, tool_name, input and tool_use_id. Its handleResponse reads
// response.allowed, reason, interrupt and updatedInput from a success reply.
// The allowed boolean supplies the protocol's two permission choices; it is
// separate from AskUserQuestion's required structured updatedInput answers.
var workbuddyPermissionInteraction = nativeInteractionSpec{
	method:  "can_use_tool",
	project: nativeDecisionPermission,
	requestID: func(params map[string]any, frameID any) (string, error) {
		id, ok := frameID.(string)
		if !ok || id == "" || jsondoc.Text(params["tool_use_id"]) == "null" || jsondoc.Text(params["tool_use_id"]) == "" {
			return "", &bindingError{message: "WORKBUDDY_INTERACTION: original request and tool identities are required"}
		}
		return id, nil
	},
	summary: func(params map[string]any) string { return "Permission for " + jsondoc.Text(params["tool_name"]) },
	options: func(map[string]any) any {
		return []any{
			map[string]any{"value": "true", "label": "Allow once", "decision": "accept"},
			map[string]any{"value": "false", "label": "Deny", "decision": "decline"},
		}
	},
	body: func(params map[string]any) map[string]any {
		return params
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

var workbuddyQuestionInteraction = nativeInteractionSpec{
	method:    "can_use_tool",
	requestID: workbuddyPermissionInteraction.requestID,
	summary:   func(map[string]any) string { return "AskUserQuestion" },
	options:   func(map[string]any) any { return nil },
	body:      workbuddyPermissionInteraction.body,
	project:   nativeToolQuestion,
	reply: func(_ map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel || choice.Decline {
			return map[string]any{"result": map[string]any{"allowed": false, "interrupt": choice.Cancel}}, nil
		}
		if _, ok := choice.Answers.(map[string]any); !ok {
			return nil, fmt.Errorf("WORKBUDDY_INTERACTION: original questions require structured answers")
		}
		return map[string]any{"result": map[string]any{"allowed": true, "updatedInput": map[string]any{"answers": choice.Answers}}}, nil
	},
}

// SdkElicitationClient replies to the outer request id. ElicitationService
// withdraws the form using the logical elicitation id and its owner session.
var workbuddyElicitationInteraction = nativeInteractionSpec{
	method:  "elicitation_create",
	project: nativeElicitationProjection,
	requestID: func(params map[string]any, frameID any) (string, error) {
		id := nativeSelectionString(frameID)
		session := nativeSelectionString(params["sessionId"])
		metadata := workbuddyElicitationMetadata(params)
		if id == "" || session == "" || nativeSelectionString(metadata["elicitationId"]) == "" ||
			nativeSelectionString(metadata["sessionId"]) != session ||
			nativeSelectionString(metadata["toolCallId"]) != nativeSelectionString(params["toolCallId"]) {
			return "", &bindingError{message: "WORKBUDDY_INTERACTION: original form request, session and elicitation identities are required"}
		}
		return id, nil
	},
	summary: func(params map[string]any) string { return jsondoc.Text(params["message"]) },
	options: func(map[string]any) any { return nativeDecisionOptions([]any{"accept", "decline", "cancel"}) },
	body:    workbuddyPermissionInteraction.body,
	reply:   nativeElicitationReply,
}

func workbuddyElicitationMetadata(params any) map[string]any {
	return jsondoc.Object(jsondoc.Get(jsondoc.Get(params, "_meta"), "codebuddy.ai"))
}

func workbuddyOrdinaryElicitation(request map[string]any) bool {
	schema := request["requestedSchema"]
	if _, ok := jsondoc.Get(schema, "properties").(map[string]any); !ok || request["mode"] != "form" || jsondoc.Get(schema, "type") != "object" {
		return false
	}
	// Dedicated WorkBuddy cards carry display data in the vendor metadata.
	for key := range workbuddyElicitationMetadata(request) {
		switch key {
		case "elicitationId", "sessionId", "toolCallId":
		default:
			return false
		}
	}
	return true
}

func workbuddyStreamHooks(argv []string) nativeHooks {
	return nativeHooks{
		transportPrefix: "WORKBUDDY_NATIVE", closedMessage: "Native output closed",
		evidence: nativeControlEvidence,
		envelope: func(frame map[string]any) map[string]any {
			return map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": frame["id"], "response": frame["result"],
			}}
		},
	}
}

func workbuddyWithdrawnRequest(client *nativeClient, channel, data any) string {
	client.stateMu.Lock()
	defer client.stateMu.Unlock()
	switch channel {
	case "permission":
		id := nativeSelectionString(jsondoc.Get(data, "requestId"))
		hold := client.holdByIDLocked(id)
		if hold != nil && hold.method == workbuddyPermissionInteraction.method && jsondoc.Get(data, "toolCallId") == hold.params["tool_use_id"] {
			return id
		}
	case "elicitation":
		id := nativeSelectionString(jsondoc.Get(data, "elicitationId"))
		session := nativeSelectionString(workbuddyElicitationMetadata(data)["sessionId"])
		if id != "" && session != "" {
			for _, hold := range client.holdings {
				if hold.method == workbuddyElicitationInteraction.method && hold.params["sessionId"] == session &&
					workbuddyElicitationMetadata(hold.params)["elicitationId"] == id {
					return hold.requestID
				}
			}
		}
	}
	return ""
}

func workbuddyHoldInteraction(client *nativeClient, value any) error {
	if jsondoc.Get(value, "type") == "control_notification" {
		if id := workbuddyWithdrawnRequest(client, jsondoc.Get(value, "channel"), jsondoc.Get(value, "data")); id != "" {
			client.invalidatePendings(id)
		}
		return nil
	}
	if jsondoc.Get(value, "type") != "control_request" {
		return nil
	}
	request := jsondoc.Object(jsondoc.Get(value, "request"))
	spec := workbuddyInteractionSpec(nativeSelectionString(request["subtype"]), request)
	if spec == nil {
		return &blockedError{message: "WORKBUDDY_INTERACTION_UNAVAILABLE: unsupported original control request"}
	}
	if spec == &workbuddyElicitationInteraction && !workbuddyOrdinaryElicitation(request) {
		return &blockedError{message: "WORKBUDDY_INTERACTION_UNAVAILABLE: the original elicitation requires its WorkBuddy card interface"}
	}
	tool := jsondoc.Text(request["tool_name"])
	if spec == &workbuddyPermissionInteraction {
		allowed, err := nativeToolRelayed(client.directory, tool)
		if err != nil {
			return err
		}
		if !allowed {
			return &blockedError{message: "WORKBUDDY_INTERACTION_UNAVAILABLE: original tool requires its native input contract: " + tool}
		}
	}
	params := maps.Clone(request)
	if metadata, ok := jsondoc.Entry(value, "_meta"); ok && spec != &workbuddyElicitationInteraction {
		params["_meta"] = metadata
	}
	return client.holdInteraction(spec, map[string]any{
		"id": jsondoc.Get(value, "request_id"), "method": request["subtype"],
	}, params)
}
