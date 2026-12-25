package workflow

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/persistence"
)

func executionCosts(operation ExecutionOperation, usage TokenUsage, state, reason string) fixtureObservation {
	return fixtureObservation{Costs: map[CostSourceRef]ResolvedCostSource{
		{Execution: operation.Ref, RunID: operation.Ref.RunID, ActionID: operation.Material.ActionID, Provider: operation.Provider}: {State: state, Usage: usage, Reason: reason},
	}}
}

func TestRetiredExecutionCostSettlesOriginalSource(t *testing.T) {
	for _, scenario := range []struct {
		name, source string
		known, final TokenUsage
		want         TokenUsage
	}{
		{"ready", CostSourceReady, TokenUsage{}, TokenUsage{InputCacheHitTokens: 1, InputCacheMissTokens: 5, OutputTokens: 2}, TokenUsage{InputCacheHitTokens: 1, InputCacheMissTokens: 5, OutputTokens: 2}},
		{"cumulative-final", CostSourceReady, TokenUsage{InputCacheMissTokens: 10, OutputTokens: 2}, TokenUsage{InputCacheMissTokens: 25, OutputTokens: 7}, TokenUsage{InputCacheMissTokens: 25, OutputTokens: 7}},
		{"incomplete-lower-bound", CostSourceUnavailable, TokenUsage{InputCacheMissTokens: 10, OutputTokens: 2}, TokenUsage{InputCacheMissTokens: 5}, TokenUsage{InputCacheMissTokens: 10, OutputTokens: 2}},
		{"unavailable-known-usage", CostSourceUnavailable, TokenUsage{}, TokenUsage{InputCacheMissTokens: 5, OutputTokens: 2}, TokenUsage{InputCacheMissTokens: 5, OutputTokens: 2}},
		{"pending-known-usage", CostSourcePending, TokenUsage{InputCacheMissTokens: 10, OutputTokens: 2}, TokenUsage{}, TokenUsage{InputCacheMissTokens: 10, OutputTokens: 2}},
		{"pending-unmeasured", CostSourcePending, TokenUsage{}, TokenUsage{}, TokenUsage{}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			e, directory, action, material := executionEngine(t)
			operation := claimExecution(t, e, action, directory, material)
			submitExecution(t, e, operation, ExecutionStarted, "")
			if scenario.known != (TokenUsage{}) {
				if _, _, err := e.Drive(executionCosts(operation, scenario.known, CostSourceReady, "")); err != nil {
					t.Fatal(err)
				}
			}
			fact := executionFact(operation.Ref, ExecutionEnded, ExecutionInterrupted)
			fact.RequestDigest = operation.RequestDigest
			event, err := NewExecutionObservationEvent(fact)
			if err != nil {
				t.Fatal(err)
			}
			observed := executionCosts(operation, scenario.final, scenario.source, "original invocation has no complete source")
			if _, err := e.Submit(event, observed); err != nil {
				t.Fatal(err)
			}
			store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
			if err != nil {
				t.Fatal(err)
			}
			e, err = newFixtureEngine(store, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := e.Load()
			if err != nil {
				t.Fatal(err)
			}
			state := snapshot.State
			if state.dispatchTokenTotal() != scenario.want.InputCacheHitTokens+scenario.want.InputCacheMissTokens+scenario.want.OutputTokens {
				t.Fatalf("original source total changed: %+v", state.Cost)
			}
			if scenario.source == CostSourcePending && scenario.known == (TokenUsage{}) {
				if state.Cost != nil {
					t.Fatal("pending retirement fabricated measured cost")
				}
			} else {
				entry := state.Cost.Dispatches[operation.Ref.ExecutionID]
				if entry.Target != operation.Ref.Task.String() || entry.InputCacheHitTokens != scenario.want.InputCacheHitTokens || entry.InputCacheMissTokens != scenario.want.InputCacheMissTokens || entry.OutputTokens != scenario.want.OutputTokens {
					t.Fatalf("original identity or measured usage changed: %+v", entry)
				}
				if scenario.source == CostSourceUnavailable && (entry.Source != CostUnavailable || entry.Reason != "original invocation has no complete source") {
					t.Fatal("incomplete original source lost its reason", entry)
				}
			}
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			after, err := e.Load()
			if err != nil || !reflect.DeepEqual(state.Cost, after.State.Cost) {
				t.Fatal("reopening without another source sample changed original usage", err)
			}
		})
	}
}

func TestExecutionReservationUsesFreshCostBeforeBudget(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, operation, ExecutionStarted, "")
	submitExecution(t, e, operation, ExecutionEnded, ExecutionInterrupted)
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	cap := int64(20)
	snapshot.State.TokenCapMaxTokens = &cap
	if _, err := e.seedState(snapshot.State, snapshot.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	observed := executionCosts(operation, TokenUsage{InputCacheMissTokens: 25, OutputTokens: 7}, CostSourceReady, "")
	if _, _, err := e.ReserveExecution(action, operation.Parent, observed); err == nil {
		t.Fatal("new execution reserved before its original usage reached the budget")
	}
	snapshot, err = e.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt := snapshot.State.Attempts[operation.Ref.AttemptID]
	if snapshot.State.dispatchTokenTotal() != 32 || !snapshot.State.hasPendingBudgetAsk() || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 {
		t.Fatal("budget refusal lost source, asked no decision or created another execution", snapshot.State.Cost, attempt)
	}
}

func TestExecutionReplacementRetainsAndSeparatesOriginalCost(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	original := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, original, ExecutionStarted, "")
	if _, _, err := e.Drive(executionCosts(original, TokenUsage{InputCacheMissTokens: 25, OutputTokens: 7}, CostSourceReady, "")); err != nil {
		t.Fatal(err)
	}
	submitExecution(t, e, original, ExecutionEnded, ExecutionInterrupted)
	replacement := claimExecution(t, e, action, directory, material)
	submitExecution(t, e, replacement, ExecutionStarted, "")
	if _, _, err := e.Drive(executionCosts(replacement, TokenUsage{InputCacheMissTokens: 3, OutputTokens: 1}, CostSourceReady, "")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	state := snapshot.State
	if len(state.Cost.Dispatches) != 2 || state.dispatchTokenTotal() != 36 || state.Cost.Dispatches[original.Ref.ExecutionID].InputCacheMissTokens != 25 || state.Cost.Dispatches[replacement.Ref.ExecutionID].InputCacheMissTokens != 3 {
		t.Fatal("replacement mixed the two original native sources", state.Cost)
	}
}
