package workflow

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"
)

func TestRecordIsIdempotentPerDispatch(t *testing.T) {
	run := &RunCost{}
	entry := DispatchCost{Target: "quality", Kind: "gate", InputCacheHitTokens: 2, InputCacheMissTokens: 8, OutputTokens: 5, TotalInputTokens: 10, Source: CostTranscript}
	run.recordDispatch("dispatch-1", entry)
	run.recordDispatch("dispatch-1", entry) // repeat must be a no-op
	run.recordDispatch("dispatch-2", DispatchCost{Target: "qa-design", Kind: "action", InputCacheHitTokens: 1, InputCacheMissTokens: 2, OutputTokens: 4, TotalInputTokens: 3, Source: CostUnavailable})
	want := RunCost{TotalInputTokens: 13, InputCacheHitTokens: 3, InputCacheMissTokens: 10, OutputTokens: 9, Dispatches: map[string]DispatchCost{"dispatch-1": entry, "dispatch-2": {Target: "qa-design", Kind: "action", InputCacheHitTokens: 1, InputCacheMissTokens: 2, OutputTokens: 4, TotalInputTokens: 3, Source: CostUnavailable}}}
	if !reflect.DeepEqual(*run, want) {
		t.Fatalf("run=%+v want %+v", *run, want)
	}
}

func TestMergeNamespacesAndIsIdempotent(t *testing.T) {
	run := &RunCost{TotalInputTokens: 10, InputCacheHitTokens: 2, InputCacheMissTokens: 8, OutputTokens: 5, Dispatches: map[string]DispatchCost{"master-1": {Target: "quality", Kind: "gate", TotalInputTokens: 10, InputCacheHitTokens: 2, InputCacheMissTokens: 8, OutputTokens: 5, Source: CostTranscript}}}
	other := &RunCost{TotalInputTokens: 30, InputCacheHitTokens: 3, InputCacheMissTokens: 27, OutputTokens: 15, Dispatches: map[string]DispatchCost{"slice-1": {Target: "qa-design", Kind: "action", TotalInputTokens: 30, InputCacheHitTokens: 3, InputCacheMissTokens: 27, OutputTokens: 15, Source: CostTranscript}}}
	// Namespace prefixes the incoming dispatch ids so a master and its slices
	// never collide.
	run.mergeDispatches("slice-a", other)
	if run.TotalInputTokens != 40 || run.InputCacheHitTokens != 5 || run.InputCacheMissTokens != 35 || run.OutputTokens != 20 {
		t.Fatalf("merged totals=%+v", run)
	}
	if _, ok := run.Dispatches["slice-a/slice-1"]; !ok {
		t.Fatalf("incoming dispatch was not namespaced: %+v", run.Dispatches)
	}
	if _, ok := run.Dispatches["slice-1"]; ok {
		t.Fatalf("incoming dispatch leaked an unnamespaced key: %+v", run.Dispatches)
	}
	// Re-merging the same run is a no-op (idempotent), never double-counting.
	before := *run
	before.Dispatches = maps.Clone(run.Dispatches)
	run.mergeDispatches("slice-a", other)
	if !reflect.DeepEqual(*run, before) {
		t.Fatalf("re-merge re-added numbers: %+v", *run)
	}
	// Nil receiver/source are no-ops.
	(*RunCost)(nil).mergeDispatches("ns", other)
	run.mergeDispatches("ns", nil)
	if !reflect.DeepEqual(*run, before) {
		t.Fatalf("nil merge mutated the run: %+v", *run)
	}
}

func TestRunCostJSONRoundTripAndOmission(t *testing.T) {
	run := &RunCost{TotalInputTokens: 13, InputCacheHitTokens: 3, InputCacheMissTokens: 10, OutputTokens: 9, Dispatches: map[string]DispatchCost{"d": {Target: "quality", Kind: "gate", TotalInputTokens: 13, Source: CostTranscript}}}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RunCost
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, *run) {
		t.Fatalf("round trip=%+v want %+v", decoded, *run)
	}
	// A nil projection is omitted rather than emitted as a null object.
	wrapped := struct {
		Cost *RunCost `json:"cost,omitempty"`
	}{Cost: nil}
	data, err = json.Marshal(wrapped)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "cost") {
		t.Fatalf("nil cost projection was not omitted: %s", data)
	}
}
