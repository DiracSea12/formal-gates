package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestNativePermissionConfirmationShowsSubmittedDecision(t *testing.T) {
	for _, test := range []struct {
		name    string
		args    []string
		label   string
		outcome string
	}{
		{"allow", []string{"--choice", "1"}, "Allow once", `{"outcome":"selected","optionId":"allow-once"}`},
		{"reject", []string{"--choice", "2"}, "Reject once", `{"outcome":"selected","optionId":"reject-once"}`},
		{"cancel", []string{"--cancel"}, "取消", `{"outcome":"cancelled"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "dsh", 41)
			f.client.hooks = dshHooks()
			path := filepath.Join(f.run, "decision.json")
			args := append([]string{"--run", f.run, "--save-decision", path}, test.args...)
			if code, stderr := respondCLI(t, args...); code != 0 {
				t.Fatal(code, stderr)
			}
			var message string
			code, stderr := respondWithHostDisplay(t, func(text string) { message = text }, "--decision-file", path)
			if code != 0 || !f.client.deliverOneAnswer() {
				t.Fatal("permission decision not delivered", code, stderr)
			}
			if want := "提交权限决定「" + test.label + "」（请求 41） · Operation 41"; message != want {
				t.Errorf("permission window = %q, want %q", message, want)
			}
			want := `{"jsonrpc":"2.0","id":41,"result":{"outcome":` + test.outcome + `}}`
			if !jsondoc.ValuesEqual(decodeTestJSON(t, f.sent.String()), decodeTestJSON(t, want)) {
				t.Fatalf("permission reply = %s, want %s", f.sent.String(), want)
			}
		})
	}
}

func TestNativePermissionConfirmationUsesOriginalOperation(t *testing.T) {
	const thin = `{"toolCallId":"original-call"}`
	const described = `{"toolCallId":"original-call","title":"Read","rawInput":{"file_path":"guide.csv","content":"private material"}}`
	const options = `[{"optionId":"reject-original","name":"Reject","kind":"reject_once"},{"optionId":"allow-original","name":"Allow once","kind":"allow_once"}]`
	const update = `{"method":"session/update","params":{"sessionId":"original-session","update":{"sessionUpdate":"tool_call","toolCallId":"original-call","title":"pwsh","kind":"execute","rawInput":{"command":"node --check label.mjs","description":"private material"}}}}`
	const newer = `{"method":"session/update","params":{"sessionId":"original-session","update":{"sessionUpdate":"tool_call_update","toolCallId":"original-call","title":"after-request","rawInput":{"command":"unrelated command"}}}}`
	for _, test := range []struct {
		name, tool, before, want string
	}{
		{"prior tool update", thin, update, "pwsh · node --check label.mjs"},
		{"inline operation", described, update, "Read · guide.csv"},
		{"different call", thin, strings.Replace(update, "original-call", "other-call", 1), "original-call"},
		{"different session", thin, strings.Replace(update, "original-session", "other-session", 1), "original-call"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "dsh")
			if err := writeAtomicJSON(filepath.Join(f.job, "native-source.json"), map[string]any{"sessionId": "original-session"}); err != nil {
				t.Fatal(err)
			}
			eventPath := filepath.Join(f.job, "native-events.jsonl")
			events, err := os.Create(eventPath)
			if err != nil {
				t.Fatal(err)
			}
			defer events.Close()
			f.client.eventsFile = events
			f.client.hooks = dshHooks()
			request := `{"id":41,"method":"session/request_permission","params":{"sessionId":"original-session","toolCall":` + test.tool + `,"options":` + options + `}}`
			for _, event := range []string{test.before, request, newer} {
				f.client.messages.put(decodeTestJSON(t, event))
				if _, err := f.client.receive(nil); err != nil {
					t.Fatal(err)
				}
			}
			path, candidate := f.prepare(1, 2, 1)
			if !jsondoc.ValuesEqual(candidate.Pending["toolCall"], decodeTestJSON(t, test.tool)) ||
				!jsondoc.ValuesEqual(candidate.Pending["options"], decodeTestJSON(t, options)) {
				t.Fatal("original request body or options changed", candidate.Pending)
			}
			if test.name == "prior tool update" {
				changed, err := RelayNativeInteractions(f.run, TerminalConfirmationSource, nil, func(value any) error {
					message := value.(*mcp.Form).Message
					if !strings.Contains(message, "pwsh") || !strings.Contains(message, "node --check label.mjs") ||
						strings.Contains(message, "after-request") {
						t.Errorf("terminal permission lost the original operation: %s", message)
					}
					return context.Canceled
				}, nil)
				if changed || !errors.Is(err, context.Canceled) {
					t.Fatal("interrupted terminal permission changed the original request", changed, err)
				}
			}
			check := func(message string) {
				t.Helper()
				if message != "提交权限决定「Allow once」（请求 41） · "+test.want ||
					strings.Contains(message, "private material") || strings.Contains(message, "after-request") {
					t.Errorf("permission window = %q, want original operation %q", message, test.want)
				}
			}
			check(candidate.ConfirmationMessage())
			code, stderr := respondWithHostDisplay(t, check, "--decision-file", path)
			if code != 0 {
				t.Fatal(code, stderr)
			}
			if !f.client.deliverOneAnswer() {
				t.Fatal("the original transport did not deliver the selected option")
			}
			reply := decodeTestJSON(t, f.sent.String())
			if !jsondoc.ValuesEqual(jsondoc.Get(reply, "id"), 41) || jsondoc.Get(reply, "jsonrpc") != "2.0" ||
				jsondoc.Get(jsondoc.Get(jsondoc.Get(reply, "result"), "outcome"), "optionId") != "allow-original" {
				t.Fatal("permission reply changed its native identity or option", reply)
			}
			receipt, recorded, err := RecordedNativeAnswer(candidate)
			if err != nil || !recorded || receipt.Status != "delivered" {
				t.Fatal("delivered answer has no exact receipt", receipt, recorded, err)
			}
		})
	}
}

func TestNativePermissionConfirmationBoundsLongCommand(t *testing.T) {
	directory := t.TempDir()
	writeNativeTestRequest(t, directory, "dsh")
	record := jsondoc.Object(decodeTestJSON(t, cliPendingPermission))
	record["toolCall"] = map[string]any{"toolCallId": "call-9", "title": "pwsh", "rawInput": map[string]any{"command": "node --check " + strings.Repeat("文件", 200) + " label.mjs"}}
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{directory, record}, nativeSelection{Choice: 1})
	if err != nil {
		t.Fatal(err)
	}
	message := candidate.ConfirmationMessage()
	if !strings.HasPrefix(message, "提交权限决定「Allow once」（请求 41） · pwsh · node --check ") ||
		!strings.Contains(message, " … ") || !strings.HasSuffix(message, " label.mjs") || len([]rune(message)) > 200 {
		t.Errorf("long command is not shown as a bounded excerpt: %q", message)
	}
}

func TestCodexNativePermissionShowsOriginalReasonWithoutCommand(t *testing.T) {
	for _, test := range []struct{ method, params, want string }{
		{"item/fileChange/requestApproval", `{"threadId":"original-thread","turnId":"original-turn","itemId":"original-edit","reason":"Update guide.csv"}`, "Update guide.csv"},
		{"item/permissions/requestApproval", `{"threadId":"original-thread","turnId":"original-turn","itemId":"original-permission","reason":"Fetch the dependency manifest","permissions":{"network":{"enabled":true}}}`, "Fetch the dependency manifest"},
	} {
		t.Run(test.method, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "codex")
			turn := "original-turn"
			f.client.hooks.interactions = codexInteractionSpecs("original-thread", &turn)
			frame := map[string]any{"id": 41, "method": test.method, "params": decodeTestJSON(t, test.params)}
			if err := f.client.answerReverse(frame); err != nil {
				t.Fatal(err)
			}
			_, candidate := f.prepare(1, 1, 1)
			if got := candidate.ConfirmationMessage(); got != "提交权限决定「accept」（请求 41） · "+test.want {
				t.Errorf("permission window = %q, want original reason %q", got, test.want)
			}
		})
	}
}
