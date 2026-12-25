package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	proofcodec "formal-gates/internal/harness/proof"
)

// The fixture writes original held protocol records and the actual test
// process identity. Callbacks simulate host responses, not live host UI.
func nativeRelayFixture(t *testing.T, provider string, record map[string]any) (string, string) {
	t.Helper()
	run := t.TempDir()
	directory := filepath.Join(run, "native", "original-input", "original-call")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	writeNativeTestRequest(t, directory, provider)
	record["connection"], record["request_id"], record["status"] = 1, "original-request", "pending"
	if err := writeAtomicJSON(nativePendingPath(directory), []any{record}); err != nil {
		t.Fatal(err)
	}
	created, ok := proofcodec.ProcessCreationTime(os.Getpid())
	if !ok {
		t.Fatal("current process birth fact unavailable")
	}
	if err := writeAtomicJSON(filepath.Join(directory, "process.json"), map[string]any{"pid": os.Getpid(), "started_at": created.Unix()}); err != nil {
		t.Fatal(err)
	}
	if !NativeJobAlive(directory) {
		t.Fatal("fixture original process is not live")
	}
	return run, directory
}

func TestRelayNativePermissionPreservesOriginalOptionAndSingleAnswer(t *testing.T) {
	for _, test := range []struct {
		name     string
		provider string
		record   map[string]any
		spec     nativeInteractionSpec
		want     string
	}{
		{"ACP", "dsh", map[string]any{"method": "session/request_permission", "options": []any{map[string]any{"optionId": "deny", "kind": "reject_once"}, map[string]any{"optionId": "original-allow", "kind": "allow_once"}}}, acpPermissionInteraction, `{"result":{"outcome":{"optionId":"original-allow","outcome":"selected"}}}`},
		{"ZCode", "zcode", map[string]any{"method": zcodePermissionMethod, "options": []any{map[string]any{"optionId": "deny", "kind": "deny", "response": map[string]any{"decision": "deny"}}, map[string]any{"optionId": "original-allow", "kind": "allow_once", "response": map[string]any{"decision": "allow", "reason": "original reason"}}}}, zcodePermissionInteraction, `{"result":{"decision":"allow","reason":"original reason"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			run, directory := nativeRelayFixture(t, test.provider, test.record)
			before := readCLIFile(t, nativePendingPath(directory))
			calls := 0
			permission := func(value any) error {
				candidate, ok := value.(NativeAnswerCandidate)
				if !ok || candidate.Directory != resolveNativePath(directory) || candidate.Pending["request_id"] != "original-request" || candidate.Selection.Choice != 2 {
					t.Fatal("changed original permission candidate", value)
				}
				calls++
				return nil
			}
			changed, err := RelayNativeInteractions(run, "same-host-permission", permission, func(any) error {
				t.Fatal("host permission was turned into semantic input")
				return nil
			}, nil)
			if err != nil || !changed || calls != 1 {
				t.Fatal(changed, calls, err)
			}
			answer, err := readJSONFile(nativeAnswerPath(directory))
			if err != nil {
				t.Fatal(err)
			}
			if getOf(answer, "request_id") != "original-request" || getOf(answer, "confirmation") != "same-host-permission" {
				t.Fatal("answer lost original request or channel", answer)
			}
			payload, err := test.spec.reply(test.record, nativeAnswerChoice{OptionID: textOf(getOf(answer, "option"))})
			if err != nil || mustCanonical(t, payload) != test.want {
				t.Fatal("actual provider protocol reply changed", payload, err)
			}
			original := readCLIFile(t, nativeAnswerPath(directory))
			changed, err = RelayNativeInteractions(run, "same-host-permission", permission, nil, nil)
			if err != nil || changed || calls != 1 || original != readCLIFile(t, nativeAnswerPath(directory)) || before != readCLIFile(t, nativePendingPath(directory)) {
				t.Fatal("unconsumed answer re-prompted, overwrote the slot or changed pending evidence", changed, calls, err)
			}
		})
	}
	for _, spec := range codexInteractionSpecs("thread", new(string)) {
		if !strings.Contains(spec.method, "requestApproval") {
			continue
		}
		t.Run(spec.method, func(t *testing.T) {
			record := map[string]any{"method": spec.method, "options": nativeDecisionOptions([]any{"acceptForSession", "decline", "accept"}), "permissions": map[string]any{"network": map[string]any{"enabled": true}}}
			run, directory := nativeRelayFixture(t, "codex", record)
			changed, err := RelayNativeInteractions(run, "same-host", func(value any) error {
				if value.(NativeAnswerCandidate).Selection.Choice != 3 {
					t.Fatal("expanded permission or picked the first option")
				}
				return nil
			}, nil, nil)

			if err != nil || !changed {
				t.Fatal(changed, err)
			}
			answer, _ := readJSONFile(nativeAnswerPath(directory))
			payload, err := spec.reply(record, nativeAnswerChoice{OptionID: textOf(getOf(answer, "option"))})
			if err != nil || payload["result"] == nil {
				t.Fatal("original Codex protocol rejected delivered answer", err)
			}
		})
	}
}

func TestRelayNativePermissionWithoutOnceOptionKeepsOriginalPending(t *testing.T) {
	record := map[string]any{"method": "session/request_permission", "options": []any{
		map[string]any{"optionId": "original-always", "kind": "allow_always", "name": "Allow always"},
		map[string]any{"optionId": "original-reject", "kind": "reject_once", "name": "Reject"},
	}}
	run, directory := nativeRelayFixture(t, "dsh", record)
	original := readCLIFile(t, nativePendingPath(directory))
	permissionCalls, forms := 0, 0
	changed, err := RelayNativeInteractions(run, "original-host-form", func(any) error {
		permissionCalls++
		return nil
	}, func(any) error {
		forms++
		return nil
	}, nil)

	if changed || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || permissionCalls != 0 || forms != 0 || original != readCLIFile(t, nativePendingPath(directory)) {
		t.Fatal("expanded permission became an automatic selection or semantic form", changed, permissionCalls, forms, err)
	}
	if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
		t.Fatal("unsupported permission wrote an answer", err)
	}
}

func TestRelayNativePermissionRejection(t *testing.T) {
	t.Run("original request", func(t *testing.T) {
		f := newAnswerReceiptFixture(t, "dsh", 41)
		calls := 0
		reject := func(value any) error {
			candidate := value.(NativeAnswerCandidate)
			if candidate.Directory != f.job || candidate.Pending["request_id"] != "41" || candidate.Selection.Choice != 1 {
				t.Fatal("wrong permission candidate", candidate)
			}
			calls++
			return fmt.Errorf("permission response: %w", ErrHostPermissionRejected)
		}
		changed, err := RelayNativeInteractions(f.run, "host-permission", reject, nil, nil)
		if err != nil || !changed || calls != 1 {
			t.Fatal(changed, calls, err)
		}
		answer, err := readJSONFile(nativeAnswerPath(f.job))
		if err != nil || getOf(answer, "confirmation") != "host-permission" || getOf(answer, "option") != "reject-once" {
			t.Fatal("missing original denial", answer, err)
		}
		if !f.client.deliverOneAnswer() || f.sent.String() != `{"id":41,"result":{"outcome":{"optionId":"reject-once","outcome":"selected"}}}`+"\n" {
			t.Fatal("worker did not receive the original reject-once decision", f.sent.String())
		}
		if changed, err := RelayNativeInteractions(f.run, "host-permission", reject, nil, nil); changed || err != nil || calls != 1 {
			t.Fatal("delivered rejection was repeated", changed, calls, err)
		}
	})
	t.Run("no reject-once", func(t *testing.T) {
		run, directory := nativeRelayFixture(t, "dsh", map[string]any{
			"method": "session/request_permission", "options": []any{
				map[string]any{"optionId": "always", "kind": "reject_always"},
				map[string]any{"optionId": "once", "kind": "allow_once"},
			},
		})
		original := readCLIFile(t, nativePendingPath(directory))
		changed, err := RelayNativeInteractions(run, "host-permission", func(value any) error {
			candidate := value.(NativeAnswerCandidate)
			if candidate.Pending["request_id"] != "original-request" || candidate.Selection.Choice != 2 {
				t.Fatal("wrong permission candidate", candidate)
			}
			return ErrHostPermissionRejected
		}, nil, nil)
		if changed || err == nil || !strings.Contains(err.Error(), "reject-once") || readCLIFile(t, nativePendingPath(directory)) != original {
			t.Fatal("missing reject-once did not keep the original permission pending", changed, err)
		}
		if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
			t.Fatal("rejection selected another option", err)
		}
	})
}

func TestRelayNativeWorkBuddyPermissionKeepsOriginalBooleanChoice(t *testing.T) {
	record := map[string]any{"method": "can_use_tool", "tool_name": "mcp__gatetasks__workspace", "tool_use_id": "original-tool-use", "input": map[string]any{"root": "original-root"}, "options": []any{
		map[string]any{"value": "true", "decision": "accept", "label": "Allow once"},
		map[string]any{"value": "false", "decision": "decline", "label": "Deny"},
	}}
	operation := nativeQuestionView(record, registeredNativeImplementation(t, "workbuddy").projectInteraction(record), 1)["operation"].(map[string]any)
	if operation["tool_name"] != record["tool_name"] || operation["tool_use_id"] != record["tool_use_id"] || !reflect.DeepEqual(operation["input"], record["input"]) {
		t.Fatal("original operation identity omitted", operation)
	}
	run, directory := nativeRelayFixture(t, "workbuddy", record)
	calls := 0
	changed, err := RelayNativeInteractions(run, "original-permission", func(value any) error {
		calls++
		candidate := value.(NativeAnswerCandidate)
		if candidate.Selection.Choice != 1 || candidate.Pending["request_id"] != "original-request" {
			t.Fatal("changed native request", candidate)
		}
		return nil
	}, func(any) error {
		t.Fatal("ordinary request became semantic input")
		return nil
	}, nil)

	answer, readErr := readJSONFile(nativeAnswerPath(directory))
	if err != nil || readErr != nil || !changed || calls != 1 || getOf(answer, "option") != "true" {
		t.Fatal(changed, calls, answer, err, readErr)
	}
}

func TestRelayNativeInputsPreserveCompleteValues(t *testing.T) {
	original := strings.Repeat("original text 中文\n", 100)
	questions := []any{map[string]any{"id": "operation", "question": strings.Repeat("question ", 200), "options": []any{map[string]any{"label": "Keep"}, map[string]any{"label": "Apply original value"}}}, map[string]any{"id": "note", "question": "Original explanation?"}}
	run, directory := nativeRelayFixture(t, "codex", map[string]any{"method": "item/tool/requestUserInput", "questions": questions})
	count := 0
	changed, err := RelayNativeInteractions(run, "native-input", func(any) error {
		t.Fatal("permission approval cannot answer semantic input")
		return nil
	}, func(value any) error {
		form := value.(*Form)
		if form.Message != "第1题\n\n"+textOf(getOf(questions[0], "question"))+"\n\n第2题\n\n"+textOf(getOf(questions[1], "question")) {
			t.Fatal("original question was shortened or reformatted")
		}
		form.Content, _ = json.Marshal(map[string]any{"choice_1": "2", "text_2": original})
		count++
		return nil
	}, nil)

	if err != nil || !changed || count != 1 {
		t.Fatal(changed, count, err)
	}
	answer, _ := readJSONFile(nativeAnswerPath(directory))
	expected := map[string]any{"operation": map[string]any{"answers": []any{"Apply original value"}}, "note": map[string]any{"answers": []any{original}}}
	if !reflect.DeepEqual(getOf(answer, "answers"), expected) {
		t.Fatal("text or original options were replaced/truncated", answer)
	}
	for _, spec := range codexInteractionSpecs("thread", new(string)) {
		if spec.method == "item/tool/requestUserInput" {
			if _, err := spec.reply(map[string]any{"questions": questions}, nativeAnswerChoice{Answers: getOf(answer, "answers")}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRelayNativeZCodeMultipleAndFormValues(t *testing.T) {
	record := map[string]any{"method": zcodeUserInputMethod, "questions": []any{map[string]any{"question": "Flags?", "multiSelect": true, "options": []any{map[string]any{"label": "A", "value": "original-a"}, map[string]any{"label": "B", "value": "original-b"}}}}}
	run, directory := nativeRelayFixture(t, "zcode", record)
	changed, err := RelayNativeInteractions(run, "native-input", nil, func(value any) error {
		value.(*Form).Content = json.RawMessage(`{"option_1":true,"option_2":true}`)
		return nil
	}, nil)

	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	answer, _ := readJSONFile(nativeAnswerPath(directory))
	payload, err := zcodeUserInputInteraction.reply(record, nativeAnswerChoice{Answers: getOf(answer, "answers")})
	if err != nil || mustCanonical(t, payload) != `{"result":{"action":"accept","content":{"answer":["original-a","original-b"]}}}` {
		t.Fatal(payload, err)
	}
	formRecord := map[string]any{"method": "mcpServer/elicitation/request", "mode": "form", "message": "Original form", "options": nativeDecisionOptions([]any{"decline", "accept", "cancel"}), "requestedSchema": map[string]any{"properties": map[string]any{"color": map[string]any{"type": "string", "enum": []any{"original-red", "original-blue"}}, "count": map[string]any{"type": "integer"}, "enabled": map[string]any{"type": "boolean"}, "note": map[string]any{"type": "string"}, "ratio": map[string]any{"type": "number"}}}}
	run, directory = nativeRelayFixture(t, "codex", formRecord)
	calls := 0
	changed, err = RelayNativeInteractions(run, "native-input", nil, func(value any) error {
		form := value.(*Form)
		calls++
		if fields := objectOrEmpty(form.RequestedSchema["properties"]); len(fields) != 5 {
			t.Fatal("original form lost fields", fields)
		}
		return (&mcpServer{}).confirmAnswer(mcpFrame{Result: json.RawMessage(`{"action":"accept","content":{"color":"2","count":7,"enabled":true,"note":"line one\nline two","ratio":1.25}}`)}, form)
	}, nil)

	if err != nil || !changed || calls != 1 {
		t.Fatal(changed, calls, err)
	}
	answer, _ = readJSONFile(nativeAnswerPath(directory))
	expected := map[string]any{"color": "original-blue", "count": json.Number("7"), "enabled": true, "note": "line one\nline two", "ratio": json.Number("1.25")}
	if getOf(answer, "option") != "accept" || mustCanonical(t, getOf(answer, "answers")) != mustCanonical(t, expected) {
		t.Fatal("original elicitation fields changed", answer)
	}
	// A form without fields still relays a schema hosts accept: required is a
	// list, never null.
	run, _ = nativeRelayFixture(t, "codex", map[string]any{"method": "mcpServer/elicitation/request", "mode": "form", "message": "Confirm only", "options": nativeDecisionOptions([]any{"decline", "accept"}), "requestedSchema": map[string]any{"properties": map[string]any{}}})
	var relayed string
	if _, err := RelayNativeInteractions(run, "native-input", nil, func(value any) error {
		form := value.(*Form)
		schema, err := json.Marshal(form.RequestedSchema)
		relayed = string(schema)
		form.Content = json.RawMessage(`{}`)
		return err
	}, nil); err != nil || relayed != `{"properties":{},"required":[],"type":"object"}` {
		t.Fatal(relayed, err)
	}
}

func TestRelayNativeCancellationFreshnessAndUnsupportedLeavePending(t *testing.T) {
	for _, mode := range []string{"cancel", "unavailable", "changed", "invalid-content", "unknown", "exit", "missing-process", "stopped-during-response", "no-once"} {
		t.Run(mode, func(t *testing.T) {
			record := map[string]any{"method": "item/tool/requestUserInput", "questions": []any{map[string]any{"id": "note", "question": "Reason?"}}}
			if mode == "unknown" {
				record["method"] = "unsupported/method"
			}
			provider := "codex"
			if mode == "no-once" {
				provider = "dsh"
				record = map[string]any{"method": "session/request_permission", "options": []any{map[string]any{"kind": "allow_always", "optionId": "expanded"}}}
			}
			run, directory := nativeRelayFixture(t, provider, record)
			before := readCLIFile(t, nativePendingPath(directory))
			calls := 0
			if mode == "exit" {
				if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "missing-process" {
				if err := os.Remove(filepath.Join(directory, "process.json")); err != nil {
					t.Fatal(err)
				}
			}
			var form func(any) error
			if mode != "unavailable" {
				form = func(value any) error {
					calls++
					value.(*Form).OnAnswerQueued = func() error { t.Fatal("unsubmitted form admitted an answer"); return nil }
					if mode == "stopped-during-response" {
						if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
							t.Fatal(err)
						}
					}
					if mode == "cancel" {
						return errors.New("original host cancelled")
					}
					if mode == "changed" {
						record["request_id"] = "changed-request"
						if err := writeAtomicJSON(nativePendingPath(directory), []any{record}); err != nil {
							t.Fatal(err)
						}
					}
					value.(*Form).Content = json.RawMessage(`{"text":"original answer"}`)
					if mode == "invalid-content" {
						value.(*Form).Content = json.RawMessage(`{"text":"answer","unissued":"value"}`)
					}
					return nil
				}
			}
			var permission func(any) error
			if mode == "no-once" {
				permission = func(any) error {
					t.Fatal("only expanded permission was silently selected")
					return nil
				}
			}
			changed, err := RelayNativeInteractions(run, "original-host", permission, form, nil)
			skipped := mode == "exit" || mode == "missing-process"
			if changed || (!skipped && err == nil) || (skipped && err != nil) {
				t.Fatal(changed, err)
			}
			if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
				t.Fatal("refusal wrote an answer", err)
			}
			if mode != "changed" && readCLIFile(t, nativePendingPath(directory)) != before {
				t.Fatal("refusal rewrote pending facts")
			}
			if skipped && calls != 0 {
				t.Fatal("historical native question was shown", calls)
			}
		})
	}
}

func TestRelayNativeMultipleChoiceUsesOneFormAndPreservesOriginalValues(t *testing.T) {
	options := []any{}
	for i := range 8 {
		options = append(options, map[string]any{"label": strings.Repeat("option ", 100), "description": fmt.Sprintf("Original description %d\n%s", i, strings.Repeat("details ", 100)), "value": fmt.Sprintf("original-%d", i)})
	}
	question := "  Original\n" + strings.Repeat("explanation ", 200)
	run, directory := nativeRelayFixture(t, "zcode", map[string]any{"method": zcodeUserInputMethod, "questions": []any{map[string]any{"question": question, "multiSelect": true, "options": options}}})
	calls := 0
	changed, err := RelayNativeInteractions(run, "same-native-host", nil, func(value any) error {
		form := value.(*Form)
		properties := objectOrEmpty(form.RequestedSchema["properties"])
		if len(properties) != len(options) || form.Message != question || len(form.Questions) != 0 {
			t.Fatal("native form did not carry the complete original question and options", len(properties), form.Questions)
		}
		answer := map[string]bool{}
		for key, property := range properties {
			index, err := strconv.Atoi(strings.TrimPrefix(key, "option_"))
			if err != nil || index < 1 || index > len(options) || getOf(property, "title") != getOf(options[index-1], "label") || getOf(property, "description") != getOf(options[index-1], "description") {
				t.Fatal("original option label or description changed", key, property)
			}
			answer[key] = key == "option_1" || key == "option_8"
		}
		calls++
		response, err := json.Marshal(map[string]any{"action": "accept", "content": answer})
		if err != nil {
			return err
		}
		return (&mcpServer{}).confirmAnswer(mcpFrame{Result: response}, form)
	}, nil)

	if err != nil || !changed || calls != 1 {
		t.Fatal(changed, calls, err)
	}
	answer, err := readJSONFile(nativeAnswerPath(directory))
	if err != nil || getOf(answer, "request_id") != "original-request" || mustCanonical(t, getOf(answer, "answers")) != `{"answer":["original-0","original-7"]}` {
		t.Fatal("acceptance did not preserve the original request and selected values", answer, err)
	}
}

func TestRelayNativePermissionWithoutHostCapabilityKeepsOriginalPending(t *testing.T) {
	run, directory := nativeRelayFixture(t, "dsh", decodeTestJSON(t, cliPendingPermission).(map[string]any))
	original := readCLIFile(t, nativePendingPath(directory))
	forms := 0
	changed, err := RelayNativeInteractions(run, "host-permission", nil, func(any) error {
		forms++
		return nil
	}, nil)
	if changed || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || forms != 0 || original != readCLIFile(t, nativePendingPath(directory)) {
		t.Fatal("missing permission capability became a business form", changed, forms, err)
	}
	if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
		t.Fatal("unsupported permission wrote an answer", err)
	}
}

func TestRelayTerminalPermissionDeliversOriginalOneShotDecision(t *testing.T) {
	for _, tc := range []struct {
		name, choice, action, wire string
		interrupted                error
	}{
		{name: "deny", choice: "1", wire: `{"result":{"outcome":{"optionId":"reject-original","outcome":"selected"}}}`},
		{name: "allow_once", choice: "2", wire: `{"result":{"outcome":{"optionId":"allow-original","outcome":"selected"}}}`},
		{name: "cancel_choice", choice: "3", wire: `{"result":{"outcome":{"outcome":"cancelled"}}}`},
		{name: "dismiss", action: "cancel"},
		{name: "outside_offered_choices", choice: "4"},
		{name: "interrupted", action: "cancel", interrupted: context.Canceled},
		{name: "disconnected", action: "cancel", interrupted: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := map[string]any{
				"method": "session/request_permission", "summary": "Original permission question",
				"toolCall": map[string]any{"toolCallId": "original-tool", "title": "Inspect", "kind": "read", "rawInput": map[string]any{"path": "original.txt"}},
				"options": []any{
					map[string]any{"optionId": "allow-persist", "kind": "allow_always", "name": "Always allow"},
					map[string]any{"optionId": "reject-original", "kind": "reject_once", "name": "Original denial", "description": "Deny this invocation"},
					map[string]any{"optionId": "allow-original", "kind": "allow_once", "name": "Original consent", "description": "Allow this invocation"},
					map[string]any{"optionId": "reject-persist", "kind": "reject_always", "name": "Always deny"},
				},
			}
			run, directory := nativeRelayFixture(t, "dsh", record)
			original := readCLIFile(t, nativePendingPath(directory))
			calls := 0
			terminal := func(value any) error {
				calls++
				form := value.(*Form)
				form.OnAnswerQueued = func() error { t.Fatal("permission admitted a business answer"); return nil }
				for _, part := range []string{"Original permission question", "original-request", "original-tool", "Inspect", "original.txt"} {
					if !strings.Contains(form.Message, part) {
						t.Errorf("permission lost original operation detail %q: %s", part, form.Message)
					}
				}
				field := objectOrEmpty(getOf(form.RequestedSchema["properties"], "choice"))
				if got := mustCanonical(t, field["oneOf"]); got != `[{"const":"1","description":"Deny this invocation","title":"Original denial"},{"const":"2","description":"Allow this invocation","title":"Original consent"},{"const":"3","title":"取消"}]` {
					t.Fatal("terminal choices changed original metadata or added standing permission", got)
				}
				form.Action = tc.action
				form.Content = json.RawMessage(fmt.Sprintf(`{"choice":%q}`, tc.choice))
				return tc.interrupted
			}
			changed, err := RelayNativeInteractions(run, TerminalConfirmationSource, nil, terminal, nil)
			if calls != 1 || readCLIFile(t, nativePendingPath(directory)) != original {
				t.Fatal("terminal changed or did not prompt for the original pending request", calls)
			}
			if tc.wire == "" {
				wantErr := tc.interrupted
				if wantErr == nil && tc.action == "cancel" {
					wantErr = formActionError("cancel")
				}
				if changed || err == nil || wantErr != nil && !errors.Is(err, wantErr) {
					t.Fatal("invalid or lost input became a decision", changed, err)
				}
				if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
					t.Fatal("invalid or lost input left an answer", err)
				}
				return
			}
			if !changed || err != nil {
				t.Fatal(changed, err)
			}
			answer, err := readJSONFile(nativeAnswerPath(directory))
			if err != nil || getOf(answer, "request_id") != "original-request" || getOf(answer, "confirmation") != TerminalConfirmationSource {
				t.Fatal("answer lost original request or decision source", answer, err)
			}
			payload, err := acpPermissionInteraction.reply(record, nativeAnswerChoice{OptionID: textOf(getOf(answer, "option")), Cancel: getOf(answer, "cancel") == true})
			if err != nil || mustCanonical(t, payload) != tc.wire {
				t.Fatal("original ACP choice changed", payload, err)
			}
			changed, err = RelayNativeInteractions(run, TerminalConfirmationSource, nil, terminal, nil)
			if changed || err != nil || calls != 1 {
				t.Fatal("terminal repeated a queued answer", changed, calls, err)
			}
		})
	}
}

func TestRelayTerminalPermissionPreservesZCodeDenialResponse(t *testing.T) {
	record := map[string]any{
		"method": zcodePermissionMethod, "toolName": "Read", "input": map[string]any{"file_path": "original.txt"},
		"options": []any{
			map[string]any{"optionId": "original-allow", "kind": "allow_once", "label": "Allow this request", "response": map[string]any{"decision": "allow"}},
			map[string]any{"optionId": "original-deny", "kind": "deny", "label": "Deny this request", "response": map[string]any{"decision": "deny", "reason": "Original denial reason"}},
		},
	}
	run, directory := nativeRelayFixture(t, "zcode", record)
	changed, err := RelayNativeInteractions(run, TerminalConfirmationSource, nil, func(value any) error {
		form := value.(*Form)
		field := objectOrEmpty(getOf(form.RequestedSchema["properties"], "choice"))
		options := FormOptions(field)
		if len(options) != 3 || getOf(options[1], "label") != "Deny this request" || !strings.Contains(form.Message, "original.txt") {
			t.Fatal("ZCode original denial and operation not offered", options, form.Message)
		}
		form.Content = json.RawMessage(`{"choice":"2"}`)
		return nil
	}, nil)
	if !changed || err != nil {
		t.Fatal(changed, err)
	}
	answer, err := readJSONFile(nativeAnswerPath(directory))
	if err != nil || getOf(answer, "option") != "original-deny" {
		t.Fatal("ZCode option identity changed", answer, err)
	}
	payload, err := zcodePermissionInteraction.reply(record, nativeAnswerChoice{OptionID: textOf(getOf(answer, "option"))})
	if err != nil || mustCanonical(t, payload) != `{"result":{"decision":"deny","reason":"Original denial reason"}}` {
		t.Fatal("ZCode original denial response changed", payload, err)
	}
}

func TestRelayNativePermissionHostRefusalKeepsOriginalPending(t *testing.T) {
	run, directory := nativeRelayFixture(t, "dsh", decodeTestJSON(t, cliPendingPermission).(map[string]any))
	original := readCLIFile(t, nativePendingPath(directory))
	for _, failure := range []error{errors.New("the requesting host declined permission"), context.Canceled, context.DeadlineExceeded, io.EOF} {
		changed, err := RelayNativeInteractions(run, "same-host", func(any) error { return failure }, func(any) error {
			t.Fatal("host error was replaced by a second form")
			return nil
		}, nil)
		if changed || !errors.Is(err, failure) || original != readCLIFile(t, nativePendingPath(directory)) {
			t.Fatal("host error altered the original pending question", failure, changed, err)
		}
		if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
			t.Fatal("host error was submitted as a permission decision", failure, err)
		}
	}
}

func TestRelayNativeChoiceDescriptionsRemainComplete(t *testing.T) {
	question := "  Original question\n" + strings.Repeat("question ", 100)
	options := []any{
		map[string]any{"label": "First\n" + strings.Repeat("label ", 100), "description": "  First description\n" + strings.Repeat("details ", 100)},
		map[string]any{"label": "Second\n" + strings.Repeat("label ", 100), "description": "  Second description\n" + strings.Repeat("details ", 100)},
	}
	for _, multiple := range []bool{false, true} {
		for _, extended := range []bool{false, true} {
			t.Run(fmt.Sprintf("multiple=%t/extended=%t", multiple, extended), func(t *testing.T) {
				run, directory := nativeRelayFixture(t, "codex", map[string]any{"method": "item/tool/requestUserInput", "questions": []any{map[string]any{"id": "original", "question": question, "multiSelect": multiple, "isOther": true, "options": options}}})
				changed, err := RelayNativeInteractions(run, "original-host", nil, func(value any) error {
					form := value.(*Form)
					if form.Message != question {
						t.Fatal("original question text changed")
					}
					schema, err := form.standardSchema()
					if err != nil {
						t.Fatal(err)
					}
					if extended {
						var err error
						schema, err = form.questionsSchema()
						if err != nil {
							t.Fatal(err)
						}
					}
					encoded, err := json.Marshal(schema)
					if err != nil {
						t.Fatal(err)
					}
					// Unmarshal strings to compare original text independently of JSON escaping.
					var projected any
					if err := json.Unmarshal(encoded, &projected); err != nil {
						t.Fatal(err)
					}
					fields := objectOrEmpty(getOf(projected, "properties"))
					for i, option := range options {
						label, description := textOf(getOf(option, "label")), textOf(getOf(option, "description"))
						if multiple && !extended {
							field := fields["option_"+strconv.Itoa(i+1)]
							if getOf(field, "title") != label || getOf(field, "description") != description {
								t.Fatal("boolean option lost its label or description", field)
							}
						} else {
							choice := fields["choice"]
							if extended {
								option := listOf(getOf(getOf(choice, "items"), "x-openai-suggestions"))[i]
								if getOf(option, "title") != label || getOf(option, "description") != description {
									t.Fatal("suggestion label or complete description changed", choice)
								}
							} else if listOf(getOf(choice, "enumNames"))[i] != label || !strings.Contains(textOf(getOf(choice, "description")), label+"\n"+description) {
								t.Fatal("standard enum label or complete description changed", choice)
							}
						}
					}
					content := map[string]any{"choice": "2", "choice-text": "  original\nanswer  "}
					if multiple {
						content = map[string]any{"option_2": true, "option_2-text": "  original\nanswer  "}
					}
					if extended {
						choice := fields["choice"]
						optionID := getOf(listOf(getOf(getOf(choice, "items"), "x-openai-suggestions"))[1], "const")
						content = map[string]any{"choice": []any{optionID, "  original\nanswer  "}}
					}
					response, _ := json.Marshal(map[string]any{"action": "accept", "content": content})
					return (&mcpServer{extendedFormSupported: extended}).confirmAnswer(mcpFrame{Result: response}, form)
				}, nil)
				if !changed || err != nil {
					t.Fatal(changed, err)
				}
				answer, err := readJSONFile(nativeAnswerPath(directory))
				if err != nil || !reflect.DeepEqual(getOf(getOf(getOf(answer, "answers"), "original"), "answers"), []any{getOf(options[1], "label"), "  original\nanswer  "}) {
					t.Fatal("projected form changed original answer", answer, err)
				}
			})
		}
	}
}

func TestRelayNativeElicitationPreservesFieldText(t *testing.T) {
	title := "Original title\n" + strings.Repeat("title ", 100)
	description := "  Original description\n" + strings.Repeat("details ", 100)
	for _, enumerated := range []bool{false, true} {
		t.Run(fmt.Sprintf("enumerated=%t", enumerated), func(t *testing.T) {
			property := map[string]any{"type": "string", "title": title, "description": description}
			if enumerated {
				property["enum"] = []any{"red", "blue"}
				property["enumNames"] = []any{title, "Other original title"}
			}
			record := map[string]any{"method": "mcpServer/elicitation/request", "message": description, "options": nativeDecisionOptions([]any{"accept", "decline", "cancel"}), "requestedSchema": map[string]any{"properties": map[string]any{"original": property}, "required": []any{"original"}}}
			run, directory := nativeRelayFixture(t, "codex", record)
			changed, err := RelayNativeInteractions(run, "original-host", nil, func(value any) error {
				form := value.(*Form)
				displayed := getOf(getOf(form.RequestedSchema, "properties"), "original")
				if form.Message != description || getOf(displayed, "title") != title || getOf(displayed, "description") != description {
					t.Fatal("original elicitation text changed", form)
				}
				if enumerated {
					options := FormOptions(objectOrEmpty(displayed))
					if len(options) != 2 || getOf(options[0], "label") != title || getOf(options[1], "label") != "Other original title" {
						t.Fatal("original enum labels changed", displayed)
					}
				}
				form.Content = json.RawMessage(`{"original":"1"}`)
				return nil
			}, nil)
			answer, readErr := readJSONFile(nativeAnswerPath(directory))
			want := "1"
			if enumerated {
				want = "red"
			}
			if !changed || err != nil || readErr != nil || getOf(getOf(answer, "answers"), "original") != want {
				t.Fatal(changed, answer, err, readErr)
			}
		})
	}
}
