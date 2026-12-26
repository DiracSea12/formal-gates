package harness

import (
	"encoding/json"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestZcodeQuestionDecisionPreservesOriginalValues(t *testing.T) {
	question := func(text string, multiple bool, options ...any) any {
		return map[string]any{"question": text, "header": text, "multiSelect": multiple, "options": options}
	}
	option := func(value, label string) any { return map[string]any{"value": value, "label": label} }
	for _, tc := range []struct {
		name      string
		questions []any
		responses []nativeQuestionResponse
		content   any
		cancel    bool
	}{
		{"single", []any{question("Proceed?", false, option("yes", "Display yes"))}, []nativeQuestionResponse{{Choices: []int{1}}}, map[string]any{"answer": "yes"}, false},
		{"multiple", []any{question("First?", false, option("first", "Display first")), question("Second?", false, option("second", "Display second"))}, []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}, map[string]any{"answers": map[string]any{"First?": "first", "Second?": "second"}}, false},
		{"multiple_selections", []any{question("Select?", true, option("one", "Display one"), option("two", "Display two"))}, []nativeQuestionResponse{{Choices: []int{2, 1}}}, map[string]any{"answer": []any{"two", "one"}}, false},
		{"open_text", []any{question("Explain?", false)}, []nativeQuestionResponse{{Text: "original\ntext"}}, map[string]any{"answer": "original\ntext"}, false},
		{"mixed", []any{question("Select?", true, option("one", "Display one"), option("two", "Display two")), question("Explain?", false)}, []nativeQuestionResponse{{Choices: []int{1, 2}}, {Text: "original text"}}, map[string]any{"answers": map[string]any{"Select?": []any{"one", "two"}, "Explain?": "original text"}}, false},
		{"cancel", []any{
			question("First?", false, option("North dock", "North dock"), option("Blue box", "Blue box")),
			question("Second?", false, option("East gate", "East gate"), option("West gate", "West gate")),
		}, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{"sessionId": "session", "requestId": "question", "questions": tc.questions}
			if tc.cancel {
				params["toolName"] = "AskUserQuestion"
				params["turnId"] = "original-turn"
				params["toolCallId"] = "original-tool"
			}
			spec := zcodeUserInputInteraction
			hold := nativePendingHold{requestID: "question", method: spec.method, status: "pending", summary: spec.summary(params), options: spec.options(params), body: spec.body(params)}
			record := hold.pendingRecord(1)
			projection := registeredNativeImplementation(t, "zcode").projectInteraction(record)
			view := nativeQuestionView(record, projection, 1)
			for i, raw := range tc.questions {
				row := jsondoc.List(view["questions"])[i]
				if !jsondoc.ValuesEqual(jsondoc.Get(row, "multiSelect"), jsondoc.Get(raw, "multiSelect")) {
					t.Fatal("displayed selection cardinality differs from the original question")
				}
			}
			answer, err := assembleNativeAnswer(record, projection, nativeSelection{Responses: tc.responses, Cancel: tc.cancel})
			if err != nil || jsondoc.Get(answer, "request_id") != "question" {
				t.Fatal("original question binding lost", err)
			}
			payload, err := spec.reply(params, nativeAnswerChoice{Cancel: jsondoc.Get(answer, "cancel") == true, OptionID: jsondoc.Text(jsondoc.Get(answer, "option")), Answers: jsondoc.Get(answer, "answers")})
			if err != nil {
				t.Fatal(err)
			}
			wanted := map[string]any{"action": "accept", "content": tc.content}
			if tc.cancel {
				wanted = map[string]any{"action": "cancel"}
			}
			if !jsondoc.ValuesEqual(jsondoc.Get(payload, "result"), wanted) {
				t.Fatalf("original protocol reply=%s want=%s", mustCanonical(t, payload), mustCanonical(t, wanted))
			}
		})
	}
}

func TestZcodeNativeQuestionRelaysSelectionAndNote(t *testing.T) {
	const request = `{"requestId":"original-request","sessionId":"original-session","turnId":"original-turn","toolCallId":"original-tool","toolName":"AskUserQuestion","schema":{"toolName":"AskUserQuestion"},"questions":[{"question":"Which dock?","header":"Dock","options":[{"value":"North dock","label":"North dock","description":"North loading dock"},{"value":"Blue box","label":"Blue box","description":"Blue storage box"}]}]}`
	for _, tc := range []struct {
		name        string
		multiSelect bool
		action      string
		body        string
		want        string
	}{
		{"selection and note", false, "accept", `{"choice":"1","text":"  原备注\n第二行  "}`, `{"action":"accept","content":{"answer":"North dock","annotations":{"Which dock?":{"notes":"  原备注\n第二行  "}}}}`},
		{"empty note", false, "accept", `{"choice":"2","text":""}`, `{"action":"accept","content":{"answer":"Blue box"}}`},
		{"other answer", false, "accept", `{"text":"South dock"}`, `{"action":"accept","content":{"answer":"South dock"}}`},
		{"multiple choices and note", true, "accept", `{"option_1":true,"option_2":true,"text":" both "}`, `{"action":"accept","content":{"answer":["North dock","Blue box"],"annotations":{"Which dock?":{"notes":" both "}}}}`},
		{"declined", false, "decline", `{}`, `{"action":"decline"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "zcode")
			params := jsondoc.Object(decodeTestJSON(t, request))
			jsondoc.Object(jsondoc.List(params["questions"])[0])["multiSelect"] = tc.multiSelect
			frame := map[string]any{"id": "original-frame", "method": "interaction/requestUserInput", "params": params}
			spec := zcodeInteractions.lookup(frame["method"].(string), params)
			if err := f.client.holdInteraction(spec, frame, params); err != nil {
				t.Fatal(err)
			}
			forms := 0
			changed, err := RelayNativeInteractions(f.run, "test-host", nil, func(value any) error {
				forms++
				form := value.(*mcp.Form)
				if form.Message != "Which dock?" || len(form.Questions) != 1 || form.Questions[0].Text != "text" {
					t.Fatalf("original options and note must share one question: %+v", form)
				}
				form.Action, form.Content = tc.action, json.RawMessage(tc.body)
				return nil
			}, nil)
			if err != nil || !changed || forms != 1 || f.sent.Len() != 0 {
				t.Fatalf("one original question must queue one reply: changed=%v forms=%d err=%v wire=%q", changed, forms, err, f.sent.String())
			}
			frame["id"] = "resumed-frame"
			if err := f.client.holdInteraction(spec, frame, params); err != nil {
				t.Fatal(err)
			}
			if !f.client.deliverOneAnswer() || f.client.deliverOneAnswer() {
				t.Fatal("resumed request did not deliver exactly one reply")
			}
			want := decodeTestJSON(t, `{"id":"resumed-frame","result":`+tc.want+`}`)
			if got := decodeTestJSON(t, f.sent.String()); !jsondoc.ValuesEqual(got, want) {
				t.Fatalf("original protocol reply=%s want=%s", f.sent.String(), mustCanonical(t, want))
			}
		})
	}
}

func TestZcodeQuestionResponsesRespectDisplayedShape(t *testing.T) {
	question := map[string]any{"question": "Select?", "options": []any{map[string]any{"value": "one", "label": "Display one"}, map[string]any{"value": "two", "label": "Display two"}}}
	record := map[string]any{"method": zcodeUserInputMethod, "questions": []any{question}}
	for _, tool := range []string{"McpElicitation", "ExitPlanMode", "unknown"} {
		record["toolName"] = tool
		projection := registeredNativeImplementation(t, "zcode").projectInteraction(record)
		if projection.freeText(question) {
			t.Fatalf("%s did not offer a note", tool)
		}
	}
	delete(record, "toolName")
	for _, selection := range []nativeSelection{
		{Responses: []nativeQuestionResponse{{Choices: []int{1, 2}}}},
		{Responses: []nativeQuestionResponse{{Text: "not offered"}}},
		{Responses: []nativeQuestionResponse{{Choices: []int{3}}}},
		{Responses: []nativeQuestionResponse{{}}},
		{Decline: true, Cancel: true},
		{Decline: true, Choice: 1},
		{Decline: true, Responses: []nativeQuestionResponse{{Choices: []int{1}}}},
	} {
		if _, err := assembleNativeAnswer(record, registeredNativeImplementation(t, "zcode").projectInteraction(record), selection); err == nil {
			t.Fatal("undisplayed response accepted", selection)
		}
	}
}
