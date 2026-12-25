package worker

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewReviewOutputRequiresReadableProblemImpactAndRemedy(t *testing.T) {
	for _, field := range []string{"actualError", "deferralImpact", "suggestedChange"} {
		for _, value := range []any{nil, "", " \n\t "} {
			finding := map[string]any{"title": "取消后丢失意见", "severity": "P3", "message": "The cancellation example omits retained pending decisions.", "actualError": "取消后意见不再显示。", "deferralImpact": "用户不能继续处理原意见。", "suggestedChange": "取消时保留原待办。"}
			if value == nil {
				delete(finding, field)
			} else {
				finding[field] = value
			}
			body, _ := json.Marshal(map[string]any{"findings": []any{finding}})
			input := semanticInput()
			input.Handler = "engine.gate.v3"
			if _, err := DecodeResultWithPaths(input, "original", body, "digest", nil); err == nil || !strings.Contains(err.Error(), field) {
				t.Fatalf("accepted missing or blank %s: %v", field, err)
			}
		}
	}
}

// A title beyond the limit goes back to its author; a stored result holding the
// same title stays readable.
func TestFindingTitleLimitAppliesOnlyToSubmission(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.gate.v3"
	for length, accepted := range map[int]bool{FindingTitleLimit: true, FindingTitleLimit + 1: false} {
		finding := map[string]any{"title": strings.Repeat("题", length), "severity": "P3", "message": "Original concern.", "actualError": "取消后意见不再显示。", "deferralImpact": "用户不能继续处理原意见。", "suggestedChange": "取消时保留原待办。"}
		body, _ := json.Marshal(map[string]any{"findings": []any{finding}})
		if err := submissionError(input, body, nil, nil); (err == nil) != accepted {
			t.Fatalf("submission of a %d-character title: %v", length, err)
		}
		if _, err := DecodeResultWithPaths(input, "original", body, "digest", nil); err != nil {
			t.Fatalf("stored result with a %d-character title was rejected: %v", length, err)
		}
	}
}
