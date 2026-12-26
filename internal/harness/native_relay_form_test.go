package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestRelayNativeDSHChoiceAndSeparateNoteUseOneOriginalForm(t *testing.T) {
	const note = "  保留原文🙂\n多行备注  "
	const other = "  自选输入  "
	const question = "请选择本次交付演示使用的标签文本。"
	const instruction = "可附加备注，将原样记录到 README；留空表示无备注。"
	for _, extended := range []bool{false, true} {
		for _, tc := range []struct {
			name, action, custom, comment string
			pick, nullChoice              bool
			want                          string
		}{
			{"selection and comment", "accept", "", note, true, false, `[{"id":"demo_label","selected":["Blue box"]},{"id":"demo_note","selected":[],"custom":"  保留原文🙂\n多行备注  "}]`},
			{"blank comment", "accept", "", "", true, false, `[{"id":"demo_label","selected":["Blue box"]},{"id":"demo_note","selected":[]}]`},
			{"Other and comment", "accept", other, note, false, false, `[{"id":"demo_label","selected":[],"custom":"  自选输入  "},{"id":"demo_note","selected":[],"custom":"  保留原文🙂\n多行备注  "}]`},
			{"skip selection", "accept", "", note, false, false, `[{"id":"demo_label","selected":[]},{"id":"demo_note","selected":[],"custom":"  保留原文🙂\n多行备注  "}]`},
			{"null selection with comment", "accept", "", note, false, true, ""},
			{"cancel with partial input", "cancel", "", note, true, false, ""},
			{"all blank", "accept", "", "", false, false, ""},
		} {
			capabilities, method := `{"elicitation":{"form":{}}}`, "elicitation/create"
			if extended {
				capabilities, method = `{"extensions":{"openai/elicitation":{"form":{}}}}`, "openai/elicitation/create"
			}
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				record := map[string]any{"method": "user-question/ask", "requestId": "original-request", "questions": []any{
					map[string]any{"id": "demo_label", "header": "交付演示文本", "question": question, "options": []any{
						map[string]any{"label": "North dock", "description": "原 North dock 说明"},
						map[string]any{"label": "Blue box", "description": "原 Blue box 说明"},
					}},
					map[string]any{"id": "demo_note", "header": "备注（可选）", "question": instruction},
				}}
				run, dir := nativeRelayFixture(t, "dsh", record)
				before := readCLIFile(t, nativePendingPath(dir))
				var output, diagnostics bytes.Buffer
				var changed bool
				var relayErr error
				calls := 0
				code := nativeFormRequestPeer(t, `{"id":1,"method":"initialize","params":{"capabilities":`+capabilities+`}}`,
					`{"id":2,"method":"tools/call","params":{"name":"relay","arguments":{"request":"original-request"}}}`,
					&output, &diagnostics, func(name string, args json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
						if name != "relay" || string(args) != `{"request":"original-request"}` {
							t.Fatal("host form left the original consumer", name, string(args))
						}
						changed, relayErr = RelayNativeInteractions(run, "original-host", nil, confirm, nil)
						return nil, relayErr
					}, func(frame map[string]any) string {
						calls++
						params := jsondoc.Object(frame["params"])
						schema := jsondoc.Object(params["requestedSchema"])
						fields := jsondoc.Object(schema["properties"])
						if frame["method"] != method || params["message"] != "第1题：交付演示文本\n\n"+question+"\n\n第2题：备注（可选）\n\n"+instruction ||
							len(jsondoc.List(schema["required"])) != 0 || jsondoc.Get(fields["text_2"], "title") != "第2题：备注（可选）" || jsondoc.Get(fields["text_2"], "type") != "string" {
							t.Fatal("original independent note missing or became mandatory", frame)
						}
						content := map[string]any{}
						if tc.comment != "" {
							content["text_2"] = tc.comment
						}
						if extended {
							field := fields["choice_1"]
							options := jsondoc.List(jsondoc.Get(jsondoc.Get(field, "items"), "x-openai-suggestions"))
							if len(fields) != 2 || jsondoc.Get(field, "title") != "第1题：交付演示文本" || len(options) != 2 ||
								jsondoc.Get(options[0], "title") != "North dock" || jsondoc.Get(options[0], "description") != "原 North dock 说明" ||
								jsondoc.Get(options[1], "title") != "Blue box" || jsondoc.Get(options[1], "description") != "原 Blue box 说明" {
								t.Fatal("original extended options changed", frame)
							}
							entries := []any{}
							if tc.pick {
								entries = append(entries, jsondoc.Get(options[1], "const"))
							}
							if tc.custom != "" {
								entries = append(entries, tc.custom)
							}
							if tc.nullChoice {
								content["choice_1"] = nil
							} else if len(entries) > 0 {
								content["choice_1"] = entries
							}
						} else {
							field := fields["choice_1"]
							if len(fields) != 3 || jsondoc.Get(field, "title") != "第1题：交付演示文本" || jsondoc.Get(fields["choice_1-text_1"], "type") != "string" ||
								!reflect.DeepEqual(jsondoc.Get(field, "enumNames"), []any{"North dock", "Blue box"}) ||
								jsondoc.Get(field, "description") != "North dock\n原 North dock 说明\n\nBlue box\n原 Blue box 说明" {
								t.Fatal("original standard options or Other changed", frame)
							}
							if tc.nullChoice {
								content["choice_1"] = nil
							} else if tc.pick {
								content["choice_1"] = jsondoc.List(jsondoc.Get(field, "enum"))[1]
							}
							if tc.custom != "" {
								content["choice_1-text_1"] = tc.custom
							}
						}
						return mustCanonical(t, map[string]any{"id": frame["id"], "result": map[string]any{"action": tc.action, "content": content}})
					})
				if code != 0 || diagnostics.Len() != 0 || calls != 1 || before != readCLIFile(t, nativePendingPath(dir)) {
					t.Fatal("the original request changed or was split", code, diagnostics.String(), calls, output.String())
				}
				if tc.want == "" {
					if changed || relayErr == nil || tc.action == "cancel" && !errors.Is(relayErr, ErrNativeFormDismissed) {
						t.Fatal("unfinished input advanced the original request", changed, relayErr)
					}
					if _, err := os.Stat(nativeAnswerPath(dir)); !os.IsNotExist(err) {
						t.Fatal("unfinished input wrote an answer", err)
					}
					return
				}
				answer, err := readJSONFile(nativeAnswerPath(dir))
				if relayErr != nil || !changed || err != nil || jsondoc.Get(answer, "request_id") != "original-request" || jsondoc.Text(jsondoc.Get(answer, "connection")) != "1" ||
					!reflect.DeepEqual(jsondoc.Get(answer, "answers"), decodeTestJSON(t, tc.want)) {
					t.Fatal("answers crossed original DSH questions", changed, relayErr, answer, err)
				}
			})
		}
	}
}

type relayFormReply struct {
	picks  []int
	text   *string
	action string
}

func TestNativeQuestionPresentationPreservesOriginalMetadata(t *testing.T) {
	question := "完整原问题 <text>\n\n" + strings.Repeat("长问题🙂 ", 300)
	detail := "  ## 原计划\n- 比较两种方案\n- 保留原回退入口 🙂\n  "
	suggestionConst := func(index int) string { return "\x00formal-gates-option:" + strconv.Itoa(index+1) }
	options := []any{map[string]any{"label": "同名", "description": "  第一项原说明\n🙂  "}, map[string]any{"label": "同名", "description": "第二项原说明"}}
	for _, tc := range []struct{ header, detail, message string }{
		{header: "原短标题", message: question},
		{message: question},
		{header: "Plan review", detail: detail, message: question + "\n\n" + detail},
	} {
		for _, freeText := range []bool{false, true} {
			for _, multiple := range []bool{false, true} {
				record := map[string]any{"method": "item/tool/requestUserInput", "questions": []any{map[string]any{"id": "original-question", "header": tc.header, "question": question, "detail": tc.detail, "isOther": freeText, "multiSelect": multiple, "options": options}}}
				calls := 0
				selection, err := readNativeInteraction(record, registeredNativeImplementation(t, "codex").projectInteraction(record), func(value any) error {
					calls++
					form := value.(*mcp.Form)
					title, _ := form.RequestedSchema["title"].(string)
					if form.Message != tc.message || title != tc.header {
						t.Fatal("original title, question and supporting detail changed", form)
					}
					if freeText {
						return answerDisplayedForm(t, form, true, func(schema map[string]any) json.RawMessage {
							suggestions := jsondoc.List(jsondoc.Get(jsondoc.Get(jsondoc.Get(schema["properties"], "choice"), "items"), "x-openai-suggestions"))
							if len(suggestions) != len(options) {
								t.Fatal("original suggestions missing", suggestions)
							}
							for i, option := range suggestions {
								if jsondoc.Get(option, "title") != "同名" || jsondoc.Get(option, "description") != jsondoc.Get(options[i], "description") || jsondoc.Get(option, "const") != suggestionConst(i) {
									t.Fatal("suggestion lost original option metadata or identity", option)
								}
							}
							content := map[string]any{"choice": []any{suggestionConst(1), "  原备注\n🙂  "}}
							return json.RawMessage(mustCanonical(t, map[string]any{"action": "accept", "content": content}))
						})
					}
					fields := jsondoc.Object(form.RequestedSchema["properties"])
					if multiple {
						if jsondoc.Get(fields["option_2"], "description") != jsondoc.Get(options[1], "description") {
							t.Fatal("multiple option metadata changed", fields)
						}
						form.Content = json.RawMessage(`{"option_2":true}`)
					} else {
						entries := mcp.FormOptions(jsondoc.Object(fields["choice"]))
						for i, option := range entries {
							if jsondoc.Get(option, "label") != "同名" || jsondoc.Get(option, "description") != jsondoc.Get(options[i], "description") || jsondoc.Get(option, "value") != strconv.Itoa(i+1) {
								t.Fatal("scalar option metadata changed", option)
							}
						}
						form.Content = json.RawMessage(`{"choice":"2"}`)
					}
					return nil
				})
				if err != nil || calls != 1 || len(selection.Responses) != 1 || !reflect.DeepEqual(selection.Responses[0].Choices, []int{2}) || freeText && selection.Responses[0].Text != "  原备注\n🙂  " {
					t.Fatal("presentation changed original answer or split the question", selection, calls, err)
				}
			}
		}
	}
}

// The peer reads the actual advertised options before answering the original
// request. The fixture is a protocol peer, not a native GUI or human response.
func relayFormPeer(t *testing.T, run, capability string, reply relayFormReply, multiple bool) (error, int) {
	t.Helper()
	in, writer := io.Pipe()
	reader, out := io.Pipe()
	t.Cleanup(func() {
		in.Close()
		writer.Close()
		reader.Close()
		out.Close()
	})
	var stderr bytes.Buffer
	var callErr error
	var originalWire []byte
	done := make(chan int, 1)
	go func() {
		done <- serveContextTools(in, out, &stderr, nil, func(_ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			ask := func(value any) error {
				f := value.(*mcp.Form)
				err := confirm(value)
				if len(f.RawContent) > 0 && (f.Action != reply.action || !bytes.Equal(f.RawContent, originalWire)) {
					t.Error("original raw response changed", f.Action, string(f.RawContent), string(originalWire))
				}
				return err
			}
			changed, err := RelayNativeInteractions(run, "original-host", nil, ask, nil)
			callErr = err
			return map[string]any{"changed": changed}, err
		}, nil)
		out.Close()
	}()
	encoder := json.NewEncoder(writer)
	decoder := json.NewDecoder(reader)
	encode := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"capabilities": json.RawMessage(capability)}})
	var frame map[string]any
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "relay", "arguments": map[string]any{}}})
	forms := 0
	for {
		frame = nil
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == nil {
			break
		}
		forms++
		fields := jsondoc.Object(jsondoc.Get(jsondoc.Get(frame["params"], "requestedSchema"), "properties"))
		values := map[string]any{}
		if frame["method"] == "openai/elicitation/create" {
			if len(fields) != 1 || jsondoc.Get(fields["choice"], "type") != "array" {
				t.Fatal("same question split", frame)
			}
			description := jsondoc.Get(fields["choice"], "description")
			if !multiple && description != "选项最多选一个。" || multiple && description != nil {
				t.Fatal("original selection cardinality was not described", description)
			}
			suggestions := jsondoc.List(jsondoc.Get(jsondoc.Get(fields["choice"], "items"), "x-openai-suggestions"))
			want := []string{"Keep", "Apply", "Inspect", "Retain"}
			if !multiple {
				want = want[:2]
			}
			if len(suggestions) != len(want) {
				t.Fatal("original choices changed", suggestions)
			}
			for i, title := range want {
				if jsondoc.Get(suggestions[i], "title") != title {
					t.Fatal("original label changed", suggestions)
				}
			}
			required := jsondoc.List(jsondoc.Get(jsondoc.Get(frame["params"], "requestedSchema"), "required"))
			if len(required) != 0 || jsondoc.Get(fields["choice"], "minItems") != float64(0) {
				t.Fatal("ordinary input became mandatory decision", frame)
			}
			entries := []any{}
			for _, index := range reply.picks {
				entries = append(entries, jsondoc.Get(suggestions[index], "const"))
			}
			if reply.text != nil {
				entries = append(entries, *reply.text)
			}
			values["choice"] = entries
		} else {
			if frame["method"] != "elicitation/create" {
				t.Fatal("unsupported route", frame)
			}
			note := "choice-text"
			if multiple {
				note = "option_4-text"
				if len(fields) != 5 {
					t.Fatal("standard boolean schema changed", fields)
				}
				for i, title := range []string{"Keep", "Apply", "Inspect", "Retain"} {
					field := fields["option_"+strconv.Itoa(i+1)]
					if jsondoc.Get(field, "type") != "boolean" || jsondoc.Get(field, "title") != title {
						t.Fatal("standard labels/types changed", fields)
					}
				}
				for _, index := range reply.picks {
					values["option_"+strconv.Itoa(index+1)] = true
				}
			} else if len(fields) == 2 {
				if !reflect.DeepEqual(jsondoc.Get(fields["choice"], "enum"), []any{"1", "2"}) || !reflect.DeepEqual(jsondoc.Get(fields["choice"], "enumNames"), []any{"Keep", "Apply"}) {
					t.Fatal("standard original enum changed", fields)
				}
				if len(reply.picks) > 0 {
					values["choice"] = string(rune('1' + reply.picks[0]))
				}
			} else {
				t.Fatal("original fields changed", fields)
			}
			if reply.text != nil {
				values[note] = *reply.text
			}
		}
		originalWire, _ = json.Marshal(values)
		encode(map[string]any{"id": frame["id"], "result": map[string]any{"action": reply.action, "content": values}})
	}
	writer.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 {
		t.Fatal(code, stderr.String())
	}
	return callErr, forms
}

func TestRelayNativeQuestionKeepsChoiceAndTextOnOnePage(t *testing.T) {
	modern := `{"extensions":{"openai/elicitation":{"form":{}}}}`
	standard := `{"elicitation":{"form":{}}}`
	both := `{"elicitation":{"form":{}},"extensions":{"openai/elicitation":{"form":{}}}}`
	text := func(s string) *string { return &s }
	for _, tc := range []struct {
		name, capability string
		multiple         bool
		reply            relayFormReply
		valid            bool
	}{
		{"original selection and raw text", modern, false, relayFormReply{[]int{1}, text("  native\n原文🙂  "), "accept"}, true},
		{"text only", both, false, relayFormReply{nil, text("change plan"), "accept"}, true},
		{"numeric text only", modern, false, relayFormReply{nil, text("1"), "accept"}, true},
		{"original label as text", modern, false, relayFormReply{nil, text("Apply"), "accept"}, true},
		{"business value as text", modern, false, relayFormReply{nil, text("CONFIRM"), "accept"}, true},
		{"number beside selection", modern, false, relayFormReply{[]int{1}, text("2"), "accept"}, true},
		{"selection only", modern, false, relayFormReply{[]int{1}, nil, "accept"}, true},
		{"empty remains unsubmitted", modern, false, relayFormReply{nil, nil, "accept"}, false},
		{"empty custom remains unsubmitted", modern, false, relayFormReply{nil, text(""), "accept"}, false},
		{"two single options", modern, false, relayFormReply{[]int{1, 0}, nil, "accept"}, false},
		{"duplicate single option", modern, false, relayFormReply{[]int{1, 1}, nil, "accept"}, false},
		{"cancel", modern, false, relayFormReply{[]int{1}, text("kept"), "cancel"}, false},
		{"decline", modern, false, relayFormReply{[]int{1}, text("kept"), "decline"}, false},
		{"standard selection with text", standard, false, relayFormReply{[]int{1}, text("  native\n原文🙂  "), "accept"}, true},
		{"standard numeric text", standard, false, relayFormReply{nil, text("1"), "accept"}, true},
		{"invalid extension uses standard", `{"elicitation":{"form":{}},"extensions":{"openai/elicitation":{"form":null}}}`, false, relayFormReply{[]int{1}, text("2"), "accept"}, true},
		{"no capability", `{}`, false, relayFormReply{[]int{1}, nil, "accept"}, false},
		{"generic multiple set preserves original order", modern, true, relayFormReply{[]int{3, 1, 0}, text("1"), "accept"}, true},
		{"generic multiple text only", modern, true, relayFormReply{nil, text("2"), "accept"}, true},
		{"generic multiple duplicate", modern, true, relayFormReply{[]int{1, 1}, nil, "accept"}, false},
		{"generic multiple cancellation", modern, true, relayFormReply{[]int{3, 0}, text("kept"), "cancel"}, false},
		{"generic standard booleans", standard, true, relayFormReply{[]int{3, 1, 0}, text("1"), "accept"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := []any{map[string]any{"label": "Keep"}, map[string]any{"label": "Apply"}}
			if tc.multiple {
				options = append(options, map[string]any{"label": "Inspect"}, map[string]any{"label": "Retain"})
			}
			// Generic relay multiSelect coverage does not assert that Codex offers this type.
			record := map[string]any{"method": "item/tool/requestUserInput", "questions": []any{map[string]any{"id": "operation", "question": "Original operation", "isOther": true, "multiSelect": tc.multiple, "options": options}}}
			run, dir := nativeRelayFixture(t, "codex", record)
			pending := readCLIFile(t, nativePendingPath(dir))
			err, forms := relayFormPeer(t, run, tc.capability, tc.reply, tc.multiple)
			expectedForms := 1
			if tc.capability == `{}` {
				expectedForms = 0
			}
			if (err == nil) != tc.valid || forms != expectedForms {
				t.Fatal(err, forms)
			}
			if pending != readCLIFile(t, nativePendingPath(dir)) {
				t.Fatal("original pending request changed")
			}
			if !tc.valid {
				if _, err := os.Stat(nativeAnswerPath(dir)); !os.IsNotExist(err) {
					t.Fatal("unaccepted input wrote answer", err)
				}
				if tc.reply.action == "cancel" || tc.reply.action == "decline" {
					retry := relayFormReply{[]int{0}, text("  retry original  "), "accept"}
					if tc.reply.action == "cancel" {
						if err, count := relayFormPeer(t, run, tc.capability, retry, tc.multiple); err != nil || count != 0 {
							t.Fatal("automatic progress displayed a dismissed form", err, count)
						}
						material, err := NativeRequestPayloadDirectory(run, 1)
						if err != nil {
							t.Fatal(err)
						}
						if err := ReopenNativeForm(material, host.Call{}); err != nil {
							t.Fatal(err)
						}
					}
					if err, count := relayFormPeer(t, run, tc.capability, retry, tc.multiple); err != nil || count != 1 {
						t.Fatal("original question did not recover", err, count)
					}
					answer, err := readJSONFile(nativeAnswerPath(dir))
					values := jsondoc.Get(jsondoc.Get(jsondoc.Get(answer, "answers"), "operation"), "answers")
					if err != nil || jsondoc.Get(answer, "request_id") != "original-request" || jsondoc.Text(jsondoc.Get(answer, "connection")) != "1" || !reflect.DeepEqual(values, []any{"Keep", "  retry original  "}) {
						t.Fatal("reopened question changed the original request or answer", answer, err)
					}
				}
				return
			}
			answer, err := readJSONFile(nativeAnswerPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			want := []any{}
			indices := append([]int(nil), tc.reply.picks...)
			sort.Ints(indices)
			for _, index := range indices {
				want = append(want, jsondoc.Get(options[index], "label"))
			}
			if tc.reply.text != nil && *tc.reply.text != "" {
				want = append(want, *tc.reply.text)
			}
			if !reflect.DeepEqual(jsondoc.Get(jsondoc.Get(jsondoc.Get(answer, "answers"), "operation"), "answers"), want) || jsondoc.Get(answer, "request_id") != "original-request" || jsondoc.Text(jsondoc.Get(answer, "connection")) != "1" || jsondoc.Get(answer, "confirmation") != "original-host" {
				t.Fatal("original response changed", answer, want)
			}
			original := readCLIFile(t, nativeAnswerPath(dir))
			changed, err := RelayNativeInteractions(run, "original-host", nil, func(any) error {
				t.Error("answered original request reasked")
				return nil
			}, nil)
			if err != nil || changed || readCLIFile(t, nativeAnswerPath(dir)) != original {
				t.Fatal("repeat changed original response", changed, err)
			}
		})
	}
}
