package workflow

import (
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/plan"
)

func TestContinuationCostUsesOriginalCumulativeSourceAndAdmission(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	probe := &costSourceProbe{state: CostSourceReady}
	partial := WorkerResultPayload{ActionID: pending.ActionID, Provider: s.RunProvider, Outcome: OutcomePass, PayloadDigest: "actual-first", Validation: &ValidationResult{Binding: s.DispatchBindings[pending.ActionID], Status: "CONTINUE", Development: &DevelopmentEvidence{Paths: []string{}, Summary: "Read the actual contract", RemainingWork: "Deliver app.txt"}}}
	partial.Execution, _ = s.ExecutionRef(pending.Task)
	vectors := []TokenUsage{{InputCacheMissTokens: 19655, OutputTokens: 119}, {InputCacheMissTokens: 40544, OutputTokens: 238}, {InputCacheMissTokens: 61532, OutputTokens: 450}}
	var observed fixtureObservation
	admit := func(payload *WorkerResultPayload, event string, want string) {
		t.Helper()
		accepted, _, err := e.observing(observed).admitWorkerResultRecord(s, pending.ActionID, payload, event, "", 1, 2, observed.values())
		if err != nil || accepted.Status != want {
			t.Fatalf("%s: %#v %v", event, accepted, err)
		}
	}
	_, originalExecution, _ := s.Execution(partial.Execution)
	for index, usage := range vectors {
		probe.usage = usage
		observed = probe.sample(s, pending.ActionID)
		if err := e.observing(observed).recordExecutionCosts(s, 1); err != nil {
			t.Fatal(err)
		}
		if index > 0 {
			partial.SourceResult = s.Results[pending.ActionID].Digest
			partial.PayloadDigest = map[int]string{1: "actual-second", 2: "actual-final"}[index]
			body, progress := *partial.Validation, *partial.Validation.Development
			progress.Summary = "Delivered current behavior"
			if index == 2 {
				body.Status = "PASS"
				progress.Paths = []string{"app.txt"}
				progress.RemainingWork = ""
				progress.Completion = &plan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "Ready for original approved checks"}
				finishExecutionFixture(t, s, partial.Execution, ExecutionCompleted)
			}
			body.Development = &progress
			partial.Validation = &body
		}
		admit(&partial, partial.PayloadDigest, "ACCEPTED")
		entry := s.Cost.Dispatches[partial.Execution.ExecutionID]
		_, currentExecution, _ := s.Execution(partial.Execution)
		if len(s.Cost.Dispatches) != 1 || entry.TotalInputTokens != usage.InputCacheMissTokens || entry.OutputTokens != usage.OutputTokens || s.Cost.TotalInputTokens != usage.InputCacheMissTokens || s.Cost.OutputTokens != usage.OutputTokens || !reflect.DeepEqual(currentExecution.Reference, originalExecution.Reference) {
			t.Fatalf("turn %d did not replace original cumulative entry: %#v", index, s.Cost)
		}
		resolvedCount := probe.called
		admit(&partial, "repeat:"+partial.PayloadDigest, "DUPLICATE")
		if probe.called != resolvedCount {
			t.Fatal("duplicate completion re-resolved cumulative usage")
		}
		if index == 0 {
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var reopened State
			if err := json.Unmarshal(data, &reopened); err != nil {
				t.Fatal(err)
			}
			s = &reopened
		}
	}
	if probe.called != 3 || s.Results[pending.ActionID].Validation.Status != "PASS" || s.ActiveAttempts()[pending.Task].BusinessFailures != 1 {
		t.Fatal("continuation changed source resolution, completion or retry policy")
	}

	stale := partial
	stale.PayloadDigest = "actual-stale"
	stale.SourceResult = "not-current"
	if _, _, err := e.admitWorkerResultRecord(s, pending.ActionID, &stale, "stale", "", 2, 3, Observation{}); err == nil || probe.called != 3 {
		t.Fatal("invalid source chain changed metering")
	}
	cap := int64(61982)
	s.TokenCapMaxTokens = &cap
	if s.dispatchTokenTotal() != 61982 || s.tokenCapStatus() != TokenCapExceeded || !s.tokenCapExceeded() {
		t.Fatal("guard did not see exact cumulative native consumption")
	}
}

func TestContinuationUnavailableKeepsGuardKnownLowerBound(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	probe := &costSourceProbe{state: CostSourceReady, usage: TokenUsage{InputCacheHitTokens: 10, InputCacheMissTokens: 20, OutputTokens: 5}}
	cap := int64(35)
	s.TokenCapMaxTokens = &cap
	e.observing(probe.sample(s, pending.ActionID)).dispatchCostHeld(s, pending.ActionID)
	probe.state = CostSourceUnavailable
	probe.reason = "actual native continuation has no complete usage"
	e.observing(probe.sample(s, pending.ActionID)).dispatchCostHeld(s, pending.ActionID)
	ref, _ := s.ExecutionRef(pending.Task)
	entry := s.Cost.Dispatches[ref.ExecutionID]
	if entry.Source != CostUnavailable || entry.Reason != probe.reason || entry.InputCacheHitTokens != 10 || entry.InputCacheMissTokens != 20 || entry.OutputTokens != 5 || s.tokenCapStatus() != TokenCapUnavailable || s.dispatchTokenTotal() != 35 || !s.tokenCapExceeded() {
		t.Fatalf("missing source erased actual cost or fabricated reliable capacity: %#v", s.Cost)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var reopened State
	if err := json.Unmarshal(data, &reopened); err != nil {
		t.Fatal(err)
	}
	if reopened.dispatchTokenTotal() != 35 || reopened.tokenCapStatus() != TokenCapUnavailable || !reopened.tokenCapExceeded() {
		t.Fatal("recovery changed measured lower bound/source qualification")
	}
}

func TestUnavailableDispatchRecordsKnownNativeUsage(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	probe := &costSourceProbe{state: CostSourceUnavailable, reason: "original invocation has no provider usage"}
	e.observing(probe.sample(s, pending.ActionID)).dispatchCostHeld(s, pending.ActionID)
	probe.usage = TokenUsage{InputCacheHitTokens: 15104, InputCacheMissTokens: 20726, OutputTokens: 10780}
	for range 2 {
		e.observing(probe.sample(s, pending.ActionID)).dispatchCostHeld(s, pending.ActionID)
	}
	ref, _ := s.ExecutionRef(pending.Task)
	entry := s.Cost.Dispatches[ref.ExecutionID]
	if entry.Source != CostUnavailable || entry.Reason != probe.reason || entry.TotalInputTokens != 35830 || entry.InputCacheHitTokens != 15104 || entry.InputCacheMissTokens != 20726 || entry.OutputTokens != 10780 || s.Cost.TotalInputTokens != 35830 || s.Cost.OutputTokens != 10780 {
		t.Fatalf("resumed measured usage was lost, duplicated or marked complete: %#v", s.Cost)
	}
	s.releaseAttempt(pending.Task, false)
	probe.usage = TokenUsage{InputCacheHitTokens: 20000, InputCacheMissTokens: 40000, OutputTokens: 16000}
	if err := e.recordExecutionCosts(s, 1); err != nil {
		t.Fatal(err)
	}
	if s.Cost.Dispatches[ref.ExecutionID] != entry || s.Cost.TotalInputTokens != 35830 || s.Cost.OutputTokens != 10780 {
		t.Fatal("a completed dispatch changed its frozen accounting")
	}
}
