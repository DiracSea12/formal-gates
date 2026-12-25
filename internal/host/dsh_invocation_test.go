package host

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDSHInvocationReadsExactChildAndNativeTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native-session.jsonl")
	prompt := "read original material and claim its exact worker"
	ref := Invocation{Provider: DeepSeek, Transcript: path, Session: "child", Parent: "parent", Turn: "0"}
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
	if err != nil || thread.Workspace != "native-child-workspace" || len(thread.Turns) != 2 || turn.ID != "0" || turn.State != "completed" || turn.Model != `["native-provider","original-model"]` || turn.Effort != "high" || string(turn.ApprovalPolicy) != `"ask"` || string(turn.SandboxPolicy) != `"workspace-write"` || turn.Usage != (Usage{InputCacheMissTokens: 10, InputCacheHitTokens: 4, OutputTokens: 3}) || !turn.UsageAvailable {
		t.Fatalf("original native invocation lost: %+v / %v", turn, err)
	}
	for _, wrong := range []Invocation{
		{Provider: DeepSeek, Transcript: path, Session: "other", Parent: "parent"},
		{Provider: DeepSeek, Transcript: path, Session: "child", Parent: "other"},
		{Provider: DeepSeek, Transcript: path, Session: "child", Parent: "parent", Turn: "missing"},
	} {
		if _, _, err := wrong.Observe(); err == nil {
			t.Fatalf("accepted foreign native source: %+v", wrong)
		}
	}
}

func TestDSHInvocationFollowsLocalWorkspaceRoot(t *testing.T) {
	ref := Invocation{Provider: DeepSeek, Transcript: filepath.Join(t.TempDir(), "native-session.jsonl"), Session: "child", Parent: "parent", Turn: "1"}
	transcript := `{"header":{"version":4,"id":"child","cwd":"/project","parentSession":"parent","origin":"subagent","isSeeded":false},"inheritedEventCount":0}
{"sessionId":"child","event":{"seq":0,"type":"subagent/descriptor","data":{"version":3,"mode":"continuable"}}}
{"sessionId":"child","event":{"seq":1,"type":"workspace-root/change","data":{"cwd":"/project/isolated"}}}
{"sessionId":"child","event":{"seq":2,"type":"turn/start","data":{"turn":1}}}
{"sessionId":"child","event":{"seq":3,"type":"request/header","data":{"header":{"config":{"provider":"provider","model":"model"}}}}}
`
	check := func(workspace, state string) {
		t.Helper()
		if err := os.WriteFile(ref.Transcript, []byte(transcript), 0600); err != nil {
			t.Fatal(err)
		}
		thread, turn, err := ref.Observe()
		if err != nil || thread.Workspace != workspace || turn.State != state {
			t.Fatalf("workspace %q, turn %q, error %v, want %q and %q", thread.Workspace, turn.State, err, workspace, state)
		}
	}
	check("/project/isolated", "running")
	transcript += `{"sessionId":"child","event":{"seq":4,"type":"workspace-root/change","data":{"cwd":"/different","host":{"id":"remote","cwd":"/project/isolated"}}}}
{"sessionId":"child","event":{"seq":5,"type":"working-directory/change","data":{"cwd":"/project/isolated"}}}
{"sessionId":"child","event":{"seq":6,"type":"turn/end","data":{"turn":1,"reason":{"kind":"completed"}}}}
`
	check("/different", "completed")
}

func TestDSHInvocationTerminalReasonsPreserveNativeFailure(t *testing.T) {
	for _, reason := range []string{"error", "blocked", "max-tokens", "aborted", "interrupted", "forked", "unsupported"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			prompt := "original worker input"
			ref := Invocation{Provider: DeepSeek, Session: "child", Parent: "parent", Turn: "0", Transcript: filepath.Join(directory, "session.jsonl")}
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

func TestDSHInvocationToolFactsKeepOriginalTurnAndCallerState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native-session.jsonl")
	ref := Invocation{Provider: DeepSeek, Transcript: path, Session: "child", Parent: "parent", Turn: "0"}
	rows := []any{map[string]any{"header": map[string]any{"id": "child", "parentSession": "parent", "origin": "subagent", "isSeeded": false}, "inheritedEventCount": 0}}
	event := func(kind string, data any) {
		rows = append(rows, map[string]any{"sessionId": "child", "event": map[string]any{"seq": len(rows) - 1, "type": kind, "data": data}})
	}
	event("turn/start", map[string]any{"turn": 0})
	event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
	event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "provider", "model": "model"}}})
	event("tool/call", map[string]any{"turn": 0, "step": 1, "callId": "private", "name": "workspace", "arguments": `{"action":"context"}`})
	event("tool/result", map[string]any{"turn": 0, "step": 1, "message": map[string]any{"role": "tool", "toolCallId": "private", "content": []any{map[string]any{"type": "text", "text": "private role material"}}}})
	event("tool/call", map[string]any{"turn": 0, "step": 2, "callId": "original-command", "name": "bash", "arguments": `{"command":"label DSH"}`})
	event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}})
	event("turn/start", map[string]any{"turn": 1})
	event("tool/call", map[string]any{"turn": 1, "step": 0, "callId": "other-command", "name": "bash", "arguments": `{"command":"label peer"}`})
	event("tool/result", map[string]any{"turn": 1, "step": 0, "message": map[string]any{"toolCallId": "other-command", "content": "peer output"}})
	event("tool/result", map[string]any{"turn": 0, "step": 2, "message": map[string]any{"toolCallId": "original-command", "content": []any{map[string]any{"type": "text", "text": "DSH original output"}}, "isError": true, "_meta": map[string]any{"unknown": "private metadata"}}})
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
	for range 2 {
		thread, turn, err := ref.Observe()
		if err != nil || turn.State != "completed" || len(turn.Tools) != 0 || len(thread.NativeCalls) != 2 {
			t.Fatalf("native facts changed original caller/turn: %+v %+v %v", thread, turn, err)
		}
		call := thread.NativeCalls[1]
		if call.CallID != "original-command" || call.Arguments != `{"command":"label DSH"}` || !strings.Contains(string(call.Output), "DSH original output") || !strings.Contains(string(call.Output), `"isError":true`) || strings.Contains(string(call.Output), "peer output") || strings.Contains(string(call.Output), "private metadata") {
			t.Fatal("original tool input/output or turn identity changed", call)
		}
		if thread.NativeCalls[0].Namespace != "formal-gates" {
			t.Fatal("native plugin tool registration identity was lost")
		}
	}
	original, err := os.ReadFile(path)
	if err != nil || string(original) != string(body) {
		t.Fatal("observation rewrote original session", err)
	}
}

func TestDSHInvocationUnmeteredAttemptPreservesOriginalFacts(t *testing.T) {
	for _, state := range []string{"running", "error", "completed"} {
		t.Run(state, func(t *testing.T) {
			ref := Invocation{Provider: DeepSeek, Session: "child", Parent: "parent", Turn: "1", Transcript: filepath.Join(t.TempDir(), "session.jsonl")}
			rows := []any{map[string]any{"header": map[string]any{"id": ref.Session, "parentSession": ref.Parent, "origin": "subagent", "isSeeded": false}, "inheritedEventCount": 0}}
			event := func(kind string, data any) {
				rows = append(rows, map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": len(rows) - 1, "type": kind, "data": data}})
			}
			failure := map[string]any{"message": "DeepSeek Messages transport failed", "code": "TRANSPORT"}
			event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
			event("turn/start", map[string]any{"turn": 1})
			event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash", "reasoningEffort": "high"}}})
			event("assistant/message", map[string]any{"turn": 1, "step": 1, "usage": map[string]any{"inputTokens": 8, "cacheReadTokens": 3, "outputTokens": 2}})
			event("tool/call", map[string]any{"turn": 1, "step": 1, "callId": "original-call", "name": "worker", "arguments": `{"operation":"workspace","arguments":{"action":"context"}}`})
			event("assistant/attempt", map[string]any{"turn": 1, "step": 2, "stream": []any{map[string]any{"type": "chunk", "chunk": map[string]any{"type": "finish", "reason": map[string]any{"kind": "error", "failure": failure}}}}})
			if state == "completed" {
				event("assistant/message", map[string]any{"turn": 1, "step": 3, "usage": map[string]any{"inputTokens": 5, "cacheReadTokens": 4, "outputTokens": 1}})
			}
			if state != "running" {
				reason := map[string]any{"kind": state}
				if state == "error" {
					reason["error"] = failure
				}
				event("turn/end", map[string]any{"turn": 1, "reason": reason})
			}
			var body []byte
			for _, row := range rows {
				line, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				body = append(body, append(line, '\n')...)
			}
			if err := os.WriteFile(ref.Transcript, body, 0600); err != nil {
				t.Fatal(err)
			}
			wantState := state
			if state == "error" {
				wantState = "failed"
			}
			for range 2 {
				thread, turn, err := ref.Observe()
				if err != nil || turn.ID != ref.Turn || turn.State != wantState || turn.Model != `["deepseek-official","deepseek-flash"]` || turn.Effort != "high" || turn.UsageAvailable || turn.Usage != (Usage{}) || len(thread.NativeCalls) != 1 || thread.NativeCalls[0].CallID != "original-call" {
					t.Fatal("unmetered attempt discarded original native facts", thread, turn, err)
				}
				if state == "error" && (turn.Reason != "error" || !strings.Contains(string(turn.Failure), "TRANSPORT")) {
					t.Fatal("original terminal failure was replaced", turn)
				}
			}
			descriptor, err := Lookup(DeepSeek)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := descriptor.ReadUsage(strings.NewReader(string(body))); err == nil || !strings.Contains(err.Error(), "no committed usage") {
				t.Fatal("partial measured usage became the complete cost", err)
			}
		})
	}
}
