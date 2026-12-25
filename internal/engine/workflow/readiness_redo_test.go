package workflow

import (
	"reflect"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
)

// A later start-readiness round continues the previous proposal with the
// confirmations since its revision, unless that round reported P0/P1.
func TestReadinessRedoContinuesOnlyANonBlockingProposal(t *testing.T) {
	previous := &developmentplan.GranularityReview{Reason: "previous proposal"}
	s := &State{
		Results: map[string]WorkerResult{"earlier": {WorkerResultPayload: WorkerResultPayload{Review: &ReviewResultEvidence{GranularityReview: previous}}}},
		RequirementRevisions: []ConfirmedRevision{
			{Revision: "first", Source: RequirementSourceIntake},
			{Revision: "second", Source: RequirementSourceUserInitiated, Classification: RequirementClassificationPreserved, Reason: "add the relay unit"},
		},
	}
	s.ReviewSeries.StartReadiness.RawCandidates = []review.RawCandidate{{DispatchID: "earlier", RequirementRevision: "first", RawStatus: OutcomePass}}
	plan, redo := s.planRedo("current")
	want := &PlanRedo{Revision: "first", DispatchID: "earlier", Changes: []RedoChange{{Source: RequirementSourceUserInitiated, Classification: RequirementClassificationPreserved}}}
	if plan != previous || !reflect.DeepEqual(redo, want) {
		t.Fatalf("incremental redo lost the previous proposal or its changes: %+v", redo)
	}
	if plan, _ := s.planRedo("earlier"); plan != nil {
		t.Fatal("a round continued its own proposal")
	}
	s.ReviewSeries.StartReadiness.RawCandidates[0].RawStatus = OutcomeFail
	if plan, redo := s.planRedo("current"); plan != nil || redo != nil {
		t.Fatal("a round with P0/P1 was continued instead of fully re-reviewed")
	}
}
