package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

func TestNativeConfirmationCarriesOriginalDecision(t *testing.T) {
	const message = "确认本次原操作\n\n原因：原执行需要重试。\n影响：只重试当前操作。"
	for _, channel := range []struct{ name, capabilities, method string }{
		{"standard", `{"elicitation":{"form":{}}}`, "elicitation/create"},
		{"extension", `{"extensions":{"openai/elicitation":{"form":{}}}}`, "openai/elicitation/create"},
		{"standard with legacy extension", `{"elicitation":{"form":{}},"extensions":{"openai/form":{}}}`, "elicitation/create"},
	} {
		for _, action := range []string{"accept", "decline", "cancel"} {
			for _, content := range []string{`{}`, `{"reason":""}`, `{"reason":"  任意说明🙂\n保留原文  "}`} {
				t.Run(channel.name+action+content, func(t *testing.T) {
					form := ConfirmationForm(message)
					wire := `{"id":1,"method":"initialize","params":{"capabilities":` + channel.capabilities + `}}` + "\n" +
						`{"id":2,"method":"tools/call","params":{"name":"original","arguments":{"identity":"current"}}}` + "\n" +
						`{"id":"formal-gates-confirmation-1","result":{"action":"` + action + `","content":` + content + `}}` + "\n"
					var out, diagnostics bytes.Buffer
					continued, requests := false, 0
					code := nativeFormPeer(t, wire, &out, &diagnostics, func(name string, args json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
						if name != "original" || string(args) != `{"identity":"current"}` {
							t.Fatal("confirmation left original operation", name, string(args))
						}
						if err := confirm(&form); err != nil {
							return nil, err
						}
						continued = true
						return nil, nil
					}, func(frame map[string]any) {
						requests++
						params := jsondoc.Object(frame["params"])
						schema := jsondoc.Object(params["requestedSchema"])
						fields := jsondoc.Object(schema["properties"])
						if frame["method"] != channel.method || frame["id"] != "formal-gates-confirmation-1" || params["message"] != message || len(fields) != 1 || !reflect.DeepEqual(fields["reason"], ConfirmationNoteField()) || !reflect.DeepEqual(schema["required"], []any{}) {
							t.Fatal("confirmation lost its display message, original host action, or optional note", frame)
						}
					})
					if code != 0 || diagnostics.Len() != 0 || requests != 1 || continued != (action == "accept") || form.Action != action || form.HostAction != action || string(form.RawContent) != content {
						t.Fatal("original decision changed or nonaccept continued", code, diagnostics.String(), continued, requests, form, out.String())
					}
					logical := form.Content
					if action != "accept" {
						logical = form.UnacceptedContent
					}
					var actual, original map[string]string
					if json.Unmarshal(logical, &actual) != nil || json.Unmarshal([]byte(content), &original) != nil || !reflect.DeepEqual(actual, original) {
						t.Fatal("original note changed", string(logical), content)
					}
				})
			}
		}
	}
}

func TestNativeConfirmationRejectsInvalidContentWithoutChangingHostAction(t *testing.T) {
	for _, extended := range []bool{false, true} {
		for _, sample := range []struct{ outer, content, want string }{
			{"accept", `{"reason":null}`, ""},
			{"accept", `{"reason":17}`, ""},
			{"accept", `{"other":"unoffered"}`, ""},
			{"accept", `{"response":"accept","reason":"保留"}`, ""},
			{"accept", `{"response":"decline","reason":"保留"}`, ""},
			{"decline", `{"reason":"拒绝"}`, "decline"},
			{"cancel", `{"reason":"取消"}`, "cancel"},
		} {
			t.Run(fmt.Sprint(extended)+sample.outer+sample.content, func(t *testing.T) {
				form := ConfirmationForm("当前决定")
				result := `{"action":"` + sample.outer + `","content":` + sample.content + `}`
				err := (&server{formSupported: !extended, extendedFormSupported: extended}).confirmAnswer(inboundFrame{Result: json.RawMessage(result)}, &form)
				if err == nil || form.Action != sample.want || form.HostAction != sample.outer || string(form.RawContent) != sample.content || sample.want != "" && len(form.Content) != 0 {
					t.Fatal("invalid acceptance or host rejection became approval", form, err)
				}
				if sample.want != "" && string(form.UnacceptedContent) != sample.content {
					t.Fatal("host rejection lost its note", form)
				}
			})
		}
		// An acceptance without the form's fields is no answer: nothing of it is recorded.
		t.Run(fmt.Sprint(extended)+"acceptnull", func(t *testing.T) {
			form := ConfirmationForm("当前决定")
			err := (&server{formSupported: !extended, extendedFormSupported: extended}).confirmAnswer(inboundFrame{Result: json.RawMessage(`{"action":"accept","content":null}`)}, &form)
			var unanswered *FormUnanswered
			if !errors.As(err, &unanswered) || !reflect.DeepEqual(form, ConfirmationForm("当前决定")) {
				t.Fatal("an empty acceptance was recorded as the user's answer", form, err)
			}
		})
	}
}

func TestNativeStandardChoicesPrecedeTheirOptionalNote(t *testing.T) {
	for _, sample := range []struct {
		name, choice, text, raw, note, label string
		properties                           map[string]any
		required, optionFields               []string
	}{
		{"material", "action", "reason", `{"action":"restore","file":"original.md"}`, "action-reason", "说明（选填）", map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"restore", "abort"}, "enumNames": []string{"恢复", "保留"}, "description": "original action"},
			"file":   map[string]any{"type": "string"}, "reason": ConfirmationNoteField(),
		}, []string{"action"}, nil},
		{"control", "choice", "reason", `{"choice":"fresh"}`, "choice-reason", "说明（选填）", map[string]any{
			"choice": map[string]any{"type": "string", "enum": []string{"fresh", "abort"}, "enumNames": []string{"重新开始", "保留"}}, "reason": ConfirmationNoteField(),
		}, []string{"choice"}, nil},
		{"decision group", "decision-000002-choice", "note", `{"decision-000001-choice":"CONFIRM","decision-000002-choice":"proceed"}`, "decision-000002-choice-note", "说明（选填）", map[string]any{
			"decision-000001-choice": map[string]any{"type": "string", "enum": []string{"CONFIRM", "DISMISS"}, "default": "CONFIRM"},
			"decision-000002-choice": map[string]any{"type": "string", "enum": []string{"proceed", "abort"}}, "note": ConfirmationNoteField(),
		}, []string{"decision-000001-choice", "decision-000002-choice"}, nil},
		{"multiple choice", "choice", "text", `{"option_1":true,"option_2":false}`, "option_2-text", "说明（选填）", map[string]any{
			"option_1": map[string]any{"type": "boolean", "title": "第一项"}, "option_2": map[string]any{"type": "boolean", "title": "第二项"}, "text": ConfirmationNoteField(),
		}, []string{}, []string{"option_1", "option_2"}},
		{"worker note", "落款", "落款备注", `{"落款":"North"}`, "落款-落款备注", "落款备注", map[string]any{
			"落款": map[string]any{"type": "string", "enum": []string{"North", "South"}}, "落款备注": map[string]any{"type": "string", "title": "落款备注"},
		}, []string{"落款"}, nil},
	} {
		for _, note := range []string{"", strings.Repeat("原文🙂", 500) + "\n  keep  "} {
			for _, action := range []string{"accept", "decline", "cancel"} {
				t.Run(sample.name+action+note[:min(len(note), 3)], func(t *testing.T) {
					form := Form{Message: sample.name, Questions: []FormChoiceText{{Choice: sample.choice, Text: sample.text, OptionFields: sample.optionFields}}, RequestedSchema: map[string]any{"type": "object", "properties": sample.properties, "required": sample.required}}
					original, _ := json.Marshal(form.RequestedSchema)
					var values map[string]any
					_ = json.Unmarshal([]byte(sample.raw), &values)
					if note != "" {
						values[sample.note] = note
					}
					raw, _ := json.Marshal(values)
					wire := `{"id":1,"method":"initialize","params":{"capabilities":{"elicitation":{"form":{}}}}}` + "\n" +
						`{"id":2,"method":"tools/call","params":{"name":"original","arguments":{"run":"original-run"}}}` + "\n" +
						`{"id":"formal-gates-confirmation-1","result":{"action":"` + action + `","content":` + string(raw) + `}}` + "\n"
					var output, diagnostics bytes.Buffer
					var confirmErr error
					code := nativeFormPeer(t, wire, &output, &diagnostics, func(name string, args json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
						if name != "original" || string(args) != `{"run":"original-run"}` {
							t.Fatal("question left original operation", name, string(args))
						}
						confirmErr = confirm(&form)
						return nil, confirmErr
					}, func(frame map[string]any) {
						fields := jsondoc.Object(jsondoc.Object(jsondoc.Object(frame["params"])["requestedSchema"])["properties"])
						for name, value := range values {
							field := jsondoc.Object(fields[name])
							if field["type"] == nil || field["type"] == "boolean" && reflect.TypeOf(value).Kind() != reflect.Bool {
								t.Fatal("reply does not belong to the displayed original fields", name, frame)
							}
						}
					})
					if code != 0 || diagnostics.Len() != 0 || (confirmErr == nil) != (action == "accept") || string(form.RawContent) != string(raw) || form.HostAction != action {
						t.Fatal("question response was lost or accepted incorrectly", form, confirmErr, output.String())
					}
					logical := form.Content
					if action != "accept" {
						logical = form.UnacceptedContent
					}
					var actual map[string]any
					if err := json.Unmarshal(logical, &actual); err != nil || actual[sample.text] != values[sample.note] {
						t.Fatal("note changed", string(logical), err)
					}
					for _, choice := range form.Questions[0].choiceFields() {
						if actual[choice] != values[choice] {
							t.Fatal("original choice lost its type or value", choice, string(logical))
						}
					}
					decoder := json.NewDecoder(&output)
					requests := 0
					for decoder.More() {
						var frame map[string]any
						if err := decoder.Decode(&frame); err != nil {
							t.Fatal(err)
						}
						if frame["method"] == nil {
							continue
						}
						requests++
						schema := jsondoc.Object(jsondoc.Object(frame["params"])["requestedSchema"])
						fields := jsondoc.Object(schema["properties"])
						keys := []string{}
						for key := range fields {
							keys = append(keys, key)
						}
						slices.Sort(keys)
						if frame["method"] != "elicitation/create" || frame["id"] != "formal-gates-confirmation-1" || len(fields) != len(sample.properties) {
							t.Fatal("standard form lost its original call or fields", frame)
						}
						if label := jsondoc.Object(fields[sample.note])["title"]; label != sample.label {
							t.Fatal("the optional note lost its original label", label)
						}
						note := slices.Index(keys, sample.note)
						for _, choice := range form.Questions[0].choiceFields() {
							field, _ := json.Marshal(fields[choice])
							want, _ := json.Marshal(sample.properties[choice])
							if !bytes.Equal(field, want) {
								t.Fatal("choice definition changed", string(field), string(want))
							}
							if slices.Index(keys, choice) > note {
								t.Fatal("the optional note is shown before a choice of its question", keys)
							}
						}
					}
					after, _ := json.Marshal(form.RequestedSchema)
					if requests != 1 || !bytes.Equal(original, after) {
						t.Fatal("original question changed or duplicated", requests, string(after))
					}
				})
			}
		}
	}
}

func TestNativeStandardReplyIsRetainedAfterContextExpires(t *testing.T) {
	for _, kind := range []string{"confirmation", "choice", "multiple"} {
		t.Run(kind, func(t *testing.T) {
			form := ConfirmationForm("当前决定")
			raw := `{"reason":"当前原文"}`
			if kind == "choice" {
				form = *choiceTextForm()
				raw = `{"choice":"DISMISS","choice-reason":"当前原文"}`
			} else if kind == "multiple" {
				form = Form{Questions: []FormChoiceText{{Choice: "choice", Text: "text", OptionFields: []string{"option_1"}}}, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"option_1": map[string]any{"type": "boolean", "title": "原选项"}, "text": ConfirmationNoteField()}}}
				raw = `{"option_1":false,"option_1-text":"当前原文"}`
			}
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(context.Canceled)
			call := &ToolCall{cancel: stop, scope: "original-run", earlyReplies: map[string]inboundFrame{}}
			s := &server{ctx: context.Background(), errout: io.Discard, formSupported: true, active: call, pendingConfirm: map[string]chan inboundFrame{}, pendingOutbound: map[string]outboundCall{}}
			s.encoder = json.NewEncoder(writerFunc(func(body []byte) (int, error) {
				var frame inboundFrame
				_ = json.Unmarshal(body, &frame)
				if frame.Method == "elicitation/create" {
					if string(frame.ID) != `"formal-gates-confirmation-1"` {
						t.Fatal("original waiter changed", string(frame.ID))
					}
					s.routeResponse(inboundFrame{ID: frame.ID, Result: json.RawMessage(`{"action":"accept","content":` + raw + `}`)})
					stop(context.Canceled)
				}
				return len(body), nil
			}))
			if err := s.confirmation(context.WithValue(ctx, ToolCallKey{}, call))(&form); err == nil || len(form.Content) != 0 || string(form.RawContent) != raw || form.HostAction != "accept" || !bytes.Contains(form.UnacceptedContent, []byte("当前原文")) || bytes.Contains(form.UnacceptedContent, []byte(`"response"`)) {
				t.Fatal("expired input was accepted or lost original evidence", form, err)
			}
		})
	}
}

// Hosts label a field without a title by its internal name.
func TestWorkerInputFieldsNeedUserFacingTitles(t *testing.T) {
	for _, test := range []struct {
		name     string
		field    map[string]any
		accepted bool
	}{
		{"titled", map[string]any{"type": "string", "title": "落款", "description": "写在信末的名字"}, true},
		{"description only", map[string]any{"type": "string", "description": "落款"}, false},
		{"blank title", map[string]any{"type": "string", "title": " "}, false},
		{"title a host would cut", map[string]any{"type": "string", "title": strings.Repeat("落款", 20)}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			form := Form{RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"signature": test.field}}}
			err := form.CheckTitles()
			if test.accepted != (err == nil) {
				t.Fatal("wrong title decision", err)
			}
			if err != nil && (!strings.Contains(err.Error(), `"signature"`) || !strings.Contains(err.Error(), "title written for the user")) {
				t.Fatal("the refusal does not say which field to name", err)
			}
		})
	}
}
