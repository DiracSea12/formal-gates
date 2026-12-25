package worker

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func TestDevelopmentPlanPreparationPreservesOriginalChecksWithoutReviewEvidence(t *testing.T) {
	command := "./project-check --label '原命令 two words'\n"
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.development.plan.v1", RunID: "project", Provider: "codex", Pending: workflow.PendingAction{ActionID: "prepare", AttemptID: "issued"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "Confirmed behavior"}, Validation: &workflow.ValidationInput{}, ApprovedChecks: []developmentplan.DevelopmentCheck{{ID: "project-edit", Purpose: developmentplan.CheckEdit, Command: command}}}
	proposal := &Granularity{Reason: "One public behavior", VerificationTier: "FINAL", Batches: []Batch{{ExecutionRequirements: []string{"WORKSPACE"}, NewArtifacts: []string{"app.go"}, Subtasks: []Subtask{{Description: "Implement the confirmed behavior"}}, DoD: []Criterion{{Description: "The public behavior holds"}}, Deliverable: "Confirmed behavior", PublicEntry: "app run", Interfaces: "Public command", StateBoundary: "Project files", Risk: "Local change", Rollback: "Revert the change", Recovery: "Resume the original task", Handoff: "Ready for validation", ContextCost: "One duty", Checks: []Check{{Reuse: 1}, {Goal: "Complete project build", Purpose: developmentplan.CheckFullBuild}, {Goal: "Complete project tests", Purpose: developmentplan.CheckFullTests}}}}}
	raw, err := json.Marshal(DevelopmentPlan{GranularityReview: proposal})
	if err != nil {
		t.Fatal(err)
	}
	original, err := DecodeResultWithFacts(input, "result", raw, "verified-native-source", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if original.Result.Review != nil || original.Result.Validation.Development != nil || len(original.Result.Validation.Findings) != 0 {
		t.Fatal("preparation claimed review or implementation evidence")
	}
	plan := original.Result.Validation.GranularityReview
	if err := developmentplan.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan.Batches[0].Checks[0], input.ApprovedChecks[0]) || plan.Batches[0].Checks[1].Command != "" || plan.Batches[0].Checks[1].Goal != "Complete project build" {
		t.Fatal("preparation changed the original invocation or filled a missing call")
	}
	stored, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var recovered workflow.WorkerInput
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	replay, err := DecodeResultWithFacts(recovered, "result", raw, "verified-native-source", nil, nil)
	if err != nil || !reflect.DeepEqual(replay, original) {
		t.Fatal("recovery changed original proposal or invocation bytes", err)
	}
	material, err := renderFixture(input, prompts.PromptCatalog{Base: "independent-review-only", Actions: []prompts.PromptDefinition{{ID: "development-plan", Content: "Prepare the confirmed development contract"}}})
	if err != nil || !material.ReadOnly || strings.Contains(material.Prompt, "independent-review-only") {
		t.Fatal("preparation inherited an independent review duty or writable workspace", err)
	}
	published := publishedFields(t, input)
	if published["granularityReview"] == nil || published["findings"] != nil {
		t.Fatal("preparation exposes unrelated semantic evidence", published)
	}
	batch := itemFields(published["granularityReview"].(map[string]any)["properties"].(map[string]any)["batches"])
	if itemFields(batch["checks"])["command"] != nil {
		t.Fatal("preparation format allows copying an invocation")
	}
	proposal.Batches[0].Checks = []Check{{Command: command, Purpose: developmentplan.CheckEdit}}
	raw, err = json.Marshal(DevelopmentPlan{GranularityReview: proposal})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeResult(input, "copied-command", raw, "verified-native-source"); err == nil {
		t.Fatal("preparation copied an invocation instead of selecting its original check")
	}
	if _, err := DecodeResult(input, "review-claim", []byte(`{"granularityReview":{},"findings":[{"title":"Late input"}]}`), "verified-native-source"); err == nil {
		t.Fatal("preparation returned review findings")
	}
}

func TestDisabledDevelopmentKeepsTechnicalReviewWithoutPlan(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.readiness.plan.v6", DevelopmentDisabled: true, RunID: "project", Provider: "codex", Pending: workflow.PendingAction{ActionID: "technical", AttemptID: "issued"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "Confirmed behavior"}, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}}
	if published := publishedFields(t, input); published["granularityReview"] != nil || published["findings"] == nil {
		t.Fatal("technical review did not respect the selected duty", published)
	}
	event, err := DecodeResult(input, "technical-result", []byte(`{"findings":[]}`), "verified-native-source")
	if err != nil || event.Result.Review == nil || event.Result.Review.GranularityReview != nil {
		t.Fatal("technical review without development required a plan", err)
	}
	if _, err := DecodeResult(input, "unselected-plan", []byte(`{"findings":[],"granularityReview":{"reason":"one unit"}}`), "verified-native-source"); err == nil {
		t.Fatal("technical review prepared unselected development")
	}
	material, err := renderFixture(input, prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "start-readiness"}}})
	if err != nil || strings.Contains(material.Prompt, "approvedPlan") || strings.Contains(material.Prompt, "Each proposed batch") {
		t.Fatal("technical material retained a development preparation duty", err)
	}
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "start-readiness", Content: "technical-review-duty"}, {ID: "development-plan", Content: "shared-execution-plan-contract"}}}
	material, err = renderFixture(input, catalog)
	if err != nil || !strings.Contains(material.Prompt, "technical-review-duty") || strings.Contains(material.Prompt, "shared-execution-plan-contract") {
		t.Fatal("disabled development changed technical review or retained its plan contract", err)
	}
	input.DevelopmentDisabled = false
	material, err = renderFixture(input, catalog)
	if err != nil || strings.Count(material.Prompt, "technical-review-duty") != 1 || strings.Contains(material.Prompt, "shared-execution-plan-contract") {
		t.Fatal("technical review did not retain its single complete editable duty", err)
	}
	input.Handler, input.Review, input.Validation = "engine.development.plan.v1", nil, &workflow.ValidationInput{}
	material, err = renderFixture(input, catalog)
	if err != nil || strings.Count(material.Prompt, "shared-execution-plan-contract") != 1 || strings.Contains(material.Prompt, "technical-review-duty") {
		t.Fatal("selected development preparation did not receive its exact shared contract", err)
	}
}

// withUnchangedPlan completes a technical review body whose plan stays as it was.
func withUnchangedPlan(review []byte) []byte {
	return append(bytes.TrimSuffix(review, []byte("}")), `,"granularityReview":{}}`...)
}

// A technical review prepares development whatever its findings, so a report
// that blocks still submits its plan proposal.
func TestBlockingTechnicalReviewSubmitsItsPlan(t *testing.T) {
	input := readinessProposalInput(t, nil)
	report := []byte(`{"findings":[{"title":"Missing entry","severity":"P1","category":"acceptance-entry","severityRationale":"The delivery cannot be accepted","message":"The acceptance entry is missing","actualError":"No command checks the delivery","deferralImpact":"The delivery cannot be checked","suggestedChange":"Name the command"}]}`)
	if err := submissionError(input, report, nil, nil); err == nil || !strings.Contains(err.Error(), "granularityReview") {
		t.Fatal("the session accepted a blocking report without its plan", err)
	}
	if _, err := DecodeResult(input, "missing-plan", report, "verified-native-source"); err == nil || !strings.Contains(err.Error(), "granularityReview") {
		t.Fatal("a blocking report without its plan was decoded", err)
	}
	complete := withUnchangedPlan(report)
	if err := submissionError(input, complete, nil, nil); err != nil {
		t.Fatal(err)
	}
	event, err := DecodeResult(input, "complete", complete, "verified-native-source")
	if err != nil {
		t.Fatal(err)
	}
	if result := event.Result.Review; result.Status != "FAIL" || !reflect.DeepEqual(result.GranularityReview.Batches, input.ApprovedPlan.Batches) {
		t.Fatal("the blocking report lost the plan it retains", result)
	}
	input.DevelopmentDisabled = true
	if event, err = DecodeResult(input, "development-disabled", report, "verified-native-source"); err != nil || event.Result.Review.Status != "FAIL" || event.Result.Review.GranularityReview != nil {
		t.Fatal("a review without development required a plan", err)
	}
}
