package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/host"
)

func TestCursorHookDoesNotCollectConversation(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, event := range []string{"preToolUse", "postToolUse", "postToolUseFailure", "afterAgentResponse", "sessionEnd"} {
		payload := map[string]any{"hook_event_name": event, "conversation_id": "main", "generation_id": "generation", "workspace_roots": []string{root}, "tool_name": "MCP:drive", "tool_use_id": "original-call", "tool_input": map[string]any{}, "tool_output": `{}`, "text": "assistant body"}
		var stdout, stderr bytes.Buffer
		if code := Run("formal-gates", []string{"hook", "decide", "--provider", host.Cursor}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: bytes.NewReader(mustJSON(t, payload)), Stdout: &stdout, Stderr: &stderr}); code != 0 {
			t.Fatalf("unrelated native hook failed: %d %s", code, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(root, ".gates", "tmp", "cursor-conversation.jsonl")); !os.IsNotExist(err) {
			t.Fatal("hook created unused conversation observations", event, err)
		}
	}
}
