package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

type recordedReview struct {
	Input      workflow.WorkerInput `json:"input"`
	Submission map[string][]map[string]any
}

// readRecordedReview returns a case review as a reviewer submitted it, with the
// material it was issued.
func readRecordedReview(t *testing.T, name string) recordedReview {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded recordedReview
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	return recorded
}

func (r recordedReview) row(field string, entry int) map[string]any {
	for _, row := range r.Submission[field] {
		if row["entry"] == float64(entry) {
			return row
		}
	}
	return nil
}

// settle checks the submission of a reviewer that tried every case and decodes
// the same body again from the stored material, which must agree.
func (r recordedReview) settle(t *testing.T) (*qa.ReviewResult, error) {
	t.Helper()
	raw, err := json.Marshal(r.Submission)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(r.Input)
	if err != nil {
		t.Fatal(err)
	}
	var reopened workflow.WorkerInput
	if err := json.Unmarshal(stored, &reopened); err != nil {
		t.Fatal(err)
	}
	digest := definition.Digest(raw)
	var trials []LocationFact
	for _, item := range r.Input.Validation.Manifest.Cases {
		trials = append(trials, trialOf(t, item.CaseID, 0))
	}
	submitted, submitErr := DecodeSubmission(r.Input, raw, nil, trials)
	recovered, recoverErr := DecodeResultWithFacts(reopened, workflow.EventID(digest), raw, digest, nil, trials)
	if submitErr != nil || recoverErr != nil {
		if submitErr == nil || recoverErr == nil || submitErr.Error() != recoverErr.Error() {
			t.Fatalf("the submission and its recovery disagree: %v / %v", submitErr, recoverErr)
		}
		return nil, submitErr
	}
	if !reflect.DeepEqual(submitted, recovered.Result) {
		t.Fatal("the submission and its recovery hold different results")
	}
	return submitted.Validation.Review, nil
}

func decisionFor(decisions []qa.ReviewDecision, id string) qa.ReviewDecision {
	for _, decision := range decisions {
		if decision.ID == id {
			return decision
		}
	}
	return qa.ReviewDecision{}
}

func TestRecordedReviewKeepsConclusionsWithoutTheirUnusedExplanations(t *testing.T) {
	recorded := readRecordedReview(t, "case_review_overfilled")
	unused := recorded.row("pointDecisions", 7)
	unused["evidence"] = "The output on return shows a missing result"
	review, err := recorded.settle(t)
	if err != nil {
		t.Fatal("explanations a conclusion does not use held the review", err)
	}
	point := decisionFor(review.PointDecisions, "AC-010")
	if point.Status != qa.StatusPass || point.Reason != unused["reason"] {
		t.Fatalf("the conclusion took an explanation it does not use: %+v", point)
	}
	if review.Verdict() != qa.StatusFail || decisionFor(review.CaseDecisions, "case-14").Status != qa.StatusFail || decisionFor(review.CaseDecisions, "case-12").Status != qa.StatusPass {
		t.Fatal("the submitted conclusions changed", review.CaseDecisions)
	}
}

func TestRecordedReviewPutsReorderedConclusionsAtTheirNumbers(t *testing.T) {
	recorded := readRecordedReview(t, "case_review_reordered")
	failure := recorded.row("sourceDecisions", 1)
	review, err := recorded.settle(t)
	if err != nil {
		t.Fatal("conclusions out of order were refused", err)
	}
	first, third := decisionFor(review.SourceDecisions, "REQ-001"), decisionFor(review.SourceDecisions, "REQ-003")
	if first.Status != qa.StatusFail || first.Reason != failure["reason"] || third.Status != qa.StatusPass || third.Reason != recorded.row("sourceDecisions", 3)["reason"] {
		t.Fatalf("conclusions were recorded in the submitted order: %+v / %+v", first, third)
	}
	excerpt, _ := strings.CutPrefix(failure["basis"].(string), "REQ-001 要求：")
	if first.Basis != "“"+excerpt+"”\n"+failure["evidence"].(string) || !strings.Contains(recorded.Input.RequirementDocument.Requirements[0].Requirement, excerpt) {
		t.Fatal("the evidence holds something other than the original text", first.Basis)
	}

	failure["status"] = qa.StatusPass
	if _, err := recorded.settle(t); err == nil || !strings.Contains(err.Error(), "sourceDecisions 第 2 项（原编号 1）") || !strings.Contains(err.Error(), "两者矛盾") {
		t.Fatal("a PASS that argues for a failure was accepted", err)
	}
}

func TestRecordedReviewRefusesARequirementTheMaterialDoesNotState(t *testing.T) {
	recorded := readRecordedReview(t, "case_review_quoting_own_oracle")
	row := recorded.row("caseDecisions", 17)
	original := recorded.Input.RequirementDocument.Requirements[0].Requirement
	for name, basis := range map[string]string{
		"own oracle": row["basis"].(string),
		"invented":   "每行输出前必须带上行号",
		"spliced":    "按 UTF-8 读取文件……顺序与原文件一致",
		"origin":     "REQ-001 要求：",
	} {
		row["basis"] = basis
		if _, err := recorded.settle(t); err == nil || !strings.Contains(err.Error(), "caseDecisions 第 1 项（原编号 17）") || !strings.Contains(err.Error(), "basis") {
			t.Fatal("a quote the requirements do not contain was accepted", name, err)
		}
	}
	excerpt := "按 UTF-8 读取文件"
	for _, basis := range []string{original, excerpt, "REQ-001 要求：“" + excerpt + "”"} {
		row["basis"] = basis
		review, err := recorded.settle(t)
		if err != nil {
			t.Fatal("a quote of the source requirement was refused", basis, err)
		}
		want := excerpt
		if basis == original {
			want = original
		}
		if got := decisionFor(review.CaseDecisions, "case-17").Basis; got != "“"+want+"”\n"+row["evidence"].(string) {
			t.Fatal("the evidence does not hold the original text", got)
		}
	}
}

func TestFailureQuotesOriginalsThatContainTheirOwnPunctuation(t *testing.T) {
	const original = `参数错误时输出“usage: labels <输入文件>”：标准输出为空，退出码为 2。标签写成 "A:B"`
	for basis, want := range map[string]string{
		original:             original,
		"“" + original + "”": original,
		"AC-007：" + original: original,
		"参数错误时输出“usage: labels <输入文件>”：标准输出为空": "参数错误时输出“usage: labels <输入文件>”：标准输出为空",
		"AC-007 oracle：“usage: labels <输入文件>”": "“usage: labels <输入文件>”",
		"usage: labels": "usage: labels",
	} {
		input := semanticInput()
		input.Validation.Manifest.Points[0].Oracle = original
		if got := quotedOriginal(basisOriginals(input, qa.ReviewPoint, 0), basis); got != want {
			t.Errorf("%s was recorded as %q, want %q", basis, got, want)
		}
	}
}

// The numbers a reviewer reads beside each item are the ones it submits.
func TestPublishedNumbersIdentifyTheirDecisions(t *testing.T) {
	published := regexp.MustCompile(`(?m)^## (sources|coverage|sharedSteps|cases) (\d+)\n`)
	fields := map[string]string{"sources": "sourceDecisions", "coverage": "pointDecisions", "cases": "caseDecisions", "sharedSteps": "sharedStepDecisions"}
	manifest := func(kind qa.ReviewKind) qa.AcceptanceManifest {
		name := strings.ToLower(string(kind))
		m := qa.AcceptanceManifest{Binding: semanticInput().Validation.Manifest.Binding, Sources: []string{name + " source A", name + " source B", name + " source C"}}
		m.Binding.ReviewKind = kind
		for _, letter := range []string{"A", "B", "C"} {
			m.Points = append(m.Points, qa.AcceptancePoint{PointID: name + " point " + letter, ObservableBehavior: name + " point " + letter, Oracle: "observed " + letter})
			m.Cases = append(m.Cases, qa.AcceptanceCase{CaseID: name + " case " + letter, Oracle: name + " case " + letter, PublicEntry: "run", Steps: "run it", TestRef: "suite_test.go::Test" + letter})
			m.SharedSteps = append(m.SharedSteps, qa.SharedStep{ID: name + " step " + letter, Procedure: name + " step " + letter})
		}
		return m
	}
	blackbox, whitebox := manifest(qa.ReviewBlackbox), manifest(qa.ReviewWhitebox)
	for _, issued := range []qa.AcceptanceManifest{blackbox, whitebox} {
		t.Run(string(issued.Binding.ReviewKind), func(t *testing.T) {
			input := semanticInput()
			input.Handler = definition.HandlerQAReview
			input.Validation.Manifest = issued
			input.Validation.Contract = &qa.CoverageContract{Manifests: []qa.AcceptanceManifest{blackbox, whitebox}}
			input.Validation.SourcePoints = nil
			for _, m := range input.Validation.Contract.Manifests {
				for i, point := range m.Points {
					input.Validation.SourcePoints = append(input.Validation.SourcePoints, workflow.SourcePoint{SourceID: m.Sources[i], PointID: point.PointID})
				}
			}
			input.Validation.CarriedReview = &qa.ReviewResult{}
			for position, group := range qa.ReviewGroups() {
				carryDecision(input, group, issued.ReviewIDs(group)[position%2], "carried")
			}
			_, sections := contextBytes(t, input)
			text, _, err := RequiredContext(sections)
			if err != nil {
				t.Fatal(err)
			}
			submission := map[string][]map[string]any{}
			marks := published.FindAllStringSubmatchIndex(text, -1)
			for i := len(marks) - 1; i >= 0; i-- {
				mark, end := marks[i], len(text)
				if i+1 < len(marks) {
					end = marks[i+1][0]
				}
				body := text[mark[1]:end]
				if strings.Contains(body, "沿用上次结论") {
					continue
				}
				number, _ := strconv.Atoi(text[mark[4]:mark[5]])
				field := fields[text[mark[2]:mark[3]]]
				submission[field] = append(submission[field], map[string]any{"entry": number, "status": "PASS", "reason": body})
			}
			review, err := recordedReview{Input: input, Submission: submission}.settle(t)
			if err != nil {
				t.Fatal("the published numbers were refused", err)
			}
			for _, group := range qa.ReviewGroups() {
				decisions := *review.Decisions(group)
				if len(decisions) != 3 {
					t.Fatal("a decision is missing", group, decisions)
				}
				for _, decision := range decisions {
					if decision.Inherited != (decision.Reason == "carried") || !decision.Inherited && !strings.Contains(decision.Reason, `"`+decision.ID+`"`) {
						t.Fatalf("a decision was recorded for another item: %+v", decision)
					}
				}
			}
		})
	}
}
