package host

import (
	"encoding/json"
	"fmt"
	"io"
)

// claudeReplies keeps the usage of each model reply. Claude Code writes one row
// per content block of a reply, and every row repeats the reply's usage.
type claudeReplies map[string]Usage

func (replies claudeReplies) record(id string, usage ClaudeUsage) {
	value, prior := usage.Value(), replies[id]
	replies[id] = Usage{
		InputCacheHitTokens:  max(prior.InputCacheHitTokens, value.InputCacheHitTokens),
		InputCacheMissTokens: max(prior.InputCacheMissTokens, value.InputCacheMissTokens),
		OutputTokens:         max(prior.OutputTokens, value.OutputTokens),
	}
}

func (replies claudeReplies) total() Usage {
	var total Usage
	for _, usage := range replies {
		total.Add(usage)
	}
	return total
}

// parseClaudeTranscript sums the usage of each reply in a Claude Code
// transcript, identified by its message.id.
// Unknown line shapes and missing optional fields are skipped, never fatal;
// a transcript with no assistant line carrying usage is a structural failure.
// A formal-gates event file holds turn.complete events instead; its usage is
// the last completed turn's, because a continued child's file carries the
// events of the turns it continues.
func parseClaudeTranscript(reader io.Reader) (Usage, error) {
	var completed *ClaudeEvent
	replies := claudeReplies{}
	err := scanTranscriptLines(reader, func(line []byte) bool {
		var event ClaudeEvent
		if json.Unmarshal(line, &event) == nil && event.Type == "turn.complete" {
			completed = &event
			return true
		}
		var entry struct {
			Type    string `json:"type"`
			Message *struct {
				ID    string       `json:"id"`
				Usage *ClaudeUsage `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			return false // unknown line shape: skip, never fatal
		}
		if entry.Type != "assistant" || entry.Message == nil || entry.Message.Usage == nil {
			return false
		}
		replies.record(entry.Message.ID, *entry.Message.Usage)
		return true
	})
	if err != nil {
		return Usage{}, err
	}
	if completed != nil {
		if completed.Event.Usage == nil {
			return Usage{}, fmt.Errorf("Claude native turn has no response usage")
		}
		return completed.Event.Usage.Value(), nil
	}
	return replies.total(), nil
}
