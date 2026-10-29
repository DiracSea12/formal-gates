package host

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeInvocationUsesOriginalInputTurnAndResponseUsage(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "projects", "workspace", "parent", "subagents", "agent-child.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	var rows, events []any
	user := func(id, text string) any {
		return map[string]any{"type": "user", "uuid": id, "sessionId": "parent", "agentId": "child", "isSidechain": true, "cwd": home, "message": map[string]any{"content": text}}
	}
	appendTurn := func(uuid, turn, input, call string, count int) {
		rows = append(rows, user(uuid, input))
		rows = append(rows, user(uuid, input))
		rows = append(rows, map[string]any{"type": "api-request", "id": "request-" + turn, "sessionId": "parent", "agentId": "child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
		rows = append(rows, map[string]any{"type": "assistant", "uuid": "response-" + turn, "sessionId": "parent", "agentId": "child", "isSidechain": true, "requestRef": "request-" + turn, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "tool_use", "id": call, "name": "mcp__plugin_formal-gates_formal-gates__worker", "input": map[string]any{"operation": "claim", "material": "original"}}}, "stop_reason": nil, "usage": map[string]any{"input_tokens": count - 5, "output_tokens": 1, "cache_read_input_tokens": 2}}})
		rows = append(rows, map[string]any{"type": "user", "uuid": "tool-result-" + turn, "sessionId": "parent", "agentId": "child", "isSidechain": true, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": call, "content": "claimed"}}}})
		rows = append(rows, map[string]any{"type": "api-request", "id": "final-request-" + turn, "sessionId": "parent", "agentId": "child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
		rows = append(rows, map[string]any{"type": "assistant", "uuid": "final-response-" + turn, "sessionId": "parent", "agentId": "child", "isSidechain": true, "requestRef": "final-request-" + turn, "message": map[string]any{"model": "claude-opus-model", "content": []any{map[string]any{"type": "text", "text": "Complete"}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 5, "output_tokens": 2, "cache_read_input_tokens": 0}}})
		events = append(events, map[string]any{"type": "session.append", "event": map[string]any{"uuid": uuid, "agentId": "child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": input}}}}})
		events = append(events, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": turn, "agentId": "child", "index": 0, "model": "claude-opus-model", "effort": "max"}})
		events = append(events, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": turn, "agentId": "child", "index": 1, "model": "claude-opus-model", "effort": "max"}})
		events = append(events, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": turn, "agentId": "child", "reason": "answer", "isAborted": false, "usage": map[string]any{"model": "claude-opus-model", "input_tokens": count, "output_tokens": 3, "cache_read_input_tokens": 2}}})
	}
	write := func(path string, values []any) []byte {
		t.Helper()
		var body []byte
		for _, value := range values {
			line, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			body = append(append(body, line...), '\n')
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		return body
	}
	appendTurn("input-one", "native-turn-one", "first", "call-one", 11)
	appendTurn("input-two", "native-turn-two", ClaudeInput("second", true), "call-two", 17)
	write(path, rows)
	ref := Invocation{Provider: Claude, Parent: "parent", InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(ClaudeInput("second", true)))), UsageTranscript: filepath.Join(home, "events.jsonl")}
	write(ref.UsageTranscript, events)
	actual, err := FindClaudeInvocation(home, ref)
	if err != nil {
		t.Fatal(err)
	}
	thread, turn, err := actual.Observe()
	if err != nil || turn.ID != "native-turn-two" || turn.State != "completed" || turn.Usage.InputCacheMissTokens != 17 || len(thread.Turns) != 2 || thread.Turns[0].ID != "native-turn-one" {
		t.Fatalf("native input/turn/usage boundary lost: %+v %+v %v", thread, turn, err)
	}
	if err := VerifyClaudeTool(actual, "call-two", "worker", json.RawMessage(`{"material":"original","operation":"claim"}`)); err != nil {
		t.Fatal(err)
	}
	if err := VerifyClaudeTool(actual, "call-one", "worker", json.RawMessage(`{"material":"original","operation":"claim"}`)); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("another turn's native call acquired the material", err)
	}
	metered, err := parseClaudeTranscript(strings.NewReader(string(write(ref.UsageTranscript, events))))
	if err != nil || metered != turn.Usage {
		t.Fatal("historical native events were double counted", metered, err)
	}
	events[len(events)-1].(map[string]any)["event"].(map[string]any)["usage"].(map[string]any)["input_tokens"] = 99
	write(ref.UsageTranscript, events)
	if _, _, err := actual.Observe(); err == nil || !strings.Contains(err.Error(), "usage differs") {
		t.Fatal("native summary replaced original response usage", err)
	}
	events[len(events)-1].(map[string]any)["event"].(map[string]any)["usage"].(map[string]any)["input_tokens"] = 17
	write(ref.UsageTranscript, events)
	rows = append(rows, user("duplicate-input", ClaudeInput("second", true)))
	write(path, rows)
	if _, err := FindClaudeInvocation(home, ref); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("ambiguous original input acquired another execution", err)
	}
}

func TestClaudeInvocationTerminalReasonsPreserveNativeFacts(t *testing.T) {
	for _, reason := range []string{"error", "refusal", "aborted"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			prompt := "original issued action"
			ref := Invocation{Provider: Claude, Parent: "parent", Session: "child", Turn: "turn", Transcript: filepath.Join(directory, "child.jsonl"), UsageTranscript: filepath.Join(directory, "events.jsonl"), InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))}
			write := func(path string, values ...any) {
				t.Helper()
				var body []byte
				for _, value := range values {
					line, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					body = append(append(body, line...), '\n')
				}
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(ref.Transcript,
				map[string]any{"type": "user", "uuid": "input", "sessionId": "parent", "agentId": "child", "isSidechain": true, "cwd": directory, "message": map[string]any{"content": prompt}},
				map[string]any{"type": "api-request", "id": "request", "sessionId": "parent", "agentId": "child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
			input := map[string]any{"type": "session.append", "event": map[string]any{"uuid": "input", "agentId": "child", "message": map[string]any{"type": "user", "content": []any{map[string]any{"type": "text", "text": prompt}}}}}
			step := map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "turn", "agentId": "child", "index": 0, "model": "claude-opus-model", "effort": "max"}}
			complete := map[string]any{"turnId": "turn", "agentId": "child", "reason": reason, "isAborted": reason == "aborted"}
			if reason == "refusal" {
				complete["refusal"] = json.RawMessage(`{"category":"policy","explanation":"Original refusal explanation"}`)
			}
			publish := func() {
				write(ref.UsageTranscript, input, step, map[string]any{"type": "turn.complete", "event": complete})
			}
			publish()
			for range 2 {
				_, turn, err := ref.Observe()
				if err != nil || turn.Reason != reason || turn.ID != ref.Turn || turn.Model != "claude-opus-model" || turn.Effort != "max" || turn.UsageAvailable || turn.Usage != (Usage{}) {
					t.Fatal("terminal observation changed original facts or fabricated usage", turn, err)
				}
				if reason == "aborted" && turn.State != "aborted" || reason != "aborted" && turn.State != "failed" {
					t.Fatal("native terminal did not retain its semantic boundary", turn)
				}
				if reason == "refusal" && string(turn.Failure) != string(complete["refusal"].(json.RawMessage)) {
					t.Fatal("native refusal cause was replaced", string(turn.Failure))
				}
			}
			for _, changes := range []map[string]any{{"reason": "unavailable"}, {"agentId": "another-child"}, {"turnId": "another-turn"}, {"isAborted": reason != "aborted"}} {
				original := map[string]any{}
				for key, value := range changes {
					original[key], complete[key] = complete[key], value
				}
				publish()
				if _, _, err := ref.Observe(); err == nil {
					t.Fatal("inconsistent native terminal acquired the original invocation", changes)
				}
				for key, value := range original {
					complete[key] = value
				}
			}
		})
	}
}
