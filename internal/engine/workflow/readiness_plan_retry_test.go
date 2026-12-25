package workflow

import (
	"strings"
	"testing"

	"formal-gates/internal/engine/review"
)

func TestBlockingReviewCorrectionRetainsIncompleteNewPlan(t *testing.T) {
	e, dir := canonicalReviewEngine(t)
	product := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "product", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "complete", nil))
	technical := pendingActionByStep(t, e, "review.readiness")
	submitVerifiedReviewResult(t, e, "blocking", technical, plannedReviewEvidence(review.StartReadiness, technical, "", "FAIL", "missing entry", []review.Finding{{Severity: "P1", Category: "acceptance-entry", Message: "documented entry missing"}}))
	finding, _, _ := latestReviewFinding(t, e, review.StartReadiness, "finding")
	askAndDecideRequirement(t, e, "correction", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "corrected", DeltaDigest: "sha256:correction", ImpactDigest: "sha256:impact", Source: RequirementSourceReviewFindingP1, FindingDigests: []string{finding}, Classification: RequirementClassificationChanged, RedoStartReadiness: true}, BaseRevision: e.LoadMustSucceed(t).State.RequirementRevision()})
	fresh := pendingActionByStep(t, e, "review.readiness")
	revision := e.LoadMustSucceed(t).State.RequirementRevision()
	evidence := plannedReviewEvidenceAt(review.StartReadiness, fresh, revision, "PASS", "corrected public entry", nil)
	evidence.GranularityReview.Batches[0].Risk = "new-public-entry-risk"
	evidence.GranularityReview.Batches[0].DependsOn = []string{evidence.GranularityReview.Batches[0].ID}
	result := submitVerifiedReviewResult(t, e, "incomplete-full-review", fresh, evidence)
	if result.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("invalid graph not rejected", result)
	}
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	retry := pendingActionByStep(t, e, "review.readiness")
	reopened, err := newFixtureEngine(mustStore(t, dir), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	state := reopened.LoadMustSucceed(t).State
	plan, redo := state.planRedo(retry)

	if redo == nil || plan == nil || plan.Batches[0].Risk != "new-public-entry-risk" || redo.DispatchID != fresh || !strings.Contains(redo.Reason, evidence.GranularityReview.Batches[0].ID+" → "+evidence.GranularityReview.Batches[0].ID) {
		t.Fatal("older blocking verdict suppresses the newest incomplete proposal and forces another full review")
	}
}

// A review's conclusion does not change what its plan must satisfy.
func TestBlockingReviewSubmitsAValidPlan(t *testing.T) {
	e, _ := canonicalReviewEngine(t)
	product := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "product", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "complete", nil))
	blocking := func(action string) ReviewResultEvidence {
		return plannedReviewEvidence(review.StartReadiness, action, "", "FAIL", "missing entry", []review.Finding{{Severity: "P1", Category: "acceptance-entry", Message: "documented entry missing"}})
	}
	submit := func(event string, change func(*ReviewResultEvidence)) Acceptance {
		t.Helper()
		if _, _, err := e.Drive(fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
		action := pendingActionByStep(t, e, "review.readiness")
		evidence := blocking(action)
		change(&evidence)
		return submitVerifiedReviewResult(t, e, event, action, evidence)
	}
	if accepted := submit("missing-plan", func(evidence *ReviewResultEvidence) { evidence.GranularityReview = nil }); accepted.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("a blocking review without a plan was accepted", accepted)
	}
	if accepted := submit("self-dependency", func(evidence *ReviewResultEvidence) {
		evidence.GranularityReview.Batches[0].DependsOn = []string{evidence.GranularityReview.Batches[0].ID}
	}); accepted.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("a blocking review with an invalid plan was accepted", accepted)
	}
	if accepted := submit("complete", func(*ReviewResultEvidence) {}); accepted.Status != "ACCEPTED" {
		t.Fatal("a complete blocking review was rejected", accepted)
	}
}

func TestRejectedBlockingReviewDoesNotHideLaterIncompletePlan(t *testing.T) {
	e, dir := canonicalReviewEngine(t)
	product := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "product", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "complete", nil))
	technical := pendingActionByStep(t, e, "review.readiness")
	submitExecutionRegistration(t, e, "blocking-spawn", technical)
	invalid, err := NewInvalidWorkerResultEvent("blocking-result", technical, testProvider, "blocking-source", "review result is incomplete")
	if err != nil {
		t.Fatal(err)
	}
	evidence := plannedReviewEvidence(review.StartReadiness, technical, "", "FAIL", "public entry missing", []review.Finding{{Severity: "P1", Category: "acceptance-entry", Message: "documented entry missing"}})
	invalid.Result.Review = &evidence
	if accepted, err := e.Submit(invalid, completedResultObservation(t, e, &invalid)); err != nil || accepted.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("incomplete blocking review was not rejected", accepted, err)
	}
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	fresh := pendingActionByStep(t, e, "review.readiness")
	evidence = plannedReviewEvidence(review.StartReadiness, fresh, "", "PASS", "complete current proposal", nil)
	evidence.GranularityReview.Batches[0].Risk = "new-public-entry-risk"
	evidence.GranularityReview.Batches[0].DependsOn = []string{evidence.GranularityReview.Batches[0].ID}
	if accepted := submitVerifiedReviewResult(t, e, "incomplete-new-proposal", fresh, evidence); accepted.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("invalid graph accepted", accepted)
	}
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	retry := pendingActionByStep(t, e, "review.readiness")
	reopened, err := newFixtureEngine(mustStore(t, dir), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	plan, redo := reopened.LoadMustSucceed(t).State.planRedo(retry)
	if plan == nil || redo == nil || plan.Batches[0].Risk != "new-public-entry-risk" || redo.DispatchID != fresh || !strings.Contains(redo.Reason, evidence.GranularityReview.Batches[0].ID+" → "+evidence.GranularityReview.Batches[0].ID) {
		t.Fatal("earlier rejected blocker hid the later complete review proposal", plan, redo)
	}
}
