package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/harness"
)

func originalReviewFeedbackFixture() facade.Run {
	original := review.Finding{ID: "private-finding", Digest: "private-digest", Severity: "P1", Message: "Original concern", SeverityRationale: "Original severity rationale", Requirement: "Original requirement", NormalPath: "Original normal entry", ActualError: "Original actual error", DeferralImpact: "Original deferral consequence", Locations: []string{"app.go:9"}, Verification: review.FindingVerification{Scope: "Original scope", Severity: "Original severity check", Causality: "Original cause", Reproduction: "Original reproduction", Classification: "Original classification"}}
	return facade.Run{RunID: "feedback-run", Review: facade.ReviewFace{Actions: []facade.ReviewActionFace{{Action: "product-review", Candidates: []facade.ReviewCandidateFace{{RawStatus: "FAIL", Message: "Original product conclusion", RequirementRevision: "reviewed-revision", Excluded: true, Findings: []facade.ReviewFindingFace{{Evidence: original, Severity: "P1", EffectiveDecision: "DEFER", DecisionReason: "User consciously postpones this concern"}}, OperatorVerification: review.OperatorVerification{Evidence: "Independent disagreement remains separate"}}, {RawStatus: "PASS", Message: "Original empty report", RequirementRevision: "current-revision", Findings: []facade.ReviewFindingFace{}}}}, {Action: "start-readiness", Unadmitted: []facade.ReviewSourceFace{{Status: "FAIL", Message: "Original unadmitted technical conclusion", RequirementRevision: "pending-revision", Admission: "PENDING", Findings: []review.Finding{original}}}}}}}
}

// The same review after independent verification admitted the pending
// technical result: its original findings now await the user's disposition.
func admittedReviewFeedbackFixture() facade.Run {
	run := originalReviewFeedbackFixture()
	technical := &run.Review.Actions[1]
	source := technical.Unadmitted[0]
	findings := make([]facade.ReviewFindingFace, 0, len(source.Findings))
	for _, finding := range source.Findings {
		findings = append(findings, facade.ReviewFindingFace{Evidence: finding, ID: finding.ID, Digest: "admitted-" + finding.Digest, Severity: finding.Severity, Message: finding.Message})
	}
	technical.Candidates = []facade.ReviewCandidateFace{{RawStatus: source.Status, Message: source.Message, RequirementRevision: source.RequirementRevision, DispatchID: "technical-dispatch", ResultDigest: "admitted-result", Findings: findings, OperatorVerification: review.OperatorVerification{Evidence: "Independent verification confirmed the original finding"}}}
	technical.Unadmitted = nil
	return run
}

func TestWorkflowReviewPresentsAdmissionOutcomeNotPendingResult(t *testing.T) {
	pending, admitted := originalReviewFeedbackFixture(), admittedReviewFeedbackFixture()
	forms := 0
	native := IO{nativeForm: func(any) error { forms++; return nil }}
	if err := requireWorkflowReviewFeedback(native, pending); err != nil || forms != 0 {
		t.Fatal("a result awaiting independent verification requested a chat presentation", err, forms)
	}
	var terminal bytes.Buffer
	if err := requireWorkflowReviewFeedback(workflowReviewOutput(IO{Stderr: &terminal}), pending); err != nil || terminal.Len() != 0 {
		t.Fatal("a result awaiting independent verification was printed before admission", err, terminal.String())
	}
	if text := workflowReviewConversationText(pending); !strings.Contains(text, "Original concern") {
		t.Fatal("the pending original result left the readable projection", text)
	}
	var required *workflowReviewFeedbackRequired
	if err := requireWorkflowReviewFeedback(native, admitted); !errors.As(err, &required) || forms != 0 || required.feedback != workflowReviewFeedback(admitted.Review) || !strings.Contains(required.feedback, "Original concern") {
		t.Fatal("admitted findings awaiting disposition were not presented", err, forms)
	}
	if len(required.sources) != 1 || required.sources[0]["dispatchId"] != "technical-dispatch" || required.sources[0]["resultDigest"] != "admitted-result" || required.sources[0]["findingDigest"] != "admitted-private-digest" {
		t.Fatal("presentation did not name the admitted candidate", required.sources)
	}
	native.presentation = []workflowPresentation{}
	for _, source := range workflowReviewFeedbackSources(pending) {
		native.presentation = append(native.presentation, workflowPresentation{Source: source})
	}
	if err := requireWorkflowReviewFeedback(native, admitted); !errors.As(err, &required) {
		t.Fatal("the pending result's sources stood in for the admitted candidate", err)
	}
	rejected := originalReviewFeedbackFixture()
	rejected.Review.Actions[1].Unadmitted[0].Admission, rejected.Review.Actions[1].Unadmitted[0].Reason = "REJECTED_INVALID_RESULT", "Independent verification rejected the original result"
	if err := requireWorkflowReviewFeedback(IO{nativeForm: func(any) error { forms++; return nil }}, rejected); !errors.As(err, &required) || forms != 0 {
		t.Fatal("a rejected original result was not presented", err, forms)
	}
}

func TestWorkflowReviewPresentsCurrentProblemsAndRetainsOriginalFacts(t *testing.T) {
	run := originalReviewFeedbackFixture()
	before, _ := json.Marshal(run)
	text, ok := workflowRunView(run)["reviewFeedback"].(string)
	if !ok {
		t.Fatal("default response omitted current review problem")
	}
	for _, want := range []string{"Original concern", "Original actual error", "Original deferral consequence"} {
		if !strings.Contains(text, want) {
			t.Fatal("current problem or impact missing", want, text)
		}
	}
	for _, internal := range []string{"Original product conclusion", "Original severity rationale", "Original normal entry", "Original scope", "User consciously postpones this concern", "Independent disagreement remains separate", "reviewed-revision", "pending-revision", "private-finding", "private-digest"} {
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
	if err := writeWorkflowReviewFeedback(&keyboard, run.Review); err != nil || strings.TrimSpace(keyboard.String()) != text {
		t.Fatal("CLI and MCP current problem text differ", err)
	}
}

func TestMCPWorkflowFeedbackUsesReadableContentAndOriginalStructuredResult(t *testing.T) {
	run := originalReviewFeedbackFixture()
	expected := workflowRunView(run)
	wire := `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}` + "\n" + `{"id":2,"method":"tools/call","params":{"name":"feedback","arguments":{}}}` + "\n"
	var out, errout bytes.Buffer
	code := harness.ServeTools(strings.NewReader(wire), &out, &errout, nil, func(name string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
		if name != "feedback" {
			t.Errorf("unexpected protocol method %s", name)
		}
		return workflowToolPresentation(expected), nil
	}, nil)
	if code != 0 || errout.Len() != 0 {
		t.Fatal("MCP presentation failed", code, errout.String())
	}
	decoder := json.NewDecoder(&out)
	found := false
	for decoder.More() {
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["id"] != float64(2) {
			continue
		}
		found = true
		result := frame["result"].(map[string]any)
		content := result["content"].([]any)[0].(map[string]any)["text"].(string)
		if content != expected["reviewFeedback"] || json.Valid([]byte(content)) {
			t.Fatal("current conversation received internal JSON or incomplete original feedback", content)
		}
		structured := result["structuredContent"].(map[string]any)
		if structured["runId"] != run.RunID || structured["reviewFeedback"] != content {
			t.Fatal("readable conversation and program projection lost their common source", structured)
		}
	}
	if !found {
		t.Fatal("MCP returned no original call result", out.String())
	}
	if _, wrapped := workflowToolPresentation(map[string]any{"ok": true}).(workflowToolResponse); wrapped {
		t.Fatal("unrelated tools changed their presentation")
	}
}
