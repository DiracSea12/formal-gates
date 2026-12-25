package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

// The peer answers only after reading the actual form request. EOF follows the
// tool result, except when the case disconnects while the form is pending.
func nativeFormPeer(t *testing.T, wire string, output, stderr *bytes.Buffer, call func(string, json.RawMessage, func(any) error, json.RawMessage) (any, error), beforeReply ...func(map[string]any)) int {
	t.Helper()
	frames := strings.SplitN(wire, "\n", 3)
	if len(frames) != 3 {
		t.Fatal("peer requires initialize, original call, and response")
	}
	return nativeFormRequestPeer(t, frames[0], frames[1], output, stderr, call, func(frame map[string]any) string {
		for _, check := range beforeReply {
			check(frame)
		}
		return frames[2]
	})
}

func nativeFormRequestPeer(t *testing.T, initialize, request string, output, stderr *bytes.Buffer, call func(string, json.RawMessage, func(any) error, json.RawMessage) (any, error), respond func(map[string]any) string) int {
	t.Helper()
	input, feed := io.Pipe()
	reader, writer := io.Pipe()
	t.Cleanup(func() {
		input.Close()
		feed.Close()
		reader.Close()
		writer.Close()
	})
	done := make(chan int, 1)
	go func() {
		code := serveContextTools(input, io.MultiWriter(output, writer), stderr, nil, call, nil)
		writer.Close()
		done <- code
	}()
	write := func(frame string) {
		t.Helper()
		if _, err := io.WriteString(feed, frame+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	decoder := json.NewDecoder(reader)
	read := func() map[string]any {
		t.Helper()
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	write(initialize)
	if frame := read(); frame["id"] != float64(1) || frame["result"] == nil {
		t.Fatal("initialization response changed", frame)
	}
	write(request)
	for {
		frame := read()
		if frame["method"] == nil {
			if frame["id"] != float64(2) {
				t.Fatal("result belongs to another original call", frame)
			}
			break
		}
		if frame["method"] == "notifications/cancelled" {
			if getOf(frame["params"], "requestId") != "formal-gates-confirmation-1" {
				t.Fatal("cancellation belongs to another form", frame)
			}
			continue
		}
		if (frame["method"] != "elicitation/create" && frame["method"] != "openai/elicitation/create") || frame["id"] != "formal-gates-confirmation-1" {
			t.Fatal("unexpected form request", frame)
		}
		reply := respond(frame)
		if strings.TrimSpace(reply) == "" {
			feed.Close()
		} else {
			write(reply)
		}
	}
	feed.Close()
	return <-done
}

func TestNativeFormReceivesOnlyItsHostResponseContent(t *testing.T) {
	content := `{"choice":"DEFER","reason":"Keep the reported limitation visible.\nRevisit after verification."}`
	for _, test := range []struct {
		name, response, problem string
		accepted                bool
	}{
		{"structured acceptance", `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":` + content + `}}`, "", true},
		{"permission acceptance has no answer", `{"id":"formal-gates-confirmation-1","result":{"action":"accept"}}`, "宿主没有返回用户的选择", false},
		{"null answer", `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":null}}`, "宿主没有返回用户的选择", false},
		{"array answer", `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":[]}}`, "宿主没有返回用户的选择", false},
		{"unknown action", `{"id":"formal-gates-confirmation-1","result":{"action":"later"}}`, "宿主没有返回用户的选择", false},
		{"host error", `{"id":"formal-gates-confirmation-1","error":{"code":-32001,"message":"Request timed out"}}`, "宿主没有返回用户的选择（原文：", false},
		{"decline", `{"id":"formal-gates-confirmation-1","result":{"action":"decline","content":` + content + `}}`, "not executed", false},
		{"cancel", `{"id":"formal-gates-confirmation-1","result":{"action":"cancel","content":` + content + `}}`, "not executed", false},
		{"disconnect", "", "not received", false},
		{"wrong response owner", `{"id":"another-form","result":{"action":"accept","content":` + content + `}}`, "another request", false},
		{"original call cancelled", `{"method":"notifications/cancelled","params":{"requestId":2}}`, "not executed", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			schema := map[string]any{
				"type": "object",
				"properties": map[string]any{
					"choice": map[string]any{"type": "string", "enum": []string{"CONFIRM", "DISMISS", "DEFER"}},
					"reason": map[string]any{"type": "string", "minLength": 1},
				},
				"required": []string{"choice", "reason"},
			}
			form := &Form{Message: "Review finding: select a disposition and provide your reason.", RequestedSchema: schema, Content: json.RawMessage(`{"stale":true}`)}
			wire := `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"elicitation":{"form":{}}}}}` + "\n" +
				`{"id":2,"method":"tools/call","params":{"name":"review","arguments":{"result":"original-result"}}}` + "\n" + test.response + "\n"
			var out, stderr bytes.Buffer
			executed := false
			code := nativeFormPeer(t, wire, &out, &stderr, func(name string, arguments json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
				if name != "review" || string(arguments) != `{"result":"original-result"}` {
					err := fmt.Errorf("original review call changed: %s %s", name, arguments)
					t.Error(err)
					return nil, err
				}
				if err := confirm(form); err != nil {
					return nil, err
				}
				executed = true
				return map[string]any{"answer": form.Content}, nil
			})
			if code != 0 || stderr.Len() != 0 || executed != test.accepted {
				t.Fatalf("code=%d executed=%v stderr=%s output=%s", code, executed, stderr.String(), out.String())
			}
			if test.accepted {
				if string(form.Content) != content {
					t.Fatalf("host response bytes changed: %s", form.Content)
				}
			} else if len(form.Content) != 0 || !strings.Contains(out.String(), test.problem) {
				t.Fatalf("rejected response leaked content or lost error: content=%s output=%s", form.Content, out.String())
			}
			if test.name == "decline" || test.name == "cancel" {
				if form.Action != test.name || string(form.UnacceptedContent) != content {
					t.Fatalf("unaccepted host response was not retained as evidence: action=%s content=%s", form.Action, form.UnacceptedContent)
				}
			} else if !test.accepted && (form.Action != "" || len(form.UnacceptedContent) != 0) {
				t.Fatalf("unrelated or absent response became evidence: action=%s content=%s", form.Action, form.UnacceptedContent)
			}
			requests := 0
			decoder := json.NewDecoder(&out)
			for decoder.More() {
				var frame map[string]any
				if err := decoder.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if frame["method"] != "elicitation/create" {
					continue
				}
				requests++
				params := objectOrEmpty(frame["params"])
				actualSchema, err := json.Marshal(params["requestedSchema"])
				if err != nil {
					t.Fatal(err)
				}
				originalSchema, err := json.Marshal(schema)
				if err != nil {
					t.Fatal(err)
				}
				if frame["id"] != "formal-gates-confirmation-1" || params["mode"] != "form" || params["message"] != form.Message || !bytes.Equal(actualSchema, originalSchema) {
					t.Fatalf("host did not receive the exact form: %v", frame)
				}
			}
			if requests != 1 {
				t.Fatalf("elicitation requests=%d", requests)
			}
		})
	}
}

func TestNativeFormLeavesBusinessValidationToItsCaller(t *testing.T) {
	wire := `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"elicitation":{"form":{}}}}}` + "\n" +
		`{"id":2,"method":"tools/call","params":{"name":"review","arguments":{}}}` + "\n" +
		`{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{}}}` + "\n"
	var out, stderr bytes.Buffer
	validated := false
	code := nativeFormPeer(t, wire, &out, &stderr, func(_ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		form := &Form{Message: "Choose your review disposition.", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string"}}, "required": []string{"choice"}}}
		if err := confirm(form); err != nil {
			return nil, err
		}
		if string(form.Content) != "{}" {
			err := fmt.Errorf("transport rewrote the original empty answer: %s", form.Content)
			t.Error(err)
			return nil, err
		}
		validated = true
		return nil, fmt.Errorf("the caller rejects a missing business choice")
	})
	if code != 0 || stderr.Len() != 0 || !validated || !strings.Contains(out.String(), "the caller rejects a missing business choice") {
		t.Fatalf("code=%d validation=%v stderr=%s output=%s", code, validated, stderr.String(), out.String())
	}
}

func choiceTextForm() *Form {
	return &Form{Message: "Original decision", Questions: []FormChoiceText{{Choice: "choice", Text: "reason"}}, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string", "title": "Decision", "enum": []string{"CONFIRM", "DISMISS", "DEFER"}, "enumNames": []string{"Adopt", "Dismiss", "Defer"}}, "reason": map[string]any{"type": "string", "description": "Dismiss and defer require a reason."}, "parallel": map[string]any{"type": "string"}}, "required": []string{"choice"}}}
}

func TestNativeChoiceTextPreservesOriginalInput(t *testing.T) {
	for _, tc := range []struct {
		name, wire, wantChoice, wantReason string
		valid                              bool
	}{
		{"accept without note", `{"choice":["@1"]}`, "CONFIRM", "", true},
		{"dismiss with note", `{"choice":["@2","  原文\n保留  "],"parallel":"independent"}`, "DISMISS", "  原文\n保留  ", true},
		{"text before option", `{"choice":[" raw note ","@3"]}`, "DEFER", " raw note ", true},
		{"business value as text", `{"choice":["CONFIRM"]}`, "", "CONFIRM", false},
		{"option with identical supplement", `{"choice":["@1","CONFIRM"]}`, "CONFIRM", "CONFIRM", true},
		{"free text", `{"choice":["Please change the proposal"]}`, "", "Please change the proposal", false},
		{"multiple original options", `{"choice":["@1","@3"]}`, "", "", false},
		{"duplicate option", `{"choice":["@1","@1"]}`, "", "", false},
		{"empty answer", `{"choice":[]}`, "", "", false},
		{"null entry", `{"choice":["@1",null]}`, "", "", false},
		{"string instead of array", `{"choice":"CONFIRM"}`, "", "", false},
		{"removed text field", `{"choice":["@1"],"reason":"not offered"}`, "", "", false},
		{"unknown field", `{"choice":["@1"],"other":"not offered"}`, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := choiceTextForm()
			tc.wire = nativeChoiceTextWire(t, f, tc.wire)
			f.RawContent = json.RawMessage(tc.wire)
			err := f.decodeQuestions()
			var unaccepted *FormReplyRequired
			if (err == nil) != tc.valid || err != nil && !errors.As(err, &unaccepted) {
				t.Fatal(err)
			}
			if string(f.RawContent) != tc.wire {
				t.Fatal("raw answer changed", string(f.RawContent))
			}
			if tc.wantChoice != "" || tc.wantReason != "" {
				var got struct{ Choice, Reason string }
				if json.Unmarshal(f.Content, &got) != nil || got.Choice != tc.wantChoice || got.Reason != tc.wantReason {
					t.Fatalf("logical reply=%s", f.Content)
				}
			}
		})
	}
}

func TestNativeChoiceTextUsesAdvertisedExtensionAndOriginalWaiter(t *testing.T) {
	for _, tc := range []struct {
		name, capability, action, content, method string
		valid                                     bool
	}{
		{"modern", "{\"extensions\":{\"openai/elicitation\":{\"form\":{}}}}", "accept", `{"choice":["@2","  native note  "]}`, "openai/elicitation/create", true},
		{"both extensions", `{"extensions":{"openai/form":{},"openai/elicitation":{"form":{}}}}`, "accept", `{"choice":["@2","  native note  "]}`, "openai/elicitation/create", true},
		{"standard with legacy extension", `{"elicitation":{"form":{}},"extensions":{"openai/form":{}}}`, "accept", `{"choice":"DISMISS","choice-reason":"  native note  "}`, "elicitation/create", true},
		{"cancel standard with legacy extension", `{"elicitation":{"form":{}},"extensions":{"openai/form":{}}}`, "cancel", `null`, "elicitation/create", false},
		{"legacy extension without standard", `{"extensions":{"openai/form":{}}}`, "", "", "", false},
		{"standard", "{\"elicitation\":{\"form\":{}}}", "accept", `{"choice":"DISMISS","choice-reason":"  native note  "}`, "elicitation/create", true},
		{"invalid modern capability", "{\"elicitation\":{\"form\":{}},\"extensions\":{\"openai/elicitation\":{\"form\":null}}}", "accept", `{"choice":"DISMISS","choice-reason":"  native note  "}`, "elicitation/create", true},
		{"cancel modern", "{\"extensions\":{\"openai/elicitation\":{\"form\":{}}}}", "cancel", `{"choice":["@2","  native note  "]}`, "openai/elicitation/create", false},
		{"decline modern", "{\"extensions\":{\"openai/elicitation\":{\"form\":{}}}}", "decline", `{"choice":["@2","  native note  "]}`, "openai/elicitation/create", false},
		{"free modern", "{\"extensions\":{\"openai/elicitation\":{\"form\":{}}}}", "accept", `{"choice":["new instruction"]}`, "openai/elicitation/create", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := choiceTextForm()
			extended := tc.method == "openai/elicitation/create"
			if extended {
				tc.content = nativeChoiceTextWire(t, f, tc.content)
			}
			wire := `{"id":1,"method":"initialize","params":{"capabilities":` + tc.capability + `}}` + "\n" + `{"id":2,"method":"tools/call","params":{"name":"original","arguments":{"identity":"original"}}}` + "\n"
			if tc.method != "" {
				wire += `{"id":"formal-gates-confirmation-1","result":{"action":"` + tc.action + `","content":` + tc.content + `}}` + "\n"
			}
			var out, stderr bytes.Buffer
			var confirmErr error
			code := nativeFormPeer(t, wire, &out, &stderr, func(name string, args json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
				if name != "original" || string(args) != `{"identity":"original"}` {
					err := fmt.Errorf("wrong original call: %s %s", name, args)
					t.Error(err)
					return nil, err
				}
				confirmErr = confirm(f)
				return nil, confirmErr
			})
			if code != 0 || stderr.Len() != 0 || (confirmErr == nil) != tc.valid {
				t.Fatal(code, stderr.String(), confirmErr, out.String())
			}
			count := 0
			decoder := json.NewDecoder(&out)
			for decoder.More() {
				var frame map[string]any
				if err := decoder.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if frame["method"] == nil {
					continue
				}
				count++
				if frame["method"] != tc.method || frame["id"] != "formal-gates-confirmation-1" {
					t.Fatal(frame)
				}
				params := objectOrEmpty(frame["params"])
				properties := objectOrEmpty(objectOrEmpty(params["requestedSchema"])["properties"])
				choice := objectOrEmpty(properties["choice"])
				if extended {
					if len(properties) != 2 || choice["type"] != "array" || objectOrEmpty(choice["items"])["x-openai-suggestions"] == nil || choice["default"] != nil {
						t.Fatal(properties)
					}
				} else {
					if len(properties) != 3 || !reflect.DeepEqual(choice["enum"], []any{"CONFIRM", "DISMISS", "DEFER"}) {
						t.Fatal(properties)
					}
				}
			}
			if tc.method == "" {
				if count != 0 || confirmErr == nil || !strings.Contains(confirmErr.Error(), "NATIVE_CONFIRMATION_UNAVAILABLE") || f.HostAction != "" {
					t.Fatal("unsupported host issued a question or recorded a decision", count, confirmErr, f.HostAction)
				}
				return
			}
			if count != 1 {
				t.Fatal("cancellation/failure retried", count)
			}
			if string(f.RawContent) != tc.content {
				t.Fatal("original response lost", string(f.RawContent))
			}
			if tc.valid && string(f.Content) != `{"choice":"DISMISS","reason":"  native note  "}` {
				t.Fatal("original choice or note changed", string(f.Content))
			}
			if tc.action == "cancel" && (f.Action != "cancel" || len(f.Content) != 0) {
				t.Fatal("cancelled form submitted an answer", f.Action, string(f.Content))
			}
		})
	}
}

func TestNativeChoiceTextRetainsLongUnicodeNote(t *testing.T) {
	f := choiceTextForm()
	note := "  " + strings.Repeat("文字🙂", 1500) + "\nlast line  "
	f.RawContent, _ = json.Marshal(map[string]any{"choice": []string{nativeChoiceTextSuggestion(t, f, 2), note}})
	if err := f.decodeQuestions(); err != nil {
		t.Fatal(err)
	}
	var got struct{ Choice, Reason string }
	if json.Unmarshal(f.Content, &got) != nil || got.Choice != "DEFER" || got.Reason != note {
		t.Fatal("long original note changed")
	}
}

func TestNativeChoiceTextLeavesOtherFormsOnStandardChannel(t *testing.T) {
	f := &Form{Message: "Original choice only", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string", "enum": []string{"confirm", "cancel"}}}, "required": []string{"choice"}}}
	wire := `{"id":1,"method":"initialize","params":{"capabilities":{"elicitation":{"form":{}},"extensions":{"openai/elicitation":{"form":{}}}}}}` + "\n" + `{"id":2,"method":"tools/call","params":{"name":"original","arguments":{}}}` + "\n" + `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{"choice":"confirm"}}}` + "\n"
	var out, stderr bytes.Buffer
	code := nativeFormPeer(t, wire, &out, &stderr, func(_ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		return nil, confirm(f)
	})
	if code != 0 || stderr.Len() != 0 || string(f.Content) != `{"choice":"confirm"}` || string(f.RawContent) != string(f.Content) || !strings.Contains(out.String(), `"method":"elicitation/create"`) || strings.Contains(out.String(), `"method":"openai/elicitation/create"`) {
		t.Fatal(code, stderr.String(), out.String())
	}
}

// A host with only the extension still shows a form without a choice field,
// with its original schema.
func TestNativeExtensionOnlyHostShowsPlainForm(t *testing.T) {
	f := &Form{Message: "Original confirmation", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"reason": map[string]any{"type": "string"}}, "required": []string{}}}
	wire := `{"id":1,"method":"initialize","params":{"capabilities":{"extensions":{"openai/elicitation":{"form":{}}}}}}` + "\n" + `{"id":2,"method":"tools/call","params":{"name":"original","arguments":{}}}` + "\n" + `{"id":"formal-gates-confirmation-1","result":{"action":"accept","content":{"reason":"note"}}}` + "\n"
	var out, stderr bytes.Buffer
	code := nativeFormPeer(t, wire, &out, &stderr, func(_ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
		return nil, confirm(f)
	})
	if code != 0 || stderr.Len() != 0 || f.Action != "accept" || string(f.Content) != `{"reason":"note"}` || !strings.Contains(out.String(), `"method":"openai/elicitation/create"`) || !strings.Contains(out.String(), `"requestedSchema":{"properties":{"reason":{"type":"string"}},"required":[],"type":"object"}`) {
		t.Fatal(code, stderr.String(), out.String())
	}
}

func nativeChoiceTextSuggestion(t *testing.T, f *Form, index int) string {
	t.Helper()
	schema, err := f.questionsSchema()
	if err != nil {
		t.Fatal(err)
	}
	suggestions := schema["properties"].(map[string]any)[f.Questions[0].Choice].(map[string]any)["items"].(map[string]any)["x-openai-suggestions"].([]map[string]any)
	return suggestions[index]["const"].(string)
}
func nativeChoiceTextWire(t *testing.T, f *Form, raw string) string {
	t.Helper()
	for i := 0; i < 3; i++ {
		marker, _ := json.Marshal(fmt.Sprintf("@%d", i+1))
		token, _ := json.Marshal(nativeChoiceTextSuggestion(t, f, i))
		raw = strings.ReplaceAll(raw, string(marker), string(token))
	}
	return raw
}

func TestNativeChoiceTextUsesStringMetadata(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		title, description       any
		hasTitle, hasDescription bool
	}{
		{name: "absent metadata"},
		{name: "null metadata", title: nil, description: nil},
		{name: "other metadata types", title: 17, description: false},
		{name: "empty strings", title: "", description: "", hasTitle: true, hasDescription: true},
		{name: "original metadata", title: "  原标题🙂  ", description: "  原说明\nkeep whitespace  ", hasTitle: true, hasDescription: true},
		{name: "title without description", title: "Decision", hasTitle: true},
		{name: "description without title", description: "Reason", hasDescription: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := choiceTextForm()
			properties := f.RequestedSchema["properties"].(map[string]any)
			choice := properties["choice"].(map[string]any)
			text := properties["reason"].(map[string]any)
			delete(choice, "title")
			delete(text, "description")
			if tc.name != "absent metadata" {
				choice["title"] = tc.title
				text["description"] = tc.description
			}
			original, err := json.Marshal(f.RequestedSchema)
			if err != nil {
				t.Fatal(err)
			}
			schema, err := f.questionsSchema()
			if err != nil {
				t.Fatal(err)
			}
			field := schema["properties"].(map[string]any)["choice"].(map[string]any)
			title, hasTitle := field["title"]
			description, hasDescription := field["description"]
			wantDescription := "选项最多选一个。"
			if tc.hasDescription {
				wantDescription += "\n\n" + tc.description.(string)
			}
			if hasTitle != tc.hasTitle || !hasDescription || hasTitle && title != tc.title || description != wantDescription {
				t.Fatal("optional metadata changed", field)
			}
			after, err := json.Marshal(f.RequestedSchema)
			if err != nil || !bytes.Equal(original, after) {
				t.Fatal("logical schema changed", string(original), string(after), err)
			}
			suggestions := field["items"].(map[string]any)["x-openai-suggestions"].([]map[string]any)
			if field["type"] != "array" || field["minItems"] != 1 || field["maxItems"] != 2 || !reflect.DeepEqual(schema["required"], []string{"choice"}) || suggestions[0]["title"] != "Adopt" {
				t.Fatal("original choice contract changed", schema)
			}
		})
	}
}

// The questions are ones real workers sent with titles, options or notes in
// place of field names.
func TestQuestionFieldErrorNamesTheFieldsToUse(t *testing.T) {
	style := `"style":{"type":"string","title":"说明风格","enum":["面向新读者","面向老读者"]}`
	signature := `"signature":{"type":"string","title":"落款","enum":["工具维护组","命令使用者"]}`
	notes := `"styleNote":{"type":"string","title":"说明风格备注（选填）"},"signatureNote":{"type":"string","title":"落款备注（选填）"}`
	for _, test := range []struct{ name, properties, questions, want string }{
		{"no note fields", style + "," + signature,
			`[{"choice":"说明风格","text":"面向新读者 / 面向老读者"},{"choice":"落款","text":"工具维护组 / 命令使用者"}]`,
			`questions item 1: choice "说明风格" does not name a choice field in requestedSchema.properties; this form has no note fields, so omit questions`},
		{"note fields", style + "," + signature + "," + notes,
			`[{"choice":"说明风格：面向新读者 / 面向老读者","text":"请选择说明风格，可附选填备注。"},{"choice":"落款：工具维护组 / 命令使用者","text":"请选择落款，可附选填备注。"}]`,
			`questions item 1: choice "说明风格：面向新读者 / 面向老读者" does not name a choice field in requestedSchema.properties; use field names: choice is one of ["signature" "style"], text is one of ["signatureNote" "styleNote"]; leave out choices without a note field`},
		{"later note", style + "," + signature + "," + notes,
			`[{"choice":"style","text":"styleNote"},{"choice":"signature","text":"请选择落款，可附选填备注。"}]`,
			`questions item 2: text "请选择落款，可附选填备注。" does not name a note field in requestedSchema.properties; use field names: choice is one of ["signature" "style"], text is one of ["signatureNote" "styleNote"]; leave out choices without a note field`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var form Form
			if err := json.Unmarshal([]byte(`{"requestedSchema":{"type":"object","properties":{`+test.properties+`},"required":["style","signature"]}}`), &form); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(test.questions), &form.Questions); err != nil {
				t.Fatal(err)
			}
			if _, err := form.standardSchema(); err == nil || err.Error() != test.want {
				t.Fatalf("got %v\nwant %s", err, test.want)
			}
		})
	}
}

func TestNativeChoiceTextKeepsMultipleSelectionWithOneOption(t *testing.T) {
	form := Form{
		Questions: []FormChoiceText{{Choice: "choice", Text: "note", OptionFields: []string{"only"}}},
		RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"only": map[string]any{"type": "boolean", "title": "Only option", "description": "  Original option detail  "},
			"note": map[string]any{"type": "string", "description": "  Original note detail\n🙂  "},
		}},
	}
	schema, err := form.questionsSchema()
	if err != nil {
		t.Fatal(err)
	}
	field := schema["properties"].(map[string]any)["choice"].(map[string]any)
	suggestions := getOf(field["items"], "x-openai-suggestions").([]map[string]any)
	if field["maxItems"] != 2 || field["description"] != "  Original note detail\n🙂  " || suggestions[0]["description"] != "  Original option detail  " {
		t.Fatal("multiple selection inherited a single-selection instruction", field)
	}
}

func TestNativeChoiceTextPreservesOptionDescriptions(t *testing.T) {
	for _, multiple := range []bool{false, true} {
		form := &Form{Questions: []FormChoiceText{{Choice: "choice", Text: "note"}}, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"choice": map[string]any{"type": "string", "oneOf": []any{map[string]any{"const": "original", "title": "原选项", "description": "  原选项说明\n🙂  "}}},
			"only":   map[string]any{"type": "boolean", "title": "原选项", "description": "  原选项说明\n🙂  "},
			"note":   map[string]any{"type": "string"},
		}}}
		if multiple {
			form.Questions[0].OptionFields = []string{"only"}
		}
		schema, err := form.questionsSchema()
		if err != nil {
			t.Fatal(err)
		}
		options := getOf(getOf(getOf(schema["properties"], "choice"), "items"), "x-openai-suggestions").([]map[string]any)
		if len(options) != 1 || getOf(options[0], "description") != "  原选项说明\n🙂  " || getOf(options[0], "title") != "原选项" || getOf(options[0], "const") != choiceTextOption(0) {
			t.Fatal("option description must remain with its original suggestion", schema)
		}
	}
}
