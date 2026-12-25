package workflow

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestActiveDispatchCumulativeUsagePreservesOtherCosts(t *testing.T) {
	run := &RunCost{}
	other := DispatchCost{Target: "other", Kind: "gate", Source: CostTranscript, TotalInputTokens: 10, InputCacheHitTokens: 3, InputCacheMissTokens: 7, OutputTokens: 2}
	run.recordDispatch("other", other)
	owner := OwnerCost{Source: CostTranscript, TotalInputTokens: 5, InputCacheMissTokens: 5, OutputTokens: 1}
	run.recordOwner(owner)
	first := DispatchCost{Target: "task", Kind: "action", Source: CostTranscript, TotalInputTokens: 20, InputCacheHitTokens: 6, InputCacheMissTokens: 14, OutputTokens: 4}
	run.recordDispatchCumulative("active", first)
	second := first
	second.TotalInputTokens = 40
	second.InputCacheHitTokens = 12
	second.InputCacheMissTokens = 28
	second.OutputTokens = 8
	run.recordDispatchCumulative("active", second)
	run.recordDispatchCumulative("active", second)
	if len(run.Dispatches) != 2 || run.TotalInputTokens != 55 || run.InputCacheHitTokens != 15 || run.InputCacheMissTokens != 40 || run.OutputTokens != 11 || !reflect.DeepEqual(run.Dispatches["other"], other) || !reflect.DeepEqual(*run.Owner, owner) {
		t.Fatalf("cumulative replacement changed unrelated or repeated costs: %#v", run)
	}
	frozen, _ := json.Marshal(run)
	run.recordDispatch("active", first)
	after, _ := json.Marshal(run)
	if string(frozen) != string(after) {
		t.Fatal("ordinary final Record stopped being immutable")
	}
}

func TestUnavailableContinuationRetainsExactMeasuredPrefix(t *testing.T) {
	run := &RunCost{}
	measured := DispatchCost{Target: "task", Kind: "action", Source: CostTranscript, TotalInputTokens: 20, InputCacheHitTokens: 6, InputCacheMissTokens: 14, OutputTokens: 4}
	run.recordDispatchCumulative("active", measured)
	unavailable := DispatchCost{Target: measured.Target, Kind: measured.Kind, Source: CostUnavailable, Reason: "continuation source has no complete usage record"}
	run.recordDispatchCumulative("active", unavailable)
	entry := run.Dispatches["active"]
	if entry.Source != CostUnavailable || entry.Reason != unavailable.Reason || entry.TotalInputTokens != 20 || entry.InputCacheHitTokens != 6 || entry.InputCacheMissTokens != 14 || entry.OutputTokens != 4 || run.TotalInputTokens != 20 || run.OutputTokens != 4 {
		t.Fatalf("unavailable continuation erased exact usage/source qualification: %#v", run)
	}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var reopened RunCost
	if err := json.Unmarshal(data, &reopened); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*run, reopened) {
		t.Fatal("persisted unavailable prefix lost original exact numbers")
	}
	recovered := measured
	recovered.TotalInputTokens = 40
	recovered.InputCacheHitTokens = 12
	recovered.InputCacheMissTokens = 28
	recovered.OutputTokens = 8
	reopened.recordDispatchCumulative("active", recovered)
	if reopened.TotalInputTokens != 40 || reopened.OutputTokens != 8 || reopened.Dispatches["active"].Source != CostTranscript {
		t.Fatal("genuine cumulative source did not restore exact accounting")
	}
}

func TestUnavailableCumulativeUsageRecordsKnownContinuationOnce(t *testing.T) {
	run := &RunCost{}
	entry := DispatchCost{Target: "task", Kind: "action", Source: CostUnavailable, Reason: "original invocation has no provider usage"}
	run.recordDispatchCumulative("active", entry)
	entry.TotalInputTokens, entry.InputCacheHitTokens, entry.InputCacheMissTokens, entry.OutputTokens = 35830, 15104, 20726, 10780
	run.recordDispatchCumulative("active", entry)
	run.recordDispatchCumulative("active", entry)
	if run.Dispatches["active"] != entry || run.TotalInputTokens != 35830 || run.InputCacheHitTokens != 15104 || run.InputCacheMissTokens != 20726 || run.OutputTokens != 10780 {
		t.Fatalf("known incomplete cumulative usage was lost or duplicated: %#v", run)
	}
	unproven := entry
	unproven.TotalInputTokens, unproven.InputCacheHitTokens, unproven.InputCacheMissTokens, unproven.OutputTokens = 0, 0, 0, 0
	run.recordDispatchCumulative("active", unproven)
	if run.Dispatches["active"] != entry || run.TotalInputTokens != 35830 || run.OutputTokens != 10780 {
		t.Fatal("an unavailable source erased its exact measured prefix")
	}
	regressed := entry
	regressed.TotalInputTokens, regressed.InputCacheHitTokens, regressed.InputCacheMissTokens, regressed.OutputTokens = 40000, 10000, 30000, 12000
	run.recordDispatchCumulative("active", regressed)
	if run.Dispatches["active"] != entry {
		t.Fatal("a regressed source fabricated a tuple from different measurements")
	}
}

func TestCumulativeMeasurementsKeepMonotonicTotals(t *testing.T) {
	run := &RunCost{}
	original := DispatchCost{Source: CostTranscript, TotalInputTokens: 20, InputCacheHitTokens: 5, InputCacheMissTokens: 15, OutputTokens: 8}
	run.recordDispatchCumulative("call", original)
	regressed := original
	regressed.TotalInputTokens, regressed.InputCacheMissTokens = 10, 5
	run.recordDispatchCumulative("call", regressed)
	if run.Dispatches["call"] != original || run.TotalInputTokens != 20 {
		t.Fatal("cumulative measurement subtracted measured usage", run)
	}
}
