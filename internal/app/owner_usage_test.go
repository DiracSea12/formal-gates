package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

const ownerCodexStart = `{"timestamp":"start","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10}}}}
`
const ownerCodexEnd = `{"timestamp":"end","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":160,"cached_input_tokens":25,"output_tokens":14}}}}
`

func TestOwnerIntervalUsesBothExistingParsers(t *testing.T) {
	for _, tc := range []struct{ provider, start, end string }{
		{"codex", ownerCodexStart, ownerCodexEnd},
		{"claude", `{"type":"assistant","uuid":"before","message":{"id":"msg-before","usage":{"input_tokens":80,"cache_read_input_tokens":20,"output_tokens":10}}}` + "\n",
			`{"type":"assistant","uuid":"after","message":{"id":"msg-after","usage":{"input_tokens":55,"cache_read_input_tokens":5,"output_tokens":4}}}` + "\n"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			path := writeOwnerUsageFixture(t, tc.start)
			baseline, err := captureOwnerBaseline(tc.provider, path)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate process restart: only the small JSON baseline survives.
			data, err := json.Marshal(baseline)
			if err != nil {
				t.Fatal(err)
			}
			var restored workflow.OwnerUsageBaseline
			if err := json.Unmarshal(data, &restored); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.start+tc.end), 0o600); err != nil {
				t.Fatal(err)
			}
			usage, err := measureOwner(tc.provider, path, &restored)
			want := host.Usage{InputCacheHitTokens: 5, InputCacheMissTokens: 55, OutputTokens: 4}
			if err != nil || usage != want {
				t.Fatalf("delta=%+v err=%v, want %+v", usage, err, want)
			}
		})
	}
}

func TestOwnerBaselineAndEndMustBeVerifiable(t *testing.T) {
	for _, tc := range []struct{ name, provider, content string }{
		{"missing provider", "", ownerCodexStart},
		{"unsupported provider", "cursor", ownerCodexStart},
		{"missing usage", "codex", "{}\n"},
		{"unparseable", "codex", "not json\n"},
		{"partial tail", "codex", ownerCodexStart + `{"type":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := captureOwnerBaseline(tc.provider, writeOwnerUsageFixture(t, tc.content)); err == nil {
				t.Fatal("unverifiable baseline was accepted")
			}
		})
	}
	for _, name := range []string{"missing baseline", "missing source", "truncated", "rewritten", "longer rewrite", "rewritten partial tail", "partial tail", "terminated partial tail", "malformed tail", "unparseable end"} {
		t.Run(name, func(t *testing.T) {
			path := writeOwnerUsageFixture(t, ownerCodexStart)
			baseline, err := captureOwnerBaseline("codex", path)
			if err != nil {
				t.Fatal(err)
			}
			content := ownerCodexStart + ownerCodexEnd
			switch name {
			case "missing baseline":
				baseline = nil
			case "missing source":
				path += ".missing"
			case "truncated":
				content = "{}\n"
			case "rewritten":
				content = strings.ReplaceAll(ownerCodexStart, "100", "200")
			case "longer rewrite":
				content = strings.ReplaceAll(content, "100", "200") + "{}\n"
			case "rewritten partial tail":
				content = strings.ReplaceAll(ownerCodexStart, "100", "200") + `{"type":`
			case "partial tail":
				content += `{"type":`
			case "terminated partial tail":
				content += "{\"type\":\n"
			case "malformed tail":
				content += "not json"
			case "unparseable end":
				content = ownerCodexStart + "not json\n"
			}
			if name != "missing source" {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			usage, err := measureOwner("codex", path, baseline)
			if err == nil || usage != (host.Usage{}) {
				t.Fatalf("unverifiable interval produced usage=%+v err=%v", usage, err)
			}
			wantReadFailure := name == "missing source" || name == "partial tail"
			if ownerTranscriptReadFailed(err) != wantReadFailure {
				t.Fatalf("source read classification = %v, error = %v", ownerTranscriptReadFailed(err), err)
			}
		})
	}
}

func TestOwnerUnchangedTranscriptHasExactZeroUsage(t *testing.T) {
	path := writeOwnerUsageFixture(t, ownerCodexStart)
	baseline, err := captureOwnerBaseline("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := measureOwner("codex", path, baseline)
	if err != nil || usage != (host.Usage{}) {
		t.Fatalf("unchanged source usage=%+v err=%v", usage, err)
	}
}

func TestOwnerTranscriptDistinguishesNativeUsageErrors(t *testing.T) {
	path := writeOwnerUsageFixture(t, dshMessageUsage)
	baseline, err := captureOwnerBaseline("deepseek-harness", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, provider, continuation, reason string }{
		{"interrupted attempt", "deepseek-harness", `{"sessionId":"session","event":{"seq":16,"type":"assistant/attempt","data":{}}}` + "\n", "DSH interrupted model attempt has no committed usage"},
		{"missing committed usage", "deepseek-harness", `{"sessionId":"session","event":{"seq":16,"type":"assistant/message","data":{}}}` + "\n", "DSH committed model event identity or usage is unavailable"},
		{"unsupported provider", "unsupported", "", `unsupported transcript provider "unsupported"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(dshMessageUsage+tc.continuation), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := measureOwner(tc.provider, path, baseline)
			if err == nil || err.Error() != tc.reason || ownerTranscriptReadFailed(err) {
				t.Fatalf("native semantic error was classified as a transient read: %v", err)
			}
		})
	}
}

func TestOwnerTranscriptRejectsRegressedNativeUsage(t *testing.T) {
	start := `{"type":"assistant","uuid":"before","message":{"id":"msg-before","usage":{"input_tokens":100,"cache_read_input_tokens":20,"output_tokens":10}}}` + "\n"
	end := `{"type":"turn.complete","event":{"usage":{"input_tokens":50,"cache_read_input_tokens":10,"output_tokens":5}}}` + "\n"
	path := writeOwnerUsageFixture(t, start)
	baseline, err := captureOwnerBaseline("claude", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(start+end), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = measureOwner("claude", path, baseline)
	if err == nil || err.Error() != "owner usage interval is inconsistent" || ownerTranscriptReadFailed(err) {
		t.Fatalf("regressed cumulative usage was classified as a transient read: %v", err)
	}
}

func TestOwnerTranscriptRecoversIncompleteNativeRecord(t *testing.T) {
	path := writeOwnerUsageFixture(t, dshMessageUsage)
	baseline, err := captureOwnerBaseline("deepseek-harness", path)
	if err != nil {
		t.Fatal(err)
	}
	partial := dshCachedMessageUsage[:len(dshCachedMessageUsage)/2]
	if err := os.WriteFile(path, []byte(dshMessageUsage+partial), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = measureOwner("deepseek-harness", path, baseline)
	if err == nil || err.Error() != "owner transcript has no complete trailing record" || !ownerTranscriptReadFailed(err) {
		t.Fatalf("incomplete native record was not classified as retryable: %v", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(dshCachedMessageUsage[len(partial):]); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	usage, err := measureOwner("deepseek-harness", path, baseline)
	if err != nil {
		t.Fatal(err)
	}
	want := host.Usage{InputCacheHitTokens: 8832, InputCacheMissTokens: 3728, OutputTokens: 100}
	repeat, err := measureOwner("deepseek-harness", path, baseline)
	if usage != want || repeat != want || err != nil {
		t.Fatalf("completed native record did not restore exact usage: first %+v, repeated %+v %v", usage, repeat, err)
	}
}

func ownerUsageEvent(stamp string, input, cached, output int64) string {
	raw, _ := json.Marshal(map[string]any{"timestamp": stamp, "type": "event_msg", "payload": map[string]any{"type": "token_count", "model": "qa-model", "info": map[string]any{"last_token_usage": map[string]int64{"input_tokens": input, "cached_input_tokens": cached, "output_tokens": output, "reasoning_output_tokens": output / 2}}}})
	return string(raw) + "\n"
}

func TestOwnerIntervalExcludesHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.jsonl")
	first := ownerUsageEvent("one", 100, 40, 20)
	if err := os.WriteFile(path, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	baseline, err := captureOwnerBaseline("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.Usage != (workflow.TokenUsage{InputCacheHitTokens: 40, InputCacheMissTokens: 60, OutputTokens: 20}) || baseline.Size != int64(len(first)) || baseline.Digest == "" {
		t.Fatalf("baseline %+v", baseline)
	}
	if err := os.WriteFile(path, []byte(first+ownerUsageEvent("two", 35, 15, 8)), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := measureOwner("codex", path, baseline)
	if err != nil || got != (host.Usage{InputCacheHitTokens: 15, InputCacheMissTokens: 20, OutputTokens: 8}) {
		t.Fatalf("got %+v err %v", got, err)
	}
	got2, err := measureOwner("codex", path, baseline)
	if err != nil || got2 != got {
		t.Fatalf("repeat %+v %v", got2, err)
	}
}

func TestOwnerIntervalRequiresSupportedProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.jsonl")
	if err := os.WriteFile(path, []byte(ownerUsageEvent("one", 100, 40, 20)), 0600); err != nil {
		t.Fatal(err)
	}
	baseline, err := captureOwnerBaseline("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := measureOwner("cursor", path, baseline)
	if err == nil || got != (host.Usage{}) {
		t.Fatalf("got %+v, err %v", got, err)
	}
}

const dshMessageUsage = `{"sessionId":"session","event":{"seq":15,"type":"assistant/message","data":{"usage":{"inputTokens":7875,"cacheReadTokens":768,"outputTokens":205,"reasoningTokens":9,"totalTokens":8848}}}}` + "\n"
const dshCachedMessageUsage = `{"sessionId":"session","event":{"seq":22,"type":"assistant/message","data":{"usage":{"inputTokens":3728,"cacheReadTokens":8832,"outputTokens":100,"reasoningTokens":6,"totalTokens":12660}}}}` + "\n"
const zcodeTurnUsage = `{"sessionId":"session","turnId":"turn","seq":1658,"type":"turn.completed","payload":{"usage":{"source":"provider","modelRequestCount":8,"inputTokens":304400,"cacheReadTokens":270848,"outputTokens":23243,"reasoningTokens":0,"totalTokens":327643}}}` + "\n"

func TestNativeOwnerIntervalUsesPersistedUsageBaseline(t *testing.T) {
	for _, tc := range []struct {
		provider, start, continuation string
		want                          host.Usage
	}{
		{"dsh", dshMessageUsage, dshCachedMessageUsage, host.Usage{InputCacheHitTokens: 8832, InputCacheMissTokens: 3728, OutputTokens: 100}},
		{"zcode", zcodeTurnUsage, strings.ReplaceAll(zcodeTurnUsage, `"turnId":"turn"`, `"turnId":"another"`), host.Usage{InputCacheHitTokens: 270848, InputCacheMissTokens: 33552, OutputTokens: 23243}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			path := writeOwnerUsageFixture(t, tc.start)
			baseline, err := captureOwnerBaseline(tc.provider, path)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(baseline)
			if err != nil {
				t.Fatal(err)
			}
			var restored workflow.OwnerUsageBaseline
			if err := json.Unmarshal(encoded, &restored); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.start+tc.continuation), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := measureOwner(tc.provider, path, &restored)
			if err != nil || got != tc.want {
				t.Fatalf("owner interval=%+v err=%v want=%+v", got, err, tc.want)
			}
		})
	}
}

// Claude writes one row per content block, each repeating the usage of the whole
// reply. A reply whose first row precedes the interval belongs before it.
func TestOwnerIntervalCountsEachClaudeReplyOnce(t *testing.T) {
	row := func(uuid, reply string, output int) string {
		return fmt.Sprintf(`{"type":"assistant","uuid":%q,"message":{"id":%q,"usage":{"input_tokens":2,"cache_read_input_tokens":1000,"output_tokens":%d}}}`, uuid, reply, output) + "\n"
	}
	start := row("row-1", "msg-start", 300)
	path := writeOwnerUsageFixture(t, start)
	baseline, err := captureOwnerBaseline("claude", path)
	if err != nil {
		t.Fatal(err)
	}
	interval := row("row-2", "msg-start", 300) +
		row("row-3", "msg-a", 40) + row("row-4", "msg-a", 40) + row("row-5", "msg-a", 40) +
		row("row-6", "msg-b", 7)
	if err := os.WriteFile(path, []byte(start+interval), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := measureOwner("claude", path, baseline)
	if err != nil {
		t.Fatal(err)
	}
	want := host.Usage{InputCacheMissTokens: 2 + 2, InputCacheHitTokens: 1000 + 1000, OutputTokens: 40 + 7}
	if got != want {
		t.Fatalf("owner interval=%+v want=%+v", got, want)
	}
}

func TestOwnerIntervalStreamsTheTranscript(t *testing.T) {
	row := func(id string, input int64) string {
		raw, _ := json.Marshal(map[string]any{"type": "assistant", "uuid": id, "message": map[string]any{
			"id": id, "content": strings.Repeat("x", 64<<10), "usage": map[string]int64{"input_tokens": input, "output_tokens": 1},
		}})
		return string(raw) + "\n"
	}
	var history strings.Builder
	for i := 0; history.Len() < 64<<20; i++ {
		history.WriteString(row(fmt.Sprint("history-", i), 1))
	}
	path := writeOwnerUsageFixture(t, history.String())
	allocated := func(read func() error) uint64 {
		t.Helper()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := read(); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	var baseline *workflow.OwnerUsageBaseline
	capture := allocated(func() (err error) {
		baseline, err = captureOwnerBaseline("claude", path)
		return err
	})
	if err := os.WriteFile(path, []byte(history.String()+row("end", 7)), 0o600); err != nil {
		t.Fatal(err)
	}
	var usage host.Usage
	measure := allocated(func() (err error) {
		usage, err = measureOwner("claude", path, baseline)
		return err
	})
	if usage != (host.Usage{InputCacheMissTokens: 7, OutputTokens: 1}) || baseline.Size != int64(history.Len()) {
		t.Fatalf("streamed interval = %+v, baseline size %d of %d", usage, baseline.Size, history.Len())
	}
	if limit := uint64(history.Len() / 4); capture > limit || measure > limit {
		t.Fatalf("owner reads allocated %d and %d bytes for a %d-byte transcript", capture, measure, history.Len())
	}
}

func writeOwnerUsageFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
