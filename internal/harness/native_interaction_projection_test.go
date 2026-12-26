package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/jsondoc"
)

func TestNativeQuestionCodecUsesOriginalProvider(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	request := map[string]any{"type": "control_request", "request_id": "original-question", "request": map[string]any{
		"subtype": "can_use_tool", "session_id": "original-session", "tool_name": "AskUserQuestion", "tool_use_id": "original-tool",
		"input": map[string]any{"questions": []any{map[string]any{"question": "Original?"}}},
	}}
	if err := workbuddyHoldInteraction(f.client, request); err != nil {
		t.Fatal(err)
	}
	records, err := readNativePendings(f.job)
	if err != nil || len(records) != 1 {
		t.Fatal("missing original held question", records, err)
	}
	record := jsondoc.Object(records[0])
	implementation, err := readNativeInteractionImplementation(f.job)
	if err != nil {
		t.Fatal(err)
	}
	if record["session_id"] != "original-session" || implementation.interactionSpec("can_use_tool", record) != &workbuddyQuestionInteraction {
		t.Fatal("saved WorkBuddy question did not select its original codec", record)
	}
}

// Both host form formats must deliver the same original protocol values.
func TestNativeQuestionFormsPreserveOriginalReply(t *testing.T) {
	codex := codexInteractionSpecs("thread", new(string)).lookup("item/tool/requestUserInput", nil)
	for _, tc := range []struct {
		name     string
		provider string
		spec     *nativeInteractionSpec
		params   string
		picks    []int
		note     string
		freeText bool
		want     string
	}{
		{
			name: "codex-label", provider: "codex", spec: codex,
			params: `{"questions":[{"id":"original-q","question":"Original question?\n  detail","header":"Original header","options":[{"label":"Visible A","description":"Detail A"},{"label":"Visible B","description":"Detail B"}]}]}`,
			picks:  []int{1},
			want:   `{"answers":{"original-q":{"answers":["Visible B"]}}}`,
		},
		{
			name: "workbuddy-label-and-text", provider: "workbuddy", spec: &workbuddyQuestionInteraction,
			params: `{"tool_name":"AskUserQuestion","tool_use_id":"original-tool","input":{"questions":[{"question":"Original question?\n  detail","header":"Original header","multiSelect":true,"options":[{"label":"Visible A","description":"Detail A"},{"label":"Visible B","description":"Detail B"}]}]}}`,
			picks:  []int{0, 1}, note: " exact\ntext ", freeText: true,
			want: `{"allowed":true,"updatedInput":{"answers":{"Original question?\n  detail":"Visible A, Visible B,  exact\ntext "}}}`,
		},
		{
			name: "claude-label-and-text", provider: "claude", spec: &claudeQuestionInteraction,
			params: `{"session_id":"original-session","tool_name":"AskUserQuestion","tool_use_id":"original-tool","requires_user_interaction":true,"input":{"metadata":{"source":"original-source"},"questions":[{"question":"Original question?\n  detail","header":"Original header","multiSelect":true,"options":[{"label":"Visible A","description":"Detail A"},{"label":"Visible B","description":"Detail B"}]}]}}`,
			picks:  []int{0, 1}, note: " exact\ntext ", freeText: true,
			want: `{"behavior":"allow","updatedInput":{"metadata":{"source":"original-source"},"questions":[{"question":"Original question?\n  detail","header":"Original header","multiSelect":true,"options":[{"label":"Visible A","description":"Detail A"},{"label":"Visible B","description":"Detail B"}]}],"answers":{"Original question?\n  detail":"Visible A, Visible B,  exact\ntext "}}}`,
		},
		{
			name: "zcode-values", provider: "zcode", spec: &zcodeUserInputInteraction,
			params: `{"questions":[{"question":"Original question?\n  detail","header":"Original header","multiSelect":true,"options":[{"value":"wire-A","label":"Visible A","description":"Detail A"},{"value":"wire-B","label":"Visible B","description":"Detail B"}]}]}`,
			picks:  []int{0, 1},
			want:   `{"action":"accept","content":{"answer":["wire-A","wire-B"]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := jsondoc.Object(decodeTestJSON(t, tc.params))
			var originalDigest string
			entries := []string{"form"}
			if tc.freeText {
				entries = append(entries, "extended-form")
			}
			for _, entry := range entries {
				t.Run(entry, func(t *testing.T) {
					run := t.TempDir()
					directory := filepath.Join(run, "jobs", "original")
					hold := &nativePendingHold{requestID: "original-request", method: tc.spec.method, frameID: "original-frame", params: params, spec: tc.spec, status: "pending", summary: tc.spec.summary(params), options: tc.spec.options(params), body: tc.spec.body(params)}
					writePendingsFile(t, directory, tc.provider, mustCanonical(t, hold.pendingRecord(7)))
					pendingBytes, err := os.ReadFile(nativePendingPath(directory))
					if err != nil {
						t.Fatal(err)
					}
					var shown, stderr bytes.Buffer
					if code := NativeShow(run, &shown, &stderr); code != 0 {
						t.Fatalf("show exit=%d: %s", code, &stderr)
					}
					var views []map[string]any
					if err := json.Unmarshal(shown.Bytes(), &views); err != nil || len(views) != 1 {
						t.Fatal("original question not shown", shown.String(), err)
					}
					rows := jsondoc.List(views[0]["questions"])
					if len(rows) != 1 {
						t.Fatal("original question count changed", rows)
					}
					row := rows[0]
					if jsondoc.Get(row, "text") != "Original question?\n  detail" || jsondoc.Get(row, "header") != "Original header" || jsondoc.Get(row, "freeText") != tc.freeText {
						t.Fatal("question presentation changed", row)
					}
					options := jsondoc.List(jsondoc.Get(row, "options"))
					if len(options) != 2 {
						t.Fatal("original option count changed", options)
					}
					for i, option := range options {
						if jsondoc.Get(option, "label") != []string{"Visible A", "Visible B"}[i] || jsondoc.Get(option, "description") != []string{"Detail A", "Detail B"}[i] {
							t.Fatal("original option presentation changed", option)
						}
					}
					response := nativeQuestionResponse{Text: tc.note}
					for _, pick := range tc.picks {
						response.Choices = append(response.Choices, pick+1)
					}
					candidate, err := prepareHeldTest(t, directory, 1, nativeSelection{Responses: []nativeQuestionResponse{response}})
					if err != nil {
						t.Fatal(err)
					}
					if belongs, err := NativeAnswerBelongsToRun(run, candidate); err != nil || !belongs {
						t.Fatal("candidate lost the original run", belongs, err)
					}
					capabilities := `{"elicitation":{"form":{}}}`
					method := "elicitation/create"
					if entry == "extended-form" {
						capabilities = `{"elicitation":{"form":{}},"extensions":{"openai/elicitation":{"form":{}}}}`
						method = "openai/elicitation/create"
					}
					initialize := `{"id":1,"method":"initialize","params":{"capabilities":` + capabilities + `}}`
					request := `{"id":2,"method":"tools/call","params":{"name":"relay","arguments":{"run":"original-run"}}}`
					var output, diagnostics bytes.Buffer
					changed, forms := false, 0
					code := nativeFormRequestPeer(t, initialize, request, &output, &diagnostics, func(name string, args json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
						if name != "relay" || string(args) != `{"run":"original-run"}` {
							t.Fatal("form left the original relay call", name, string(args))
						}
						var err error
						changed, err = RelayNativeInteractions(run, "original-host", func(any) error {
							t.Fatal("business question became permission")
							return nil
						}, confirm, nil)
						return nil, err
					}, func(frame map[string]any) string {
						forms++
						params := jsondoc.Object(frame["params"])
						message := "Original header\n\nOriginal question?\n  detail"
						if entry == "extended-form" {
							message = "Original question?\n  detail"
							if jsondoc.Get(params["requestedSchema"], "title") != "Original header" {
								t.Fatal("extended form lost its original short header", frame)
							}
						}
						if frame["method"] != method || params["mode"] != "form" || params["message"] != message {
							t.Fatal("form changed the original channel or question", frame)
						}
						values := projectedQuestionFormReply(t, params, tc.picks, tc.note)
						reply, err := json.Marshal(map[string]any{"id": frame["id"], "result": map[string]any{"action": "accept", "content": values}})
						if err != nil {
							t.Fatal(err)
						}
						return string(reply)
					})
					if code != 0 || diagnostics.Len() != 0 || !changed || forms != 1 {
						t.Fatal("form did not submit the original question once", code, diagnostics.String(), changed, forms, output.String())
					}
					requireAnswerReceipt(t, candidate, "queued")
					unchanged, err := os.ReadFile(nativePendingPath(directory))
					if err != nil || !bytes.Equal(pendingBytes, unchanged) {
						t.Fatal("projection changed persisted original evidence", err)
					}
					var wire bytes.Buffer
					client := &nativeClient{directory: directory, generation: 7, holdings: []*nativePendingHold{hold}, stdin: immediateReplyWriter{write: wire.Write}}
					if !client.deliverOneAnswer() || client.deliverOneAnswer() {
						t.Fatal("original answer was not delivered exactly once")
					}
					want := map[string]any{"id": "original-frame", "result": decodeTestJSON(t, tc.want)}
					if !jsondoc.ValuesEqual(decodeTestJSON(t, wire.String()), want) {
						t.Fatal("original reply changed", wire.String(), tc.want)
					}
					requireAnswerReceipt(t, candidate, "delivered")
					if originalDigest != "" && originalDigest != hold.actualAnswerDigest {
						t.Fatal("form formats delivered different original values")
					}
					originalDigest = hold.actualAnswerDigest
				})
			}
		})
	}
}

// Replies use the fields and option values actually offered by the negotiated peer.
func projectedQuestionFormReply(t *testing.T, params map[string]any, picks []int, note string) map[string]any {
	t.Helper()
	fields := jsondoc.Object(jsondoc.Get(params["requestedSchema"], "properties"))
	labels := []any{"Visible A", "Visible B"}
	details := []any{"Detail A", "Detail B"}
	const description = "Visible A\nDetail A\n\nVisible B\nDetail B"
	values := map[string]any{}
	options := 0
	for name, raw := range fields {
		field := jsondoc.Object(raw)
		switch field["type"] {
		case "boolean":
			index := slices.Index(labels, field["title"])
			if index < 0 || field["description"] != details[index] {
				t.Fatal("boolean option lost original presentation", field)
			}
			options++
			values[name] = slices.Contains(picks, index)
		case "string":
			if enum := jsondoc.List(field["enum"]); len(enum) != 0 {
				if !reflect.DeepEqual(field["enumNames"], labels) || field["description"] != description || len(enum) != len(labels) || len(picks) != 1 {
					t.Fatal("single choice lost original presentation", field)
				}
				options += len(enum)
				values[name] = enum[picks[0]]
			} else {
				if field["title"] != "其他说明（选填）" {
					t.Fatal("unoffered note field", field)
				}
				values[name] = note
			}
		case "array":
			suggestions := jsondoc.List(jsondoc.Get(field["items"], "x-openai-suggestions"))
			if len(suggestions) != len(labels) || field["description"] != nil {
				t.Fatal("grouped choice lost original presentation", field)
			}
			for i, suggestion := range suggestions {
				if jsondoc.Get(suggestion, "title") != labels[i] || jsondoc.Get(suggestion, "description") != details[i] {
					t.Fatal("grouped option label or complete description changed", suggestion)
				}
			}
			options += len(suggestions)
			entries := []any{}
			for _, pick := range picks {
				entries = append(entries, jsondoc.Get(suggestions[pick], "const"))
			}
			entries = append(entries, note)
			values[name] = entries
		default:
			t.Fatal("unsupported actual question field", name, field)
		}
	}
	if options != len(labels) {
		t.Fatal("original options missing or duplicated", fields)
	}
	return values
}
