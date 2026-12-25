package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCodexParentUsageKeepsSharedResponseHistoryAcrossTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "parent.jsonl")
	raw := codexIdentity(codexParentID, "")
	for _, id := range []string{"original", "mirror"} {
		raw += codexStarted(id) + codexResponseUsage(codexParentID, id, "response", 10, 4, 3)
		raw += codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": id})
	}
	if err := os.WriteFile(path, []byte(raw+`{"type":`), 0600); err != nil {
		t.Fatal(err)
	}
	thread, measure, err := ReadCodexParentUsage(path, codexParentID, os.ReadFile)
	if err != nil || len(thread.Turns) != 2 || !thread.Turns[1].UsageAvailable {
		t.Fatal("missing local response evidence", err)
	}
	got, err := measure(slices.Values([]string{"original", "mirror"}))
	if err == nil || !strings.Contains(err.Error(), "mirror") || got != (Usage{InputCacheHitTokens: 4, InputCacheMissTokens: 6, OutputTokens: 3}) {
		t.Fatal("parent must retain the original charge and report the unmeasured turn", got, err)
	}
}

func TestCodexMeteringKeepsThreadAndTranscriptBoundaries(t *testing.T) {
	const turn = "work"
	prefix := codexIdentity(codexParentID, "") + codexStarted(turn) +
		codexRecord("event_msg", map[string]any{"type": "notice", "info": "details", "usage": "unrelated"}) +
		codexRecord("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": "unavailable"}})
	path := filepath.Join(t.TempDir(), "parent.jsonl")
	raw := prefix + codexUsageLine("event_msg", "", "2026-09-01T00:00:01Z", 10, 4, 3)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	thread, measure, err := ReadCodexParentUsage(path, codexParentID, os.ReadFile)
	if err != nil || len(thread.Turns) != 1 || thread.Turns[0].UsageAvailable {
		t.Fatal("cumulative counters changed local response evidence", err)
	}
	want := Usage{InputCacheHitTokens: 4, InputCacheMissTokens: 6, OutputTokens: 3}
	got, err := measure(slices.Values([]string{turn}))
	if err != nil || got != want {
		t.Fatal("lost the original cumulative counter", got, err)
	}
	foreign := prefix + codexResponseUsage(codexChildID, turn, "other", 10, 4, 3)
	if err := os.WriteFile(path, []byte(foreign), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadCodexParentUsage(path, codexParentID, os.ReadFile); err == nil {
		t.Fatal("foreign response accepted as parent usage")
	}
	if _, err := ReadCodexExecutionUsage([]byte(foreign), codexParentID, slices.Values([]string{turn})); err == nil {
		t.Fatal("foreign response accepted as execution usage")
	}
	if got, err := ReadTranscriptUsage("codex", strings.NewReader(foreign)); err != nil || got != want {
		t.Fatal("unscoped transcript reader lost the response", got, err)
	}
}

func TestCodexExecutionUsageReadsOnlyItsOriginalTurns(t *testing.T) {
	const thread = "native-thread"
	var rollout strings.Builder
	add := func(kind string, payload map[string]any) {
		t.Helper()
		if err := json.NewEncoder(&rollout).Encode(map[string]any{"type": kind, "payload": payload}); err != nil {
			t.Fatal(err)
		}
	}
	add("session_meta", map[string]any{"id": thread})
	turn := func(id string, input, cached, output int64) {
		add("event_msg", map[string]any{"type": "task_started", "turn_id": id})
		add("event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": map[string]int64{"input_tokens": input, "cached_input_tokens": cached, "output_tokens": output}}})
	}
	turn("first-execution", 100, 20, 10)
	turn("resumed-execution", 175, 35, 18)
	turn("warm-retry", 220, 50, 29)
	check := func(ids []string, expected Usage) {
		t.Helper()
		got, err := ReadCodexExecutionUsage([]byte(rollout.String()), thread, slices.Values(ids))
		if err != nil || got != expected {
			t.Fatalf("usage for %v differs: got %+v, want %+v, err=%v", ids, got, expected, err)
		}
	}
	check([]string{"first-execution"}, Usage{InputCacheMissTokens: 80, InputCacheHitTokens: 20, OutputTokens: 10})
	resumed := []string{"resumed-execution", "warm-retry"}
	resumedUsage := Usage{InputCacheMissTokens: 90, InputCacheHitTokens: 30, OutputTokens: 19}
	check(resumed, resumedUsage)
	turn("later-execution", 440, 155, 64)
	check(resumed, resumedUsage)
	check([]string{"later-execution"}, Usage{InputCacheMissTokens: 115, InputCacheHitTokens: 105, OutputTokens: 35})
	if _, err := ReadCodexExecutionUsage([]byte(rollout.String()), thread, slices.Values([]string{"unmeasured-turn"})); err == nil {
		t.Fatal("missing exact turn usage was accepted")
	}
	for _, id := range []string{"original", "mirror"} {
		add("event_msg", map[string]any{"type": "task_started", "turn_id": id})
		add("token_usage_record", map[string]any{
			"thread_id": thread, "turn_id": id, "response_id": "shared-response",
			"usage": map[string]int{"input_tokens": 7, "output_tokens": 2},
		})
	}
	got, err := ReadCodexExecutionUsage([]byte(rollout.String()), thread, slices.Values([]string{"original", "mirror"}))
	if err == nil || got != (Usage{InputCacheMissTokens: 7, OutputTokens: 2}) {
		t.Fatalf("duplicated response hid missing turn usage or lost known charges: %+v, %v", got, err)
	}
	check(resumed, resumedUsage)
}
