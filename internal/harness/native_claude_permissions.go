package harness

import (
	"fmt"
	"maps"
	"path/filepath"

	"formal-gates/internal/jsondoc"
)

func claudeInteractionSpec(method string, record map[string]any) *nativeInteractionSpec {
	if method != claudePermissionInteraction.method {
		return nil
	}
	if record["tool_name"] == "AskUserQuestion" {
		return &claudeQuestionInteraction
	}
	return &claudePermissionInteraction
}

// Claude's SDK permission response carries behavior and the original input.
// The control envelope binds that response to its original request_id.
var claudePermissionInteraction = nativeInteractionSpec{
	method:  "can_use_tool",
	project: nativeDecisionPermission,
	requestID: func(params map[string]any, frameID any) (string, error) {
		id, ok := frameID.(string)
		if !ok || id == "" || nativeSelectionString(params["tool_use_id"]) == "" || nativeSelectionString(params["session_id"]) == "" {
			return "", &bindingError{message: "CLAUDE_INTERACTION: original request, session and tool identities are required"}
		}
		return id, nil
	},
	summary: func(params map[string]any) string { return "Permission for " + jsondoc.Text(params["tool_name"]) },
	options: func(map[string]any) any {
		return []any{
			map[string]any{"value": "allow", "label": "Allow once", "decision": "accept"},
			map[string]any{"value": "deny", "label": "Deny", "decision": "decline"},
		}
	},
	body: func(params map[string]any) map[string]any {
		return params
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

var claudeQuestionInteraction = nativeInteractionSpec{
	method:    "can_use_tool",
	requestID: claudePermissionInteraction.requestID,
	summary:   func(map[string]any) string { return "AskUserQuestion" },
	options:   func(map[string]any) any { return nil },
	body:      claudePermissionInteraction.body,
	project:   nativeToolQuestion,
	reply: func(params map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel || choice.Decline {
			return map[string]any{"result": map[string]any{"behavior": "deny", "message": "Question declined", "interrupt": choice.Cancel}}, nil
		}
		if _, ok := choice.Answers.(map[string]any); !ok {
			return nil, fmt.Errorf("CLAUDE_INTERACTION: original questions require structured answers")
		}
		input, ok := params["input"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("CLAUDE_INTERACTION: original question input is required")
		}
		updated := maps.Clone(input)
		updated["answers"] = choice.Answers
		return map[string]any{"result": map[string]any{"behavior": "allow", "updatedInput": updated}}, nil
	},
}

func claudePrepareInput(client *nativeClient, request any, _ string, prompt string, selection map[string]any) error {
	frame, err := claudeFirstInput(client, request, prompt, selection, false)
	if err != nil {
		return err
	}
	return client.send(frame)
}

func claudeFirstInput(client *nativeClient, request any, prompt string, selection map[string]any, identify bool) (map[string]any, error) {
	if _, err := nativeControlRequest(client, "initialize"); err != nil {
		return nil, err
	}
	if claudeRequestedEffort(request) != "" {
		settings, err := nativeControlRequest(client, nativeSettingsControl)
		if err != nil {
			return nil, err
		}
		effort := claudeAppliedEffort(settings)
		if err := claudeCheckEffort(request, effort); err != nil {
			return nil, err
		}
		selection["reasoning_effort"] = effort
	}
	session, input := "", ""
	if continuation, err := claudeContinuationBinding(request); err != nil {
		return nil, err
	} else if continuation != nil {
		session, identify = continuation.Session, true
	}
	if identify {
		input = claudeContinuationInputID(request)
	}
	return claudeUserInput(prompt, session, input), nil
}

func claudeStreamHooks(_ []string) nativeHooks {
	return nativeHooks{
		transportPrefix: "CLAUDE_NATIVE", closedMessage: "Native output closed",
		evidence: nativeControlEvidence,
		envelope: func(frame map[string]any) map[string]any {
			return map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": frame["id"], "response": frame["result"],
			}}
		},
	}
}

func claudeHoldPermission(client *nativeClient, value any) error {
	switch jsondoc.Get(value, "type") {
	case "control_cancel_request":
		id := nativeSelectionString(jsondoc.Get(value, "request_id"))
		if id == "" {
			return &bindingError{message: "CLAUDE_INTERACTION: cancellation requires its original request identity"}
		}
		client.invalidatePendings(id)
		return nil
	case "control_request":
	default:
		return nil
	}
	request := jsondoc.Object(jsondoc.Get(value, "request"))
	tool := jsondoc.Text(request["tool_name"])
	spec := claudeInteractionSpec(nativeSelectionString(request["subtype"]), request)
	if spec == nil {
		return &blockedError{message: "CLAUDE_INTERACTION_UNAVAILABLE: original request requires its native input contract: " + tool}
	}
	if spec == &claudePermissionInteraction {
		if request["requires_user_interaction"] == true {
			return &blockedError{message: "CLAUDE_INTERACTION_UNAVAILABLE: original user interaction requires its native input contract: " + tool}
		}
		allowed, err := nativeToolRelayed(client.directory, tool)
		if err != nil {
			return err
		}
		if !allowed {
			return &blockedError{message: "CLAUDE_INTERACTION_UNAVAILABLE: original request requires its native input contract: " + tool}
		}
	}
	if _, ok := request["input"].(map[string]any); !ok {
		return &bindingError{message: "CLAUDE_INTERACTION: original tool input is required"}
	}
	identity, err := readJSONFile(filepath.Join(client.directory, "identity.json"))
	if err != nil {
		return err
	}
	params := maps.Clone(request)
	if metadata, ok := jsondoc.Entry(value, "_meta"); ok {
		params["_meta"] = metadata
	}
	params["session_id"] = jsondoc.Get(identity, "identity")
	return client.holdInteraction(spec, map[string]any{"id": jsondoc.Get(value, "request_id"), "method": spec.method}, params)
}
