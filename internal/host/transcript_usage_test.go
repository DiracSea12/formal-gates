package host

import (
	"strings"
	"testing"
)

// claudeFixture mirrors the current real Claude Code subagent transcript
// shape: one row per content block of a reply, each with its own uuid and the
// reply's message.id and usage. Optional fields may be missing.
const claudeFixture = `{"parentUuid":null,"isSidechain":true,"agentId":"agent-1","type":"user","message":{"role":"user","content":"hello"}}
{"uuid":"u-0001","isSidechain":true,"agentId":"agent-1","type":"assistant","message":{"id":"msg-1","type":"message","role":"assistant","usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":30,"output_tokens":40,"service_tier":"standard"}}}
{"uuid":"u-0002","type":"assistant","message":{"id":"msg-2","usage":{"input_tokens":10,"output_tokens":5}}}
{"uuid":"u-0003","type":"assistant","message":{"id":"msg-1","usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":30,"output_tokens":40}}}
{"type":"assistant","message":{"id":"msg-3","usage":{"input_tokens":1,"output_tokens":2}}}
{"type":"assistant","message":{"content":[{"type":"text","text":"no usage here"}]}}
{"type":"tool_result","message":{"usage":{"input_tokens":999,"output_tokens":999}}}
{"type":"assistant","message":{"id":"msg-4","usage":{"input_tokens":5,"output_tokens":-3}}}
{"broken json line
`

// codexFixture mirrors the current real Codex rollout shape: event_msg
// records with payload.type == "token_count", incremental last_token_usage,
// and cumulative total_token_usage; the last event carries only the
// cumulative counter to exercise the delta fallback.
const codexFixture = `{"timestamp":"2026-07-19T23:17:09.078Z","type":"session_meta","payload":{"session_id":"s-1"}}
{"timestamp":"2026-07-19T23:17:10.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":10,"cache_write_input_tokens":0,"output_tokens":30,"reasoning_output_tokens":5,"total_tokens":130},"last_token_usage":{"input_tokens":100,"cached_input_tokens":10,"cache_write_input_tokens":0,"output_tokens":30,"reasoning_output_tokens":5,"total_tokens":130},"model_context_window":353400},"rate_limits":{"limit_id":"codex"}}}
{"timestamp":"2026-07-19T23:17:11.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150,"cached_input_tokens":10,"cache_write_input_tokens":2,"output_tokens":40,"reasoning_output_tokens":8,"total_tokens":190},"last_token_usage":{"input_tokens":50,"cached_input_tokens":0,"cache_write_input_tokens":2,"output_tokens":10,"reasoning_output_tokens":3,"total_tokens":60},"model_context_window":353400}}}
{"timestamp":"2026-07-19T23:17:11.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":50,"cached_input_tokens":0,"cache_write_input_tokens":2,"output_tokens":10,"reasoning_output_tokens":3,"total_tokens":60}}}}
{"timestamp":"2026-07-19T23:17:12.000Z","type":"response_item","payload":{"type":"message"}}
{"timestamp":"2026-07-19T23:17:13.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":40,"cache_write_input_tokens":2,"output_tokens":80,"reasoning_output_tokens":12,"total_tokens":380}}}}
{"timestamp":"2026-07-19T23:17:13.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":40,"cache_write_input_tokens":2,"output_tokens":80,"reasoning_output_tokens":12,"total_tokens":380}}}}
{"not valid json
`

func TestParseClaudeTranscriptCountsEachReplyOnce(t *testing.T) {
	usage, err := ReadTranscriptUsage("claude-code", strings.NewReader(claudeFixture))
	if err != nil {
		t.Fatal(err)
	}
	// Cache hit is cache_read_input_tokens (30). Cache miss is input_tokens
	// (100+10+1+5) plus cache_creation_input_tokens (20). Output is
	// output_tokens (40+5+2, the negative 3 counts as absent).
	want := Usage{InputCacheHitTokens: 30, InputCacheMissTokens: 136, OutputTokens: 47}
	if usage != want {
		t.Fatalf("usage=%+v want %+v", usage, want)
	}
	// The unified total is the input side only: cache hit plus cache miss.
	if got := usage.InputCacheHitTokens + usage.InputCacheMissTokens; got != 166 {
		t.Fatalf("total input=%d want 166", got)
	}
}

func TestParseCodexTranscriptDeltasCumulativeAndDeduplicatesLastMirror(t *testing.T) {
	usage, err := ReadTranscriptUsage("codex", strings.NewReader(codexFixture))
	if err != nil {
		t.Fatal(err)
	}
	// Reasoning output is a breakdown of output_tokens, never added on top.
	// Hit is cached_input_tokens and miss is the rest of input_tokens, which
	// already includes the cache write tokens (2).
	// Event 1: last usage input 100 / cached 10 / output 30 -> hit 10, miss 90.
	// Event 2: last usage input 50 / cached 0 / output 10 -> hit 0, miss 50.
	// Event 3: duplicate of event 2 -> deduped.
	// Event 5: cumulative only; delta from event 2's cumulative
	//          150/10/40 is 150/30/40 -> hit 30, miss 120.
	// Event 6: duplicate of event 5 -> deduped.
	want := Usage{InputCacheHitTokens: 40, InputCacheMissTokens: 260, OutputTokens: 80}
	if usage != want {
		t.Fatalf("usage=%+v want %+v", usage, want)
	}
	// The unified total is the input side only: cache hit plus cache miss,
	// never output.
	if got := usage.InputCacheHitTokens + usage.InputCacheMissTokens; got != 300 {
		t.Fatalf("total input=%d want 300", got)
	}
}

func TestParseCodexClampsNegativeMiss(t *testing.T) {
	// A corrupted usage where cached exceeds input must yield a zero miss,
	// never a negative number.
	fixture := `{"timestamp":"t1","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":5,"cached_input_tokens":9,"output_tokens":2,"reasoning_output_tokens":1}}}}
`
	usage, err := ReadTranscriptUsage("codex", strings.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	want := Usage{InputCacheHitTokens: 9, InputCacheMissTokens: 0, OutputTokens: 2}
	if usage != want {
		t.Fatalf("usage=%+v want %+v", usage, want)
	}
}

func TestParseTranscriptAcceptsProviderAliases(t *testing.T) {
	for _, provider := range []string{"claude-code", "claude", "claude code"} {
		if _, err := ReadTranscriptUsage(provider, strings.NewReader(claudeFixture)); err != nil {
			t.Fatalf("provider %q failed: %v", provider, err)
		}
	}
	if _, err := ReadTranscriptUsage("cursor", strings.NewReader(codexFixture)); err == nil {
		t.Fatal("unsupported provider accepted an otherwise usable transcript")
	}
}

// Current Codex writes each response as well as a legacy total+last mirror.
// Replayed request records and later rate-limit refreshes must add no tokens.
func TestParseCodexCurrentRequestsAndMirrors(t *testing.T) {
	modern := `{"timestamp":"2026-09-06T16:43:02Z","type":"token_usage_record","payload":{"response_id":"resp-1","usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20},"thread_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20}}}` + "\n"
	mirror := `{"timestamp":"2026-09-06T16:43:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20},"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20}}}}` + "\n"
	second := `{"timestamp":"2026-09-06T16:43:04Z","type":"token_usage_record","payload":{"response_id":"resp-2","usage":{"input_tokens":25,"cached_input_tokens":10,"output_tokens":7},"thread_token_usage":{"input_tokens":125,"cached_input_tokens":50,"output_tokens":27}}}` + "\n"
	for name, content := range map[string]string{
		"modern and mirrors":   modern + mirror + strings.ReplaceAll(mirror, "16:43:03", "16:43:09") + second + modern,
		"legacy before modern": mirror + modern + second,
		"current records only": modern + second + modern,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ReadTranscriptUsage("codex", strings.NewReader(content))
			if err != nil || got != (Usage{InputCacheHitTokens: 50, InputCacheMissTokens: 75, OutputTokens: 27}) {
				t.Fatalf("usage=%+v err=%v", got, err)
			}
		})
	}
}

func TestCodexResumeDoesNotMixThreadAndProcessCounters(t *testing.T) {
	transcript := `{"type":"token_usage_record","payload":{"response_id":"before-resume","usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20},"thread_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":20}}}}
{"type":"token_usage_record","payload":{"response_id":"after-resume-1","usage":{"input_tokens":25,"cached_input_tokens":10,"output_tokens":7},"thread_token_usage":{"input_tokens":125,"cached_input_tokens":50,"output_tokens":27}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":25,"cached_input_tokens":10,"output_tokens":7}}}}
{"type":"token_usage_record","payload":{"response_id":"after-resume-2","usage":{"input_tokens":30,"cached_input_tokens":20,"output_tokens":8},"thread_token_usage":{"input_tokens":155,"cached_input_tokens":70,"output_tokens":35}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":55,"cached_input_tokens":30,"output_tokens":15}}}}
`
	got, err := ReadTranscriptUsage("codex", strings.NewReader(transcript))
	if err != nil || got != (Usage{InputCacheHitTokens: 70, InputCacheMissTokens: 85, OutputTokens: 35}) {
		t.Fatalf("resume usage=%+v err=%v", got, err)
	}
}

func TestDispatchParserDeduplicatesUsage(t *testing.T) {
	line := codexUsageLine("event_msg", "", "one", 100, 40, 20)
	got, err := ReadTranscriptUsage("codex", strings.NewReader("{}\n"+line+line))
	if err != nil || got != (Usage{InputCacheHitTokens: 40, InputCacheMissTokens: 60, OutputTokens: 20}) {
		t.Fatalf("got %+v %v", got, err)
	}
	if _, err = ReadTranscriptUsage("codex", strings.NewReader("{}\n")); err == nil || !strings.Contains(err.Error(), "no parseable token usage") {
		t.Fatalf("missing usage: %v", err)
	}
}
