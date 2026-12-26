package harness

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestNativeRelayOriginalReplyOracle(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			record := map[string]any{"method": "mcpServer/elicitation/request", "mode": "form", "message": "Choose whether to answer", "options": nativeDecisionOptions([]any{"accept", "decline", "cancel"}), "requestedSchema": map[string]any{"properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []any{"text"}}}
			run, directory := nativeRelayFixture(t, "codex", record)
			original := readCLIFile(t, nativePendingPath(directory))
			calls := 0
			changed, err := RelayNativeInteractions(run, "original-mcp", nil, func(value any) error {
				calls++
				result, _ := json.Marshal(map[string]any{"action": action})
				return answerForm(t, value.(*mcp.Form), result)
			}, nil)
			if action == "cancel" {
				if changed || !errors.Is(err, mcp.FormActionError("cancel")) || calls != 1 {
					t.Fatal("dismissal did not remain pending", changed, calls, err)
				}
				if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
					t.Fatal("dismissal generated an answer", err)
				}
				if original != readCLIFile(t, nativePendingPath(directory)) {
					t.Fatal("dismissal modified the original pending request")
				}
				changed, err = RelayNativeInteractions(run, "reconnected-mcp", nil, func(any) error {
					t.Fatal("dismissed request was presented again")
					return nil
				}, nil)
				if changed || err != nil {
					t.Fatal("refresh changed the unanswered request", changed, err)
				}
				return
			}
			if err != nil || !changed || calls != 1 {
				t.Fatalf("original %s was not relayed: changed=%v calls=%d err=%v", action, changed, calls, err)
			}
			answer, err := readJSONFile(nativeAnswerPath(directory))
			if err != nil {
				t.Fatal(err)
			}
			for _, spec := range codexInteractionSpecs("thread", new(string)) {
				if spec.method != record["method"] {
					continue
				}
				wire, err := spec.reply(record, nativeAnswerChoice{Cancel: jsondoc.Get(answer, "cancel") == true, OptionID: jsondoc.Text(jsondoc.Get(answer, "option")), Answers: jsondoc.Get(answer, "answers")})
				if err != nil || jsondoc.Get(jsondoc.Get(wire, "result"), "action") != action || jsondoc.Get(jsondoc.Get(wire, "result"), "content") != nil {
					t.Fatalf("original action changed at wire boundary: %v %v", wire, err)
				}
			}
		})
	}
}

func TestNativeRelayOriginalQuestionOracle(t *testing.T) {
	message := "Original question\n\n" + strings.Repeat("完整内容 ", 100)
	label := strings.Repeat("原选项", 40)
	description := "This description changes which choice is appropriate."
	record := map[string]any{"method": "item/tool/requestUserInput", "questions": []any{map[string]any{"id": "choice", "question": message, "options": []any{map[string]any{"label": label, "description": description}}}}}
	run, _ := nativeRelayFixture(t, "codex", record)
	_, err := RelayNativeInteractions(run, "original-mcp", nil, func(value any) error {
		form := value.(*mcp.Form)
		if form.Message != message {
			t.Error("original question whitespace or text was changed")
		}
		schema, _ := json.Marshal(form.RequestedSchema)
		if !strings.Contains(string(schema), label) || !strings.Contains(string(schema), description) {
			t.Error("original option label or description was omitted")
		}
		return answerForm(t, form, json.RawMessage(`{"action":"accept","content":{"choice":"1"}}`))
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
}
