package validate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStandaloneReviewRequiresReadableProblemImpactAndRemedy(t *testing.T) {
	for _, field := range []string{"actualError", "deferralImpact", "suggestedChange"} {
		for _, value := range []any{nil, "", " \n\t "} {
			finding := map[string]any{"title": "取消后丢失意见", "severity": "P3", "message": "The cancellation example omits retained pending decisions.", "actualError": "取消后意见不再显示。", "deferralImpact": "用户不能继续处理原意见。", "suggestedChange": "取消时保留原待办。"}
			if value == nil {
				delete(finding, field)
			} else {
				finding[field] = value
			}
			body, _ := json.Marshal(map[string]any{"findings": []any{finding}})
			if _, err := ValidateStandaloneGateResult(body, StandaloneGateContext{}); err == nil || !strings.Contains(err.Error(), field) {
				t.Fatalf("accepted missing or blank %s: %v", field, err)
			}
		}
	}
}

func TestStandaloneReviewAcceptsWorkerFindingWithoutMessage(t *testing.T) {
	raw := []byte(`{"findings":[{"title":"Help omits option","severity":"P2","actualError":"Help omits an option.","deferralImpact":"Users cannot discover the option.","suggestedChange":"Describe the option."}]}`)
	result, err := ValidateStandaloneGateResult(raw, StandaloneGateContext{})
	if err != nil || result.Status != "PASS" {
		t.Fatalf("worker finding rejected: %+v %v", result, err)
	}
}

func TestStandaloneReviewRejectsUnknownSeverity(t *testing.T) {
	raw := []byte(`{"findings":[{"title":"Help omits option","severity":"urgent","actualError":"Help omits an option.","deferralImpact":"Users cannot discover the option.","suggestedChange":"Describe the option."}]}`)
	if _, err := ValidateStandaloneGateResult(raw, StandaloneGateContext{}); err == nil {
		t.Fatal("unknown severity accepted")
	}
}
