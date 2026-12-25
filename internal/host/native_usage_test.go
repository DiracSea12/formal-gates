package host

import (
	"strings"
	"testing"
)

const dshMessageUsage = `{"sessionId":"session","event":{"seq":15,"type":"assistant/message","data":{"usage":{"inputTokens":7875,"cacheReadTokens":768,"outputTokens":205,"reasoningTokens":9,"totalTokens":8848}}}}` + "\n"
const dshCachedMessageUsage = `{"sessionId":"session","event":{"seq":22,"type":"assistant/message","data":{"usage":{"inputTokens":3728,"cacheReadTokens":8832,"outputTokens":100,"reasoningTokens":6,"totalTokens":12660}}}}` + "\n"
const zcodeTurnUsage = `{"sessionId":"session","turnId":"turn","seq":1658,"type":"turn.completed","payload":{"usage":{"source":"provider","modelRequestCount":8,"inputTokens":304400,"cacheReadTokens":270848,"outputTokens":23243,"reasoningTokens":0,"totalTokens":327643}}}` + "\n"
const zcodeFailedTurnUsage = `{"sessionId":"session","turnId":"another","seq":1659,"type":"turn.failed","payload":{"usage":{"source":"provider","modelRequestCount":1,"inputTokens":80,"cacheReadTokens":20,"outputTokens":5}}}` + "\n"

func TestNativeUsagePreservesHostTokenCategoriesAndReplay(t *testing.T) {
	for _, tc := range []struct {
		provider string
		content  string
		want     Usage
	}{
		{"dsh", dshMessageUsage + dshCachedMessageUsage + dshMessageUsage, Usage{InputCacheHitTokens: 9600, InputCacheMissTokens: 11603, OutputTokens: 305}},
		{"zcode", zcodeTurnUsage + strings.ReplaceAll(zcodeTurnUsage, `"turnId":"turn"`, `"turnId":"another"`), Usage{InputCacheHitTokens: 541696, InputCacheMissTokens: 67104, OutputTokens: 46486}},
		{"zcode", zcodeTurnUsage + zcodeFailedTurnUsage + zcodeTurnUsage, Usage{InputCacheHitTokens: 270868, InputCacheMissTokens: 33612, OutputTokens: 23248}},
		{"zcode", zcodeFailedTurnUsage, Usage{InputCacheHitTokens: 20, InputCacheMissTokens: 60, OutputTokens: 5}},
		{"dsh", `{"sessionId":"session","event":{"seq":23,"type":"compaction/summary","data":{"llmStreamCall":true,"usage":{"inputTokens":7,"cacheReadTokens":11,"outputTokens":5}}}}` + "\n", Usage{InputCacheHitTokens: 11, InputCacheMissTokens: 7, OutputTokens: 5}},
		// The first request of a session writes the cache and reads nothing from it.
		{"dsh", `{"sessionId":"session","event":{"seq":1,"type":"assistant/message","data":{"usage":{"inputTokens":12,"outputTokens":3,"totalTokens":9015,"cacheWriteTokens":9000}}}}` + "\n", Usage{InputCacheMissTokens: 9012, OutputTokens: 3}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			got, err := ReadTranscriptUsage(tc.provider, strings.NewReader(tc.content))
			if err != nil || got != tc.want {
				t.Fatalf("usage=%+v err=%v want=%+v", got, err, tc.want)
			}
		})
	}
}

// Each source reports 100 cache reads, 60 cache writes, 40 other input and 5
// output in its own native fields.
func TestUsageCountsCacheWritesAsUncachedInput(t *testing.T) {
	for _, tc := range []struct {
		name, provider, content string
	}{
		{"Claude reports writes apart from input", "claude", `{"type":"assistant","message":{"id":"msg-1","usage":{"input_tokens":40,"cache_creation_input_tokens":60,"cache_read_input_tokens":100,"output_tokens":5}}}`},
		{"Claude turn event", "claude", `{"type":"turn.complete","event":{"usage":{"input_tokens":40,"cache_creation_input_tokens":60,"cache_read_input_tokens":100,"output_tokens":5}}}`},
		{"Codex input includes writes", "codex", `{"type":"token_usage_record","payload":{"response_id":"resp-1","usage":{"input_tokens":200,"cached_input_tokens":100,"cache_write_input_tokens":60,"output_tokens":5,"total_tokens":205}}}`},
		{"DSH reports writes apart from input", "dsh", `{"sessionId":"session","event":{"seq":1,"type":"assistant/message","data":{"usage":{"inputTokens":40,"cacheReadTokens":100,"cacheWriteTokens":60,"outputTokens":5,"totalTokens":205}}}}`},
		{"ZCode input includes writes", "zcode", `{"sessionId":"session","turnId":"turn","type":"turn.completed","payload":{"usage":{"source":"provider","modelRequestCount":1,"inputTokens":200,"cacheReadTokens":100,"cacheWriteTokens":60,"outputTokens":5,"totalTokens":205}}}`},
		{"WorkBuddy reports writes apart from input", "workbuddy", `[{"id":"item","session_id":"session","providerData":{"usage":{"inputTokens":40,"outputTokens":5},"rawUsage":{"cache_read_input_tokens":100,"cache_creation_input_tokens":60}}}]`},
		{"WorkBuddy prompt total includes writes", "workbuddy", `[{"id":"item","session_id":"session","providerData":{"usage":{"inputTokens":200,"outputTokens":5},"rawUsage":{"prompt_tokens":200,"prompt_cache_hit_tokens":100,"prompt_cache_write_tokens":60}}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadTranscriptUsage(tc.provider, strings.NewReader(tc.content+"\n"))
			if want := (Usage{InputCacheHitTokens: 100, InputCacheMissTokens: 100, OutputTokens: 5}); err != nil || got != want {
				t.Fatalf("usage=%+v err=%v want=%+v", got, err, want)
			}
		})
	}
}

func TestNativeUsageKeepsIncompleteSourcesUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, provider, content string
	}{
		{"Codex empty transcript", "codex", ""},
		{"DSH missing identity", "dsh", strings.ReplaceAll(dshMessageUsage, `"seq":15,`, "")},
		{"DSH interrupted attempt", "dsh", dshMessageUsage + `{"sessionId":"session","event":{"type":"assistant/attempt","seq":16,"data":{"usage":{"inputTokens":3}}}}`},
		{"DSH conflicting replay", "dsh", dshMessageUsage + strings.ReplaceAll(dshMessageUsage, `"inputTokens":7875`, `"inputTokens":7876`)},
		{"DSH mixed sessions", "dsh", dshMessageUsage + strings.ReplaceAll(dshCachedMessageUsage, `"sessionId":"session"`, `"sessionId":"other"`)},
		{"ZCode missing usage", "zcode", zcodeTurnUsage + `{"sessionId":"session","turnId":"another","type":"turn.completed","payload":{}}`},
		{"ZCode missing input", "zcode", strings.ReplaceAll(zcodeTurnUsage, `"inputTokens":304400,`, "")},
		{"ZCode no backend", "zcode", strings.ReplaceAll(zcodeTurnUsage, `"modelRequestCount":8`, `"modelRequestCount":0`)},
		{"ZCode absent provider", "zcode", strings.ReplaceAll(zcodeTurnUsage, `"source":"provider"`, `"source":"unavailable"`)},
		{"ZCode cache beyond input", "zcode", strings.ReplaceAll(zcodeTurnUsage, `"cacheReadTokens":270848`, `"cacheReadTokens":304401`)},
		{"ZCode conflicting replay", "zcode", zcodeTurnUsage + strings.ReplaceAll(zcodeTurnUsage, `"outputTokens":23243`, `"outputTokens":23244`)},
		{"ZCode mixed sessions", "zcode", zcodeTurnUsage + strings.ReplaceAll(zcodeTurnUsage, `"sessionId":"session"`, `"sessionId":"other"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadTranscriptUsage(tc.provider, strings.NewReader(tc.content))
			if err == nil || got != (Usage{}) {
				t.Fatalf("unavailable source produced usage=%+v err=%v", got, err)
			}
		})
	}
}
