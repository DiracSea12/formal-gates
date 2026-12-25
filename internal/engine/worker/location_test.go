package worker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func TestFindingLocationsUseOriginalSourceFacts(t *testing.T) {
	for _, handler := range []string{"engine.review.worker.v3", "engine.gate.v3", "engine.qa.execution.v4"} {
		t.Run(handler, func(t *testing.T) {
			input := semanticInput()
			input.Handler = handler
			input.RequirementDocument.Path = "requirements.md"
			input.RequirementDocument.Content = "# Original requirement\nRequired behavior.\n"
			finding := Finding{Title: "Source clarification", Severity: "P3", Message: "The original source needs clarification", ActualError: "The required behavior does not say what result the command should return.", DeferralImpact: "Readers cannot determine the expected command outcome.", SuggestedChange: "State the expected command result alongside the required behavior.", Locations: []Location{{Read: 2, Line: 2}, {Listing: 1, Entry: 1, Line: 2}, {RequirementLine: 2}}}
			var value any = Gate{Findings: []Finding{finding}}
			if handler == "engine.review.worker.v3" {
				input.Validation = nil
				input.Review = &workflow.WorkerReviewInput{Action: review.ProductReview}
				body := Review{Findings: []Finding{finding}}
				value = body
			} else if handler == "engine.qa.execution.v4" {
				input.Validation.Execution = &qa.ExecutionBinding{RequiredSourcesDigest: "sources", ManifestDigest: "manifest", MapDigest: "map", WhitelistDigest: "whitelist", Candidate: qa.ValidationCandidate{Identity: "candidate"}, Scope: qa.ScopeFull}
				value = ExecutionJudgments{Execution: findingComparison(&input), Findings: []Finding{finding}}
			}
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			facts := []LocationFact{{Kind: "listing", Paths: []string{"source.go", "other.go"}}, {Kind: "read", Paths: []string{"source.go"}, Content: []byte("package app\nfunc Main() {}\n")}}
			event, err := DecodeResultWithFacts(input, "result", raw, "original-output", nil, facts)
			if err != nil {
				t.Fatal(err)
			}
			locations := event.Result.Validation
			actual := []string{}
			if event.Result.Review != nil {
				actual = event.Result.Review.Findings[0].Locations
			} else {
				actual = locations.Findings[0].Locations
			}
			if !reflect.DeepEqual(actual, []string{"source.go:2", "source.go", "requirements.md:2"}) {
				t.Fatalf("original paths/lines were not assembled: %v", actual)
			}
			copied := strings.Replace(string(raw), `[{"read":2,"line":2},{"listing":1,"entry":1,"line":2},{"requirementLine":2}]`, `["source.go:2"]`, 1)
			if copied == string(raw) {
				t.Fatal("raw-location negative control did not replace the field")
			}
			if _, err := DecodeResultWithFacts(input, "copied", []byte(copied), "original-output", nil, facts); err == nil {
				t.Fatal("raw string location wire was accepted")
			}
		})
	}
}

func findingComparison(input *workflow.WorkerInput) Execution {
	input.Validation.Whitelist = &qa.ApprovedWhitelist{Entries: []qa.WhitelistEntry{
		{ReviewKind: qa.ReviewBlackbox, SourceID: "alpha", PointID: "one", CaseID: "new"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "prior"},
	}}
	input.Validation.RequiredCases, input.Validation.PendingCases = []string{"new", "prior"}, []string{"new", "prior"}
	input.Validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "new", Operations: []workflow.ExecutionOperationFact{{ActionID: "original-op",
		Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case:new", Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"./app"}}}},
		Evidence:   workflow.CheckEvidence{ExitCode: 0, StdoutText: "observed output"},
	}}}}
	return Execution{Records: []Observation{{Case: 1, Result: qa.ExecutedPass, Comparison: "The observed output matches the approved oracle"}}}
}
