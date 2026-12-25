package worker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestRetryPreservesRemovalOutsideRejectedProposal(t *testing.T) {
	input := readinessProposalInput(t, nil)
	input.ApprovedPlan.VerificationTier = "FINAL"
	input.ApprovedPlan.CheckpointGroups = nil
	input.ApprovedPlan.CheckpointReason = ""
	input.PlanRedo = &workflow.PlanRedo{Reason: "localized revision"}
	raw := []byte(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"dependsOn":[2],"reason":"merge delivery"}],"removed":[{"reuse":2,"reason":"merge second into first"}]}}`)
	rejected, err := DecodeResultWithFacts(input, "invalid", raw, "native-rejected", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "batches 第 1 项（原编号 1）.dependsOn：2 超出可选范围 1–1") || rejected.Result == nil || rejected.Result.Review == nil {
		t.Fatal("expected parsed dependency rejection", err)
	}
	original := rejected.Result.Review.GranularityReview
	input.ApprovedPlan = original
	input.PlanRedo = &workflow.PlanRedo{Reason: err.Error(), UnresolvedReferences: rejected.Result.UnresolvedReferences}
	frozen, _ := json.Marshal(input)
	var restored workflow.WorkerInput
	if err := json.Unmarshal(frozen, &restored); err != nil {
		t.Fatal(err)
	}
	retry := []byte(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"dependsOn":[],"reason":"correct dependency"}]}}`)
	for _, current := range []workflow.WorkerInput{input, restored} {
		result, err := DecodeResultWithFacts(current, "retry", retry, "native-retry", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, note := range result.Result.Review.GranularityReview.Notes {
			if note.Batch == "second" && note.Removed && note.Reason == "merge second into first" {
				found = true
			}
		}
		if !found {
			t.Fatalf("retry lost deletion rationale: %+v", result.Result.Review.GranularityReview.Notes)
		}
		repeated, err := DecodeResultWithFacts(current, "retry", retry, "native-retry", nil, nil)
		if err != nil || !reflect.DeepEqual(result, repeated) {
			t.Fatal("repeat changed removal", err)
		}
	}
}
