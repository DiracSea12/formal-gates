package cli

import (
	"bytes"
	"encoding/json"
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

func TestWorkflowReviewFeedbackPreservesAllOriginalBusinessContent(t *testing.T) {
	run := originalReviewFeedbackFixture()
	before, _ := json.Marshal(run)
	text, ok := workflowRunView(run)["reviewFeedback"].(string)
	if !ok {
		t.Fatal("default workflow response omitted readable review feedback")
	}
	for _, want := range []string{"Original product conclusion", "Original concern", "Original severity rationale", "Original requirement", "Original normal entry", "Original actual error", "Original deferral consequence", "app.go:9", "Original scope", "Original severity check", "Original cause", "Original reproduction", "Original classification", "User consciously postpones this concern", "Independent disagreement remains separate", "Original empty report", "Original unadmitted technical conclusion", "reviewed-revision", "pending-revision"} {
		if !strings.Contains(text, want) {
			t.Fatalf("original feedback omitted %q: %s", want, text)
		}
	}
	for _, internal := range []string{"private-finding", "private-digest", "dispatchId", "effectiveDecisionId", "workerMaterials", `"findings"`} {
		if strings.Contains(text, internal) {
			t.Fatal("business feedback contains internal transport fields", internal)
		}
	}
	after, _ := json.Marshal(run)
	if !bytes.Equal(before, after) {
		t.Fatal("feedback presentation changed original evidence")
	}
	var keyboard bytes.Buffer
	if err := writeWorkflowReviewFeedback(&keyboard, run.Review); err != nil || strings.TrimSpace(keyboard.String()) != text {
		t.Fatal("CLI keyboard confirmation and workflow response used different feedback", err)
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
