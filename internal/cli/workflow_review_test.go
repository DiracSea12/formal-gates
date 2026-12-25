package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
)

func originalReviewFeedbackFixture() app.Run {
	original := review.Finding{ID: "private-finding", Digest: "private-digest", Severity: "P1", Message: "Original concern", SeverityRationale: "Original severity rationale", Requirement: "Original requirement", NormalPath: "Original normal entry", ActualError: "Original actual error", DeferralImpact: "Original deferral consequence", Locations: []string{"app.go:9"}, Verification: review.FindingVerification{Scope: "Original scope", Severity: "Original severity check", Causality: "Original cause", Reproduction: "Original reproduction", Classification: "Original classification"}}
	return app.Run{RunID: "feedback-run", Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "product-review", Candidates: []app.ReviewCandidateFace{{RawStatus: "FAIL", Message: "Original product conclusion", RequirementRevision: "reviewed-revision", Excluded: true, Findings: []app.ReviewFindingFace{{Evidence: original, Severity: "P1", EffectiveDecision: "DEFER", DecisionReason: "User consciously postpones this concern"}}, OperatorVerification: review.OperatorVerification{Evidence: "Independent disagreement remains separate"}}, {RawStatus: "PASS", Message: "Original empty report", RequirementRevision: "current-revision", Findings: []app.ReviewFindingFace{}}}}, {Action: "start-readiness", Unadmitted: []app.ReviewSourceFace{{Status: "FAIL", Message: "Original unadmitted technical conclusion", RequirementRevision: "pending-revision", Admission: "PENDING", Findings: []review.Finding{original}}}}}}}
}

// The same review after independent verification admitted the pending
// technical result: its original findings now await the user's disposition.
func admittedReviewFeedbackFixture() app.Run {
	run := originalReviewFeedbackFixture()
	technical := &run.Review.Actions[1]
	source := technical.Unadmitted[0]
	findings := make([]app.ReviewFindingFace, 0, len(source.Findings))
	for _, finding := range source.Findings {
		findings = append(findings, app.ReviewFindingFace{Evidence: finding, ID: finding.ID, Digest: "admitted-" + finding.Digest, Severity: finding.Severity, Message: finding.Message})
	}
	technical.Candidates = []app.ReviewCandidateFace{{RawStatus: source.Status, Message: source.Message, RequirementRevision: source.RequirementRevision, DispatchID: "technical-dispatch", ResultDigest: "admitted-result", Findings: findings, OperatorVerification: review.OperatorVerification{Evidence: "Independent verification confirmed the original finding"}}}
	technical.Unadmitted = nil
	return run
}

func TestWorkflowReviewPresentsAdmissionOutcomeNotPendingResult(t *testing.T) {
	pending, admitted := originalReviewFeedbackFixture(), admittedReviewFeedbackFixture()
	var terminal bytes.Buffer
	output := workflowReviewOutput(IO{Stderr: &terminal})
	text, reports := workflowReviewDecisionText(pending)
	if err := writeTerminalReview(output, text, reports); err != nil || terminal.Len() != 0 || !strings.Contains(text, "问题：Original actual error") {
		t.Fatal("unverified results must remain readable without prompting", err, text, terminal.String())
	}
	text, reports = workflowReviewDecisionText(admitted)
	if err := writeTerminalReview(output, text, reports); err != nil || terminal.String() != text+"\n" || !strings.Contains(text, "问题：Original actual error") {
		t.Fatal("the terminal did not print the admitted finding", err, terminal.String())
	}
	source := reports[len(reports)-1].source
	if source["dispatchId"] != "technical-dispatch" || source["resultDigest"] != "admitted-result" || source["findingDigest"] != "admitted-private-digest" {
		t.Fatal("admission did not name the original report", source)
	}
	pending.Review.Actions[1].Unadmitted[0].Admission = "REJECTED_INVALID_RESULT"
	terminal.Reset()
	text, reports = workflowReviewDecisionText(pending)
	if err := writeTerminalReview(output, text, reports); err != nil || terminal.String() != text+"\n" {
		t.Fatal("the terminal did not print the rejected report", err, terminal.String())
	}
}

func TestWorkflowReviewPresentsCurrentProblemsAndRetainsOriginalFacts(t *testing.T) {
	run := originalReviewFeedbackFixture()
	before, _ := json.Marshal(run)
	text := workflowReviewConversationText(run)
	if !strings.Contains(workflowStateText([]app.Run{run}), text) {
		t.Fatal("the run's state omitted its current review problem")
	}
	for _, want := range []string{"问题：Original actual error", "理由：Original severity rationale", "影响：Original deferral consequence"} {
		if !strings.Contains(text, want) {
			t.Fatal("current problem or impact missing", want, text)
		}
	}
	for _, internal := range []string{"Original product conclusion", "Original concern", "Original normal entry", "Original scope", "User consciously postpones this concern", "Independent disagreement remains separate", "reviewed-revision", "pending-revision", "private-finding", "private-digest"} {
		if strings.Contains(text, internal) {
			t.Fatal("history, verification or internal identity leaked into current presentation", internal)
		}
		if !strings.Contains(string(before), internal) {
			t.Fatal("fixture lacks original retained fact", internal)
		}
	}
	after, _ := json.Marshal(run)
	if !bytes.Equal(before, after) {
		t.Fatal("presentation changed original evidence")
	}
	var keyboard bytes.Buffer
	if err := writeWorkflowReviewText(&keyboard, workflowReviewConversationText(run)); err != nil || strings.TrimSpace(keyboard.String()) != text {
		t.Fatal("CLI and MCP current problem text differ", err)
	}
}

func workflowReviewConversationText(run app.Run) string {
	text, _ := workflowReviewDecisionText(run)
	return text
}
