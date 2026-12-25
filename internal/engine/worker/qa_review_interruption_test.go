package worker

import (
	"encoding/json"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"testing"
)

func TestQAReviewBlockingReportDoesNotGrantUserRecovery(t *testing.T) {
	input := semanticInput()
	input.Handler = definition.HandlerQAReview
	for _, fact := range []string{"MATERIAL_CONTAMINATION", "MISSING_CONFIRMED_DECISION", "MISSING_NATIVE_COMPARISON"} {
		t.Run(fact, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"interruptionReason": "The required review input is unavailable", "blockingFact": fact})
			if err := submissionError(input, raw, nil, nil); err != nil {
				t.Fatal(err)
			}
			event, err := DecodeResult(input, "blocked-input", raw, "original-result")
			if err != nil || event.Result == nil || event.Result.Outcome != workflow.OutcomeRuntimeError || event.Result.FailureClass != definition.FailureAgentRecoverable {
				t.Fatalf("blocking input lost recovery path: %+v %v", event, err)
			}
		})
	}
	for _, fact := range []string{"", "NO_EXECUTION_TOOLS"} {
		raw, _ := json.Marshal(map[string]string{"interruptionReason": "The review has not completed", "blockingFact": fact})
		if _, err := DecodeResult(input, "invalid", raw, "original-result"); err == nil {
			t.Fatal("unsupported blocking fact accepted", fact)
		}
	}
}
