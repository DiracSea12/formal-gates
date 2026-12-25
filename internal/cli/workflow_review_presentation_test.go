package cli

import (
	"encoding/json"
	"formal-gates/internal/host"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
)

func TestReviewPresentationUsesReadableProblemImpactAndRemedy(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	finding := &run.Review.Actions[1].Candidates[0].Findings[0].Evidence
	finding.Message = "Original full evidence: AC-002 / internal_control / quoted protocol output."
	finding.ActualError = "取消后再次打开时，原意见没有保留。"
	finding.DeferralImpact = "用户无法继续处理这条意见。"
	finding.SuggestedChange = "取消时保留原待办，下次打开继续处理。"
	finding.SeverityRationale = "问题影响处理这一条意见，重新打开页面不能恢复它。"
	text, _ := workflowReviewDecisionText(run)
	for _, part := range []string{"问题：" + finding.ActualError, "影响：" + finding.DeferralImpact, "建议改法：" + finding.SuggestedChange, "理由：" + finding.SeverityRationale} {
		if !strings.Contains(text, part) {
			t.Fatal("generated feedback lost readable explanation", part, text)
		}
	}
	if strings.Contains(text, finding.Message) {
		t.Fatal("automatic feedback dumped complete evidence", text)
	}
	finding.SuggestedChange = ""
	text, _ = workflowReviewDecisionText(run)
	if strings.Contains(text, finding.Message) || !strings.Contains(text, finding.ActualError) {
		t.Fatal("missing advice displaced the readable explanation", text)
	}
	finding.ActualError = ""
	text, _ = workflowReviewDecisionText(run)
	if !strings.Contains(text, finding.Message) {
		t.Fatal("an existing finding lost its only original explanation", text)
	}
}

func TestReviewRejectionWithoutFindingsPreservesItsActualCause(t *testing.T) {
	const reason = "问题：审查正在重做，但这份报告使用的是另一版需求。\n影响：报告不能证明当前需求已经通过审查。\n建议改法：让当前审查任务读取最新确认的完整需求后重新审查并提交。"
	run := app.Run{Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "product-review", Unadmitted: []app.ReviewSourceFace{{Status: "FAIL", Admission: "REJECTED_INVALID_RESULT", Reason: reason}}}}}}
	before, _ := json.Marshal(run)
	text, _ := workflowReviewDecisionText(run)
	if !strings.Contains(text, reason) || strings.Contains(text, "按上述原因补齐原审查结果") {
		t.Fatal("rejection lost its actual cause or suggested the wrong correction", text)
	}
	after, _ := json.Marshal(run)
	if string(before) != string(after) {
		t.Fatal("readable rejection changed original evidence")
	}
	source := &run.Review.Actions[0].Unadmitted[0]
	source.ActualError = "报告未读取当前材料。"
	source.DeferralImpact = "当前材料尚无有效审查。"
	source.SuggestedChange = "读取当前材料并提交原审查。"
	text, _ = workflowReviewDecisionText(run)
	if !strings.Contains(text, "问题："+source.ActualError+"\n影响："+source.DeferralImpact+"\n建议改法："+source.SuggestedChange) || strings.Contains(text, reason) || source.Reason != reason {
		t.Fatal("rejection did not display its structured explanation or preserve original evidence", text)
	}
	source.ActualError, source.DeferralImpact, source.SuggestedChange = "", "", ""
	source.Reason = "原审查未读取全部材料，正文中的问题：/影响：/建议改法：只是示例。"
	text, _ = workflowReviewDecisionText(run)
	for _, part := range []string{"问题：" + source.Reason, "影响：本次审查不能作为继续流程的依据。", "建议改法：针对上述具体原因"} {
		if !strings.Contains(text, part) {
			t.Fatal("existing reason lost its cause or correction guidance", part, text)
		}
	}
}

func TestReviewRejectionProjectsStructuredExplanationFromOriginalVerification(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run, _ := terminalReviewSourceFixture(t, true, true)
	const reason = "原审查没有读取要求的全部材料，正文中的影响：只是示例。"
	candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: run.ReviewVerifications[0].Digest, InvalidReason: reason}})
	if err != nil {
		t.Fatal(err)
	}
	if _, run, err = f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	run, err = reopened.Show()
	if err != nil || len(run.Review.Actions[0].Unadmitted) != 1 {
		t.Fatal("rejected original review did not survive reopening", err, run.Review)
	}
	source := run.Review.Actions[0].Unadmitted[0]
	if source.Reason != reason || source.ActualError != reason || source.DeferralImpact == "" || source.SuggestedChange == "" {
		t.Fatal("original rejection lost evidence or structured explanation", source)
	}
	text, _ := workflowReviewDecisionText(run)
	if !strings.Contains(text, "问题："+source.ActualError+"\n影响："+source.DeferralImpact+"\n建议改法："+source.SuggestedChange) {
		t.Fatal("conversation did not use the persisted structured rejection", text)
	}
}
