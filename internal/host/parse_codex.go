package host

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"iter"
)

// codexTokenUsage mirrors the per-request usage object Codex writes into
// rollout token_count events. OutputTokens already includes
// ReasoningOutputTokens; the latter is a breakdown of the output side, not
// an additional charge. InputTokens already includes both cached input and
// Codex's cache_write_input_tokens.
type codexTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
}

func (usage codexTokenUsage) value() Usage {
	cached := nonNegative(&usage.CachedInputTokens)
	return Usage{
		InputCacheHitTokens:  cached,
		InputCacheMissTokens: max(0, nonNegative(&usage.InputTokens)-cached),
		OutputTokens:         nonNegative(&usage.OutputTokens),
	}
}

type codexUsageEvent struct {
	Type     string          `json:"type"`
	ID       string          `json:"id"`
	Model    string          `json:"model"`
	TurnID   string          `json:"turn_id"`
	ThreadID string          `json:"thread_id"`
	Info     json.RawMessage `json:"info"`
}

type codexResponseTokens struct {
	codexUsageEvent
	ResponseID       string           `json:"response_id"`
	Usage            *codexTokenUsage `json:"usage"`
	ThreadTokenUsage *codexTokenUsage `json:"thread_token_usage"`
}

func (response codexResponseTokens) count(seen map[string]bool, first bool, previous codexTokenUsage) (codexTokenUsage, bool) {
	if response.Usage == nil {
		return codexTokenUsage{}, false
	}
	if response.ResponseID != "" {
		key := "response:" + response.ResponseID
		if seen[key] {
			return codexTokenUsage{}, false
		}
		seen[key] = true
	}
	// An equal first thread total is already counted by its cumulative mirror.
	if first && response.ThreadTokenUsage != nil && *response.ThreadTokenUsage == previous {
		return codexTokenUsage{}, true
	}
	return *response.Usage, true
}

// parseCodexTranscript meters native subagent rollouts over their local turns.
// Other Codex sources support token_usage_record and event_msg/token_count.
// Request records are deduplicated by response ID; token_count events mirror
// them once requests are present. Token_count-only sources use cumulative deltas
// and timestamp/model/usage keys. Any preceding cumulative prefix remains counted.
func parseCodexTranscript(reader io.Reader) (Usage, error) {
	var prefix bytes.Buffer
	scanner := codexThreadScanner(io.TeeReader(reader, &prefix))
	first, _, identityErr := scanCodexThreadIdentity(scanner)
	if err := scanner.Err(); err != nil {
		return Usage{}, err
	}
	if first.SourceSubagent {
		if identityErr != nil {
			return Usage{}, identityErr
		}
		thread, err := parseCodexThread(io.MultiReader(&prefix, reader))
		if err != nil {
			return Usage{}, err
		}
		total, available := Usage{}, false
		for _, turn := range thread.Turns {
			total.Add(turn.Usage)
			available = available || turn.UsageAvailable
		}
		if !available {
			return Usage{}, fmt.Errorf("Codex subagent transcript contains no local response token usage")
		}
		return total, nil
	}
	usage := newCodexUsage("")
	if err := scanTranscriptLines(io.MultiReader(&prefix, reader), usage.count); err != nil {
		return Usage{}, err
	}
	return usage.byTurn[""], nil
}

// All executions in a rollout share one cumulative baseline and response history.
type codexUsage struct {
	thread, source, activeTurn string
	previousTotal              codexTokenUsage
	hasRequests                bool
	seen                       map[string]bool
	byTurn                     map[string]Usage
	err                        error
}

func newCodexUsage(thread string) *codexUsage {
	return &codexUsage{thread: thread, byTurn: map[string]Usage{}, seen: map[string]bool{}}
}

func ReadCodexExecutionUsage(raw []byte, thread string, turns iter.Seq[string]) (Usage, error) {
	usage := newCodexUsage(thread)
	if err := scanTranscriptLines(bytes.NewReader(raw), usage.count); err != nil {
		return Usage{}, err
	}
	return usage.sum(turns)
}

func (usage codexUsage) sum(turns iter.Seq[string]) (Usage, error) {
	if usage.err != nil {
		return Usage{}, usage.err
	}
	if len(usage.byTurn) == 0 {
		return Usage{}, fmt.Errorf("transcript contains no parseable token usage")
	}
	var total Usage
	var missing error
	for turn := range turns {
		value, ok := usage.byTurn[turn]
		if !ok {
			missing = fmt.Errorf("Codex usage is unavailable for original turn %s", turn)
		}
		total.Add(value)
	}
	return total, missing
}

func (meter *codexUsage) count(line []byte) bool {
	var record struct {
		Timestamp string              `json:"timestamp"`
		Type      string              `json:"type"`
		Payload   codexResponseTokens `json:"payload"`
	}
	if !decodeCodexRecord(line, &record) {
		return false
	}
	return meter.record(record.Type, record.Timestamp, record.Payload.codexUsageEvent, &record.Payload)
}

func (meter *codexUsage) record(kind, timestamp string, payload codexUsageEvent, response *codexResponseTokens) bool {
	var last, cumulative *codexTokenUsage
	var usage codexTokenUsage
	switch {
	case kind == "session_meta":
		meter.source = payload.ID
		return false
	case kind == "event_msg" && payload.Type == "task_started":
		meter.activeTurn = payload.TurnID
		return false
	case kind == "token_usage_record":
		var ok bool
		usage, ok = response.count(meter.seen, !meter.hasRequests, meter.previousTotal)
		if !ok {
			return false
		}
		meter.hasRequests = true
		last, cumulative = response.Usage, response.ThreadTokenUsage
	case kind == "event_msg" && payload.Type == "token_count":
		var info struct {
			LastTokenUsage  *codexTokenUsage `json:"last_token_usage"`
			TotalTokenUsage *codexTokenUsage `json:"total_token_usage"`
			Model           string           `json:"model"`
		}
		if meter.hasRequests || json.Unmarshal(payload.Info, &info) != nil {
			return false
		}
		last, cumulative = info.LastTokenUsage, info.TotalTokenUsage
		if cumulative != nil {
			usage = cumulativeDelta(*cumulative, meter.previousTotal)
			meter.previousTotal = *cumulative
		} else if last != nil {
			usage = *last
		} else {
			return false
		}
		payload.Model = cmp.Or(payload.Model, info.Model)
	default:
		return false
	}
	if kind != "token_usage_record" || response.ResponseID == "" {
		key := timestamp + "\x00" + payload.Model + "\x00" + codexUsageKey(usage)
		if meter.seen[key] {
			return false
		}
		meter.seen[key] = true
	}
	// Record the last-only key so a total+last event and its last-only mirror
	// at the same timestamp contribute once.
	if last != nil && cumulative != nil {
		meter.seen[timestamp+"\x00"+payload.Model+"\x00"+codexUsageKey(*last)] = true
	}
	// Unscoped transcript reads combine all records under the empty key.
	turn := ""
	if meter.thread != "" {
		turn = cmp.Or(payload.TurnID, meter.activeTurn)
		if meter.source != meter.thread || payload.ThreadID != "" && payload.ThreadID != meter.thread || turn == "" {
			meter.err = fmt.Errorf("Codex usage has no exact original thread and turn")
			return true
		}
	}
	subtotal := meter.byTurn[turn]
	subtotal.Add(usage.value())
	meter.byTurn[turn] = subtotal
	return true
}

// cumulativeDelta computes the per-field delta between consecutive
// cumulative total_token_usage values. A reset (current below previous) is
// used as the next baseline; the decrease itself is not charged.
func cumulativeDelta(current, previous codexTokenUsage) codexTokenUsage {
	delta := func(cur, prev int64) int64 {
		if cur < prev {
			return 0
		}
		return cur - prev
	}
	return codexTokenUsage{
		InputTokens:           delta(current.InputTokens, previous.InputTokens),
		CachedInputTokens:     delta(current.CachedInputTokens, previous.CachedInputTokens),
		OutputTokens:          delta(current.OutputTokens, previous.OutputTokens),
		ReasoningOutputTokens: delta(current.ReasoningOutputTokens, previous.ReasoningOutputTokens),
	}
}

func codexUsageKey(usage codexTokenUsage) string {
	return fmt.Sprintf("%d\x00%d\x00%d\x00%d", usage.InputTokens, usage.CachedInputTokens, usage.OutputTokens, usage.ReasoningOutputTokens)
}
