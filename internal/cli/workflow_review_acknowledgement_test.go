package cli

import (
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestReviewBodyIncludesVerificationOfIncorrectExample(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	finding := &run.Review.Actions[1].Candidates[0].Findings[0]
	finding.Evidence.SuggestedChange = "说明连字符参数的使用方法"
	finding.Verification = &workflow.ReviewFindingVerification{Valid: true, Reason: `边界成立，但示例 --text "-5 度" 实际被接受；--text -x 才会退出 2。`}
	body, _ := workflowReviewDecisionText(run)
	if !strings.Contains(body, finding.Verification.Reason) {
		t.Fatal("verified example correction missing", body)
	}
}
