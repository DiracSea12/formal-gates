package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

// A reply that puts findings before the user says each of them once.
func TestWorkflowReplyShowsEachReviewFindingOnce(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	candidate := &run.Review.Actions[1].Candidates[0]
	second := candidate.Findings[0]
	second.ID, second.Digest = "second-finding", "admitted-second"
	second.Evidence.Title, second.Evidence.ActualError = "第二条", "Second distinct concern"
	candidate.Findings = append(candidate.Findings, second)
	for _, finding := range candidate.Findings {
		run.PendingAsks = append(run.PendingAsks, app.PendingAskFace{RequestID: "ask-" + finding.ID, Control: workflow.ControlReviewFindingDecision, Options: []workflow.AskOption{{ID: workflow.AskOptionID("confirm:" + finding.ID), Label: "采纳"}, {ID: workflow.AskOptionID("dismiss:" + finding.ID), Label: "不采纳"}}})
	}
	text := workflowConsumptionText(workflowConsumption{Run: run, Boundary: workflowHostFeedback, Feedback: workflowReviewConversationText(run)})
	for index, finding := range candidate.Findings {
		if strings.Count(text, finding.Evidence.ActualError) != 1 {
			t.Fatal("the reply does not say the finding exactly once", index, text)
		}
	}
}

// Review verification names the project's own materials to check the report
// against, without their content, the program's files or versions.
func TestReviewVerificationNamesItsMaterials(t *testing.T) {
	content := strings.Repeat("complete frozen requirement prose ", 1000)
	result := workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: "review-action", Review: &workflow.ReviewResultEvidence{Action: review.ProductReview, Findings: []review.Finding{}}}}
	input := workflow.WorkerInput{
		RequirementDocument: requirement.FrozenRequirementProjection{Path: "docs/requirements.md", ContentDigest: "sha256:requirement", Content: content},
		Materials:           []workflow.IntakeMaterial{{Path: "docs/requirements.md", Content: content, Revision: "sha256:requirement"}, {Path: "docs/notes.md", Content: content, Revision: "sha256:notes"}},
		RequirementPoints:   []requirement.Point{{ID: "AC-001", Text: content}},
	}
	run := app.Run{RunID: "run", ReviewVerifications: []workflow.WorkerResult{result}, ReviewVerificationContexts: map[string]app.ReviewVerificationContext{
		"review-action": {Material: &workflow.WorkerMaterial{Path: "materials/review-action.json"}, Input: &input},
	}}
	message, text := workflowReviewWork(run, &result, nil)
	for _, internal := range []string{"complete frozen requirement prose", "materials/review-action.json", "sha256:", "review-action"} {
		if strings.Contains(message+text, internal) {
			t.Fatal("the verification repeats material content or internal data", internal, text)
		}
	}
	for _, reference := range []string{"docs/requirements.md", "docs/notes.md", "AC-001"} {
		if !strings.Contains(text, reference) {
			t.Fatal("the verification lost what to check the report against", reference, text)
		}
	}
}

// The proposed plan is verified against the plan its review received: the draft,
// or the plan already settled.
func TestReviewVerificationComparesThePlanWithTheOneReviewed(t *testing.T) {
	plan := func(deliverable string) *developmentplan.GranularityReview {
		return &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "command", Deliverable: deliverable}}}
	}
	for name, scenario := range map[string]struct {
		input           workflow.WorkerInput
		stated, omitted []string
	}{
		"same draft":    {workflow.WorkerInput{RouteDraft: plan("命令")}, []string{"提出的开发计划与需求文件里的草案相同"}, []string{"新增", "改动如下"}},
		"changed draft": {workflow.WorkerInput{RouteDraft: plan("旧命令")}, []string{"相对需求文件里的草案改动如下", "旧命令"}, []string{"新增"}},
		"settled plan":  {workflow.WorkerInput{ApprovedPlan: plan("旧命令")}, []string{"相对已确认的计划改动如下", "旧命令"}, []string{"新增"}},
		"no draft":      {workflow.WorkerInput{}, []string{"提出的开发计划：", "新增"}, []string{"草案"}},
	} {
		t.Run(name, func(t *testing.T) {
			result := workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: "review-action", Review: &workflow.ReviewResultEvidence{Action: review.StartReadiness, GranularityReview: plan("命令")}}}
			_, text := workflowReviewWork(app.Run{ReviewVerificationContexts: map[string]app.ReviewVerificationContext{"review-action": {Input: &scenario.input}}}, &result, nil)
			requireInstruction(t, text, scenario.stated, scenario.omitted)
		})
	}
}

func requireInstruction(t *testing.T, message string, stated, omitted []string) {
	t.Helper()
	for _, want := range stated {
		if !strings.Contains(message, want) {
			t.Errorf("the item does not state %q: %s", want, message)
		}
	}
	for _, other := range omitted {
		if strings.Contains(message, other) {
			t.Errorf("the item states %q, which does not apply: %s", other, message)
		}
	}
}

// A review is verified from the item alone: how to answer its findings, only
// when it has any, and where the levels are defined.
func TestReviewVerificationExplainsHowToAnswerItsFindings(t *testing.T) {
	result := workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Review: &workflow.ReviewResultEvidence{Action: review.ProductReview}}}
	instructions := []string{"valid 和 reason", "severityRationale", workflowSeverityDefinition}
	message, text := workflowReviewWork(app.Run{}, &result, nil)
	requireInstruction(t, message, nil, instructions)
	if !strings.Contains(text, "findings 填空列表") {
		t.Fatal("a report without findings does not say what to answer", text)
	}
	result.Review.Findings = []review.Finding{{Title: "没有提示", Severity: "P2"}}
	message, _ = workflowReviewWork(app.Run{}, &result, nil)
	requireInstruction(t, message, instructions, nil)
	path, section, _ := strings.Cut(strings.TrimSuffix(workflowSeverityDefinition, "”"), "“")
	definitions, err := os.ReadFile(filepath.Join("..", "..", path))
	if err != nil || !strings.Contains(string(definitions), "\n## "+section+"\n") {
		t.Fatal("the package does not define the levels where the items point", err)
	}
}

// The findings of a round are judged from the item alone. It explains each
// decision they can take and asks only for what applies to them.
func TestJudgeWorkExplainsTheDecisionsItsFindingsCanTake(t *testing.T) {
	gate := workflow.ObservationFinding{Candidate: 1, Finding: workflow.ValidationFinding{Raw: &review.Finding{Title: "没有提示", Severity: "P2"}}}
	failure := workflow.ObservationFinding{Candidate: 2, Finding: workflow.ValidationFinding{ExecutionFailure: &workflow.ExecutionFailure{Cases: []string{"invalid"}, Place: "case:invalid"}}}
	check := workflow.ObservationFinding{Candidate: 3, Finding: workflow.ValidationFinding{ExecutionFailure: &workflow.ExecutionFailure{Cases: []string{"go test ./..."}}}}
	same := []string{"SAME_AS", "根因相同", "加重则判 NEW", "sameAs"}
	reviewed := []string{"DISMISSED（门审发现）", "DEFERRED（门审发现）：成立但本次不修", "填 severity", "与原等级不同时在 reason 说明", workflowSeverityDefinition}
	failed := []string{"执行失败不填等级", "DISMISSED（用例执行失败）", "退回设计者", "原样交给设计者和用户"}
	whitebox := []string{"DISMISSED（完整检查失败）", "case 填下面列出的白盒用例编号", "只退回这一条"}
	before := check
	before.AtStart = &workflow.StartRun{Run: "退出码：1"}
	old := []string{"DEFERRED（完整检查失败）", "改动前就有", "对照两次输出"}
	sameGate := []string{"后者须判为 NEW 或 DEFERRED"}
	sameFailure := []string{"执行失败只能归并到判为 NEW 的候选"}
	sameOld := []string{"改动前就有的完整检查失败各自判 DEFERRED"}
	repaired := []string{"完整检查失败判 NEW，包括开发者自己写的测试出错"}
	for name, scenario := range map[string]struct {
		input           workflow.AdjudicationInput
		stated, omitted [][]string
	}{
		"one gate finding":  {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{gate}}, [][]string{reviewed}, [][]string{same, failed, whitebox, repaired}},
		"one QA failure":    {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{failure}}, [][]string{failed}, [][]string{same, reviewed, whitebox, repaired}},
		"complete check":    {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{check}}, [][]string{repaired}, [][]string{same, reviewed, whitebox, {"DISMISSED", "DEFERRED"}}},
		"failed before":     {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{before}}, [][]string{repaired, old}, [][]string{same, reviewed, whitebox}},
		"with whitebox":     {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{check}, CheckCases: []qa.AcceptanceCase{{CaseID: "normal", TestRef: "app_test.go::TestNormal"}}}, [][]string{whitebox}, [][]string{same, reviewed, repaired}},
		"existing problem":  {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{gate}, Problems: []workflow.ObservationProblem{{Candidate: 1}}}, [][]string{reviewed, same, sameGate}, [][]string{failed, sameFailure, sameOld}},
		"two failed before": {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{before, before}}, [][]string{same, sameFailure, sameOld}, [][]string{sameGate, reviewed}},
		"finding of either": {workflow.AdjudicationInput{Findings: []workflow.ObservationFinding{gate, failure}}, [][]string{reviewed, same, failed, sameGate, sameFailure}, [][]string{sameOld}},
	} {
		t.Run(name, func(t *testing.T) {
			message, text := workflowJudgeWork(app.Run{}, &scenario.input)
			requireInstruction(t, message, append(slices.Concat(scenario.stated...), "NEW：成立的新问题", "另填 rootCause"), slices.Concat(scenario.omitted...))
			if listed := strings.Contains(text, "1. app_test.go::TestNormal（normal）"); listed != (len(scenario.input.CheckCases) != 0) {
				t.Fatal("the whitebox cases are not listed exactly when one can be named", text)
			}
		})
	}
}

// Cases that one failed preparation ended are judged as one failure, so its
// record is shown once with the cases it covers.
func TestJudgeWorkShowsASharedPreparationFailureOnce(t *testing.T) {
	const output = "product is not ready"
	records := []qa.ExecutionRecord{{CaseID: "a", PointID: "AC-1"}, {CaseID: "b", PointID: "AC-1"}}
	run := app.Run{Validation: &workflow.Validation{}}
	input := workflow.AdjudicationInput{
		Findings: []workflow.ObservationFinding{{Candidate: 1, Run: output, FailedRecords: []int{1, 2}, Target: workflow.ValidationTarget{ResultAction: "run"}, Finding: workflow.ValidationFinding{ExecutionFailure: &workflow.ExecutionFailure{ResultAction: "run", Cases: []string{"a", "b"}, Place: qa.ReviewPlace(qa.ReviewSharedStep, "prepare")}}}},
		Reports:  map[string]qa.ExecutionReport{"run": {Records: records}},
	}
	_, text := workflowJudgeWork(run, &input)
	if strings.Count(text, output) != 1 || !strings.Contains(text, "用例 b（验收条件 AC-1）：，因同一项准备失败") {
		t.Fatal("the shared failure is not shown once with its cases", text)
	}
}

// A complete check that failed on the final candidate is no QA case: the judge
// and the user read the approved command.
func TestFailedCompleteCheckIsNamedByItsCommand(t *testing.T) {
	finding := workflow.ValidationFinding{ExecutionFailure: &workflow.ExecutionFailure{ResultAction: "run", Cases: []string{"go test ./..."}}}
	run := app.Run{Validation: &workflow.Validation{Findings: map[string]*workflow.ValidationFinding{"failure": &finding}}}
	input := workflow.AdjudicationInput{
		Findings: []workflow.ObservationFinding{{Candidate: 1, FailedRecords: []int{1}, Target: workflow.ValidationTarget{Task: workflow.TaskKey{Step: "check.execute"}, ResultAction: "run"}, Finding: finding}},
		Reports:  map[string]qa.ExecutionReport{"run": {Records: []qa.ExecutionRecord{{CaseID: "go test ./...", Observation: "退出码：1"}}}},
	}
	_, judged := workflowJudgeWork(run, &input)
	for _, text := range []string{judged, workflowValidationObligationText(run, "failure", 1)} {
		if !strings.Contains(text, "批准的检查 go test ./...") || strings.Contains(text, "用例") {
			t.Fatal("the failed check is not named by its command", text)
		}
	}
}

// The operator's conclusion that a finding does not hold reaches the user in
// chat; the finding still awaits the user's decision.
func TestWorkflowReviewShowsOperatorInvalidConclusion(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	finding := &run.Review.Actions[1].Candidates[0].Findings[0]
	finding.Verification = &workflow.ReviewFindingVerification{Valid: false, Reason: "审查者的检出视图不含被忽略的运行记录"}
	feedback, reports := workflowReviewDecisionText(run)
	if !strings.Contains(feedback, "核实结论：主代理核实认为这条意见不成立：审查者的检出视图不含被忽略的运行记录") || !reports[len(reports)-1].NeedsPresentation {
		t.Fatal("invalid conclusion was hidden or closed the finding", feedback)
	}
	finding.Verification.Valid = true
	feedback, _ = workflowReviewDecisionText(run)
	if strings.Contains(feedback, "核实结论") {
		t.Fatal("valid finding gained an invalid conclusion", feedback)
	}
}

// A PASS awaiting independent verification reads as a normal waiting state.
func TestWorkflowReviewPendingPassIsNotAProblem(t *testing.T) {
	run := app.Run{RunID: "run", Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "product-review", Unadmitted: []app.ReviewSourceFace{{Status: "PASS", Admission: "PENDING", Findings: []review.Finding{}}}}}}}
	feedback, reports := workflowReviewDecisionText(run)
	if feedback != "产品审：PASS，等待独立核实后接纳。" || reports[0].NeedsPresentation {
		t.Fatal("pending PASS was presented as a failure", feedback)
	}
}
