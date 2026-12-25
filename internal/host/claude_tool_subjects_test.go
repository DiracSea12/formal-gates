package host

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeInvocationToolSubjectsPreserveFullResultBlocks(t *testing.T) {
	directory := t.TempDir()
	ref := Invocation{Provider: Claude, Session: "child", Parent: "parent", Turn: "turn", Transcript: filepath.Join(directory, "child.jsonl"), UsageTranscript: filepath.Join(directory, "events.jsonl")}
	results := []json.RawMessage{
		json.RawMessage(`{"type":"tool_result","tool_use_id":"call-false","content":[{"type":"text","text":"original false output"}],"is_error":false}`),
		json.RawMessage(`{"type":"tool_result","tool_use_id":"call-true","content":[{"type":"text","text":"original true failure"}],"is_error":true}`),
		json.RawMessage(`{"type":"tool_result","tool_use_id":"call-absent","content":"original absent error flag"}`),
		json.RawMessage(`{"type":"tool_result","tool_use_id":"call-null","content":null,"is_error":null}`),
	}
	blocks := []any{map[string]any{"type": "thinking", "thinking": "private model reasoning"}, map[string]any{"type": "text", "text": "private assistant text"}}
	var frozen []InvocationToolCall
	for _, raw := range results {
		var result struct {
			ToolUseID string `json:"tool_use_id"`
			Content   json.RawMessage
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		input := json.RawMessage(`{"command":"label ` + result.ToolUseID + `"}`)
		blocks = append(blocks, map[string]any{"type": "tool_use", "id": result.ToolUseID, "name": "Bash", "input": input})
		frozen = append(frozen, InvocationToolCall{Type: "tool_use", CallID: result.ToolUseID, Name: "Bash", Arguments: string(input), Output: result.Content})
	}
	row := func(kind, id string, message any) any {
		return map[string]any{"type": kind, "uuid": id, "sessionId": "parent", "agentId": "child", "isSidechain": true, "cwd": directory, "requestRef": "request", "message": message}
	}
	rows := []any{
		row("user", "input", map[string]any{"content": "original worker input"}),
		map[string]any{"type": "api-request", "id": "request", "sessionId": "parent", "agentId": "child", "params": map[string]any{"model": "claude-model", "output_config": map[string]any{"effort": "high"}}},
		row("assistant", "tool-calls", map[string]any{"model": "claude-model", "content": blocks}),
		row("user", "tool-results", map[string]any{"content": results}),
		row("assistant", "final", map[string]any{"model": "claude-model", "stop_reason": "end_turn", "content": []any{map[string]any{"type": "text", "text": "private final response"}}}),
	}
	write := func(path string, values []any) []byte {
		t.Helper()
		var body bytes.Buffer
		for _, value := range values {
			if err := json.NewEncoder(&body).Encode(value); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		return body.Bytes()
	}
	transcript := write(ref.Transcript, rows)
	events := write(ref.UsageTranscript, []any{
		map[string]any{"type": "turn.step", "event": map[string]any{"agentId": "child", "turnId": "turn", "index": 0, "model": "claude-model", "effort": "high"}},
		map[string]any{"type": "turn.complete", "event": map[string]any{"agentId": "child", "turnId": "turn", "reason": "answer"}},
	})
	for range 2 {
		thread, turn, err := ref.Observe()
		if err != nil || turn.State != "completed" {
			t.Fatal("original child protocol was not observed", thread, turn, err)
		}
		actualTools, _ := json.Marshal(turn.Tools)
		frozenTools, _ := json.Marshal(frozen)
		if !bytes.Equal(actualTools, frozenTools) {
			t.Fatalf("frozen Tools content or ordinal changed: %s != %s", actualTools, frozenTools)
		}
		if len(thread.NativeCalls) != len(results) {
			t.Fatalf("complete native tool subjects are missing: got %d want %d", len(thread.NativeCalls), len(results))
		}
		for i, result := range results {
			call := thread.NativeCalls[i]
			if call.CallID != frozen[i].CallID || call.Arguments != frozen[i].Arguments || !bytes.Equal(call.Output, result) {
				t.Fatalf("native original tool identity/result changed: %+v != %s", call, result)
			}
		}
	}
	for path, original := range map[string][]byte{ref.Transcript: transcript, ref.UsageTranscript: events} {
		body, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(body, original) {
			t.Fatal("observation changed original native evidence", path, err)
		}
	}
}
