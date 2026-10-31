package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// The fixture writes original held protocol records and the actual test
// process identity. Callbacks simulate host responses, not live host UI.
func nativeRelayFixture(t *testing.T, record map[string]any) (string, string) {
	t.Helper()
	run := t.TempDir()
	directory := filepath.Join(run, "native", "original-input", "original-call")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	record["connection"], record["request_id"], record["status"] = 1, "original-request", "pending"
	if err := writeAtomicJSON(nativePendingPath(directory), []any{record}); err != nil {
		t.Fatal(err)
	}
	created, ok := processCreationTime(os.Getpid())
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
		name   string
		record map[string]any
		spec   nativeInteractionSpec
		want   string
	}{
		{"ACP", map[string]any{"method": "session/request_permission", "options": []any{map[string]any{"optionId": "deny", "kind": "reject_once"}, map[string]any{"optionId": "original-allow", "kind": "allow_once"}}}, acpPermissionInteraction, `{"result":{"outcome":{"optionId":"original-allow","outcome":"selected"}}}`},
		{"ZCode", map[string]any{"method": zcodePermissionMethod, "options": []any{map[string]any{"optionId": "deny", "kind": "deny", "response": map[string]any{"decision": "deny"}}, map[string]any{"optionId": "original-allow", "kind": "allow_once", "response": map[string]any{"decision": "allow", "reason": "original reason"}}}}, zcodePermissionInteraction, `{"result":{"decision":"allow","reason":"original reason"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			run, directory := nativeRelayFixture(t, test.record)
			before := readCLIFile(t, nativePendingPath(directory))
			calls := 0
			permission := func(value any) error {
				candidate, ok := value.(nativeAnswerCandidate)
				if !ok || candidate.Directory != resolveNativePath(directory) || candidate.Pending["request_id"] != "original-request" || candidate.Selection.Choice != 2 {
					t.Fatal("changed original permission candidate", value)
				}
				calls++
				return nil
			}
			changed, err := RelayNativeInteractions(run, "same-host-permission", permission, func(any) error { t.Fatal("host permission was turned into semantic input"); return nil }, nil)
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
			record := map[string]any{"method": spec.method, "options": codexOptions([]any{"acceptForSession", "decline", "accept"}), "permissions": map[string]any{"network": map[string]any{"enabled": true}}}
			run, directory := nativeRelayFixture(t, record)
			changed, err := RelayNativeInteractions(run, "same-host", func(value any) error {
				if value.(nativeAnswerCandidate).Selection.Choice != 3 {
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
	run, directory := nativeRelayFixture(t, record)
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

func TestRelayNativeWorkBuddyPermissionKeepsOriginalBooleanChoice(t *testing.T) {
	record := map[string]any{"method": "can_use_tool", "tool_name": "mcp__formal-gates__workspace", "tool_use_id": "original-tool-use", "input": map[string]any{"root": "original-root"}, "options": []any{
		map[string]any{"value": "true", "decision": "accept", "label": "Allow once"},
		map[string]any{"value": "false", "decision": "decline", "label": "Deny"},
	}}
	operation := nativeQuestionView(record, 1)["operation"].(map[string]any)
	if operation["tool_name"] != record["tool_name"] || operation["tool_use_id"] != record["tool_use_id"] || !reflect.DeepEqual(operation["input"], record["input"]) {
		t.Fatal("original operation identity omitted", operation)
	}
	run, directory := nativeRelayFixture(t, record)
	calls := 0
	changed, err := RelayNativeInteractions(run, "original-permission", func(value any) error {
		calls++
		candidate := value.(nativeAnswerCandidate)
		if candidate.Selection.Choice != 1 || candidate.Pending["request_id"] != "original-request" {
			t.Fatal("changed native request", candidate)
		}
		return nil
	}, func(any) error { t.Fatal("ordinary request became semantic input"); return nil }, nil)

	answer, readErr := readJSONFile(nativeAnswerPath(directory))
	if err != nil || readErr != nil || !changed || calls != 1 || getOf(answer, "option") != "true" {
		t.Fatal(changed, calls, answer, err, readErr)
	}
}

func TestRelayNativeInputsPreserveCompleteValues(t *testing.T) {
	original := strings.Repeat("original text 中文\n", 100)
	questions := []any{map[string]any{"id": "operation", "question": strings.Repeat("question ", 200), "options": []any{map[string]any{"label": "Keep"}, map[string]any{"label": "Apply original value"}}}, map[string]any{"id": "note", "question": "Original explanation?"}}
	run, directory := nativeRelayFixture(t, map[string]any{"method": "item/tool/requestUserInput", "questions": questions})
	count := 0
	changed, err := RelayNativeInteractions(run, "native-input", func(any) error { t.Fatal("permission approval cannot answer semantic input"); return nil }, func(value any) error {
		form := value.(*Form)
		if utf8.RuneCountInString(form.Message) > 600 {
			t.Fatal("unbounded native question")
		}
		if count == 0 {
			form.Content = json.RawMessage(`{"choice":"2"}`)
		} else {
			form.Content, _ = json.Marshal(map[string]any{"text": original})
		}
		count++
		return nil
	}, nil)

	if err != nil || !changed || count != 2 {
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
	run, directory := nativeRelayFixture(t, record)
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
	formRecord := map[string]any{"method": "mcpServer/elicitation/request", "mode": "form", "message": "Original form", "options": codexOptions([]any{"decline", "accept", "cancel"}), "requestedSchema": map[string]any{"properties": map[string]any{"color": map[string]any{"type": "string", "enum": []any{"original-red", "original-blue"}}, "count": map[string]any{"type": "integer"}, "enabled": map[string]any{"type": "boolean"}, "note": map[string]any{"type": "string"}, "ratio": map[string]any{"type": "number"}}}}
	run, directory = nativeRelayFixture(t, formRecord)
	calls := 0
	replies := []string{`{"value":"2"}`, `{"value":7}`, `{"value":true}`, `{"value":"line one\nline two"}`, `{"value":1.25}`}
	changed, err = RelayNativeInteractions(run, "native-input", nil, func(value any) error {
		form := value.(*Form)
		form.Content = json.RawMessage(replies[calls])
		calls++
		return nil
	}, nil)

	if err != nil || !changed || calls != len(replies) {
		t.Fatal(changed, calls, err)
	}
	answer, _ = readJSONFile(nativeAnswerPath(directory))
	expected := map[string]any{"color": "original-blue", "count": json.Number("7"), "enabled": true, "note": "line one\nline two", "ratio": json.Number("1.25")}
	if getOf(answer, "option") != "accept" || mustCanonical(t, getOf(answer, "answers")) != mustCanonical(t, expected) {
		t.Fatal("original elicitation fields changed", answer)
	}
	// A form without fields still relays a schema hosts accept: required is a
	// list, never null.
	run, _ = nativeRelayFixture(t, map[string]any{"method": "mcpServer/elicitation/request", "mode": "form", "message": "Confirm only", "options": codexOptions([]any{"decline", "accept"}), "requestedSchema": map[string]any{"properties": map[string]any{}}})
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
			if mode == "no-once" {
				record = map[string]any{"method": "session/request_permission", "options": []any{map[string]any{"kind": "allow_always", "optionId": "expanded"}}}
			}
			run, directory := nativeRelayFixture(t, record)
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
				permission = func(any) error { t.Fatal("only expanded permission was silently selected"); return nil }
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

func TestRelayNativeMultipleChoiceKeepsShortFormsAndOriginalValues(t *testing.T) {
	options := []any{}
	for i := range 8 {
		options = append(options, map[string]any{"label": strings.Repeat("option ", 100), "value": fmt.Sprintf("original-%d", i)})
	}
	run, directory := nativeRelayFixture(t, map[string]any{"method": zcodeUserInputMethod, "questions": []any{map[string]any{"question": strings.Repeat("explanation ", 200), "multiSelect": true, "options": options}}})
	calls := 0
	changed, err := RelayNativeInteractions(run, "same-native-host", nil, func(value any) error {
		form := value.(*Form)
		properties := objectOrEmpty(form.RequestedSchema["properties"])
		if len(properties) > 3 || utf8.RuneCountInString(form.Message) > 300 {
			t.Fatal("native question expanded beyond a short form")
		}
		answer := map[string]bool{}
		for key := range properties {
			answer[key] = key == "option_1" || key == "option_8"
		}
		form.Content, _ = json.Marshal(answer)
		calls++
		return nil
	}, nil)

	if err != nil || !changed || calls != 3 {
		t.Fatal(changed, calls, err)
	}
	answer, err := readJSONFile(nativeAnswerPath(directory))
	if err != nil || mustCanonical(t, getOf(answer, "answers")) != `{"answer":["original-0","original-7"]}` {
		t.Fatal("display pagination changed original selected values", answer, err)
	}
}

func TestRelayNativePermissionWithoutHostCapabilityKeepsOriginalPending(t *testing.T) {
	run, directory := nativeRelayFixture(t, decodeTestJSON(t, cliPendingPermission).(map[string]any))
	original := readCLIFile(t, nativePendingPath(directory))
	forms := 0
	changed, err := RelayNativeInteractions(run, "host-permission", nil, func(any) error { forms++; return nil }, nil)
	if changed || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || forms != 0 || original != readCLIFile(t, nativePendingPath(directory)) {
		t.Fatal("missing permission capability became a business form", changed, forms, err)
	}
	if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
		t.Fatal("unsupported permission wrote an answer", err)
	}
}

func TestRelayNativePermissionHostRefusalKeepsOriginalPending(t *testing.T) {
	run, directory := nativeRelayFixture(t, decodeTestJSON(t, cliPendingPermission).(map[string]any))
	original := readCLIFile(t, nativePendingPath(directory))
	refusal := errors.New("the requesting host declined permission")
	changed, err := RelayNativeInteractions(run, "same-host", func(any) error { return refusal }, func(any) error {
		t.Fatal("host refusal was replaced by a second form")
		return nil
	}, nil)

	if changed || !errors.Is(err, refusal) || original != readCLIFile(t, nativePendingPath(directory)) {
		t.Fatal("host refusal altered the original pending question", changed, err)
	}
	if _, err := os.Stat(nativeAnswerPath(directory)); !os.IsNotExist(err) {
		t.Fatal("host refusal was submitted as approval", err)
	}
}
