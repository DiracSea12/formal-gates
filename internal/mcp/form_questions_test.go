package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

func groupedNativeForm() *Form {
	return &Form{Message: "处置本次审查意见", Questions: []FormChoiceText{{Choice: "first-choice", Text: "first-note"}, {Choice: "second-choice", Text: "second-note"}}, RequestedSchema: map[string]any{
		"type": "object", "properties": map[string]any{
			"first-choice":  map[string]any{"type": "string", "title": "第 1/2 条：命令输入缺项", "enum": []string{"CONFIRM", "DISMISS"}, "enumNames": []string{"采纳", "不采纳"}},
			"first-note":    ConfirmationNoteField(),
			"second-choice": map[string]any{"type": "string", "title": "第 2/2 条：命令输出缺项", "enum": []string{"CONFIRM", "DISMISS"}, "enumNames": []string{"采纳", "不采纳"}},
			"second-note":   ConfirmationNoteField(),
		}, "required": []string{"first-choice", "second-choice"},
	}}
}

func TestNativeQuestionGroupUsesOneOriginalRequest(t *testing.T) {
	const note = "  原生说明\n🙂  "
	for _, scenario := range []struct {
		name, capabilities, method, action string
		extended, valid, incomplete        bool
	}{
		{name: "standard", capabilities: `{"elicitation":{"form":{}}}`, method: "elicitation/create", action: "accept", valid: true},
		{name: "extended", capabilities: `{"extensions":{"openai/elicitation":{"form":{}}}}`, method: "openai/elicitation/create", action: "accept", extended: true, valid: true},
		{name: "extended preferred", capabilities: `{"elicitation":{"form":{}},"extensions":{"openai/elicitation":{"form":{}}}}`, method: "openai/elicitation/create", action: "accept", extended: true, valid: true},
		{name: "cancel entire group", capabilities: `{"extensions":{"openai/elicitation":{"form":{}}}}`, method: "openai/elicitation/create", action: "cancel", extended: true},
		{name: "decline entire group", capabilities: `{"extensions":{"openai/elicitation":{"form":{}}}}`, method: "openai/elicitation/create", action: "decline", extended: true},
		{name: "incomplete final question", capabilities: `{"extensions":{"openai/elicitation":{"form":{}}}}`, method: "openai/elicitation/create", action: "accept", extended: true, incomplete: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			form := groupedNativeForm()
			logical := map[string]any{"first-choice": "CONFIRM", "first-note": note, "second-choice": "DISMISS"}
			content := logical
			if scenario.extended {
				schema, err := form.questionsSchema()
				if err != nil {
					t.Fatal(err)
				}
				properties := schema["properties"].(map[string]any)
				first := properties["first-choice"].(map[string]any)["items"].(map[string]any)["x-openai-suggestions"].([]map[string]any)[0]["const"].(string)
				second := properties["second-choice"].(map[string]any)["items"].(map[string]any)["x-openai-suggestions"].([]map[string]any)[1]["const"].(string)
				content = map[string]any{"first-choice": []string{first, note}, "second-choice": []string{second}}
				if scenario.incomplete {
					content["second-choice"] = []string{"用户仅输入了说明"}
				}
			} else {
				content = map[string]any{"first-choice": "CONFIRM", "first-choice-first-note": note, "second-choice": "DISMISS"}
			}
			raw, err := json.Marshal(content)
			if err != nil {
				t.Fatal(err)
			}
			wire := `{"id":1,"method":"initialize","params":{"capabilities":` + scenario.capabilities + `}}` + "\n" + `{"id":2,"method":"tools/call","params":{"name":"original","arguments":{"run":"original-run"}}}` + "\n" + `{"id":"formal-gates-confirmation-1","result":{"action":"` + scenario.action + `","content":` + string(raw) + `}}` + "\n"
			var output, diagnostics bytes.Buffer
			var confirmErr error
			code := nativeFormPeer(t, wire, &output, &diagnostics, func(name string, arguments json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
				if name != "original" || string(arguments) != `{"run":"original-run"}` {
					t.Fatal("group left its original call", name, string(arguments))
				}
				confirmErr = confirm(form)
				return nil, confirmErr
			})
			if code != 0 || diagnostics.Len() != 0 || (confirmErr == nil) != scenario.valid {
				t.Fatal(code, diagnostics.String(), confirmErr, output.String())
			}
			calls := 0
			decoder := json.NewDecoder(&output)
			for decoder.More() {
				var frame map[string]any
				if err := decoder.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if frame["method"] == nil {
					continue
				}
				calls++
				if frame["method"] != scenario.method || frame["id"] != "formal-gates-confirmation-1" {
					t.Fatal("group was split or rebound", frame)
				}
				params := jsondoc.Object(frame["params"])
				fields := jsondoc.Object(jsondoc.Object(params["requestedSchema"])["properties"])
				expectedFields := 4
				if scenario.extended {
					expectedFields = 2
				}
				if len(fields) != expectedFields || params["message"] != form.Message || strings.ContainsAny(fmt.Sprint(params["message"]), "\r\n") {
					t.Fatal("group duplicated question fields or added body text", params)
				}
				for i, key := range []string{"first-choice", "second-choice"} {
					field := jsondoc.Object(fields[key])
					if field["title"] != []string{"第 1/2 条：命令输入缺项", "第 2/2 条：命令输出缺项"}[i] || field["default"] != nil {
						t.Fatal("question order or title changed", field)
					}
					if scenario.extended && (field["type"] != "array" || jsondoc.Object(field["items"])["x-openai-suggestions"] == nil) {
						t.Fatal("extended question did not follow the advertised array protocol", field)
					}
				}
			}
			if calls != 1 {
				t.Fatal("group did not use exactly one request", calls)
			}
			if scenario.valid {
				var actual map[string]any
				if err := json.Unmarshal(form.Content, &actual); err != nil || !reflect.DeepEqual(actual, logical) {
					t.Fatal("per-question choice or raw text crossed", string(form.Content), err)
				}
			}
			if scenario.extended && !bytes.Equal(form.RawContent, raw) {
				t.Fatal("the original grouped wire response changed", string(form.RawContent))
			}
			if scenario.action != "accept" && len(form.Content) != 0 {
				t.Fatal("cancelled group exposed accepted content", string(form.Content))
			}
		})
	}
}
