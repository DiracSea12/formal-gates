package harness

import (
	"fmt"
	"path/filepath"
	"slices"

	proofcodec "formal-gates/internal/harness/proof"
)

var dshInteractions = slices.Concat(acpInteractions, nativeInteractionSpecs{dshQuestionInteraction})

// The DSH user-questions answerer uses the native SDK's question and answer
// shapes. The ACP job also carries its original inbox claim and tool call.
var dshQuestionInteraction = nativeInteractionSpec{
	method: "user-question/ask",
	requestID: func(params map[string]any, _ any) (string, error) {
		id := nativeSelectionString(params["requestId"])
		if id == "" || len(listOf(params["questions"])) == 0 {
			return "", fmt.Errorf("DSH_INTERACTION: original question request and candidates are required")
		}
		return id, nil
	},
	summary: func(map[string]any) string { return "DSH user question" },
	options: func(map[string]any) any { return nil },
	body:    func(params map[string]any) map[string]any { return params },
	project: func(record map[string]any) nativeInteractionProjection {
		questions := listOf(record["questions"])
		return nativeInteractionProjection{
			questions: questions, optionKey: "label", multiSelectKey: "multiSelect", allowSkip: true,
			freeText: func(any) bool { return true },
			encode: func(responses []nativeQuestionAnswer) any {
				answers := make([]any, len(questions))
				for i, question := range questions {
					response := responses[i]
					answer := map[string]any{"id": getOf(question, "id"), "selected": response.Options}
					if response.Text != "" {
						answer["custom"] = response.Text
					}
					answers[i] = answer
				}
				return answers
			},
		}
	},
	reply: func(_ map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		if choice.Cancel {
			return map[string]any{"cancelled": true}, nil
		}
		if choice.Answers == nil {
			return nil, fmt.Errorf("DSH_INTERACTION: original questions require structured answers")
		}
		return map[string]any{"answers": choice.Answers}, nil
	},
}

func dshQuestionOwner(directory, session string, input map[string]any) error {
	claim, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return err
	}
	if input["sessionId"] != session || getOf(claim, "sessionId") != session ||
		nativeSelectionString(input["inputId"]) == "" || !proofcodec.ValuesEqual(input["inputId"], getOf(claim, "inputId")) ||
		!isIntegerLiteral(input["turn"]) || !proofcodec.ValuesEqual(input["turn"], getOf(claim, "turn")) {
		return fmt.Errorf("DSH_INTERACTION: native question differs from its original inbox claim")
	}
	return nil
}
