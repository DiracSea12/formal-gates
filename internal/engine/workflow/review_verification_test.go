// Review admission separates native worker completion, independent semantic
// verification, user disposition, and the confirmed correction revision.
package workflow

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/review"
)

func originalReviewResult(t *testing.T, engine *fixtureEngine, action string, findings []review.Finding) Event {
	t.Helper()
	event, err := NewReviewWorkerResultEvent("original-result", action, testProvider, "original-review-content", reviewEvidence(review.ProductReview, action, "", "PASS", "Complete original review", findings))
	if err != nil {
		t.Fatal(err)
	}
	registration := executionStartedEvent(t, engine, "original-registration", action, "original-reviewer")
	event.Result.Execution = registration.Execution.Ref
	return event
}

func TestAdvisoryReviewRecoveryRetiresOriginalObligations(t *testing.T) {
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, directory := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	submitVerifiedReviewResult(t, engine, "advisory-report", action, reviewEvidence(review.ProductReview, action, "", "PASS", "Two optional suggestions", []review.Finding{
		{Severity: "P3", Message: "Use the full name in an optional example"},
		{Severity: "P3", Message: "Use a shorter caption for the optional figure"},
	}))
	snapshot := engine.LoadMustSucceed(t)
	state := snapshot.State
	series := state.ReviewSeries.ProductReview
	report := series.RawCandidates[0]
	if len(state.PendingAsks) != 0 || !state.effectivePass(series) || len(series.Effective.AdvisoryFindingIDs) != 2 {
		t.Fatal("an advisory report did not proceed with both original suggestions recorded", state.PendingAsks, series.Effective)
	}
	first, second := report.Findings[0], report.Findings[1]
	firstRequest := reviewFindingAskID(report, first)
	secondRequest := reviewFindingAskID(report, second)
	correction := review.CorrectionInput{Action: review.ProductReview, DispatchID: report.DispatchID, ResultDigest: report.ResultDigest, RequirementRevision: report.RequirementRevision,
		FindingID: first.ID, Decision: "CONFIRM", Reason: "Adopt the optional example title", Source: "engine-decide:" + firstRequest, ExpectedEffectiveRevision: series.Effective.Revision, UserAuthorized: true}
	var err error
	state.ReviewSeries, err = review.ApplyCorrection(state.ReviewSeries, state.RunID, report.RequirementRevision, correction)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range report.Findings {
		id := reviewFindingAskID(report, finding)
		state.PendingAsks[id] = PendingAsk{RequestID: id, Control: ControlReviewFindingDecision, Resolved: finding.ID == first.ID,
			Options: []AskOption{{ID: AskOptionID("confirm:" + finding.ID), Label: "采纳"}, {ID: AskOptionID("dismiss:" + finding.ID), Label: "不采纳"}}}
	}
	const requirementAsk = "original-advisory-revision"
	pkg := RequirementDecisionPackage{CandidateRevision: "rev-optional", DeltaDigest: "optional-delta", ImpactDigest: "optional-impact", Source: RequirementSourceReviewFindingP2,
		Classification: RequirementClassificationPreserved, FindingDigests: []string{first.Digest}}
	state.PendingAsks[requirementAsk] = PendingAsk{RequestID: requirementAsk, Control: ControlRequestRequirementChange, Package: &pkg,
		BaseRevision: report.RequirementRevision, Options: requirementOptions()}
	facts := (Facts{}).Digest
	fingerprint, err := facts()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: facts, Content: state}); err != nil {
		t.Fatal(err)
	}
	reopened, err := newFixtureEngine(mustStore(t, directory), engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	loaded := reopened.LoadMustSucceed(t)
	if loaded.State.RequirementBarrierActive() || loaded.State.RequirementFindingsAdopted(&pkg) {
		t.Fatal("a record-only original candidate retained authority over new work or writes")
	}
	if len(review.SettledFindings(loaded.State.ReviewSeries)) != 0 {
		t.Fatal("a record-only decision leaked into downstream review work")
	}
	for _, request := range []string{secondRequest, requirementAsk} {
		if _, err := loaded.Freshness(RequestID(request)); err == nil || rejectionCode(t, err) != CodeEventNotCurrent {
			t.Fatal("retired original Ask can still obtain a freshness token", request, err)
		}
	}
	staleDecision, err := NewRequirementDecideEvent("stale-advisory-decision", requirementAsk, freshnessToken(loaded.Revision, requirementAsk), "proceed", pkg.Decision(report.RequirementRevision, "Original pending repair"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Submit(staleDecision, userConfirmation()); err == nil || rejectionCode(t, err) != CodeEventNotCurrent {
		t.Fatal("retired original candidate still starts a revision", err)
	}
	if _, _, err := reopened.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	current := reopened.LoadMustSucceed(t).State
	if !current.PendingAsks[secondRequest].Resolved || !current.PendingAsks[requirementAsk].Resolved || current.RequirementRevision() != report.RequirementRevision ||
		!reflect.DeepEqual(current.ReviewSeries.ProductReview.RawCandidates, series.RawCandidates) || !reflect.DeepEqual(current.ReviewSeries.ProductReview.Adjudications, state.ReviewSeries.ProductReview.Adjudications) {
		t.Fatal("resuming did not retire only the advisory work and keep its original evidence and decision")
	}
}

func TestAdvisoryReviewAllowsAnExplicitSeverityCorrection(t *testing.T) {
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	submitVerifiedReviewResult(t, engine, "advisory-report", action, reviewEvidence(review.ProductReview, action, "", "PASS", "Optional suggestion", []review.Finding{
		{Severity: "P3", Message: "The example omits the command's documented error outcome"},
	}))
	series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
	result := series.RawCandidates[0]
	finding := result.Findings[0]
	choice := AskOptionID("reseveritize:" + finding.ID)
	askAndDecide(t, engine, ControlReviewFindingDecision, "explicit-severity-correction", []AskOption{{ID: choice, Label: "Correct the severity"}}, choice, &ReviewDecisionPayload{Correction: &review.CorrectionInput{
		Action: series.Action, DispatchID: result.DispatchID, ResultDigest: result.ResultDigest, RequirementRevision: result.RequirementRevision, FindingID: finding.ID,
		Decision: "RESEVERITIZE", Severity: "P1", Reason: "The original report misclassified the omitted result", SeverityRationale: "The confirmed acceptance path requires the documented error outcome and has no alternative verification", ExpectedEffectiveRevision: series.Effective.Revision,
	}})
	state := engine.LoadMustSucceed(t).State
	if !review.HasConfirmedBlocking(state.ReviewSeries.ProductReview) || state.ReviewSeries.ProductReview.Effective.Status != "FAIL" ||
		state.ReviewSeries.ProductReview.RawCandidates[0].Findings[0].Severity != "P3" {
		t.Fatal("the explicit user correction did not use the original severity contract")
	}
}

func independentReviewObservation(t *testing.T, engine *fixtureEngine, action string, findings []ReviewFindingVerification) Event {
	t.Helper()
	source := engine.LoadMustSucceed(t).State.Results[action]
	if source.ActionID != action || source.Review == nil || source.PayloadDigest != "original-review-content" || source.Review.RequirementRevision != "rev-1" {
		t.Fatalf("independent fixture has a different original source: %+v", source)
	}
	return Event{ID: "independent-verification", Kind: KindOperatorObservation, Observation: &OperatorObservationPayload{Subject: action, Review: &ReviewVerificationObservation{ResultDigest: source.Digest, Verification: review.OperatorVerification{Checks: review.RequiredVerificationChecks(), Evidence: "Independent synthetic actor checked the exact worker payload, confirmed rev-1 and complete serial review responsibility. Source locations, documented entry, requirement match, scope and severity follow this fixture's explicitly declared scenario."}, Findings: findings}}}
}

func submitIndependentObservation(t *testing.T, engine *fixtureEngine, event Event) Acceptance {
	t.Helper()
	input := fixtureObservation{}
	if event.Result != nil {
		input = completedResultObservation(t, engine, &event)
	}
	accepted, err := engine.Submit(event, input)
	if err != nil {
		t.Fatal(err)
	}
	return accepted
}

func TestReviewCompletionWaitsForIndependentAdmissionAcrossArrivalOrders(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"receipt-first", "result-first"} {
		t.Run(order, func(t *testing.T) {
			cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
			engine, _ := reviewEngine(t, cd, reg)
			action := issueReady(t, engine)[0]
			result := originalReviewResult(t, engine, action, nil)
			if order == "result-first" {
				accepted := submitIndependentObservation(t, engine, result)
				if accepted.Status != "STAGED" || len(engine.LoadMustSucceed(t).State.PendingReviewVerifications()) != 0 {
					t.Fatal("unpaired original result created semantic authority", accepted)
				}
			}
			submitIndependentObservation(t, engine, executionStartedEvent(t, engine, "source-receipt", action, "original-reviewer"))
			if order != "result-first" {
				submitIndependentObservation(t, engine, result)
			}
			state := engine.LoadMustSucceed(t).State
			original := state.Results[action]
			plan, _, err := engine.Plan(fixtureObservation{})
			if err != nil || plan.Next.Kind != KindOperator || state.ReviewSeries.ProductReview.Completed() != 0 || len(state.PendingReviewVerifications()) != 1 || len(state.PendingActions()) != 0 {
				t.Fatalf("completed source skipped independent verification: next=%+v state=%+v err=%v", plan.Next, state.ReviewSeries.ProductReview, err)
			}
			observation := independentReviewObservation(t, engine, action, nil)
			submitIndependentObservation(t, engine, observation)
			state = engine.LoadMustSucceed(t).State
			if state.ReviewSeries.ProductReview.Completed() != 1 || state.ReviewSeries.ProductReview.Effective.Status != "PASS" || !reflect.DeepEqual(state.Results[action], original) || len(state.PendingReviewVerifications()) != 0 {
				t.Fatal("independent admission changed the raw result or counted incorrectly")
			}
			for _, repeated := range []Event{observation, func() Event { copy := observation; copy.ID = "same-verification-new-event"; return copy }()} {
				submitIndependentObservation(t, engine, repeated)
			}
			if engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview.Completed() != 1 {
				t.Fatal("replay counted the review twice")
			}
		})
	}
}

func TestIndependentReviewFindingsRequireIndividualDisposition(t *testing.T) {
	t.Parallel()
	for _, severity := range []string{"P1", "P2"} {
		t.Run(severity, func(t *testing.T) {
			cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
			engine, _ := reviewEngine(t, cd, reg)
			action := issueReady(t, engine)[0]
			findings := []review.Finding{{Severity: severity, Message: "Document omits the declared error outcome"}, {Severity: "P3", Message: "Documented option needs a bounded clarification"}}
			submitIndependentObservation(t, engine, executionStartedEvent(t, engine, "source-receipt", action, "original-reviewer"))
			submitIndependentObservation(t, engine, originalReviewResult(t, engine, action, findings))
			submitIndependentObservation(t, engine, independentReviewObservation(t, engine, action, []ReviewFindingVerification{{Valid: true, Reason: "Independently checked the omitted outcome against the documented normal error entry and requirement"}, {Valid: true, Reason: "Independently checked the option wording against the declared scope"}}))
			state := engine.LoadMustSucceed(t).State
			plan, _, err := engine.Plan(fixtureObservation{})
			if err != nil || plan.Next.Kind != KindAsk || len(plan.Next.Ask.Requests) != 2 || state.ReviewSeries.ProductReview.Completed() != 1 || len(state.PendingActions()) != 0 {
				t.Fatalf("finding disposition was concealed: %+v err=%v", plan.Next, err)
			}
			ids := append([]string{}, plan.Next.Ask.Requests...)
			for index, id := range ids {
				current := engine.LoadMustSucceed(t).State
				binding, ok := current.ReviewFindingBinding(id)
				if !ok {
					t.Fatal("another finding decision changed this stable Ask")
				}
				binding.Decision, binding.Reason = "DISMISS", "User dismisses this exact independently verified fixture finding"
				token, err := engine.Freshness(RequestID(id))
				if err != nil {
					t.Fatal(err)
				}
				event, err := NewReviewDecideEvent(EventID(fmt.Sprintf("finding-decision-%d", index)), RequestID(id), token, AskOptionID("dismiss:"+binding.FindingID), ReviewDecisionPayload{Correction: &binding})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := engine.Submit(event, fixtureObservation{UserConfirmed: true}); err != nil {
					t.Fatal(err)
				}
				if index == 0 && engine.LoadMustSucceed(t).State.PendingAsks[ids[1]].Resolved {
					t.Fatal("disposing one finding retired another finding's stable Ask")
				}
			}
			state = engine.LoadMustSucceed(t).State
			if state.ReviewSeries.ProductReview.Completed() != 1 || !state.effectivePass(state.ReviewSeries.ProductReview) || len(state.ReviewSeries.ProductReview.RawCandidates) != 1 {
				t.Fatal("dismissal required a new review or left a false obligation")
			}
		})
	}
}

func TestIndependentDisagreementPreservesOriginalForUserDisposition(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	submitIndependentObservation(t, engine, executionStartedEvent(t, engine, "source-receipt", action, "original-reviewer"))
	submitIndependentObservation(t, engine, originalReviewResult(t, engine, action, []review.Finding{{Severity: "P1", Message: "Malicious manual state edits can corrupt the projection"}}))
	original := engine.LoadMustSucceed(t).State.Results[action]
	submitIndependentObservation(t, engine, independentReviewObservation(t, engine, action, []ReviewFindingVerification{{Valid: false, Reason: "This candidate only describes malicious manual state rewriting, which reviewer-base excludes from the documented-use scope"}}))
	state := engine.LoadMustSucceed(t).State
	candidate := state.ReviewSeries.ProductReview.RawCandidates[0]
	if state.ReviewSeries.ProductReview.Completed() != 1 || state.effectivePass(state.ReviewSeries.ProductReview) || len(state.PendingAsks) != 1 || !reflect.DeepEqual(state.Results[action], original) || !strings.Contains(candidate.OperatorVerification.Evidence, "valid=false") || len(candidate.Findings) != 1 || candidate.Findings[0].Message != original.Review.Findings[0].Message || candidate.Findings[0].Severity != original.Review.Findings[0].Severity {
		t.Fatal("independent disagreement hid the original feedback or made its user decision optional")
	}
}

func TestIndependentInvalidResultUsesItsOriginalFiniteRetry(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	pending := engine.LoadMustSucceed(t).State.PendingActions()[action]
	submitIndependentObservation(t, engine, executionStartedEvent(t, engine, "source-receipt", action, "original-reviewer"))
	submitIndependentObservation(t, engine, originalReviewResult(t, engine, action, nil))
	original := engine.LoadMustSucceed(t).State.Results[action]
	event := independentReviewObservation(t, engine, action, nil)
	event.Observation.Review.InvalidReason = "The original review explicitly did not read its complete confirmed requirement; this result is incomplete"
	if _, err := engine.Submit(event, fixtureObservation{UserConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	state := engine.LoadMustSucceed(t).State
	if state.ReviewSeries.ProductReview.Completed() != 0 || state.RejectedResults[action].Status != "REJECTED_INVALID_RESULT" || !reflect.DeepEqual(state.Results[action], original) {
		t.Fatal("invalid independent review was counted or changed its original source")
	}
	if len(state.PendingActions()) != 1 {
		t.Fatalf("invalid result did not resume its one original finite duty: %+v", state.PendingActions())
	}
	for _, retry := range state.PendingActions() {
		if retry.Task != pending.Task || retry.ActionID == action || state.ActiveAttempts()[retry.Task].BusinessFailures != 1 {
			t.Fatal("invalid result created a new semantic round instead of the original retry", retry)
		}
	}
}

func TestIncompleteIndependentVerificationLeavesTheOriginalDutyUnchanged(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	submitIndependentObservation(t, engine, executionStartedEvent(t, engine, "source-receipt", action, "original-reviewer"))
	submitIndependentObservation(t, engine, originalReviewResult(t, engine, action, nil))
	before, err := json.Marshal(engine.LoadMustSucceed(t))
	if err != nil {
		t.Fatal(err)
	}
	observation := independentReviewObservation(t, engine, action, nil)
	observation.Observation.Review.Verification.Checks = []string{"binding", "completeness", "evidence", "locations", "normal-entry", "requirement-match", "scope"}
	if _, err := engine.Submit(observation, fixtureObservation{}); err == nil || rejectionCode(t, err) != CodeReviewEvidenceRejected {
		t.Fatal("incomplete independent verification created semantic authority", err)
	}
	after, err := json.Marshal(engine.LoadMustSucceed(t))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("rejected independent verification rewrote the original duty")
	}
}

func TestReviewCostHeldResultReopensWithTheSameIndependentDuty(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, dir := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	submitIndependentObservation(t, engine, executionStartedEvent(t, engine, "source-receipt", action, "original-reviewer"))
	result := originalReviewResult(t, engine, action, nil)
	input := completedResultObservation(t, engine, &result)
	source := CostSourceRef{Execution: result.Result.Execution, RunID: "run-review", ActionID: action, Provider: testProvider, Correlation: "original-reviewer"}
	input.Costs = map[CostSourceRef]ResolvedCostSource{source: {State: CostSourcePending}}
	accepted, err := engine.Submit(result, input)
	if err != nil {
		t.Fatal(err)
	}
	state := engine.LoadMustSucceed(t).State
	if accepted.Status != StatusCostPending || len(state.PendingReviewVerifications()) != 0 || state.ReviewSeries.ProductReview.Completed() != 0 || state.StagedResults[source.Execution.ExecutionID].Review == nil {
		t.Fatal("unsettled native cost created semantic authority or lost the held source")
	}
	if _, _, err := engine.Drive(fixtureObservation{Costs: map[CostSourceRef]ResolvedCostSource{source: {State: CostSourceReady, Usage: TokenUsage{InputCacheMissTokens: 120, OutputTokens: 30}}}}); err != nil {
		t.Fatal(err)
	}
	reopened, err := newFixtureEngine(mustStore(t, dir), engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	state = reopened.LoadMustSucceed(t).State
	if len(state.StagedResults) != 0 || len(state.PendingReviewVerifications()) != 1 || state.ReviewSeries.ProductReview.Completed() != 0 || state.Cost.TotalInputTokens != 120 || state.Cost.OutputTokens != 30 {
		t.Fatal("cost settlement or reopen lost the original independent duty")
	}
	observation := independentReviewObservation(t, reopened, action, nil)
	submitIndependentObservation(t, reopened, observation)
	submitIndependentObservation(t, reopened, observation)
	state = reopened.LoadMustSucceed(t).State
	if state.ReviewSeries.ProductReview.Completed() != 1 || state.Cost.TotalInputTokens != 120 || state.Cost.OutputTokens != 30 {
		t.Fatal("independent admission/replay recounted the review or native cost")
	}
}
