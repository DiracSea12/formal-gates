package worker

import (
	"encoding/json"
	"slices"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

func TestReadinessMaterialAndSemanticBodyCarryTechnicalClassification(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Handler: "engine.readiness.plan.v6", Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "requirement"}, ApprovedPlan: nativePlanForInheritance(), Review: &workflow.WorkerReviewInput{Action: review.StartReadiness, RequirementRevision: "revision"}}
	item := itemFields(publishedFields(t, input)["findings"])
	if !slices.Equal(item["category"].(map[string]any)["enum"].([]string), review.TechnicalCategories()) {
		t.Fatal("format lost the technical categories", item["category"])
	}
	for _, category := range []string{"", "unknown", "requirement-conflict", "responsibility-dependency", "acceptance-entry", "implementation-detail"} {
		for _, severity := range []string{"P0", "P1", "P2", "P3"} {
			t.Run(category+"/"+severity, func(t *testing.T) {
				body := Review{Findings: []Finding{{Title: "Source clarification", Category: category, Severity: severity, Message: "Actual documented path concern", ActualError: "The documented path omits its expected result.", DeferralImpact: "The implementation cannot be checked against a clear result.", SuggestedChange: "State the expected result and how to verify it."}}}
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				raw = withUnchangedPlan(raw)
				valid := category != "" && category != "unknown" && !(category == "implementation-detail" && (severity == "P0" || severity == "P1"))
				err = submissionError(input, raw, nil, nil)
				if (err == nil) != valid {
					t.Fatalf("tool body accepted=%v want=%v: %v", err == nil, valid, err)
				}
				event, err := DecodeResultWithPaths(input, "event", raw, "original", []string{})
				if (err == nil) != valid {
					t.Fatalf("terminal body accepted=%v want=%v: %v", err == nil, valid, err)
				}
				if valid {
					got := event.Result.Review.Findings[0]
					if got.Category != category || got.Severity != severity || event.Result.Review.Action != review.StartReadiness {
						t.Fatal("program lost original classification or issued action")
					}
				}
			})
		}
	}
}
