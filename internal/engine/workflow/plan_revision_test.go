package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
)

func TestReadinessRetryRetainsRejectedProposalReasonAndRecovery(t *testing.T) {
	key := TaskKey{Node: "review", Step: "readiness"}
	previous := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "input"}}}
	state := &State{RejectedResults: map[string]RejectedResult{"invalid": {ActionID: "invalid", Task: key, Reason: "checkpoint groups omit batch 2", Payload: WorkerResult{WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{RequirementRevision: "confirmed", GranularityReview: previous}}}}}}
	state.setAttemptFixture(key, Attempt{PreviousAction: "invalid"}, false)
	state.setPendingFixture("retry", PendingAction{ActionID: "retry", Task: key})
	check := func(state *State) {
		plan, redo := state.planRedo("retry")
		if plan == nil || plan.Batches[0].ID != "input" || redo == nil || redo.Reason != "checkpoint groups omit batch 2" || redo.DispatchID != "invalid" || len(redo.Changes) != 1 || redo.Changes[0].Source != RequirementSourceUserInitiated {
			t.Fatalf("lost incremental retry: %+v %+v", plan, redo)
		}
	}
	state.RequirementRevisions = []ConfirmedRevision{{Revision: "confirmed"}, {Revision: "current", Source: RequirementSourceUserInitiated, Reason: "extend input"}}
	check(state)
	raw, _ := json.Marshal(state)
	var restored State
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	check(&restored)
	rejected := state.RejectedResults["invalid"]
	rejected.Payload.Review.Findings = []review.Finding{{Severity: "P1"}}
	state.RejectedResults["invalid"] = rejected
	if plan, redo := state.planRedo("retry"); plan != nil || redo != nil {
		t.Fatal("P1 retry was not full review")
	}
	rejected.Payload.Review = nil
	rejected.Reason = "invalid JSON"
	state.RejectedResults["invalid"] = rejected
	state.ReviewSeries.StartReadiness.RawCandidates = []review.RawCandidate{{DispatchID: "accepted", RawStatus: "PASS", RequirementRevision: "confirmed"}}
	state.Results = map[string]WorkerResult{"accepted": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: previous}}}}
	if plan, redo := state.planRedo("retry"); plan != previous || redo == nil || !strings.Contains(redo.Reason, "invalid JSON") {
		t.Fatal("format retry lost original proposal or cause", redo)
	}
}

func TestIncrementalProposalAdmissionLocksUnchangedOriginalContract(t *testing.T) {
	original := &developmentplan.GranularityReview{Reason: "one unit", Batches: []developmentplan.DevelopmentBatch{{ID: "input", Risk: "local"}}}
	state := &State{Results: map[string]WorkerResult{"previous": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: original}}}}}
	state.ReviewSeries.StartReadiness.RawCandidates = []review.RawCandidate{{DispatchID: "previous", RawStatus: OutcomePass}}
	proposed := &developmentplan.GranularityReview{Reason: "one unit", Batches: []developmentplan.DevelopmentBatch{{ID: "input", Risk: "global"}}}
	if err := state.validatePlanProposal(state.routeDraft(), proposed, "current", nil); err == nil || !strings.Contains(err.Error(), "unaffected previous batch") {
		t.Fatal("direct proposal admission bypassed incremental lock", err)
	}
	proposed.Notes = []developmentplan.PlanNote{{Batch: "input", Reason: "current material extends input state"}}
	if err := state.validatePlanProposal(state.routeDraft(), proposed, "current", nil); err != nil {
		t.Fatal("declared revision rejected", err)
	}
}

func TestProposalAdmissionRequiresUnresolvedReferenceCorrection(t *testing.T) {
	key := TaskKey{Node: "review", Step: "readiness"}
	original := &developmentplan.GranularityReview{Reason: "original", Batches: []developmentplan.DevelopmentBatch{{ID: "input", Risk: "local"}}}
	for _, checkpoint := range []bool{false, true} {
		unresolved := &developmentplan.ProposalReferences{Batches: []string{"input"}}
		if checkpoint {
			unresolved = &developmentplan.ProposalReferences{CheckpointGroups: true}
		}
		state := &State{RejectedResults: map[string]RejectedResult{"rejected": {ActionID: "rejected", Task: key, Reason: "unresolved reference", Payload: WorkerResult{WorkerResultPayload: WorkerResultPayload{UnresolvedReferences: unresolved, Review: &ReviewResultEvidence{GranularityReview: original}}}}}}
		state.setAttemptFixture(key, Attempt{PreviousAction: "rejected"}, false)
		state.setPendingFixture("retry", PendingAction{ActionID: "retry", Task: key})
		proposed := &developmentplan.GranularityReview{Reason: "original", Batches: append([]developmentplan.DevelopmentBatch(nil), original.Batches...)}
		if err := state.validatePlanProposal(state.routeDraft(), proposed, "retry", nil); err == nil {
			t.Fatal("typed proposal silently dropped unresolved original reference")
		}
		proposed.Reason = "correct original reference"
		proposed.Notes = []developmentplan.PlanNote{{Batch: "input", Reason: "correct original dependency"}}
		if err := state.validatePlanProposal(state.routeDraft(), proposed, "retry", unresolved); err == nil {
			t.Fatal("semantic note replaced the required corrected reference field")
		}
		if err := state.validatePlanProposal(state.routeDraft(), proposed, "retry", nil); err != nil {
			t.Fatal("explicit reference correction rejected", err)
		}
	}
}

func TestProposalAdmissionPreservesStructuredCheckpointFacts(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		rejected bool
	}{
		{"inherited", false},
		{"inherited-out-of-range", true},
		{"explicit-empty", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			key := TaskKey{Node: "review", Step: "readiness"}
			original := &developmentplan.GranularityReview{Reason: "original", Batches: []developmentplan.DevelopmentBatch{{ID: "input"}, {ID: "output"}}, VerificationTier: "CHECKPOINT", CheckpointGroups: [][]string{{"input"}, {"output"}}, CheckpointReason: "verify separately"}
			var unresolved *developmentplan.ProposalReferences
			if scenario.rejected {
				unresolved = &developmentplan.ProposalReferences{CheckpointGroups: true}
			}
			state := &State{RejectedResults: map[string]RejectedResult{"rejected": {ActionID: "rejected", Task: key, Reason: "removed entry conflicts with inherited batch", Payload: WorkerResult{WorkerResultPayload: WorkerResultPayload{UnresolvedReferences: unresolved, Review: &ReviewResultEvidence{GranularityReview: original}}}}}}
			state.setAttemptFixture(key, Attempt{PreviousAction: "rejected"}, false)
			state.setPendingFixture("retry", PendingAction{ActionID: "retry", Task: key})
			raw, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			var restored State
			if err := json.Unmarshal(raw, &restored); err != nil {
				t.Fatal(err)
			}
			for _, current := range []*State{state, &restored} {
				err := current.validatePlanProposal(current.routeDraft(), original, "retry", nil)
				if (err != nil) != scenario.rejected {
					t.Fatalf("checkpoint coordinates changed at admission: %v", err)
				}
				if err != nil && !strings.Contains(err.Error(), "unresolved checkpointGroups") {
					t.Fatal(err)
				}
			}
		})
	}
}
