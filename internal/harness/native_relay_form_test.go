package harness

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"sort"
	"strconv"
	"testing"
)

type relayFormReply struct {
	picks  []int
	text   *string
	action string
}

// The peer reads the actual advertised options before answering the original
// request. The fixture is a protocol peer, not a native GUI or human response.
func relayFormPeer(t *testing.T, run, capability string, reply relayFormReply, multiple bool) (error, int) {
	t.Helper()
	in, writer := io.Pipe()
	reader, out := io.Pipe()
	t.Cleanup(func() { in.Close(); writer.Close(); reader.Close(); out.Close() })
	var stderr bytes.Buffer
	var callErr error
	var originalWire []byte
	done := make(chan int, 1)
	go func() {
		done <- ServeTools(in, out, &stderr, nil, func(_ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			changed, err := RelayNativeInteractions(run, "original-host", nil, func(value any) error {
				f := value.(*Form)
				err := confirm(value)
				if len(f.RawContent) > 0 && (f.Action != reply.action || !bytes.Equal(f.RawContent, originalWire)) {
					t.Error("original raw response changed", f.Action, string(f.RawContent), string(originalWire))
				}
				return err
			}, nil)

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
		fields := objectOrEmpty(getOf(getOf(frame["params"], "requestedSchema"), "properties"))
		values := map[string]any{}
		if frame["method"] == "openai/elicitation/create" {
			if len(fields) != 1 || getOf(fields["choice"], "type") != "array" {
				t.Fatal("same question split", frame)
			}
			suggestions := listOf(getOf(getOf(fields["choice"], "items"), "x-openai-suggestions"))
			want := []string{"Keep", "Apply", "Inspect", "Retain"}
			if !multiple {
				want = want[:2]
			}
			if len(suggestions) != len(want) {
				t.Fatal("original choices changed", suggestions)
			}
			for i, title := range want {
				if getOf(suggestions[i], "title") != title {
					t.Fatal("original label changed", suggestions)
				}
			}
			required := listOf(getOf(getOf(frame["params"], "requestedSchema"), "required"))
			if len(required) != 0 || getOf(fields["choice"], "minItems") != float64(0) {
				t.Fatal("ordinary input became mandatory decision", frame)
			}
			entries := []any{}
			for _, index := range reply.picks {
				entries = append(entries, getOf(suggestions[index], "const"))
			}
			if reply.text != nil {
				entries = append(entries, *reply.text)
			}
			values["choice"] = entries
		} else {
			if frame["method"] != "elicitation/create" {
				t.Fatal("unsupported route", frame)
			}
			if multiple {
				if len(fields) != 5 {
					t.Fatal("standard boolean schema changed", fields)
				}
				for i, title := range []string{"Keep", "Apply", "Inspect", "Retain"} {
					field := fields["option_"+strconv.Itoa(i+1)]
					if getOf(field, "type") != "boolean" || getOf(field, "title") != title {
						t.Fatal("standard labels/types changed", fields)
					}
				}
				for _, index := range reply.picks {
					values["option_"+strconv.Itoa(index+1)] = true
				}
			} else if len(fields) == 2 {
				if !reflect.DeepEqual(getOf(fields["choice"], "enum"), []any{"1", "2"}) || !reflect.DeepEqual(getOf(fields["choice"], "enumNames"), []any{"Keep", "Apply"}) {
					t.Fatal("standard original enum changed", fields)
				}
				if len(reply.picks) > 0 {
					values["choice"] = string(rune('1' + reply.picks[0]))
				}
			} else {
				t.Fatal("original fields changed", fields)
			}
			if reply.text != nil {
				values["text"] = *reply.text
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
			run, dir := nativeRelayFixture(t, record)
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
					if err, count := relayFormPeer(t, run, tc.capability, retry, tc.multiple); err != nil || count != 1 {
						t.Fatal("original question did not recover", err, count)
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
				want = append(want, getOf(options[index], "label"))
			}
			if tc.reply.text != nil && *tc.reply.text != "" {
				want = append(want, *tc.reply.text)
			}
			if !reflect.DeepEqual(getOf(getOf(getOf(answer, "answers"), "operation"), "answers"), want) || getOf(answer, "request_id") != "original-request" || textOf(getOf(answer, "connection")) != "1" || getOf(answer, "confirmation") != "original-host" {
				t.Fatal("original response changed", answer, want)
			}
			original := readCLIFile(t, nativeAnswerPath(dir))
			changed, err := RelayNativeInteractions(run, "original-host", nil, func(any) error { t.Error("answered original request reasked"); return nil }, nil)
			if err != nil || changed || readCLIFile(t, nativeAnswerPath(dir)) != original {
				t.Fatal("repeat changed original response", changed, err)
			}
		})
	}
}
