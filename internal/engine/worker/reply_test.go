package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func replyFields(t *testing.T, reply string) map[string]any {
	t.Helper()
	var submitted map[string]any
	if err := json.Unmarshal([]byte(reply), &submitted); err != nil {
		t.Fatal(err)
	}
	return submitted
}

// requireReplyDefects requires one answer to name every given defect, or to
// accept the reply when there is none.
func requireReplyDefects(t *testing.T, err error, defects ...string) {
	t.Helper()
	if len(defects) == 0 {
		if err != nil {
			t.Fatal("a complete reply was refused", err)
		}
		return
	}
	if err == nil {
		t.Fatal("a defective reply was accepted")
	}
	listed, _, _ := strings.Cut(err.Error(), "\n填写要求")
	for _, defect := range defects {
		if !strings.Contains(listed, "\n"+defect) {
			t.Errorf("the answer omits %q: %v", defect, err)
		}
	}
	if got := strings.Count(listed, "\n"); got != len(defects) {
		t.Errorf("the answer lists %d defects, want %d: %v", got, len(defects), err)
	}
}

// Each judgment states what its decision needs: a new or deferred problem its
// root cause, a gate finding that holds its severity, the others neither.
func TestJudgmentReplyNamesTheFieldsOfItsDecisions(t *testing.T) {
	t.Parallel()
	gate := workflow.ObservationFinding{}
	gate.Finding.Raw = &review.Finding{Severity: "P1"}
	failedCase := workflow.ObservationFinding{}
	failedCase.Finding.ExecutionFailure = &workflow.ExecutionFailure{Cases: []string{"case-1"}, Place: "case-1"}
	failedCheck := workflow.ObservationFinding{}
	failedCheck.Finding.ExecutionFailure = &workflow.ExecutionFailure{Cases: []string{"go test"}}
	input := &workflow.AdjudicationInput{
		Findings:   []workflow.ObservationFinding{gate, failedCheck, failedCase},
		CheckCases: []qa.AcceptanceCase{{CaseID: "case-2"}},
	}
	const deferredCheck = `{"decision":"DEFERRED","rootCause":"r","reason":"checked"}`
	const newCase = `{"decision":"NEW","rootCause":"r","reason":"checked"}`
	for _, sample := range []struct {
		name, findings string
		defects        []string
	}{
		{"complete", `{"decision":"NEW","rootCause":"r","severity":"P2","reason":"checked"},` + deferredCheck + `,` + newCase, nil},
		{"dismissed without severity", `{"decision":"DISMISSED","reason":"checked"},{"decision":"DISMISSED","case":1,"reason":"checked"},{"decision":"DISMISSED","reason":"checked"}`, nil},
		{"repeated without a root cause", `{"decision":"SAME_AS","sameAs":3,"severity":"P1","reason":"checked"},{"decision":"SAME_AS","sameAs":3,"reason":"checked"},` + newCase, nil},
		{"only decision and reason", `{"decision":"DISMISSED","reason":"checked"},{"decision":"NEW","reason":"checked"},` + newCase, []string{"findings 第 2 项.rootCause：缺少。"}},
		{"defects of several judgments", `{"decision":"DEFERRED","reason":" "},{"decision":"DISMISSED","reason":"checked"},{"decision":"SAME_AS","severity":"P1","reason":"checked"}`, []string{
			"findings 第 1 项.rootCause：缺少。", "findings 第 1 项.severity：缺少。", "findings 第 1 项.reason：不能为空。",
			"findings 第 2 项.case：缺少。", "findings 第 3 项.sameAs：缺少。", "findings 第 3 项.severity：这里没有这个字段，请删除。"}},
		{"fields of another decision", `{"decision":"DISMISSED","severity":"P2","reason":"checked"},` + deferredCheck + `,{"decision":"NEW","rootCause":"r","reason":"checked","consequence":"c"}`, []string{
			"findings 第 1 项.severity：这里没有这个字段，请删除。", "findings 第 3 项.consequence：这里没有这个字段，请删除。"}},
		{"unknown decision", `{"decision":"FIXED","rootCause":"r","reason":"checked"},` + deferredCheck + `,` + newCase, []string{`findings 第 1 项.decision：不能填 "FIXED"。`}},
		{"missing judgment", newCase, []string{"findings：须有 3 项，收到 1 项。"}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			t.Parallel()
			requireReplyDefects(t, CheckJudgments(input, replyFields(t, `{"item":"run/JUDGE/digest","findings":[`+sample.findings+`]}`)), sample.defects...)
		})
	}
}

func TestPlaceJudgmentReplyOffersThePlaceDecisions(t *testing.T) {
	t.Parallel()
	input := &workflow.AdjudicationInput{Work: []workflow.WorkDispute{{Decisions: []string{workflow.FindingNew}}, {Decisions: []string{workflow.FindingNew, workflow.FindingDeferred}}}}
	requireReplyDefects(t, CheckJudgments(input, replyFields(t, `{"item":"i","findings":[{"decision":"NEW","reason":"r"},{"decision":"DEFERRED","reason":"r"}]}`)))
	requireReplyDefects(t, CheckJudgments(input, replyFields(t, `{"item":"i","findings":[{"decision":"DEFERRED","reason":"r"},{"decision":"NEW"}]}`)),
		`findings 第 1 项.decision：不能填 "DEFERRED"。`, "findings 第 2 项.reason：缺少。")
}

func TestVerificationReplyListsEveryDefect(t *testing.T) {
	t.Parallel()
	checks := `["1","2","3","4","5","6","7","8"]`
	for _, sample := range []struct {
		name, reply string
		defects     []string
	}{
		{"complete", `{"item":"i","verification":` + checks + `,"findings":[{"valid":true,"reason":"r"},{"valid":true,"reason":"r","severity":"P2","severityRationale":"s"}]}`, nil},
		{"invalid report", `{"item":"i","invalidReason":"another candidate was reviewed"}`, nil},
		{"several defects", `{"item":"i","verification":["1","2"," "],"findings":[{"reason":"r"},{"valid":true,"severity":"P2"}]}`, []string{
			"verification：须有 8 项，收到 3 项。", "findings 第 1 项.valid：缺少。", "findings 第 2 项.reason：缺少。", "findings 第 2 项.severityRationale：缺少。"}},
		{"invalid report with judgments", `{"item":"i","invalidReason":"another candidate was reviewed","verification":` + checks + `}`, []string{"verification：这里没有这个字段，请删除。"}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			t.Parallel()
			requireReplyDefects(t, CheckVerification(2, replyFields(t, sample.reply)), sample.defects...)
		})
	}
	requireReplyDefects(t, CheckVerification(0, replyFields(t, `{"item":"i","verification":`+checks+`}`)))
}

func TestRevisionReplyListsEveryDefect(t *testing.T) {
	t.Parallel()
	for _, sample := range []struct {
		name, findings string
		defects        []string
	}{
		{"complete", `{"change":"c"},{"change":"c","meaningChanged":false},{"planChanged":false}`, nil},
		{"changed meaning and plan", `{"change":"c"},{"change":"c","meaningChanged":true,"meaning":"m","points":["AC-001"]},{"planChanged":true,"change":"c"}`, nil},
		{"several defects", `{"change":" "},{"change":"c","meaningChanged":true,"points":[]},{"planChanged":true}`, []string{
			"findings 第 1 项.change：不能为空。", "findings 第 2 项.meaning：缺少。", "findings 第 2 项.points：不能为空。", "findings 第 3 项.change：缺少。"}},
		{"unstated meaning and plan", `{"change":"c"},{"change":"c"},{}`, []string{"findings 第 2 项.meaningChanged：缺少。", "findings 第 3 项.planChanged：缺少。"}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			t.Parallel()
			requireReplyDefects(t, CheckRevision([]bool{true, false}, true, replyFields(t, `{"item":"i","findings":[`+sample.findings+`]}`)), sample.defects...)
		})
	}
}
