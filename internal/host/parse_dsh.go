package host

import (
	"encoding/json"
	"fmt"
	"io"
)

// DSH committed messages report cache reads and cache writes apart from the
// remaining input, and may omit either when it is zero.
// Reasoning is included in output; repeated sequence numbers are replayed events.
func parseDSHTranscript(reader io.Reader) (Usage, error) {
	ledger := usageLedger{}
	var invalid error
	err := scanTranscriptLines(reader, func(line []byte) bool {
		var raw struct {
			Session string `json:"sessionId"`
			Event   struct {
				Type string `json:"type"`
				Seq  *int64 `json:"seq"`
				Data struct {
					LLM   bool `json:"llmStreamCall"`
					Usage *struct {
						Input      *int64 `json:"inputTokens"`
						Output     *int64 `json:"outputTokens"`
						CacheRead  int64  `json:"cacheReadTokens"`
						CacheWrite int64  `json:"cacheWriteTokens"`
					} `json:"usage"`
				} `json:"data"`
			} `json:"event"`
		}
		if json.Unmarshal(line, &raw) != nil {
			return false
		}
		if raw.Event.Type == "assistant/attempt" {
			invalid = fmt.Errorf("DSH interrupted model attempt has no committed usage")
			return false
		}
		if raw.Event.Type != "assistant/message" && !(raw.Event.Type == "compaction/summary" && raw.Event.Data.LLM) {
			return false
		}
		u := raw.Event.Data.Usage
		if raw.Session == "" || raw.Event.Seq == nil || *raw.Event.Seq < 0 || u == nil || u.Input == nil || u.Output == nil || *u.Input < 0 || *u.Output < 0 || u.CacheRead < 0 {
			invalid = fmt.Errorf("DSH committed model event identity or usage is unavailable")
			return false
		}
		value := Usage{InputCacheMissTokens: *u.Input + u.CacheWrite, InputCacheHitTokens: u.CacheRead, OutputTokens: *u.Output}
		if err := ledger.record(raw.Session, fmt.Sprint(*raw.Event.Seq), value); err != nil {
			invalid = err
			return false
		}
		return true
	})
	if invalid != nil {
		return Usage{}, invalid
	}
	if err != nil {
		return Usage{}, err
	}
	return ledger.total, nil
}
