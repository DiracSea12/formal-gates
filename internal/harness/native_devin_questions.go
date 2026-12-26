package harness

import (
	"fmt"

	"formal-gates/internal/jsondoc"
)

// Devin PreToolUse merges hookSpecificOutput.updatedInput into the original
// tool input. Question answers retain selected labels separately from custom_text.
// https://docs.devin.ai/cli/extensibility/hooks/overview
var devinQuestionInteraction = nativeInteractionSpec{
	method: "PreToolUse",
	requestID: func(params map[string]any, _ any) (string, error) {
		session := nativeSelectionString(params["session_id"])
		tool := nativeSelectionString(params["tool_use_id"])
		if session == "" || tool == "" || params["hook_event_name"] != "PreToolUse" || params["tool_name"] != "ask_user_question" {
			return "", fmt.Errorf("DEVIN_INTERACTION: original session and question tool identities are required")
		}
		if len(jsondoc.List(jsondoc.Get(params["tool_input"], "questions"))) == 0 {
			return "", fmt.Errorf("DEVIN_INTERACTION: original questions are required")
		}
		return nativeSerializeID([]any{session, tool}), nil
	},
	summary: func(map[string]any) string { return "ask_user_question" },
	options: func(map[string]any) any { return nil },
	body:    func(params map[string]any) map[string]any { return params },
	project: func(record map[string]any) nativeInteractionProjection {
		questions := jsondoc.List(jsondoc.Get(record["tool_input"], "questions"))
		return nativeInteractionProjection{
			questions: questions, optionKey: "label", multiSelectKey: "multi_select", decline: true, allowSkip: true,
			inputIdentity: nativeInputIdentity{Session: nativeSelectionString(record["session_id"]), Call: nativeSelectionString(record["tool_use_id"])},
			freeText:      func(any) bool { return true },
			encode: func(responses []nativeQuestionAnswer) any {
				answers := map[string]any{}
				for i, question := range questions {
					response := responses[i]
					if len(response.Options) == 0 && response.Text == "" {
						continue
					}
					answer := map[string]any{"selected": response.Options}
					if response.Text != "" {
						answer["custom_text"] = response.Text
					}
					answers[jsondoc.Text(jsondoc.Get(question, "question"))] = answer
				}
				return answers
			},
		}
	},
	reply: func(_ map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel || choice.Decline {
			reason := "Question declined"
			if choice.Cancel {
				reason = "Question cancelled"
			}
			return map[string]any{"decision": "block", "reason": reason}, nil
		}
		answers, ok := choice.Answers.(map[string]any)
		if !ok || len(answers) == 0 {
			return nil, fmt.Errorf("DEVIN_INTERACTION: original questions require structured answers")
		}
		return map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse", "updatedInput": map[string]any{"answers": answers},
		}}, nil
	},
}

func devinInputFailures(directory, identity string) ([]nativeInputFailure, error) {
	calls, err := devinNativeCalls(directory, identity)
	if err != nil {
		return nil, err
	}
	var failures []nativeInputFailure
	for _, call := range calls {
		if call.Name != "ask_user_question" {
			continue
		}
		updates, err := jsondoc.Decode(call.Output)
		if err != nil {
			return nil, err
		}
		status, failed := "", false
		for _, item := range jsondoc.List(updates) {
			if original, ok := jsondoc.Get(jsondoc.Get(item, "update"), "status").(string); ok {
				status = original
				failed = failed || original == "failed"
			}
		}
		if failed {
			failures = append(failures, nativeInputFailure{Identity: nativeInputIdentity{Session: identity, Call: call.CallID}, Completed: status == "completed"})
		}
	}
	return failures, nil
}
