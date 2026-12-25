package worker

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

func numberedDesignInput(kind qa.ReviewKind, cases int) workflow.WorkerInput {
	input := semanticInput()
	input.Validation.Manifest.Binding.ReviewKind = kind
	input.Validation.Manifest.Cases = nil
	for index := range cases {
		item := qa.AcceptanceCase{CaseID: fmt.Sprintf("case-%d", index+1), Scenario: "FAILURE", Oracle: "reject the input", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"tool", "input"}}}}
		if kind != qa.ReviewWhitebox {
			item.PublicEntry, item.Preconditions, item.Steps = "tool", "none", "run the tool"
		}
		input.Validation.Manifest.Cases = append(input.Validation.Manifest.Cases, item)
	}
	return input
}

func TestRejectionListsEveryDefectOfASubmission(t *testing.T) {
	entries := make([]string, 11)
	for index := range entries {
		entries[index] = fmt.Sprintf(`{"case":%d}`, index+1)
	}
	entries[8] = `{"case":9,"preconditions":"none"}`
	entries[10] = `{"scenario":"FAILURE"}`
	whitebox := numberedDesignInput(qa.ReviewWhitebox, 10)
	for _, sample := range []struct {
		name  string
		input workflow.WorkerInput
		raw   string
		want  []string
	}{
		{"fields of different cases", whitebox, `{"cases":[` + strings.Join(entries, ",") + `],"coverage":[null,null]}`, []string{
			"cases 第 9 项（原编号 9）.preconditions：这里没有这个字段", "cases 第 11 项.oracle：缺少", "可用字段 cases 每项：case、files、operations、oracle、scenario、sharedSteps、test"}},
		{"unrelated kinds of defect", numberedDesignInput(qa.ReviewBlackbox, 3), `{"cases":[{"case":1,"scenario":"ODD"},{"case":2,"operations":[{"reuse":1,"argv":"tool"}]}],"coverage":[null,null],"mode":"BLACKBOX"}`, []string{
			`cases 第 1 项（原编号 1）.scenario：不能填 "ODD"`, "cases 第 2 项（原编号 2）.operations 第 1 项（原编号 1）.argv：类型不对", "mode：这里没有这个字段"}},
		{"entries without a counterpart", numberedDesignInput(qa.ReviewBlackbox, 3), `{"cases":[{"case":1,"operations":[{"reuse":4}]},{"case":7}],"coverage":[null,null]}`, []string{
			"cases 第 1 项（原编号 1）：operations 第 1 项（原编号 4）：reuse 4 超出可选范围 1–1", "case 7 超出可选范围 1–3"}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			err := submissionError(sample.input, []byte(sample.raw), nil, nil)
			if err == nil {
				t.Fatal("a defective submission was accepted")
			}
			for _, want := range sample.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("rejection omits %q: %v", want, err)
				}
			}
		})
	}
}

func TestRevisionRejectionNamesTheCasesLeftOut(t *testing.T) {
	input := numberedDesignInput(qa.ReviewBlackbox, 15)
	input.Validation.AffectedCases = []string{"case-3", "case-9", "case-12"}
	err := submissionError(input, []byte(`{"cases":[{"case":9,"oracle":"report the reason"},{"case":4,"oracle":"report the reason"}]}`), nil, nil)
	if err == nil {
		t.Fatal("a revision left out affected cases")
	}
	for _, want := range []string{"缺少受影响的用例 3、12", "cases 第 2 项（原编号 4）：本次只能修改用例 3、9、12"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("rejection omits %q: %v", want, err)
		}
	}
}

// dutySubmission is one duty with a submission that completes it.
type dutySubmission struct {
	name  string
	input workflow.WorkerInput
	raw   string
}

func dutySubmissions(t *testing.T) []dutySubmission {
	t.Helper()
	issued := func(handler string, validation *workflow.ValidationInput) workflow.WorkerInput {
		input := semanticInput()
		input.Handler = handler
		if validation != nil {
			input.Validation = validation
		}
		return input
	}
	reviewing := func(handler string, action review.Action) workflow.WorkerInput {
		input := issued(handler, nil)
		input.Validation, input.Review = nil, &workflow.WorkerReviewInput{Action: action}
		return input
	}
	revision := numberedDesignInput(qa.ReviewBlackbox, 15)
	revision.Validation.AffectedCases = []string{"case-9"}
	caseReview := numberedReviewInput()
	points := []requirement.Point{{ID: "AC-001", Requirement: "Input", Text: "Reject bad input", Oracle: "error"}}
	gate := issued(definition.HandlerGate, nil)
	gate.RequirementPoints = points
	development := issued(definition.HandlerDevelopmentBatch, &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: developmentplan.DevelopmentBatch{ID: "unit", RequirementPoints: []string{"AC-001"}, DoD: []developmentplan.DevelopmentCriterion{{ID: "done", Description: "Input rejected"}}}}})
	development.RequirementPoints = points
	planned := reviewing(definition.HandlerReadinessPlan, review.StartReadiness)
	planned.RequirementPoints = points
	comparison := issued(definition.HandlerQAExecution, nil)
	findingComparison(&comparison)
	comparison.Validation.Execution = &qa.ExecutionBinding{}
	comparison.Validation.PendingCases = []string{"new"}
	preparation := issued(definition.HandlerQAExecution, nil)
	preparation.Validation.CommandCases = []string{"new"}
	const finding = `{"title":"Bad input accepted","severity":"P1","message":"exit 0 on bad input","actualError":"Bad input is accepted.","deferralImpact":"Users get wrong results.","suggestedChange":"Reject the input."`
	return []dutySubmission{
		{"blackbox design", numberedDesignInput(qa.ReviewBlackbox, 0), `{"cases":[{"scenario":"FAILURE","oracle":"reject","publicEntry":"tool","preconditions":"none","steps":"run tool","operations":[{"kind":"ARGV","argv":["tool","bad"]}]}],"coverage":[[1],[1]]}`},
		{"whitebox design", numberedDesignInput(qa.ReviewWhitebox, 0), `{"cases":[{"scenario":"FAILURE","oracle":"reject","operations":[{"kind":"ARGV","argv":["go","test","."]}]}],"coverage":[[1],[1]]}`},
		{"case revision", revision, `{"cases":[{"case":9,"oracle":"report the reason","operations":[{"reuse":1,"argv":[{"reuse":1},"bad"]}]}]}`},
		{"case review", caseReview, string(numberedReviewBody(`{"entry":9,"status":"PASS","reason":"needed"},{"entry":10,"status":"PASS","reason":"needed"}`))},
		{"command preparation", preparation, `{"commands":[{"case":1,"operations":[{"kind":"SHELL","command":"tool bad"}]}]}`},
		{"result comparison", comparison, `{"records":[{"case":1,"result":"EXECUTED_FAIL","comparison":"accepted the bad input"}]}`},
		{"product review", reviewing(definition.HandlerReviewWorker, review.ProductReview), `{"findings":[` + finding + `}]}`},
		{"technical review", planned, `{"findings":[` + finding + `,"category":"acceptance-entry"}],"granularityReview":{"reason":"one unit","verificationTier":"FINAL","batches":[{` + relayProposalBatch + `,"requirements":[1]}]}}`},
		{"quality gate", gate, `{"findings":[` + finding + `}],"requirements":[{"status":"FAIL","evidence":"exit 0","findings":[1]}]}`},
		{"development", development, `{"summary":"Rejected bad input","completion":{"dod":["exit 1"],"handoff":"ready","requirements":["exit 1"]}}`},
		{"repair", issued(definition.HandlerRepair, &workflow.ValidationInput{Repair: &workflow.RepairInput{RequiredPoints: points}}), `{"summary":"Rejected bad input","requirements":["exit 1"]}`},
	}
}

func submittedNames(value any, names map[string]bool) {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			submittedNames(item, names)
		}
	case map[string]any:
		for name, item := range value {
			names[name] = true
			submittedNames(item, names)
		}
	}
}

// A worker whose first prompt was compacted away knows the format only from
// the rejection of its submission.
func TestRejectionOfAnEmptySubmissionTeachesItsCompletion(t *testing.T) {
	for _, duty := range dutySubmissions(t) {
		t.Run(duty.name, func(t *testing.T) {
			rejected := submissionError(duty.input, []byte(`{}`), []string{}, nil)
			if rejected == nil {
				t.Fatal("an empty submission was accepted")
			}
			text := rejected.Error()
			if length := utf8.RuneCountInString(text); length > RejectionLimit || strings.Contains(text, "没有列出") {
				t.Fatalf("the rejection has %d characters or leaves out defects: %s", length, text)
			}
			if !strings.Contains(text, "\n可用字段：") {
				t.Fatal("the rejection does not list the usable fields", text)
			}
			var completed any
			if err := json.Unmarshal([]byte(duty.raw), &completed); err != nil {
				t.Fatal(err)
			}
			names := map[string]bool{}
			submittedNames(completed, names)
			for name := range names {
				if !strings.Contains(text, name) {
					t.Errorf("the rejection does not name %q: %s", name, text)
				}
			}
			if err := submissionError(duty.input, []byte(duty.raw), []string{}, nil); err != nil {
				t.Fatal("the completed submission was not accepted", err)
			}
		})
	}
}

func TestRejectionBoundsItsLengthAndCountsTheRest(t *testing.T) {
	entries := make([]string, 400)
	for index := range entries {
		entries[index] = `{"case":1,"unknownField":"value"}`
	}
	err := submissionError(numberedDesignInput(qa.ReviewBlackbox, 3), []byte(`{"cases":[`+strings.Join(entries, ",")+`],"coverage":[null,null]}`), nil, nil)
	if err == nil {
		t.Fatal("unknown fields were accepted")
	}
	shown := strings.Count(err.Error(), "这里没有这个字段")
	if length := utf8.RuneCountInString(err.Error()); length > RejectionLimit || !strings.Contains(err.Error(), fmt.Sprintf("另有 %d 处", len(entries)-shown)) || !strings.Contains(err.Error(), "可用字段 cases 每项：") {
		t.Fatalf("the rejection has %d characters or lost its count or usable fields: %s", length, err)
	}
}

func TestDesignContextNamesEachFieldAsItIsSubmitted(t *testing.T) {
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		input := numberedDesignInput(kind, 2)
		_, sections := contextBytes(t, input)
		for section, published := range map[string]map[string]any{"cases": itemFields(publishedFields(t, input)["cases"]), "sharedSteps": itemFields(publishedFields(t, input)["sharedSteps"])} {
			for name := range sections[section][0].(map[string]any) {
				if published[name] == nil {
					t.Fatalf("%s %s shows %q under a name that a submission cannot use", kind, section, name)
				}
			}
		}
	}
}
