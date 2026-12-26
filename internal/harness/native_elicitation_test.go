package harness

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestNativeElicitationOriginalSchemaValues(t *testing.T) {
	for _, test := range []struct{ provider, method string }{{"devin", "elicitation/create"}, {"codex", "mcpServer/elicitation/request"}} {
		method := test.method
		t.Run(method, func(t *testing.T) {
			record := jsondoc.Object(decodeTestJSON(t, `{"method":"`+method+`","mode":"form","message":"  Original message\n ","requestedSchema":{"type":"object","title":"Root title","description":"Root description","required":["a-single","b-multi","c-enum","d-enums","e-text","f-number","g-integer","h-bool"],"properties":{
			"a-single":{"type":"string","title":"Single","description":"Single description","oneOf":[{"const":"wire-red","title":"Red title","description":"Red detail"},{"const":"wire-blue","title":"Blue title","description":"Blue detail"}]},
			"b-multi":{"type":"array","title":"Multiple","description":"Multiple description","minItems":1,"maxItems":2,"items":{"anyOf":[{"const":"wire-one","title":"One","description":"One detail"},{"const":"wire-two","title":"Two","description":"Two detail"},{"const":"wire-three","title":"Three","description":"Three detail"}]}},
			"c-enum":{"type":"string","title":"Enum","enum":["raw-a","raw-b"],"enumNames":["Label a","Label b"]},
			"d-enums":{"type":"array","title":"Enums","items":{"type":"string","enum":["a","b"]}},
			"e-text":{"type":"string","title":"Text"},"f-number":{"type":"number","title":"Number"},"g-integer":{"type":"integer","title":"Integer"},"h-bool":{"type":"boolean","title":"Boolean"},"i-optional":{"type":"string","title":"Optional"},
			"b-multi_option_1":{"type":"string","title":"Original literal key"},"b-multi_option_1_":{"type":"string","title":"Another literal key"}}}}`))
			record["options"] = nativeDecisionOptions([]any{"accept", "decline", "cancel"})
			projection := registeredNativeImplementation(t, test.provider).projectInteraction(record)
			calls := 0
			selection, err := readNativeInteraction(record, projection, func(value any) error {
				calls++
				form := value.(*mcp.Form)
				if form.Message != "  Original message\n \n\nRoot title\n\nRoot description\n\nMultiple\nMultiple description" {
					t.Fatal("root form text changed", form.Message)
				}
				fields := jsondoc.Object(form.RequestedSchema["properties"])
				if len(fields) != 14 || !slices.Equal(jsondoc.Strings(form.RequestedSchema["required"], ""), []string{"a-single", "c-enum", "e-text", "f-number", "g-integer", "h-bool"}) {
					t.Fatal("same original form lost fields or required flags", form.RequestedSchema)
				}
				single := jsondoc.Object(fields["a-single"])
				if options := mcp.FormOptions(single); len(options) != 2 || single["title"] != "Single" || single["description"] != "Single description" || jsondoc.Get(options[0], "description") != "Red detail" || jsondoc.Get(options[1], "description") != "Blue detail" {
					t.Fatal("option descriptions lost", single)
				}
				enum := mcp.FormOptions(jsondoc.Object(fields["c-enum"]))
				if len(enum) != 2 || jsondoc.Get(enum[0], "label") != "Label a" || jsondoc.Get(enum[1], "label") != "Label b" {
					t.Fatal("enum titles lost", enum)
				}
				response := map[string]any{
					"a-single": "2", "c-enum": "1", "e-text": "  free text\n original bytes  ", "f-number": 1.75, "g-integer": 17, "h-bool": false,
					"b-multi_option_1": "original scalar", "b-multi_option_1_": "another scalar",
				}
				optionValues := map[string]bool{"Multiple — One": true, "Multiple — Two": false, "Multiple — Three": true, "Enums — a": false, "Enums — b": true}
				optionDescriptions := map[string]string{"Multiple — One": "One detail", "Multiple — Two": "Two detail", "Multiple — Three": "Three detail"}
				seenOptions := map[string]bool{}
				for key, field := range fields {
					title := jsondoc.Text(jsondoc.Get(field, "title"))
					if selected, ok := optionValues[title]; ok {
						description, _ := jsondoc.Get(field, "description").(string)
						if _, exists := response[key]; exists || jsondoc.Get(field, "type") != "boolean" || description != optionDescriptions[title] {
							t.Fatal("array option lost its independent field or description", key, field)
						}
						seenOptions[title], response[key] = selected, selected
					}
				}
				if !maps.Equal(seenOptions, optionValues) {
					t.Fatal("array options changed", seenOptions)
				}
				reply, err := json.Marshal(map[string]any{"action": "accept", "content": response})
				if err != nil {
					t.Fatal(err)
				}
				return answerForm(t, form, reply)
			})
			if err != nil || calls != 1 {
				t.Fatal("expected one confirmation for the entire requested schema", calls, err)
			}
			answer, err := assembleNativeAnswer(record, projection, selection)
			want := decodeTestJSON(t, `{"a-single":"wire-blue","b-multi":["wire-one","wire-three"],"b-multi_option_1":"original scalar","b-multi_option_1_":"another scalar","c-enum":"raw-a","d-enums":["b"],"e-text":"  free text\n original bytes  ","f-number":1.75,"g-integer":17,"h-bool":false}`)
			if err != nil || !jsondoc.ValuesEqual(answer["answers"], want) {
				t.Fatal("form values changed", answer, err)
			}
		})
	}
}

func TestNativeElicitationKeepsOriginalChoices(t *testing.T) {
	record := jsondoc.Object(decodeTestJSON(t, `{"method":"elicitation/create","mode":"form","message":"Original","options":[{"value":"accept"}],"requestedSchema":{"properties":{"a-single":{"type":"string","oneOf":[{"const":"red","title":"Red title"},{"const":"blue","title":"Blue title"}]},"b-multiple":{"type":"array","items":{"anyOf":[{"const":"one","title":"One"},{"const":"two","title":"Two"},{"const":"three","title":"Three"}]}},"c-empty":{"type":"array","items":{"enum":["first","second"]}}}}}`))
	projection := registeredNativeImplementation(t, "devin").projectInteraction(record)
	selection := nativeSelection{Choice: 1, Values: []any{
		map[string]any{"choice": 2},
		map[string]any{"choices": []any{3, 1}},
		map[string]any{"choices": []any{}},
	}}
	answer, err := assembleNativeAnswer(record, projection, selection)
	if err != nil || !jsondoc.ValuesEqual(jsondoc.Get(answer, "answers"), decodeTestJSON(t, `{"a-single":"blue","b-multiple":["three","one"],"c-empty":[]}`)) {
		t.Fatal("original form values changed", answer, err)
	}
	view := nativeQuestionView(record, projection, 1)
	if jsondoc.Get(jsondoc.List(jsondoc.Get(jsondoc.List(view["fields"])[0], "options"))[1], "label") != "Blue title" {
		t.Fatal("CLI lost original choice title", view)
	}
}

func TestNativeElicitationScalarSelection(t *testing.T) {
	for _, item := range []struct {
		fieldType string
		raw       string
		want      any
	}{
		{"boolean", "false", false},
		{"integer", "9007199254740993", json.Number("9007199254740993")},
		{"number", "1.25", json.Number("1.25")},
		{"string", `"中文 \"原文\"\n第二行"`, "中文 \"原文\"\n第二行"},
	} {
		value, err := nativeElicitationScalarSelection(map[string]any{"type": item.fieldType}, json.RawMessage(item.raw))
		if err != nil || value != item.want {
			t.Fatal("original typed field changed", item, value, err)
		}
	}
}

func TestNativeElicitationRejectsInvalidSchemaSelections(t *testing.T) {
	for _, item := range []struct {
		property map[string]any
		value    string
	}{
		{map[string]any{"type": "boolean"}, "1"},
		{map[string]any{"type": "integer"}, "1.5"},
		{map[string]any{"type": "number"}, `"2"`},
		{map[string]any{"type": "number"}, "NaN"},
		{map[string]any{"type": "string", "enum": []any{"original"}}, `"original"`},
	} {
		if value, err := nativeElicitationScalarSelection(item.property, json.RawMessage(item.value)); err == nil {
			t.Fatal("invalid schema value accepted", item, value)
		}
	}
}

func TestNativeElicitationMultipleChoiceConstraints(t *testing.T) {
	property := jsondoc.Object(decodeTestJSON(t, `{"type":"array","minItems":1,"maxItems":2,"items":{"enum":["a","b","c"]}}`))
	for _, choices := range [][]any{{}, {1, 2, 3}, {1, 1}, {4}, {"1"}} {
		if _, err := nativeFormSelectedValue(property, map[string]any{"choices": choices}); err == nil {
			t.Fatal("accepted invalid native choice", choices)
		}
	}
	for _, choices := range [][]any{{1}, {2, 3}} {
		if _, err := nativeFormSelectedValue(property, map[string]any{"choices": choices}); err != nil {
			t.Fatal(choices, err)
		}
	}
}

func TestNativeElicitationArrayOmissionAndBounds(t *testing.T) {
	for _, tc := range []struct {
		name, failure                string
		required, explicit, selected bool
	}{
		{name: "optional array omitted"},
		{name: "required array omitted", required: true, failure: "minItems"},
		{name: "explicit empty array", explicit: true, failure: "minItems"},
		{name: "too many selected", explicit: true, selected: true, failure: "maxItems"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := jsondoc.Object(decodeTestJSON(t, `{"method":"elicitation/create","mode":"form","message":"Original","options":[{"value":"accept"}],"requestedSchema":{"properties":{"original":{"type":"array","minItems":1,"maxItems":1,"items":{"enum":["one","two"]}},"note":{"type":"string"}}}}`))
			if tc.required {
				jsondoc.Object(record["requestedSchema"])["required"] = []any{"original"}
			}
			projection := registeredNativeImplementation(t, "devin").projectInteraction(record)
			selection, err := readNativeInteraction(record, projection, func(value any) error {
				form := value.(*mcp.Form)
				response := map[string]any{"note": "answered separately"}
				for key := range jsondoc.Object(form.RequestedSchema["properties"]) {
					if key != "note" && tc.explicit {
						response[key] = tc.selected
					}
				}
				form.Content, _ = json.Marshal(response)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			answer, err := assembleNativeAnswer(record, projection, selection)
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatal("original choice constraints changed", answer, err)
				}
			} else if err != nil || !jsondoc.ValuesEqual(answer["answers"], map[string]any{"note": "answered separately"}) {
				t.Fatal("optional choice could not be omitted", answer, err)
			}
		})
	}
}

func TestNativeURLElicitationRemainsPending(t *testing.T) {
	record := map[string]any{"method": "mcpServer/elicitation/request", "mode": "url", "url": "https://example.org/original", "options": nativeDecisionOptions([]any{"accept", "decline", "cancel"})}
	run, directory := nativeRelayFixture(t, "codex", record)
	original := readCLIFile(t, nativePendingPath(directory))
	changed, err := RelayNativeInteractions(run, "original-host", nil, func(any) error {
		t.Fatal("URL elicitation was offered as a form")
		return nil
	}, nil)
	if changed || err == nil || !strings.Contains(err.Error(), "original host interaction") || readCLIFile(t, nativePendingPath(directory)) != original {
		t.Fatal("URL elicitation did not remain pending", changed, err)
	}
	if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
		t.Fatal("URL elicitation wrote an answer", err)
	}
}
