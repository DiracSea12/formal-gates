package worker

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func TestRequirementReadFindingLocationsUseFrozenDocumentForEveryRole(t *testing.T) {
	for _, handler := range []string{"engine.review.worker.v3", "engine.readiness.plan.v6", "engine.gate.v3", "engine.qa.execution.v4"} {
		t.Run(handler, func(t *testing.T) {
			input := semanticInput()
			input.Handler = handler
			input.RequirementDocument.Path = "requirements.md"
			input.RequirementDocument.Content = "# Frozen requirement\r\nRequired behavior.  \r\n"
			finding := Finding{Title: "Source clarification", Severity: "P3", Message: "The frozen requirement needs clarification", ActualError: "The frozen requirement does not say what result the command should return.", DeferralImpact: "Readers cannot determine the expected command outcome.", SuggestedChange: "State the expected command result in the requirement.", Locations: []Location{{Read: 1, Line: 2}, {Read: 1}, {RequirementLine: 2}}}
			var body any = Gate{Findings: []Finding{finding}}
			if handler == "engine.review.worker.v3" || handler == "engine.readiness.plan.v6" {
				input.Validation = nil
				input.Review = &workflow.WorkerReviewInput{Action: review.ProductReview}
				if handler == "engine.readiness.plan.v6" {
					input.Review.Action = review.StartReadiness
					input.ApprovedPlan = nativePlanForInheritance()
					for _, category := range review.TechnicalCategories() {
						if review.ValidateFindingClassification(review.StartReadiness, category, "P3") == nil {
							finding.Category = category
							break
						}
					}
				}
				result := Review{Findings: []Finding{finding}}
				body = result
			} else if handler == "engine.qa.execution.v4" {
				input.Validation.Execution = &qa.ExecutionBinding{Candidate: qa.ValidationCandidate{Identity: "original-candidate"}, Scope: qa.ScopeFull}
				body = ExecutionJudgments{Execution: findingComparison(&input), Findings: []Finding{finding}}
			}
			facts := []LocationFact{{Kind: "requirement", Content: []byte(input.RequirementDocument.Content)}}
			before, _ := json.Marshal(facts)
			raw, _ := json.Marshal(body)
			if handler == "engine.readiness.plan.v6" {
				raw = withUnchangedPlan(raw)
			}
			for _, invalid := range []string{"", "first\nsecond"} {
				invalidTitle, _ := json.Marshal(invalid)
				invalidRaw := bytes.Replace(raw, []byte(`"title":"Source clarification"`), append([]byte(`"title":`), invalidTitle...), 1)
				if bytes.Equal(invalidRaw, raw) {
					t.Fatal("negative control did not replace title")
				}
				if err := submissionError(input, invalidRaw, nil, facts); err == nil {
					t.Fatal("tool accepted invalid title", invalid)
				}
				if _, err := DecodeResultWithFacts(input, "invalid-title", invalidRaw, "original-output", nil, facts); err == nil {
					t.Fatal("assembler accepted invalid title", invalid)
				}
			}

			for range 2 {
				if err := submissionError(input, raw, nil, facts); err != nil {
					t.Fatal("tool validation rejected original frozen read", err)
				}
				event, err := DecodeResultWithFacts(input, "result", raw, "original-output", nil, facts)
				if err != nil {
					t.Fatal("assembler disagreed with tool validation", err)
				}
				var actual []string
				if event.Result.Review != nil {
					actual = event.Result.Review.Findings[0].Locations
				} else {
					actual = event.Result.Validation.Findings[0].Locations
				}
				if strings.Join(actual, "|") != "requirements.md:2|requirements.md|requirements.md:2" {
					t.Fatal("program did not bind original document positions", actual)
				}
				encoded, _ := json.Marshal(input)
				if err := json.Unmarshal(encoded, &input); err != nil {
					t.Fatal(err)
				}
			}
			after, _ := json.Marshal(facts)
			if !bytes.Equal(before, after) || facts[0].Kind != "requirement" || len(facts[0].Paths) != 0 {
				t.Fatal("finding projection granted a physical path to original facts")
			}
			mismatched := []LocationFact{{Kind: "requirement", Content: []byte("other frozen revision\n")}}
			if err := submissionError(input, raw, nil, mismatched); err == nil {
				t.Fatal("different original requirement content bound current document path")
			}
			if _, err := DecodeResultWithFacts(input, "mismatched", raw, "original-output", nil, mismatched); err == nil {
				t.Fatal("assembler accepted a different frozen revision")
			}
			if handler == "engine.qa.execution.v4" {
				checkpoint := body.(ExecutionJudgments)
				checkpoint.InterruptionReason = "The remaining approved fixture is unavailable"
				partial, _ := json.Marshal(checkpoint)
				if err := submissionError(input, partial, nil, facts); err != nil {
					t.Fatal("partial execution lost original finding location", err)
				}
				if result, err := DecodeResultWithFacts(input, "partial", partial, "original-output", nil, facts); err != nil || !result.Result.Validation.Checkpoint {
					t.Fatal("partial execution assembly disagreed with tool publication", err)
				}
			}
		})
	}
}

func TestRequirementReadNeverSelectsPhysicalDeliveryIdentity(t *testing.T) {
	input := semanticInput()
	input.RequirementDocument.Path = "requirements.md"
	input.RequirementDocument.Content = "Original frozen text\n"
	facts := []LocationFact{{Kind: "requirement", Content: []byte(input.RequirementDocument.Content)}}
	selection := []Location{{Read: 1}}
	if _, err := LocationPaths("artifacts", selection, facts, input.RequirementDocument); err == nil {
		t.Fatal("requirement read became a physical file selection")
	}
	var files []string
	if err := applyTestFiles(&files, &selection, facts); err == nil {
		t.Fatal("requirement read became a structural test file")
	}
	plan := &Granularity{Batches: []Batch{{Artifacts: selection}}}
	if _, err := decodeGranularity(input, plan, nil, facts, false, &developmentplan.ProposalReferences{}); err == nil || !strings.Contains(err.Error(), "read 1 不是本次读取或列表得到的编号") {
		t.Fatal("requirement read became a development artifact", err)
	}
	if facts[0].Kind != "requirement" || len(facts[0].Paths) != 0 || string(facts[0].Content) != input.RequirementDocument.Content {
		t.Fatal("physical negative controls mutated original source facts")
	}
}

func TestConfirmedMaterialReadsKeepSemanticAndPhysicalAuthoritySeparate(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.review.worker.v3"
	input.Validation = nil
	input.Review = &workflow.WorkerReviewInput{Action: review.ProductReview}
	input.Materials = []workflow.IntakeMaterial{{Path: "design.md", Content: "# Plan\nUse original command.\n~~~formal-gates-plan\n{\"batches\":\n~~~\n", Revision: "original-plan"}}
	facts := []LocationFact{{Kind: "material", Paths: []string{"design.md"}, Content: []byte(input.Materials[0].Content)}}
	body := Review{Findings: []Finding{{Title: "Source clarification", Severity: "P3", Message: "The confirmed plan needs clarification", ActualError: "The command description is ambiguous.", DeferralImpact: "Readers cannot determine which command to use.", SuggestedChange: "Clarify the command in the confirmed plan.", Locations: []Location{{Read: 1, Line: 2}}}}}
	raw, _ := json.Marshal(body)
	before, _ := json.Marshal(facts)
	if err := submissionError(input, raw, nil, facts); err != nil {
		t.Fatal("published original material finding rejected", err)
	}
	event, err := DecodeResultWithFacts(input, "material-result", raw, "original-source", nil, facts)
	if err != nil || event.Result.Review.Findings[0].Locations[0] != "design.md:2" {
		t.Fatal("finding did not bind the confirmed material source", err)
	}
	command, err := sourceReadText(facts, 1, 2, 2, nil, nil, true)
	if err != nil || command != "Use original command.\n" {
		t.Fatal("semantic value lost original material bytes", err)
	}
	if _, err = LocationPaths("artifacts", []Location{{Read: 1}}, facts, input.RequirementDocument); err == nil {
		t.Fatal("virtual confirmed material granted physical delivery selection")
	}
	changed := append([]LocationFact(nil), facts...)
	changed[0].Content = []byte("different unconfirmed plan\n")
	if err = submissionError(input, raw, nil, changed); err == nil {
		t.Fatal("unconfirmed material bytes obtained the source path")
	}
	after, _ := json.Marshal(facts)
	if !bytes.Equal(before, after) || facts[0].Kind != "material" {
		t.Fatal("semantic projection mutated original fact authority")
	}
}

func TestBusinessRequirementSelectionsKeepSourceLocationsAndOriginalValues(t *testing.T) {
	plan, err := json.Marshal(nativePlanForInheritance())
	if err != nil {
		t.Fatal(err)
	}
	prefix := "# Frozen requirement\r\n"
	suffix := "```json\r\n{\"manifest\":{\"runId\":\"业务🙂\"}}\r\n```\r\n"
	raw := prefix + "~~~formal-gates-plan\r\n" + string(plan) + "\r\n~~~\r\n" + suffix
	business := prefix + suffix
	input := roleMaterialInput("engine.review.worker.v3", qa.ReviewBlackbox)
	input.RequirementDocument.Path, input.RequirementDocument.Content = "requirements.md", raw
	input.Intake = &workflow.IntakeConfirmationReceipt{SolutionSource: "design.md"}
	input.Materials = []workflow.IntakeMaterial{{Path: "design.md", Content: raw, Revision: "complete-source"}}
	facts := []LocationFact{{Kind: "requirement", Content: []byte(business)}, {Kind: "material", Paths: []string{"design.md"}, Content: []byte(business)}}
	value := Review{Findings: []Finding{{Title: "Source clarification", Severity: "P3", Message: "Original business value needs clarification", ActualError: "The business value is ambiguous.", DeferralImpact: "Readers cannot determine the documented value.", SuggestedChange: "Clarify the value at its original source location.", Locations: []Location{{Read: 1, Line: 3}, {Read: 2, Line: 3}, {RequirementLine: 3}}}}}
	encoded, _ := json.Marshal(value)
	event, err := DecodeResultWithFacts(input, "result", encoded, "original-result", nil, facts)
	if err != nil || strings.Join(event.Result.Review.Findings[0].Locations, "|") != "requirements.md:6|design.md:6|requirements.md:6" {
		t.Fatal("business-view finding did not map to original physical source lines", err)
	}
	qa := retainedDesignInput()
	qa.RequirementDocument = input.RequirementDocument
	qa.Validation.AffectedCases = []string{"keep"}
	original := qa.Validation.Manifest.Cases[0].Operations
	if len(original) == 0 {
		t.Fatal("fixture has no original operation to preserve")
	}
	payload := []byte(`{"cases":[{"case":1,"operations":[{"reuse":1,"stdin":{"read":1,"from":3,"to":3}}]}]}`)
	result, err := DecodeResultWithFacts(qa, "result", payload, "original-source", nil, facts)
	if err != nil || result.Result.Validation.Manifest.Cases[0].Operations[0].Stdin != "{\"manifest\":{\"runId\":\"业务🙂\"}}\r\n" {
		t.Fatal("published business-view value moved or changed bytes", err)
	}
	if !bytes.Equal(facts[0].Content, []byte(business)) || string(facts[1].Content) != business {
		t.Fatal("value/finding decode mutated original published evidence")
	}
	if _, err := LocationPaths("artifacts", []Location{{Read: 1}}, facts, input.RequirementDocument); err == nil {
		t.Fatal("semantic view granted physical delivery permission")
	}
}
