package workflow

import (
	"encoding/json"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
)

func TestPlanRedoRequiresAReusableProposal(t *testing.T) {
	key := TaskKey{Node: "development", Step: "development.plan"}
	state := &State{RejectedResults: map[string]RejectedResult{"invalid": {ActionID: "invalid", Task: key, Reason: "invalid JSON"}}}
	state.setAttemptFixture(key, Attempt{PreviousAction: "invalid"}, false)
	state.setPendingFixture("retry", PendingAction{ActionID: "retry", Task: key})
	for i := 0; i < 2; i++ {
		if plan, redo := state.planRedo("retry"); plan != nil || redo != nil {
			t.Fatal("incremental redo has no batches", plan, redo)
		}
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		var restored State
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		state = &restored
	}
}

func TestPlanRedoSkipsObsoletePreparation(t *testing.T) {
	original := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "current"}}}
	retired := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "retired"}}}
	preparation := func(plan *developmentplan.GranularityReview) WorkerResult {
		return WorkerResult{WorkerResultPayload: WorkerResultPayload{Validation: &ValidationResult{GranularityReview: plan, Binding: WorkBinding{Task: TaskKey{Node: "development", Step: "development.plan"}}}}}
	}
	state := &State{Results: map[string]WorkerResult{"current": preparation(original), "obsolete": preparation(retired)}, ObsoleteActions: map[string]ObsoleteAction{"obsolete": {}}, DispatchIssueRevisions: map[string]uint64{"current": 1, "obsolete": 9}}
	for i := 0; i < 2; i++ {
		plan, redo := state.planRedo("retry")
		if plan == nil || len(plan.Batches) != 1 || plan.Batches[0].ID != "current" || redo == nil || redo.DispatchID != "current" {
			t.Fatal("retired preparation became retry context", plan, redo)
		}
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		var restored State
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		state = &restored
	}
}
