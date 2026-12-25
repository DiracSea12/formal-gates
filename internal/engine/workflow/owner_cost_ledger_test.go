package workflow

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestOwnerAndDispatchTotalsAreIndependentAndIdempotent(t *testing.T) {
	var run, child RunCost
	owner := OwnerCost{Source: CostTranscript, TotalInputTokens: 60, InputCacheHitTokens: 5, InputCacheMissTokens: 55, OutputTokens: 4}
	dispatch := DispatchCost{Source: CostTranscript, TotalInputTokens: 100, InputCacheHitTokens: 20, InputCacheMissTokens: 80, OutputTokens: 10}
	run.recordDispatch("dispatch", dispatch)
	run.recordOwner(owner)
	run.recordOwner(OwnerCost{Source: CostUnavailable})
	run.recordDispatch("dispatch", dispatch)
	child.recordOwner(OwnerCost{Source: CostTranscript, TotalInputTokens: 900, InputCacheMissTokens: 900})
	child.recordDispatch("dispatch", dispatch)
	run.mergeDispatches("child", &child)
	run.mergeDispatches("child", &child)
	if *run.Owner != owner || run.TotalInputTokens != 260 || run.InputCacheHitTokens != 45 || run.InputCacheMissTokens != 215 || run.OutputTokens != 24 || len(run.Dispatches) != 2 {
		t.Fatalf("cost projection double counted or merged child owner: %+v", run)
	}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var restored RunCost
	if err := json.Unmarshal(data, &restored); err != nil || !reflect.DeepEqual(run, restored) {
		t.Fatalf("projection did not round-trip: %+v, %v", restored, err)
	}
	restored.recordOwner(owner)
	if !reflect.DeepEqual(run, restored) {
		t.Fatal("restored projection re-added owner cost")
	}
}

func TestOwnerCumulativeKeepsMeasuredAmountsAndIncompleteSources(t *testing.T) {
	var run RunCost
	initial := OwnerCost{Source: CostTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}
	run.recordOwner(initial)
	run.recordDispatch("dispatch", DispatchCost{Source: CostTranscript, TotalInputTokens: 10, InputCacheHitTokens: 1, InputCacheMissTokens: 9, OutputTokens: 2})
	current := OwnerCost{Source: CostTranscript, TotalInputTokens: 34, InputCacheHitTokens: 3, InputCacheMissTokens: 31, OutputTokens: 14}
	run.recordOwnerCumulative(current)
	run.recordOwnerCumulative(current)
	if *run.Owner != current || run.TotalInputTokens != 44 || run.InputCacheHitTokens != 4 || run.InputCacheMissTokens != 40 || run.OutputTokens != 16 {
		t.Fatalf("cumulative owner was not updated exactly once: %+v", run)
	}
	run.recordOwnerCumulative(OwnerCost{Source: CostUnavailable, Reason: "another controller has no measured interval", UnmeteredSession: "other-session"})
	if run.Owner.Source != CostUnavailable || run.Owner.Reason != "another controller has no measured interval" || run.Owner.UnmeteredSession != "other-session" || run.Owner.TotalInputTokens != 34 || run.Owner.OutputTokens != 14 || run.TotalInputTokens != 44 || run.OutputTokens != 16 {
		t.Fatalf("unavailable source lost the measured owner prefix: %+v", run)
	}
	run.recordOwnerCumulative(OwnerCost{Source: CostUnavailable, Reason: "another source", UnmeteredSession: "later-session"})
	if run.Owner.UnmeteredSession != "other-session" {
		t.Fatalf("a later unavailable source replaced the original evidence: %+v", run)
	}
	current = OwnerCost{Source: CostTranscript, TotalInputTokens: 40, InputCacheHitTokens: 4, InputCacheMissTokens: 36, OutputTokens: 18}
	run.recordOwnerCumulative(current)
	run.recordOwnerCumulative(current)
	if run.Owner.Source != CostUnavailable || run.Owner.Reason != "another controller has no measured interval" || run.Owner.TotalInputTokens != 40 || run.Owner.OutputTokens != 18 || run.TotalInputTokens != 50 || run.OutputTokens != 20 {
		t.Fatalf("a later transcript hid the unavailable source or repeated usage: %+v", run)
	}
	run.recordOwnerCumulative(OwnerCost{Source: CostTranscript, TotalInputTokens: 30, InputCacheHitTokens: 3, InputCacheMissTokens: 27, OutputTokens: 10})
	if run.Owner.Source != CostUnavailable || run.Owner.TotalInputTokens != 40 || run.Owner.OutputTokens != 18 || run.TotalInputTokens != 50 || run.OutputTokens != 20 {
		t.Fatalf("a regressed source replaced known owner usage: %+v", run)
	}
	var fresh RunCost
	fresh.recordOwnerCumulative(current)
	fresh.recordOwnerCumulative(initial)
	if fresh.Owner.Source != CostUnavailable || fresh.Owner.Reason == "" || fresh.Owner.TotalInputTokens != 40 || fresh.OutputTokens != 18 {
		t.Fatalf("a regressed complete transcript remained complete: %+v", fresh)
	}
}

func TestOwnerCumulativeRecoversFromTransientTranscriptFailure(t *testing.T) {
	var run RunCost
	run.recordOwnerCumulative(OwnerCost{Source: CostUnavailable, Reason: "partial transcript record", RecheckTranscript: true})
	wire, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var restored RunCost
	if err := json.Unmarshal(wire, &restored); err != nil {
		t.Fatal(err)
	}
	run = restored
	exact := OwnerCost{Source: CostTranscript, TotalInputTokens: 34, InputCacheHitTokens: 3, InputCacheMissTokens: 31, OutputTokens: 14}
	run.recordOwnerCumulative(exact)
	run.recordOwnerCumulative(exact)
	if *run.Owner != exact || run.TotalInputTokens != 34 || run.InputCacheHitTokens != 3 || run.InputCacheMissTokens != 31 || run.OutputTokens != 14 {
		t.Fatalf("verified transcript did not recover exact cumulative usage: %+v", run)
	}
	var measured RunCost
	measured.recordOwner(OwnerCost{Source: CostTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8})
	measured.recordOwnerCumulative(OwnerCost{Source: CostUnavailable, Reason: "partial transcript record", RecheckTranscript: true})
	if measured.Owner.Source != CostUnavailable || !measured.Owner.RecheckTranscript || measured.Owner.TotalInputTokens != 17 || measured.OutputTokens != 8 {
		t.Fatalf("temporary read failure lost measured usage: %+v", measured)
	}
	measured.recordOwnerCumulative(exact)
	if *measured.Owner != exact || measured.TotalInputTokens != 34 || measured.OutputTokens != 14 {
		t.Fatalf("recovered transcript repeated previously measured usage: %+v", measured)
	}
}

func TestOwnerCumulativePreservesUnavailableSource(t *testing.T) {
	for _, reason := range []string{"additional controlling conversation has no bound usage interval", "owner usage interval overlaps another run", "owner baseline is unavailable", "owner source unavailable"} {
		var run RunCost
		old := OwnerCost{Source: CostUnavailable, Reason: reason}
		run.recordOwner(old)
		wire, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		var restored RunCost
		if err := json.Unmarshal(wire, &restored); err != nil {
			t.Fatal(err)
		}
		run = restored
		run.recordOwnerCumulative(OwnerCost{Source: CostTranscript, TotalInputTokens: 5, InputCacheMissTokens: 5, OutputTokens: 2})
		if run.Owner.Source != CostUnavailable || run.Owner.Reason != reason || run.Owner.UnmeteredSession != "" || run.Owner.RecheckTranscript || run.Owner.TotalInputTokens != 5 || run.OutputTokens != 2 {
			t.Fatalf("unavailable source was attributed to a fabricated or complete source: %+v", run)
		}
	}
}

func TestChildOwnerContributesWithoutReplacingThisRunsOwner(t *testing.T) {
	var run RunCost
	owner := OwnerCost{Source: CostTranscript, TotalInputTokens: 60, InputCacheHitTokens: 5, InputCacheMissTokens: 55, OutputTokens: 4}
	child := OwnerCost{Source: CostTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}
	run.recordOwner(owner)
	run.addChildOwner(&child)
	run.addChildOwner(&OwnerCost{Source: CostUnavailable})
	run.addChildOwner(nil)
	if *run.Owner != owner || run.TotalInputTokens != 77 || run.InputCacheHitTokens != 7 || run.InputCacheMissTokens != 70 || run.OutputTokens != 12 || run.Dispatches != nil {
		t.Fatalf("child owner replaced this run's owner or dispatches: %+v", run)
	}
}

func TestOwnerAndDispatchRecordedOnce(t *testing.T) {
	var run RunCost
	dispatch := DispatchCost{Target: "gate", Kind: "gate", TotalInputTokens: 10, InputCacheHitTokens: 3, InputCacheMissTokens: 7, OutputTokens: 4, Source: CostTranscript}
	owner := OwnerCost{TotalInputTokens: 35, InputCacheHitTokens: 15, InputCacheMissTokens: 20, OutputTokens: 8, Source: CostTranscript}
	run.recordDispatch("d1", dispatch)
	run.recordOwner(owner)
	before, _ := json.Marshal(run)
	run.recordOwner(owner)
	run.recordDispatch("d1", dispatch)
	after, _ := json.Marshal(run)
	if string(before) != string(after) || run.TotalInputTokens != 45 || run.InputCacheHitTokens != 18 || run.InputCacheMissTokens != 27 || run.OutputTokens != 12 || len(run.Dispatches) != 1 || !reflect.DeepEqual(run.Dispatches["d1"], dispatch) {
		t.Fatalf("double count/changed dispatch: %+v", run)
	}
}

func TestChildMergeKeepsOwnerCostsSeparate(t *testing.T) {
	var run RunCost
	if err := json.Unmarshal([]byte(`{"totalInputTokens":0,"dispatches":{}}`), &run); err != nil || run.Owner != nil {
		t.Fatalf("run cost: %+v %v", run, err)
	}
	run.recordOwner(OwnerCost{Source: CostUnavailable})
	child := RunCost{}
	child.recordDispatch("d", DispatchCost{TotalInputTokens: 7, OutputTokens: 3, Source: CostTranscript})
	child.recordOwner(OwnerCost{TotalInputTokens: 100, OutputTokens: 50, Source: CostTranscript})
	run.mergeDispatches("child", &child)
	run.mergeDispatches("child", &child)
	if run.TotalInputTokens != 7 || run.OutputTokens != 3 || len(run.Dispatches) != 1 || run.Owner.Source != CostUnavailable {
		t.Fatalf("child owner aggregated or dispatch doubled: %+v", run)
	}
}
