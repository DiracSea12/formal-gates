package host

import (
	"strings"
	"testing"
)

func TestCodexMCPNativeItemKeepsOriginalScopeAndDeduplicates(t *testing.T) {
	base := codexIdentity(codexChildID, codexParentID) + codexStarted("native-turn") + codexContext("native-turn", "selected", "high")
	item := map[string]any{"type": "McpToolCall", "id": "exec-native", "server": "formal-gates", "tool": "worker", "arguments": map[string]any{"material": "original-material", "operation": "claim"}, "status": "completed", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"claimed":true}`}}}}
	row := codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexChildID, "turn_id": "native-turn", "item": item})
	thread, err := parseCodexThread(strings.NewReader(base + row + row))
	if err != nil || len(thread.Turns[0].Tools) != 1 {
		t.Fatal("native MCP item was lost or duplicated", thread, err)
	}
	call := thread.Turns[0].Tools[0]
	if call.Type != "McpToolCall" || call.CallID != "exec-native" || call.Namespace != "formal-gates" || call.Name != "worker" || call.Output == nil || call.Arguments != `{"material":"original-material","operation":"claim"}` {
		t.Fatal("native protocol facts changed", call)
	}
	foreign := codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "native-turn", "item": item})
	if _, err := parseCodexThread(strings.NewReader(base + foreign)); err == nil {
		t.Fatal("foreign native MCP item entered the child turn")
	}
}
