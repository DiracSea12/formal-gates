package harness

import (
	"context"
	"encoding/json"
	"maps"

	"formal-gates/internal/engine/vcs"
	proofcodec "formal-gates/internal/harness/proof"
)

const (
	workbuddyCommandCallback  = "formal-gates-command"
	workbuddyHookRequestField = "formalGatesHookRequest"
)

func workbuddyCommandHooks(request any) map[string]any {
	handoff := signedGrant(request).Handoff
	if handoff == nil || getOf(request, "nativeCommands") != true {
		return nil
	}
	matcher := nativeCommandTool
	if handoff.EditChecks {
		matcher = "(" + matcher + "|" + nativeWorkspaceTool + ")"
	}
	return map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": "^" + taskToolPrefix + matcher + "$", "hookCallbackIds": []string{workbuddyCommandCallback},
	}}}
}

type workbuddyCommandHook struct {
	request, call, tool string
	input               map[string]any
}

func workbuddyIsCommandHook(frame any) bool {
	request := getOf(frame, "request")
	return getOf(frame, "type") == "control_request" && getOf(request, "subtype") == "hook_callback" &&
		getOf(request, "callback_id") == workbuddyCommandCallback
}

func (journal *workbuddyTurnJournal) commandHook(frame any) (workbuddyCommandHook, error) {
	request := getOf(frame, "request")
	input := getOf(request, "input")
	tool, owned := taskToolName(nativeSelectionString(getOf(input, "tool_name")))
	frameID := nativeSelectionString(getOf(frame, "request_id"))
	callID := nativeSelectionString(getOf(request, "tool_use_id"))
	arguments, object := getOf(input, "tool_input").(map[string]any)
	current := journal.current()
	controller := signedGrant(journal.request).Handoff
	if controller == nil || getOf(journal.request, "nativeCommands") != true ||
		!owned || tool != nativeCommandTool && (tool != nativeWorkspaceTool || !controller.EditChecks) ||
		frameID == "" || callID == "" || getOf(input, "tool_use_id") != callID || !object ||
		getOf(input, "hook_event_name") != "PreToolUse" || getOf(input, "session_id") != journal.session ||
		!vcs.SamePath(nativeSelectionString(getOf(input, "cwd")), journal.cwd) ||
		current == nil || !current.started || current.terminal != nil || journal.interrupt != "" {
		return workbuddyCommandHook{}, &bindingError{message: "WORKBUDDY_BINDING: command hook differs from the current original session, input or tool"}
	}
	arguments = maps.Clone(arguments)
	delete(arguments, workbuddyHookRequestField)
	return workbuddyCommandHook{request: frameID, call: callID, tool: tool, input: arguments}, nil
}

func (live *workbuddyLiveTurns) answerCommandHook(client *nativeClient, frame any) error {
	hook, err := live.journal.commandHook(frame)
	id := nativeSelectionString(getOf(frame, "request_id"))
	if id == "" {
		return err
	}
	response := map[string]any{"request_id": id, "subtype": "success"}
	if err != nil {
		response["subtype"], response["error"] = "error", err.Error()
	} else {
		input := maps.Clone(hook.input)
		input[workbuddyHookRequestField] = hook.request
		response["response"] = map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "updatedInput": input}}
	}
	return client.send(map[string]any{"type": "control_response", "response": response})
}

func workbuddyCommandToolCall(ctx context.Context, directory, tool string, metadata, raw json.RawMessage) (json.RawMessage, string, string, error) {
	value, err := decodeNativeJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	input := objectOrEmpty(value)
	receipt := workbuddyCommandHook{request: nativeSelectionString(input[workbuddyHookRequestField]), tool: tool, input: input}
	delete(input, workbuddyHookRequestField)
	if receipt.request == "" {
		return nil, "", "", &bindingError{message: "WORKBUDDY_BINDING: command requires its original SDK hook receipt"}
	}
	turn, call, err := workbuddyMCPToolTurn(ctx, directory, tool, metadata, "", &receipt)
	if err != nil {
		return nil, "", "", err
	}
	if turn == "" || call == "" {
		return nil, "", "", &bindingError{message: "WORKBUDDY_BINDING: command lacks its original live tool use"}
	}
	arguments, err := proofcodec.CanonicalBody(input)
	return arguments, turn, call, err
}

func (turn *workbuddyNativeTurn) commandUse(message string, receipt workbuddyCommandHook) (string, error) {
	for _, use := range turn.tools {
		for _, hook := range use.hooks {
			if hook.request != receipt.request {
				continue
			}
			if hook.tool != receipt.tool || !proofcodec.ValuesEqual(hook.input, receipt.input) ||
				use.message != "" && (use.message != message || use.name != taskToolPrefix+receipt.tool) {
				return "", &bindingError{message: "WORKBUDDY_BINDING: command hook differs from its original MCP tool use or input"}
			}
			if use.message != "" {
				return use.id, nil
			}
			return "", nil // The assistant frame can still arrive on native stdout.
		}
	}
	return "", &bindingError{message: "WORKBUDDY_BINDING: command hook receipt does not belong to the current native input"}
}
