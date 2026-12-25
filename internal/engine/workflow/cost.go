package workflow

import (
	"encoding/json"
	"strings"
)

// TokenUsage is the measured usage carried by an accepted source observation.
type TokenUsage struct {
	InputCacheHitTokens  int64
	InputCacheMissTokens int64
	OutputTokens         int64
}

// Source markers for a dispatch cost entry.
const (
	// CostTranscript marks an entry backfilled from a parsed transcript.
	CostTranscript = "transcript"
	// CostUnavailable marks an entry without a complete measured source.
	// Known cumulative measurements remain; absent measurements serialize as null.
	CostUnavailable = "unavailable"
)

// RunCost is the cost projection of a run: per-dispatch entries and the
// run totals accumulated from them, this run's owner and accepted child owners.
// Token categories are input read from cache, all other input including input
// written to the cache, and output.
// TotalInputTokens is the input-side total (cache hit + cache miss); output
// is recorded separately and never added into the total.
type RunCost struct {
	TotalInputTokens     int64                   `json:"totalInputTokens"`
	InputCacheHitTokens  int64                   `json:"inputCacheHitTokens"`
	InputCacheMissTokens int64                   `json:"inputCacheMissTokens"`
	OutputTokens         int64                   `json:"outputTokens"`
	Dispatches           map[string]DispatchCost `json:"dispatches"`
	Owner                *OwnerCost              `json:"owner,omitempty"`
}

// DispatchCost is the exact metered token usage of one dispatched gate or
// action, backfilled from its host transcript when available.
type DispatchCost struct {
	Target               string `json:"target"`
	Kind                 string `json:"kind"` // "gate" | "action"
	InputCacheHitTokens  int64  `json:"inputCacheHitTokens"`
	InputCacheMissTokens int64  `json:"inputCacheMissTokens"`
	OutputTokens         int64  `json:"outputTokens"`
	TotalInputTokens     int64  `json:"totalInputTokens"`
	Source               string `json:"source"` // "transcript" | "unavailable"
	Reason               string `json:"reason,omitempty"`
}

// recordDispatch adds the dispatch entry to the run ledger and accumulates the run
// totals. A dispatch is recorded at most once: recording the same dispatch
// id again is a no-op, so re-recording a completion never re-adds numbers.
func (run *RunCost) recordDispatch(dispatchID string, entry DispatchCost) {
	if run == nil {
		return
	}
	if run.Dispatches == nil {
		run.Dispatches = map[string]DispatchCost{}
	}
	if _, recorded := run.Dispatches[dispatchID]; recorded {
		return
	}
	run.Dispatches[dispatchID] = entry
	run.addTokens(entry.TotalInputTokens, entry.InputCacheHitTokens, entry.InputCacheMissTokens, entry.OutputTokens)
}

// recordDispatchCumulative updates one active dispatch from its original source's
// cumulative usage. Incomplete sources retain every measured token lower bound.
func (run *RunCost) recordDispatchCumulative(dispatchID string, entry DispatchCost) {
	if run == nil {
		return
	}
	previous, recorded := run.Dispatches[dispatchID]
	if !recorded {
		run.recordDispatch(dispatchID, entry)
		return
	}
	if entry.InputCacheHitTokens < previous.InputCacheHitTokens || entry.InputCacheMissTokens < previous.InputCacheMissTokens || entry.OutputTokens < previous.OutputTokens {
		previous.Source, previous.Reason = entry.Source, entry.Reason
		entry = previous
	}
	run.Dispatches[dispatchID] = entry
	run.addTokens(entry.TotalInputTokens-previous.TotalInputTokens, entry.InputCacheHitTokens-previous.InputCacheHitTokens, entry.InputCacheMissTokens-previous.InputCacheMissTokens, entry.OutputTokens-previous.OutputTokens)
}

// addTokens is shared by dispatch and owner recording. Output stays separate
// from the input total; neither path changes the other path's entries.
func (run *RunCost) addTokens(input, hit, miss, output int64) {
	run.TotalInputTokens += input
	run.InputCacheHitTokens += hit
	run.InputCacheMissTokens += miss
	run.OutputTokens += output
}

// mergeDispatches folds another run's cost ledger into this one, namespacing the
// incoming dispatch entries under "<ns>/<dispatch-id>" so dispatch ids from
// different runs never collide. Totals are accumulated per entry; an entry
// already merged under the same namespaced key is not re-added (idempotent),
// so re-merging a run never double-counts. Owner contributions remain separate.
func (run *RunCost) mergeDispatches(ns string, other *RunCost) {
	if run == nil || other == nil {
		return
	}
	for id, entry := range other.Dispatches {
		run.recordDispatch(ns+"/"+id, entry)
	}
}

// OwnerCost belongs only to this run. CostUnavailable marks an incomplete
// interval; measured lower bounds remain and absent measurements serialize as null.
// UnmeteredSession retains a verified extra source; RecheckTranscript permits
// remeasurement only against the original bound transcript and baseline.
type OwnerCost struct {
	InputCacheHitTokens  int64  `json:"inputCacheHitTokens"`
	InputCacheMissTokens int64  `json:"inputCacheMissTokens"`
	OutputTokens         int64  `json:"outputTokens"`
	TotalInputTokens     int64  `json:"totalInputTokens"`
	Source               string `json:"source"`
	Reason               string `json:"reason,omitempty"`
	UnmeteredSession     string `json:"unmeteredSession,omitempty"`
	RecheckTranscript    bool   `json:"recheckTranscript,omitempty"`
}

// Unmeasured reports an owner cost that records only why no usage could be
// measured: it carries a reason and no token counts.
func (c OwnerCost) Unmeasured() bool {
	return c.Source == CostUnavailable && c.TotalInputTokens == 0 && c.InputCacheHitTokens == 0 && c.InputCacheMissTokens == 0 && c.OutputTokens == 0 && strings.TrimSpace(c.Reason) != ""
}

// OwnerUsageBaseline fixes the parsed start baseline and the bytes it covers.
// Checking this prefix at completion distinguishes appends from truncation or
// rewriting, even when a replacement file is longer and reports larger totals.
// The owning RunState stores this small record, never transcript contents.
type OwnerUsageBaseline struct {
	Usage  TokenUsage `json:"usage"`
	Size   int64      `json:"size"`
	Digest string     `json:"digest"`
}

// recordOwner records this run's owner measurement or unavailable source once.
func (run *RunCost) recordOwner(entry OwnerCost) {
	if run == nil || run.Owner != nil {
		return
	}
	run.Owner = &entry
	run.addTokens(entry.TotalInputTokens, entry.InputCacheHitTokens, entry.InputCacheMissTokens, entry.OutputTokens)
}

// recordOwnerCumulative preserves measured lower bounds when an owner interval
// is remeasured or an additional source makes the full cost unavailable.
func (run *RunCost) recordOwnerCumulative(entry OwnerCost) {
	if run == nil {
		return
	}
	if run.Owner == nil {
		run.recordOwner(entry)
		return
	}
	previous := *run.Owner
	if previous.UnmeteredSession != "" {
		entry.UnmeteredSession = previous.UnmeteredSession
	}
	if previous.Source == CostUnavailable && !previous.RecheckTranscript {
		entry.Source, entry.Reason, entry.RecheckTranscript = CostUnavailable, previous.Reason, false
	}
	if entry.UnmeteredSession != "" {
		entry.Source, entry.RecheckTranscript = CostUnavailable, false
	}
	if entry.TotalInputTokens < previous.TotalInputTokens || entry.InputCacheHitTokens < previous.InputCacheHitTokens || entry.InputCacheMissTokens < previous.InputCacheMissTokens || entry.OutputTokens < previous.OutputTokens {
		reason, session, recheck := entry.Reason, entry.UnmeteredSession, entry.RecheckTranscript
		entry = previous
		entry.Source = CostUnavailable
		entry.UnmeteredSession, entry.RecheckTranscript = session, recheck
		if reason != "" {
			entry.Reason = reason
		} else if entry.Reason == "" {
			entry.Reason = "owner cumulative usage is below a prior measurement"
		}
	}
	run.Owner = &entry
	run.addTokens(entry.TotalInputTokens-previous.TotalInputTokens, entry.InputCacheHitTokens-previous.InputCacheHitTokens, entry.InputCacheMissTokens-previous.InputCacheMissTokens, entry.OutputTokens-previous.OutputTokens)
}

// addChildOwner adds a frozen child interval without assigning this run's Owner.
// The receipt owner must admit that child exactly once in the same transaction.
func (run *RunCost) addChildOwner(owner *OwnerCost) {
	if run == nil || owner == nil {
		return
	}
	run.addTokens(owner.TotalInputTokens, owner.InputCacheHitTokens, owner.InputCacheMissTokens, owner.OutputTokens)
}

// replaceChildOwner replaces the frozen child interval in the aggregate.
func (run *RunCost) replaceChildOwner(previous, next *OwnerCost) {
	if previous != nil {
		run.addTokens(-previous.TotalInputTokens, -previous.InputCacheHitTokens, -previous.InputCacheMissTokens, -previous.OutputTokens)
	}
	run.addChildOwner(next)
}

// Absent measurements serialize as null. Ledger arithmetic and persisted
// nonzero values retain their integer representation and source qualification.
func unavailableJSON(value any, source string, tokens [4]int64) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil || source != CostUnavailable || tokens != [4]int64{} {
		return data, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for _, key := range []string{"totalInputTokens", "inputCacheHitTokens", "inputCacheMissTokens", "outputTokens"} {
		fields[key] = json.RawMessage("null")
	}
	return json.Marshal(fields)
}

func (v DispatchCost) MarshalJSON() ([]byte, error) {
	type plain DispatchCost
	return unavailableJSON(plain(v), v.Source, [4]int64{v.TotalInputTokens, v.InputCacheHitTokens, v.InputCacheMissTokens, v.OutputTokens})
}

func (v OwnerCost) MarshalJSON() ([]byte, error) {
	type plain OwnerCost
	return unavailableJSON(plain(v), v.Source, [4]int64{v.TotalInputTokens, v.InputCacheHitTokens, v.InputCacheMissTokens, v.OutputTokens})
}
