package app

import (
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestReadinessClassificationConstrainsBlockers(t *testing.T) {
	t.Parallel()
	for _, category := range []string{"", "implementation-detail", "acceptance-entry"} {
		t.Run(category, func(t *testing.T) {
			d := startValidationDriver(t, nil)
			passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
			id := ""
			for key, p := range d.run.PendingActions {
				if p.ReviewSeries == review.StartReadiness {
					id = key
				}
			}
			if id == "" {
				t.Fatal("no readiness dispatch")
			}
			issued := d.run.PendingActions[id]
			input, current := driverState(t, d).WorkerInput(id, d.f.definition)
			if !current {
				t.Fatal("readiness lacks its issued input")
			}
			plan := commandPlan()
			fixturePlanRequirements(plan, input.RequirementPoints)
			d.receipt(id)
			event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), id, fixtureProvider, "independent-original-review", workflow.ReviewResultEvidence{
				Action: review.StartReadiness, DispatchID: id, RequirementRevision: d.revision, Status: "FAIL", GranularityReview: plan,
				Findings: []review.Finding{{Title: "Duplicate native helper", Severity: "P1", Category: category, Message: "Use a native library instead of the proposed helper", SeverityRationale: "The proposed helper adds unnecessary implementation work", Requirement: "Use the simplest existing owner", NormalPath: "Technical review of the proposed helper", ActualError: "The proposed helper duplicates native capability", DeferralImpact: "Developer must remove the duplicate helper", SuggestedChange: "Use the native library and remove the proposed helper", Locations: []string{"requirements.md"}, Verification: review.FindingVerification{Scope: "checked confirmed solution", Severity: "this is an implementation choice", Causality: "helper duplicates native operation", Reproduction: "compared solution to existing owner", Classification: "implementation detail"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			accepted := d.submit(event)
			if category == "acceptance-entry" {
				d.run, err = d.f.Show()
				if err != nil {
					t.Fatal(err)
				}
				if d.run.Review.Actions[1].Completed != 0 {
					t.Fatal("reviewer result bypassed independent classification")
				}
				verifyReviewFixture(t, d, event)
			}
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			series := snapshot.State.ReviewSeries.StartReadiness
			if category == "acceptance-entry" {
				if accepted.Status != "ACCEPTED" || series.Completed() != 1 || series.Effective.Status != "FAIL" {
					t.Fatal("valid category did not produce original blocker", accepted, series)
				}
			} else {
				if accepted.Status == "ACCEPTED" || series.Completed() != 0 || len(series.RawCandidates) != 0 {
					t.Fatal("invalid technical category created an effective blocker", accepted.Status, series.Completed(), series.Effective.Status)
				}
				rejected := snapshot.State.RejectedResults[id]
				retry := snapshot.State.ActiveAttempts()[issued.Task]
				if rejected.Status != "REJECTED_INVALID_RESULT" || rejected.Task != issued.Task || rejected.AttemptID != issued.AttemptID || retry.PreviousAction != id || retry.BusinessFailures != 1 || retry.MaxAttempts != attemptLimit || retry.BudgetExhausted() {
					t.Fatal("classification rejection did not retain original finite retry", rejected, retry)
				}
				if _, exists := snapshot.State.Results[id]; exists {
					t.Fatal("invalid classification published an effective worker result")
				}
			}
			t.Logf("category=%q acceptance=%s semanticRounds=%d effective=%s rawCandidates=%d blockers=%v", category, accepted.Status, series.Completed(), series.Effective.Status, len(series.RawCandidates), series.Effective.BlockingFindingIDs)
		})
	}
}
