package workflow

import "testing"

func TestDeferredStartKeepsItsOriginalTokenDisposition(t *testing.T) {
	state := &State{}
	state.PendingAsks = map[string]PendingAsk{"original-budget": {Validation: &ValidationRequest{Kind: KindDispatchBudgetDisposition}}}
	state.Decisions = map[string]RecordedDecision{"original-budget": {Choice: "continue", Revision: 8}}
	state.Attempts = map[string]Attempt{"original-attempt": {Executions: []Execution{{ID: "original-execution", ClaimRevision: 9, StartDelivery: 11}}}}
	if state.budgetContinueGranted(nil, "other-action", "") || !state.budgetContinueGranted(nil, "original-action", "original-execution") {
		t.Fatal("the original token disposition must stay with its denied physical execution")
	}
	state.PendingAsks["subsequent-budget"] = PendingAsk{Validation: &ValidationRequest{Kind: KindDispatchBudgetDisposition}}
	state.Decisions["subsequent-budget"] = RecordedDecision{Choice: "continue", Revision: 12}
	if !state.budgetContinueGranted(nil, "original-action", "original-execution") {
		t.Fatal("a new token disposition could not release the original qualified Start")
	}
	attempt := state.Attempts["original-attempt"]
	attempt.Executions[0].StartDelivery = 13
	state.Attempts["original-attempt"] = attempt
	if state.budgetContinueGranted(nil, "other-action", "") || !state.budgetContinueGranted(nil, "original-action", "original-execution") {
		t.Fatal("a renewed delivery did not retain the new authorization exclusively")
	}
	state.Attempts["other-attempt"] = Attempt{Executions: []Execution{{ID: "different-execution", ClaimRevision: 14}}}
	if state.budgetContinueGranted(nil, "original-action", "original-execution") {
		t.Fatal("the deferred Start reused a token disposition spent on a different execution")
	}
}
