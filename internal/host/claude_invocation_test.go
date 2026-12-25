package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClaudeInvocationUsesRegisteredChildAndResponseUsage(t *testing.T) {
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
	appendTurn("input-one", "native-turn", "original material", "original-call", 17)
	write(path, rows)
	ref := Invocation{Provider: Claude, Parent: "parent", Session: "child", Transcript: path, UsageTranscript: filepath.Join(home, "events.jsonl")}
	write(ref.UsageTranscript, events)
	thread, turn, err := ref.Observe()
	if err != nil || thread.ID != "child" || turn.ID != "native-turn" || turn.State != "completed" || turn.Usage.InputCacheMissTokens != 17 {
		t.Fatal(thread, turn, err)
	}
	reference, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyTool(t.Context(), Call{Provider: Claude, CallID: "original-call"}, reference, "worker", json.RawMessage(`{"material":"original","operation":"claim"}`)); err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if err := VerifyTool(expired, Call{Provider: Claude, CallID: "missing-call"}, reference, "worker", json.RawMessage(`{"material":"original","operation":"claim"}`)); !errors.Is(err, ErrInvocationPending) {
		t.Fatal(err)
	}
	events[len(events)-1].(map[string]any)["event"].(map[string]any)["usage"].(map[string]any)["input_tokens"] = 99
	write(ref.UsageTranscript, events)
	if _, actual, err := ref.Observe(); err != nil || actual.Usage != turn.Usage {
		t.Fatal("native summary replaced response usage", actual, err)
	}
	wrong := ref
	wrong.Parent = "other-parent"
	if _, _, err := wrong.Observe(); err == nil {
		t.Fatal("foreign parent acquired the child")
	}
}

func TestClaudeInvocationTerminalReasonsPreserveNativeFacts(t *testing.T) {
	for _, reason := range []string{"error", "refusal", "aborted"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			prompt := "original issued action"
			ref := Invocation{Provider: Claude, Parent: "parent", Session: "child", Turn: "turn", Transcript: filepath.Join(directory, "child.jsonl"), UsageTranscript: filepath.Join(directory, "events.jsonl")}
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
			for _, changes := range []map[string]any{{"reason": "unavailable"}, {"agentId": "another-child"}, {"turnId": "another-turn"}} {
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

// Claude records an API error as an assistant row with a synthetic model and no
// request reference, and can retry within the same turn.
func TestClaudeInvocationReportsHostAPIErrors(t *testing.T) {
	const limit = "You've hit your 5-hour limit · resets 6:50am (America/Los_Angeles)"
	directory := t.TempDir()
	conversation := func(kind, uuid string, message map[string]any) map[string]any {
		return map[string]any{"type": kind, "uuid": uuid, "sessionId": "parent", "agentId": "child", "isSidechain": true, "cwd": directory, "message": message}
	}
	input := conversation("user", "input", map[string]any{"content": "original issued action"})
	request := func(id string) any {
		return map[string]any{"type": "api-request", "id": id, "sessionId": "parent", "agentId": "child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}}
	}
	response := func(request, model, stop string, content map[string]any) any {
		row := conversation("assistant", "response-"+request, map[string]any{"model": model, "stop_reason": stop, "content": []any{content}, "usage": map[string]any{"input_tokens": 5, "output_tokens": 2, "cache_read_input_tokens": 1}})
		row["requestRef"] = request
		return row
	}
	toolUse := map[string]any{"type": "tool_use", "id": "call", "name": "Read", "input": map[string]any{}}
	toolResult := conversation("user", "tool-result", map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call", "content": "read"}}})
	answer := map[string]any{"type": "text", "text": "Complete"}
	apiError := conversation("assistant", "api-error", map[string]any{"model": "<synthetic>", "stop_reason": "stop_sequence", "content": []any{map[string]any{"type": "text", "text": limit}}, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0, "cache_read_input_tokens": 0}})
	apiError["isApiErrorMessage"], apiError["apiError"], apiError["error"] = true, "usage_limit_reached", "rate_limit"
	usage := map[string]any{"model": "claude-opus-model", "input_tokens": 5, "output_tokens": 2, "cache_read_input_tokens": 1}
	responseUsage := Usage{InputCacheMissTokens: 5, OutputTokens: 2, InputCacheHitTokens: 1}
	for _, test := range []struct {
		name, reason, state, failure string
		usage                        map[string]any
		expected                     Usage
		rows                         []any
	}{
		{"limit after a response", "error", "failed", `"` + limit + `"`, usage, responseUsage,
			[]any{input, request("first"), response("first", "claude-opus-model", "tool_use", toolUse), toolResult, request("second"), apiError}},
		{"limit on the first request", "error", "failed", `"` + limit + `"`, nil, Usage{},
			[]any{input, request("first"), apiError}},
		{"successful retry", "answer", "completed", "", usage, responseUsage,
			[]any{input, request("first"), apiError, request("second"), response("second", "claude-opus-model", "end_turn", answer)}},
		{"another model", "answer", "", "", usage, Usage{},
			[]any{input, request("first"), response("first", "claude-other-model", "end_turn", answer)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ref := Invocation{Provider: Claude, Parent: "parent", Session: "child", Transcript: filepath.Join(t.TempDir(), "child.jsonl"), UsageTranscript: filepath.Join(t.TempDir(), "events.jsonl")}
			complete := map[string]any{"turnId": "turn", "agentId": "child", "reason": test.reason, "isAborted": false}
			if test.usage != nil {
				complete["usage"] = test.usage
			}
			for path, rows := range map[string][]any{
				ref.Transcript: test.rows,
				ref.UsageTranscript: {
					map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "turn", "agentId": "child", "index": 0, "model": "claude-opus-model", "effort": "max"}},
					map[string]any{"type": "turn.complete", "event": complete}},
			} {
				var body []byte
				for _, row := range rows {
					line, err := json.Marshal(row)
					if err != nil {
						t.Fatal(err)
					}
					body = append(append(body, line...), '\n')
				}
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, turn, err := ref.Observe()
			if test.state == "" {
				if err == nil || errors.Is(err, ErrInvocationPending) {
					t.Fatal("a response from another model was accepted", turn, err)
				}
				return
			}
			if err != nil || turn.State != test.state || string(turn.Failure) != test.failure || turn.Usage != test.expected {
				t.Fatal("host API error changed the native turn", turn.State, string(turn.Failure), turn.Usage, err)
			}
		})
	}
}

// Claude writes a message's rows once the whole message is complete, after its
// earlier tool calls have already reached the service.
func TestClaudeToolWaitsForItsMessageRecord(t *testing.T) {
	home := t.TempDir()
	ref := Invocation{Provider: Claude, Parent: "parent", Session: "child", Transcript: filepath.Join(home, "child.jsonl"), UsageTranscript: filepath.Join(home, "events.jsonl")}
	record := func(path string, rows ...any) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		for _, row := range rows {
			if err := json.NewEncoder(file).Encode(row); err != nil {
				t.Fatal(err)
			}
		}
	}
	record(ref.UsageTranscript, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": "turn", "agentId": "child", "index": 0, "model": "claude-opus-model", "effort": "max"}})
	record(ref.Transcript,
		map[string]any{"type": "user", "uuid": "input", "sessionId": "parent", "agentId": "child", "isSidechain": true, "cwd": home, "message": map[string]any{"content": "material"}},
		map[string]any{"type": "api-request", "id": "request", "sessionId": "parent", "agentId": "child", "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
	reference, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	arguments := func(section string) json.RawMessage {
		return json.RawMessage(`{"operation":"workspace","arguments":{"action":"context","section":"` + section + `"}}`)
	}
	verify := func(ctx context.Context, call, section string) <-chan error {
		done := make(chan error, 1)
		go func() {
			done <- VerifyTool(ctx, Call{Provider: Claude, CallID: call}, reference, "worker", arguments(section))
		}()
		return done
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	abandoned, abandon := context.WithCancel(ctx)
	first, second, differing, cancelled := verify(ctx, "call-draft", "draft"), verify(ctx, "call-routes", "routes"), verify(ctx, "call-differing", "points"), verify(abandoned, "call-absent", "draft")
	select {
	case err := <-first:
		t.Fatal("a call was decided before its message was recorded", err)
	case <-time.After(50 * time.Millisecond):
	}
	abandon()
	if err := <-cancelled; !errors.Is(err, context.Canceled) {
		t.Fatal("a cancelled call kept waiting", err)
	}
	for call, section := range map[string]string{"call-draft": "draft", "call-routes": "routes", "call-differing": "draft"} {
		record(ref.Transcript, map[string]any{"type": "assistant", "uuid": call, "sessionId": "parent", "agentId": "child", "isSidechain": true, "requestRef": "request", "message": map[string]any{"model": "claude-opus-model", "stop_reason": "tool_use",
			"content": []any{map[string]any{"type": "tool_use", "id": call, "name": "mcp__plugin_formal-gates_formal-gates__worker", "input": arguments(section)}}}})
	}
	if err := errors.Join(<-first, <-second); err != nil {
		t.Fatal("parallel calls of one message were refused", err)
	}
	if err := <-differing; err == nil || errors.Is(err, ErrInvocationPending) {
		t.Fatal("different original arguments were accepted or kept waiting", err)
	}
}
