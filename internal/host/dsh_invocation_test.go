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

func TestDSHInvocationSelectsOriginalInputAndNativeTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native-session.jsonl")
	prompt := "read original material and claim its exact worker"
	ref := Invocation{Provider: DeepSeek, Transcript: path, Session: "child", Parent: "parent", InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))}
	if _, _, err := ref.Observe(); !errors.Is(err, ErrInvocationPending) {
		t.Fatal(err)
	}
	var body []byte
	appendJSON := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		body = append(append(body, raw...), '\n')
	}
	appendJSON(map[string]any{"header": map[string]any{"id": "child", "parentSession": "parent", "origin": "subagent", "isSeeded": false}, "inheritedEventCount": 0})
	seq := 0
	event := func(kind string, data any) {
		appendJSON(map[string]any{"sessionId": "child", "event": map[string]any{"seq": seq, "type": kind, "data": data}})
		seq++
	}
	event("turn/start", map[string]any{"turn": 0})
	event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
	event("approval/policy", map[string]any{"policy": "ask"})
	event("sandbox/mode", map[string]any{"mode": "workspace-write"})
	event("working-directory/change", map[string]any{"cwd": "native-child-workspace"})
	event("compaction/summary", map[string]any{"llmStreamCall": true, "usage": map[string]any{"inputTokens": 2, "cacheReadTokens": 1, "outputTokens": 1}})
	event("user/message", map[string]any{"id": "native-message", "role": "user", "content": []any{map[string]any{"type": "text", "text": prompt}}})
	event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "native-provider", "model": "original-model", "reasoningEffort": "high"}}})
	event("assistant/message", map[string]any{"turn": 0, "step": 0, "usage": map[string]any{"inputTokens": 8, "cacheReadTokens": 3, "outputTokens": 2}})
	event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}})
	event("turn/start", map[string]any{"turn": 1})
	event("user/message", map[string]any{"id": "other-message", "role": "user", "content": []any{map[string]any{"type": "text", "text": "unrelated"}}})
	event("assistant/message", map[string]any{"turn": 1, "step": 0, "usage": map[string]any{"inputTokens": 800, "cacheReadTokens": 300, "outputTokens": 200}})
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	thread, turn, err := ref.Observe()
	if err != nil || thread.Workspace != "native-child-workspace" || len(thread.Turns) != 2 || turn.ID != "0" || turn.State != "completed" || turn.Model != `["native-provider","original-model"]` || turn.Effort != "high" || turn.ApprovalPolicy != "ask" || string(turn.SandboxPolicy) != `"workspace-write"` || turn.Usage != (Usage{InputCacheMissTokens: 10, InputCacheHitTokens: 4, OutputTokens: 3}) || !turn.UsageAvailable {
		t.Fatalf("original native invocation lost: %+v / %v", turn, err)
	}
	for _, wrong := range []Invocation{
		{Provider: DeepSeek, Transcript: path, Session: "other", Parent: "parent", InputDigest: ref.InputDigest},
		{Provider: DeepSeek, Transcript: path, Session: "child", Parent: "other", InputDigest: ref.InputDigest},
		{Provider: DeepSeek, Transcript: path, Session: "child", Parent: "parent", InputDigest: ref.InputDigest, Turn: "1"},
	} {
		if _, _, err := wrong.Observe(); err == nil {
			t.Fatalf("accepted foreign native source: %+v", wrong)
		}
	}
}

func TestDSHInvocationTerminalReasonsPreserveNativeFailure(t *testing.T) {
	for _, reason := range []string{"error", "blocked", "max-tokens", "aborted", "interrupted", "forked", "unsupported"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			prompt := "original worker input"
			ref := Invocation{Provider: DeepSeek, Session: "child", Parent: "parent", Turn: "0", Transcript: filepath.Join(directory, "session.jsonl"), InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))}
			var rows []any
			rows = append(rows, map[string]any{"header": map[string]any{"id": "child", "parentSession": "parent", "origin": "subagent", "isSeeded": false}, "inheritedEventCount": 0})
			event := func(kind string, data any) {
				rows = append(rows, map[string]any{"sessionId": "child", "event": map[string]any{"seq": len(rows) - 1, "type": kind, "data": data}})
			}
			event("turn/start", map[string]any{"turn": 0})
			event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
			event("user/message", map[string]any{"id": "input", "role": "user", "content": []any{map[string]any{"type": "text", "text": prompt}}})
			event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "native-provider", "model": "original-model", "reasoningEffort": "high"}}})
			terminal := map[string]any{"kind": reason}
			if reason == "error" {
				terminal["error"] = json.RawMessage(`{"message":"Original API failure","code":"RATE_LIMIT","status":429,"providerRetryAfterMs":1000}`)
			}
			event("turn/end", map[string]any{"turn": 0, "reason": terminal})
			var body []byte
			for _, row := range rows {
				line, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				body = append(append(body, line...), '\n')
			}
			if err := os.WriteFile(ref.Transcript, body, 0600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				_, turn, err := ref.Observe()
				if reason == "unsupported" {
					if err == nil || !strings.Contains(err.Error(), "terminal reason is unavailable") {
						t.Fatal("unknown protocol reason became an accepted terminal", turn, err)
					}
					continue
				}
				want := reason
				if reason == "error" || reason == "blocked" || reason == "max-tokens" {
					want = "failed"
				}
				if err != nil || turn.State != want || turn.Reason != reason || turn.UsageAvailable || turn.Model != `["native-provider","original-model"]` || turn.ID != "0" {
					t.Fatal("native terminal lost original facts", turn, err)
				}
				if reason == "error" && string(turn.Failure) != string(terminal["error"].(json.RawMessage)) {
					t.Fatal("native structured cause was replaced", string(turn.Failure))
				}
			}
		})
	}
}
