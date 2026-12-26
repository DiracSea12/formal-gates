package harness

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type caseReviewRows map[string][]map[string]any

// caseReviewer submits a case review through the tools of its host.
type caseReviewer struct {
	directory string
	input     workflow.WorkerInput
	services  ExecutionServices
	source    string
}

func newCaseReviewer(t *testing.T, directory string, input workflow.WorkerInput) *caseReviewer {
	t.Helper()
	r := &caseReviewer{input: input}
	r.input.Provider = host.Codex
	r.directory = nativeSchemaToolFixture(t, directory, host.Codex, r.input)
	r.enter(t, "review-turn")
	return r
}

func (r *caseReviewer) enter(t *testing.T, turn string) {
	r.services = semanticAdmissionHost(t, turn)
	r.services.Observed = func(_ context.Context, _ string, paths ...string) error {
		r.source = paths[0]
		return nil
	}
}

func (r *caseReviewer) submit(t *testing.T, body any) error {
	t.Helper()
	_, err := InvokeHostWorkerTool(r.directory, "submit", creationChild, mustJSON(t, body), r.services)
	return err
}

func (r *caseReviewer) refused(t *testing.T, body any, defects ...string) string {
	t.Helper()
	err := r.submit(t, body)
	if err == nil || !strings.HasSuffix(err.Error(), worker.KeptReviewNotice) {
		t.Fatal("an incomplete review was not refused with its correction rule", err)
	}
	for _, defect := range defects {
		if !strings.Contains(err.Error(), defect) {
			t.Fatalf("the refusal does not state %q: %v", defect, err)
		}
	}
	if _, err := submittedToolFacts(r.directory, "", r.services); err != ErrSemanticSubmissionMissing {
		t.Fatal("a refused review became a result", err)
	}
	return err.Error()
}

// accepted submits the last correction and reads the result back from its
// evidence, which must equal the one that the whole review gives.
func (r *caseReviewer) accepted(t *testing.T, body any, whole caseReviewRows) *workflow.ValidationResult {
	t.Helper()
	if err := r.submit(t, body); err != nil {
		t.Fatal("the completed review was refused", err)
	}
	captured, err := readJSONFile(r.source)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := NativeWorkerResultEvidence(host.Codex, r.directory, jsondoc.Object(captured), r.services)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := worker.DecodeSubmission(r.input, evidence.Answer, nil, evidence.LocationFacts)
	if err != nil {
		t.Fatal("the recovered result is not the one that was checked", err)
	}
	want, err := worker.DecodeSubmission(r.input, mustJSON(t, whole), nil, evidence.LocationFacts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recovered.Validation, want.Validation) {
		t.Fatalf("the review differs from its whole submission:\n%s\n%s", mustJSON(t, recovered.Validation), mustJSON(t, want.Validation))
	}
	return recovered.Validation
}

func wholeCaseReview() (workflow.WorkerInput, caseReviewRows) {
	input := nativeSchemaRoleInputs()[definition.HandlerQAReview]
	input.Validation.Manifest.Cases[0].Oracle = "Exit code is 1"
	input.Validation.Manifest.Points[0].ObservableBehavior = "Report the missing field"
	return input, caseReviewRows{
		"sourceDecisions":     {{"entry": 1, "status": "PASS", "reason": "The case covers the source"}},
		"pointDecisions":      {{"entry": 1, "status": "PASS", "reason": "The case covers the behavior"}},
		"caseDecisions":       {{"entry": 1, "status": "FAIL", "reason": "Only the exit code is checked", "basis": "Report the missing field", "evidence": "Case 1 accepts exit 1 with empty stderr", "deferralImpact": "A crash could pass", "suggestedChange": "Check stderr"}},
		"sharedStepDecisions": {{"entry": 1, "status": "PASS", "reason": "The case needs the fixture"}},
	}
}

// edited returns the review with one decision changed.
func (review caseReviewRows) edited(list string, change map[string]any) caseReviewRows {
	result := maps.Clone(review)
	row := maps.Clone(review[list][0])
	maps.Copy(row, change)
	result[list] = append([]map[string]any{row}, review[list][1:]...)
	return result
}

func (review caseReviewRows) only(lists ...string) caseReviewRows {
	result := caseReviewRows{}
	for _, list := range lists {
		result[list] = review[list]
	}
	return result
}

func TestRefusedCaseReviewNeedsOnlyItsCorrections(t *testing.T) {
	input, whole := wholeCaseReview()
	r := newCaseReviewer(t, "", input)
	r.refused(t, whole.edited("caseDecisions", map[string]any{"evidence": ""}), "caseDecisions 第 1 项（原编号 1）：evidence ")
	r.accepted(t, whole.only("caseDecisions"), whole)
	if err := r.submit(t, whole.only("caseDecisions")); err != nil {
		t.Fatal("an exact repetition of the accepted submission was refused", err)
	}
}

func TestRecordedCaseReviewIsAcceptedAfterItsOneCorrection(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "engine", "worker", "testdata", "case_review_quoting_own_oracle.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Input      workflow.WorkerInput `json:"input"`
		Submission caseReviewRows       `json:"submission"`
	}
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	r := newCaseReviewer(t, "", recorded.Input)
	refusal := r.refused(t, recorded.Submission, "caseDecisions 第 1 项（原编号 17）：basis")
	if strings.Contains(refusal, "sourceDecisions") || strings.Contains(refusal, "pointDecisions") {
		t.Fatal("the refusal names decisions without a defect", refusal)
	}
	corrected := recorded.Submission.edited("caseDecisions", map[string]any{"basis": "按 UTF-8 读取文件"})
	r.accepted(t, corrected.only("caseDecisions"), corrected)
}

func TestMissingCaseDecisionIsAddedAlone(t *testing.T) {
	input, whole := wholeCaseReview()
	r := newCaseReviewer(t, "", input)
	partial := maps.Clone(whole)
	partial["pointDecisions"] = []map[string]any{}
	r.refused(t, partial, "pointDecisions：还缺编号 1 的判断。")
	r.accepted(t, whole.only("pointDecisions"), whole)
}

func TestLaterCaseDecisionReplacesTheEarlierOne(t *testing.T) {
	input, whole := wholeCaseReview()
	r := newCaseReviewer(t, "", input)
	r.refused(t, whole.edited("caseDecisions", map[string]any{"evidence": ""}))
	rejected := map[string]any{"status": "FAIL", "basis": "Report the missing field", "evidence": "No case omits the field", "deferralImpact": "A silent failure could ship", "suggestedChange": "Add a case without the field"}
	changed := whole.edited("pointDecisions", rejected)
	incomplete := changed.edited("pointDecisions", map[string]any{"basis": "Report every field"})
	refusal := r.refused(t, incomplete.only("caseDecisions", "pointDecisions"), "pointDecisions 第 1 项（原编号 1）：basis")
	if strings.Contains(refusal, "caseDecisions") {
		t.Fatal("a corrected decision was refused again", refusal)
	}
	// The defective replacement stands until it is replaced itself.
	r.refused(t, caseReviewRows{}, "pointDecisions 第 1 项（原编号 1）：basis")
	r.accepted(t, changed.only("pointDecisions"), changed)
}

func TestCaseReviewContinuesInItsExecutionOnly(t *testing.T) {
	input, whole := wholeCaseReview()
	first := newCaseReviewer(t, "", input)
	first.refused(t, whole.edited("caseDecisions", map[string]any{"evidence": ""}))
	replacement := newCaseReviewer(t, filepath.Join(filepath.Dir(first.directory), "replacement"), input)
	replacement.refused(t, whole.only("caseDecisions"), "sourceDecisions：缺少。", "pointDecisions：缺少。", "sharedStepDecisions：缺少。")

	first.enter(t, "resumed-turn")
	if err := first.submit(t, map[string]any{"interruptionReason": "The material is unclear"}); err == nil {
		t.Fatal("an unexplained interruption ended the review")
	}
	first.accepted(t, whole.only("caseDecisions"), whole)
	replacement.accepted(t, whole.only("sourceDecisions", "pointDecisions", "sharedStepDecisions"), whole)
}

// The commands of a case are asked for in every correction until they ran,
// whichever submission gave the decision.
func TestCorrectedCaseReviewStillNeedsItsTrial(t *testing.T) {
	input, whole := wholeCaseReview()
	item := &input.Validation.Manifest.Cases[0]
	item.Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"check-input", "missing"}}}
	whole = whole.edited("caseDecisions", map[string]any{"status": "PASS", "reason": "The diagnostic is compared", "basis": "", "evidence": "", "deferralImpact": "", "suggestedChange": ""})
	r := newCaseReviewer(t, "", input)
	untried := "caseDecisions 第 1 项（原编号 1）：这条用例附了命令，先用 trial 试跑，再判通过"
	r.refused(t, whole.only("sourceDecisions", "caseDecisions", "sharedStepDecisions"), "pointDecisions：缺少。")
	r.refused(t, whole.only("pointDecisions"), untried)

	tools, err := newNativeWorkspaceTools(r.directory, r.services)
	if err != nil {
		t.Fatal(err)
	}
	trial := worker.Trial{Case: item.CaseID, Operations: []worker.TrialOperation{{JobResult: worker.JobResult{ExitCode: 1, Stderr: "missing field"}}}}
	if _, err := tools.publish(nativeToolFact{Kind: worker.TrialFact, Content: mustJSON(t, trial)}); err != nil {
		t.Fatal(err)
	}
	r.accepted(t, caseReviewRows{}, whole)
}
