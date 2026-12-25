package workflow

import (
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/review"
)

func TestRequirementRevisionClosesAllAcceptedFindings(t *testing.T) {
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	product := issueReady(t, engine)[0]
	submitVerifiedReviewResult(t, engine, "product-findings", product, reviewEvidence(review.ProductReview, "product-findings", "", "FAIL", "two wording corrections", []review.Finding{
		{Severity: "P2", Message: "Clarify the command output."},
		{Severity: "P3", Message: "Clarify the command example."},
	}))
	candidate := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview.RawCandidates[0]
	for i, finding := range candidate.Findings {
		option := findingOption(t, engine, review.ProductReview, i, "confirm")
		series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
		askAndDecide(t, engine, ControlReviewFindingDecision, "confirm-"+finding.ID, []AskOption{option}, option.ID, &ReviewDecisionPayload{Correction: &review.CorrectionInput{
			Action: review.ProductReview, DispatchID: candidate.DispatchID, RequirementRevision: candidate.RequirementRevision, ResultDigest: candidate.ResultDigest, FindingID: finding.ID,
			Decision: "CONFIRM", Reason: "The wording issue is valid.", ExpectedEffectiveRevision: series.Effective.Revision,
		}})
	}
	body, err := json.Marshal(map[string]any{
		"baseRevision": "rev-1", "candidateRevision": "rev-clarified", "deltaDigest": "wording-delta", "impactDigest": "wording-impact",
		"source": RequirementSourceReviewFindingP2, "classification": RequirementClassificationPreserved,
		"findingDigests": []string{candidate.Findings[0].Digest, candidate.Findings[1].Digest},
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload RequirementDecisionPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	askAndDecideRequirement(t, engine, "clarify-both-findings", "proceed", &payload)
	state := engine.LoadMustSucceed(t).State
	for _, finding := range candidate.Findings {
		if !state.ReviewFindingRevised(finding) {
			t.Fatalf("confirmed revision left finding %s pending", finding.ID)
		}
	}
	if len(state.RequirementRevisions) != 2 {
		t.Fatalf("one revision expected: %+v", state.RequirementRevisions)
	}
	if state.reviewDispositionPending(state.ReviewSeries.ProductReview) {
		t.Fatal("all accepted findings must close with the one revision")
	}
}

func TestRequirementFindingSetEnforcesEveryEffectiveDisposition(t *testing.T) {
	for _, scenario := range []struct {
		name, first, second, source, classification string
		redo, acceptSecond, accepted                bool
	}{
		{"mixed accepted findings", "P1", "P2", RequirementSourceReviewFindingP1, RequirementClassificationChanged, true, true, true},
		{"mixed missing owning redo", "P1", "P2", RequirementSourceReviewFindingP1, RequirementClassificationChanged, false, true, false},
		{"mixed lower source", "P1", "P2", RequirementSourceReviewFindingP2, RequirementClassificationChanged, true, true, false},
		{"unaccepted second finding", "P2", "P3", RequirementSourceReviewFindingP2, RequirementClassificationPreserved, false, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
			engine, _ := reviewEngine(t, cd, reg)
			product := issueReady(t, engine)[0]
			submitVerifiedReviewResult(t, engine, "product-findings", product, reviewEvidence(review.ProductReview, "product-findings", "", "FAIL", "two requirement corrections", []review.Finding{{Severity: scenario.first, Message: "Clarify command input."}, {Severity: scenario.second, Message: "Clarify command output."}}))
			candidate := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview.RawCandidates[0]
			for i, finding := range candidate.Findings {
				if i == 1 && !scenario.acceptSecond {
					continue
				}
				option := findingOption(t, engine, review.ProductReview, i, "confirm")
				series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
				askAndDecide(t, engine, ControlReviewFindingDecision, "confirm-"+finding.ID, []AskOption{option}, option.ID, &ReviewDecisionPayload{Correction: &review.CorrectionInput{Action: review.ProductReview, DispatchID: candidate.DispatchID, RequirementRevision: candidate.RequirementRevision, ResultDigest: candidate.ResultDigest, FindingID: finding.ID, Decision: "CONFIRM", Reason: "The reported issue is valid.", ExpectedEffectiveRevision: series.Effective.Revision}})
			}
			pkg := RequirementDecisionPackage{CandidateRevision: "rev-corrected", DeltaDigest: "complete-delta", ImpactDigest: "complete-impact", Source: scenario.source, Classification: scenario.classification, RedoProductReview: scenario.redo, FindingDigests: []string{candidate.Findings[0].Digest, candidate.Findings[1].Digest}}
			request, err := NewRequirementRequestEvent("correct-requirement", pkg, requirementOptions()...)
			if err != nil {
				t.Fatal(err)
			}
			request.Request.Adoption = &ControlAdoption{}
			before := engine.LoadMustSucceed(t)
			acceptance, err := engine.Submit(request, userConfirmation())
			after := engine.LoadMustSucceed(t)
			if !scenario.accepted {
				if err == nil || !reflect.DeepEqual(before, after) {
					t.Fatal("invalid finding set changed the original workflow", err)
				}
				return
			}
			if err != nil || after.Revision != before.Revision+1 || len(after.State.RequirementRevisions) != len(before.State.RequirementRevisions)+1 {
				t.Fatal("one accepted set did not create one revision", err)
			}
			for _, finding := range candidate.Findings {
				if !after.State.ReviewFindingRevised(finding) {
					t.Fatal("accepted set left a finding pending", finding.ID)
				}
			}
			if got := after.State.PendingAsks[string(request.ID)]; !got.Resolved || !reflect.DeepEqual(got.Package.FindingDigests, pkg.FindingDigests) {
				t.Fatal("persisted package lost its original finding set", got)
			}
			if replay, err := engine.Submit(request, userConfirmation()); err != nil || !reflect.DeepEqual(replay, acceptance) || !reflect.DeepEqual(after, engine.LoadMustSucceed(t)) {
				t.Fatal("original set replay changed its receipt or state", err)
			}
		})
	}
}
