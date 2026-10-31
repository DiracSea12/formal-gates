package host

import (
	"encoding/json"
	"fmt"
	"io"
)

// parseClaudeTranscript sums per-message usage over the assistant lines of a
// Claude Code subagent transcript (agent-<id>.jsonl). Transcript entries can
// be duplicated across rewrites, so lines are deduped by their uuid.
// Unknown line shapes and missing optional fields are skipped, never fatal;
// a transcript with no assistant line carrying usage is a structural failure.
// A formal-gates event file holds turn.complete events instead; its usage is
// the last completed turn's, because a continued child's file carries the
// events of the turns it continues.
func parseClaudeTranscript(reader io.Reader) (Usage, error) {
	total := Usage{}
	var completed *claudeEvent
	seen := map[string]bool{}
	err := scanTranscriptLines(reader, func(line []byte) bool {
		var event claudeEvent
		if json.Unmarshal(line, &event) == nil && event.Type == "turn.complete" {
			completed = &event
			return true
		}
		var entry struct {
			Type    string `json:"type"`
			UUID    string `json:"uuid"`
			Message *struct {
				Usage *struct {
					InputTokens          *int64 `json:"input_tokens"`
					OutputTokens         *int64 `json:"output_tokens"`
					CacheReadInputTokens *int64 `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			return false // unknown line shape: skip, never fatal
		}
		if entry.Type != "assistant" || entry.Message == nil || entry.Message.Usage == nil {
			return false
		}
		if entry.UUID != "" {
			if seen[entry.UUID] {
				return false // duplicated across rewrites: count once
			}
			seen[entry.UUID] = true
		}
		// Priced categories only: cache hit maps to cache_read_input_tokens,
		// cache miss to input_tokens, output to output_tokens. Cache
		// creation tokens are not a priced category and are not recorded.
		total.InputCacheMissTokens += nonNegative(entry.Message.Usage.InputTokens)
		total.OutputTokens += nonNegative(entry.Message.Usage.OutputTokens)
		total.InputCacheHitTokens += nonNegative(entry.Message.Usage.CacheReadInputTokens)
		return true
	})
	if err != nil {
		return Usage{}, err
	}
	if completed != nil {
		if completed.Event.Usage == nil {
			return Usage{}, fmt.Errorf("Claude native turn has no response usage")
		}
		return completed.Event.Usage.value(), nil
	}
	return total, nil
}
