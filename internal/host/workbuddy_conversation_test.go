package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkBuddyDisplayedMessageUsesOriginalRequestAndToolResult(t *testing.T) {
	const body = "问题\n处理办法\n影响范围"
	marker := ConfirmationMarker([]map[string]string{{"runId": "current"}}, body)
	otherMarker := ConfirmationMarker([]map[string]string{{"runId": "other"}}, body)
	row := func(kind, message string, fields map[string]any) string {
		original := map[string]any{"type": kind, "sessionId": "session", "providerData": map[string]string{
			"conversationRequestId": "request", "messageId": message,
		}}
		for key, value := range fields {
			original[key] = value
		}
		raw, err := json.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw) + "\n"
	}
	user := row("message", "prompt", map[string]any{"role": "user"})
	call := func(id string) string {
		return row("function_call", id, map[string]any{"callId": "call-" + id, "name": "mcp__formal_gates__confirm_control"})
	}
	output := func(id, text string) string {
		return row("function_call_result", id, map[string]any{"callId": "call-" + id, "status": "completed",
			"output": map[string]string{"type": "text", "text": text}})
	}
	publication := func(id, marker string) string {
		return output(id, marker+"\n等待展示。\n\n"+body)
	}
	prepare, result := call("original-tool"), publication("original-tool", marker)
	other, otherResult := call("other"), publication("other", otherMarker)
	parallel := row("function_call", "original-tool", map[string]any{"callId": "call-drive", "name": "DeferExecuteTool",
		"arguments": `{"toolName":"mcp__formal_gates__drive","toolArgs":{"run":1}}`})
	delivery := func(id, marker, text string) map[string]any {
		return map[string]any{"confirmationMarker": marker, "feedback": text,
			"feedbackSources": []map[string]string{{"runId": id, "confirmationPresentation": marker}}}
	}
	driveResult := func(deliveries ...map[string]any) string {
		view := map[string]any{"boundary": "BLOCKED", "feedbackDeliveries": deliveries}
		return row("function_call_result", "original-tool", map[string]any{
			"callId": "call-drive", "status": "completed",
			"providerData": map[string]any{"conversationRequestId": "request", "messageId": "original-tool",
				"toolResult": map[string]any{"mcpMeta": map[string]any{"structuredContent": view}}},
		})
	}
	parallelResult := driveResult(delivery("other", otherMarker, body))
	diagnosed := driveResult(delivery("current", marker, body+"\nNATIVE_ANSWER_SEND_FAILED: previous request"))
	children := driveResult(delivery("other", otherMarker, "另一段正文"), delivery("original", marker, body))
	read := row("function_call", "original-tool", map[string]any{"callId": "call-original-tool", "name": "Read"})
	reused := publication("original-tool", otherMarker)
	discarded := row("message", "omitted", map[string]any{"role": "assistant",
		"providerData": map[string]any{"conversationRequestId": "request", "messageId": "omitted", "discard": true}})
	display := func(turn, id string) string {
		return row("message", id, map[string]any{
			"providerData": map[string]string{"conversationRequestId": turn, "messageId": id},
			"id":           id, "role": "assistant", "status": "completed",
			"content": []map[string]string{{"type": "output_text", "text": body}},
		})
	}
	show := display("request", "assistant-body")
	current := call("current-tool")
	reconnect := func(callID string) string {
		return row("message", "resume", map[string]any{"role": "user", "providerData": map[string]string{"conversationRequestId": "resumed"}}) +
			row("function_call", "current-tool", map[string]any{"callId": callID, "name": "mcp__formal_gates__confirm_control",
				"providerData": map[string]string{"conversationRequestId": "resumed", "messageId": "current-tool"}})
	}
	resume := reconnect("continue")
	for _, scenario := range []struct{ name, rows, request, want string }{
		{name: "original complete body", rows: user + prepare + result + show + current, want: "assistant-body"},
		{name: "current tool still unavailable", rows: user + prepare + result + show},
		{name: "body came first", rows: user + show + prepare + result + current},
		{name: "same chat after reconnect", rows: user + prepare + result + show + resume, request: "resumed", want: "assistant-body"},
		{name: "reused call ID after reconnect", rows: user + prepare + result + show + reconnect("call-original-tool"), request: "resumed", want: "assistant-body"},
		{name: "shared ID with a newer publication", rows: user + prepare + prepare + result + reused + show + current},
		{name: "shared ID with the requested publication last", rows: user + prepare + prepare + reused + result + show + current, want: "assistant-body"},
		{name: "unmarked results occupy their original call", rows: user + read + discarded + prepare + output("original-tool", "日志") + result + show + current, want: "assistant-body"},
		{name: "new call group replaces an unanswered tool", rows: user + read + show + prepare + result + display("request", "shown") + current, want: "shown"},
		{name: "retry without display before reconnect", rows: user + prepare + result + show + call("retry") + publication("retry", marker) + resume, request: "resumed", want: "assistant-body"},
		{name: "unrelated result", rows: user + prepare + publication("another-tool", marker) + show + current},
		{name: "unmarked result before display", rows: user + prepare + result + other + output("other", "等待决定。") + show + current, want: "assistant-body"},
		{name: "feedback mentions the prefix", rows: user + prepare + result + other + output("other", "审查 confirmation: 的用法。") + show + current, want: "assistant-body"},
		{name: "incomplete marker", rows: user + prepare + result + other + publication("other", otherMarker[:len(otherMarker)-1]) + show + current, want: "assistant-body"},
		{name: "same body after a different publication", rows: user + prepare + result + other + otherResult + show + current},
		{name: "two complete pairs before reconnect", rows: user + prepare + result + show + other + otherResult + display("request", "other-body") + resume, request: "resumed", want: "assistant-body"},
		{name: "parallel calls complete in reverse order", rows: user + parallel + prepare + result + parallelResult + show + current},
		{name: "parallel calls publish this request last", rows: user + prepare + parallel + parallelResult + result + show + current, want: "assistant-body"},
		{name: "the second child is displayed", rows: user + parallel + children + show + current, want: "assistant-body"},
		{name: "drive also carries a send failure", rows: user + parallel + diagnosed + show + current, want: "assistant-body"},
		{name: "body in a later request", rows: user + prepare + result + display("another", "another-body") + resume, request: "resumed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "projects", "main")
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(scenario.rows), 0600); err != nil {
				t.Fatal(err)
			}
			request := scenario.request
			if request == "" {
				request = "request"
			}
			meta, err := json.Marshal(map[string]string{"workbuddy.ai/conversationId": "session", "workbuddy.ai/requestId": request, "workbuddy.ai/messageId": "current-tool"})
			if err != nil {
				t.Fatal(err)
			}
			call, err := ReadCall(meta, nil)
			if err != nil {
				t.Fatal(err)
			}
			id, err := readWorkBuddyDisplayedMessage(call, root, marker, func(displayed string) bool { return displayed == body })
			if err != nil || id != scenario.want {
				t.Fatalf("displayed message %q, want %q, error %v", id, scenario.want, err)
			}
		})
	}
}

func TestWorkBuddySessionRecordExcludesChildrenAndRejectsAmbiguity(t *testing.T) {
	home := t.TempDir()
	main := filepath.Join(home, "projects", "workspace", "main.jsonl")
	child := filepath.Join(home, "projects", "workspace", "subagents", "main.jsonl")
	for _, path := range []string{main, child} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if path, err := WorkBuddySessionRecordPath(home, "main"); err != nil || path != main {
		t.Fatal(path, err)
	}
	other := filepath.Join(home, "projects", "other", "main.jsonl")
	if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if path, err := WorkBuddySessionRecordPath(home, "main"); err == nil {
		t.Fatal("ambiguous main session accepted", path)
	}
}
