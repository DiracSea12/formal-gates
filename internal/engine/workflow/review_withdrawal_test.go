package workflow

import (
	"testing"

	"formal-gates/internal/engine/review"
)

func TestWithdrawingEveryAdoptedFindingEndsOnlyItsOwnRevision(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		request EventID
		ends    bool
	}{
		{"opened for adopted findings", ReviewRevisionRequest(7).ID, true},
		{"requested by the user", "control:user-revision", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cd, reg := reviewStepsFixture(t, "product.review", "start.readiness", "readiness.again")
			engine, _ := reviewEngine(t, cd, reg)
			product := issueReady(t, engine)[0]
			submitVerifiedReviewResult(t, engine, "product-result", product, reviewEvidence(review.ProductReview, product, "", "PASS", "one suggestion", []review.Finding{{Severity: "P2", Message: "state the exit code"}}))
			settleFixtureFinding(t, engine, review.ProductReview, "dismiss", "DISMISS")
			readiness := pendingActionID(t, engine)
			settleFixtureFinding(t, engine, review.ProductReview, "adopt", "CONFIRM")
			revision := Event{ID: test.request, Kind: KindRequestControl, Request: &RequestPayload{Control: ControlRequestRequirementChange, Options: requirementOptions()}}
			if _, err := engine.Submit(revision, userConfirmation()); err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Submit(executionStartedEvent(t, engine, "readiness-start", readiness, "readiness-agent"), userConfirmation()); err != nil {
				t.Fatal(err)
			}
			result, err := NewReviewWorkerResultEvent("readiness-result", readiness, testProvider, "sha256:readiness", reviewEvidence(review.StartReadiness, readiness, "", "PASS", "ready", nil))
			if err != nil {
				t.Fatal(err)
			}
			claimResultExecutionFixture(t, engine, &result)
			if arrival, err := engine.Submit(result, completedResultObservation(t, engine, &result, userConfirmation())); err != nil || arrival.Status != "QUARANTINED" {
				t.Fatal("the revision must hold the arriving result", arrival, err)
			}
			settleFixtureFinding(t, engine, review.ProductReview, "withdraw", "DISMISS")
			state := engine.LoadMustSucceed(t).State
			_, admitted := state.Results[readiness]
			if state.RequirementBarrierActive() == test.ends || admitted != test.ends || state.PendingAsks[string(test.request)].Resolved != test.ends {
				t.Fatal("withdrawal settled the wrong revision", state.RequirementBarrierActive(), admitted, state.PendingAsks[string(test.request)])
			}
			if test.ends {
				verifyCompleteFixtureReview(t, engine, readiness)
				if series := engine.LoadMustSucceed(t).State.ReviewSeries.StartReadiness; series.Completed() != 1 || series.Effective.Status != "PASS" {
					t.Fatal("the held result did not complete its review", series.Effective)
				}
			}
		})
	}
}
