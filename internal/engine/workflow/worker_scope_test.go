package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
)

func TestChildWorkerScopePreservesConfirmedResponsibilitiesOnRecovery(t *testing.T) {
	t.Parallel()
	e, state, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	state.SliceChild = &SliceChildBinding{SliceID: "slice-2"}
	state.Topology = &TopologyBinding{Decision: "split", ACOwners: map[string]string{"AC-001": "slice-1", "AC-002": "slice-2", "AC-003": "master-merge", "AC-004": "master-merge"}}
	want := &WorkerScope{Owner: "slice-2", AcceptanceOwners: map[string]string{"AC-001": "slice-1", "AC-002": "slice-2", "AC-003": "master-merge", "AC-004": "master-merge"}}
	input := state.WorkerInputs(e.cfg.Definition)[pending.ActionID]
	if !reflect.DeepEqual(input.Scope, want) || input.RequirementDocument.Content != state.Validation.Document.Content {
		t.Fatalf("child lacks its original responsibility or complete requirement: %+v", input)
	}
	stored, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var recovered State
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(input, recovered.WorkerInputs(e.cfg.Definition)[pending.ActionID]) {
		t.Fatal("recovery changed the issued responsibility projection")
	}
	input.Scope.AcceptanceOwners["AC-001"] = "slice-2"
	if state.Topology.ACOwners["AC-001"] != "slice-1" || !reflect.DeepEqual(state.WorkerInputs(e.cfg.Definition)[pending.ActionID].Scope, want) {
		t.Fatal("worker scope changed the authoritative topology")
	}
	state.SliceChild = nil
	if state.WorkerInputs(e.cfg.Definition)[pending.ActionID].Scope != nil {
		t.Fatal("merge worker narrowed full-project acceptance to master-owned conditions")
	}
}

func TestRepairWorkerChecksUseTheConfirmedProjectOrSlicePlan(t *testing.T) {
	t.Parallel()
	for _, child := range []bool{false, true} {
		e, state, pending := unfinishedDevelopmentState(t, "engine.repair.v7")
		plan := plannedReviewEvidence(review.StartReadiness, "readiness", "", "PASS", "Approved project plan", nil).GranularityReview
		plan.Batches[0].ID = "owned"
		plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "complete-build"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "complete-tests"}, {ID: "local", Command: "local-oracle"}, {ID: "edit", Purpose: developmentplan.CheckEdit, Command: "owned-edit"}}
		second := plan.Batches[0]
		second.ID = "independent"
		second.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "independent-body", Description: "Independent local behavior"}}
		second.Checks = []developmentplan.DevelopmentCheck{{ID: "local", Command: "independent-local-oracle"}, {ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "independent-build"}, {ID: "edit", Purpose: developmentplan.CheckEdit, Command: "independent-edit"}}
		plan.Batches = append(plan.Batches, second)
		if err := developmentplan.ValidateGranularity(plan); err != nil {
			t.Fatal("original per-batch check identities must be legitimate", err)
		}
		if child {
			state.SliceChild = &SliceChildBinding{SliceID: "slice-2", RequirementRevision: "req"}
			state.Topology = &TopologyBinding{Decision: "split", ACOwners: map[string]string{"AC-002": "slice-2"}}
		}
		state.acceptDevelopmentPlan(plan, "")
		state.Validation.Waves[0].SourceTasks = deliveredWave(t, state, plan).SourceTasks[:1]
		input := state.WorkerInputs(e.cfg.Definition)[pending.ActionID]
		var rerun []string
		for _, check := range input.RepairChecks {
			rerun = append(rerun, check.Purpose+" "+check.Command)
		}
		if !slices.Equal(rerun, []string{"FULL_BUILD complete-build", "FULL_TESTS complete-tests", "EDIT owned-edit"}) {
			t.Fatalf("the repair reruns %q, want the complete and edit checks of the delivered batch", rerun)
		}
		if len(input.ApprovedChecks) != 7 {
			t.Fatalf("repair lost confirmed project/slice checks (child=%v): %+v", child, input)
		}
		if input.ApprovedChecks[3].ID == input.ApprovedChecks[5].ID || input.ApprovedChecks[5].Command != "independent-local-oracle" {
			t.Fatal("independent approved local checks lost their distinct batch identity")
		}
		for _, original := range plan.Batches[0].Checks {
			if !slices.ContainsFunc(input.ApprovedChecks, func(check developmentplan.DevelopmentCheck) bool {
				return check.Command == original.Command && check.Purpose == original.Purpose
			}) {
				t.Fatal("repair changed original approved command bytes or purpose")
			}
		}
		stored, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		var recovered State
		if err := json.Unmarshal(stored, &recovered); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(input, recovered.WorkerInputs(e.cfg.Definition)[pending.ActionID]) {
			t.Fatal("recovery changed approved check projection")
		}
		input.ApprovedChecks[0].Command = "not-approved"
		if plan.Batches[0].Checks[0].Command != "complete-build" {
			t.Fatal("worker projection modified authoritative plan")
		}
	}
}
