package worker

import (
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestProposalReportsInvalidReferencePositionsAcrossSubmission(t *testing.T) {
	input := readinessProposalInput(t, nil)
	for raw, location := range map[string]string{
		`{"batches":[{"reuse":1},{"reuse":2,"dependsOn":[3]}]}`:              "batches 第 2 项（原编号 2）.dependsOn：3 超出可选范围 1–2",
		`{"batches":[{"reuse":1},{"reuse":2}],"checkpointGroups":[[1],[3]]}`: "checkpointGroups 第 2 项：3 超出可选范围 1–2",
		`{"batches":[{"reuse":1,"subtasks":[{"reuse":9}]},{"reuse":2}]}`:     "batches 第 1 项（原编号 1）.subtasks 第 1 项.reuse：9 超出可选范围",
		`{"batches":[{"reuse":1},{"reuse":2}],"checkpointGroups":[]}`:        "checkpoint groups omit every batch",
	} {
		body := []byte(`{"findings":[],"granularityReview":` + raw + `}`)
		if err := submissionError(input, body, nil, nil); err == nil || !strings.Contains(err.Error(), location) {
			t.Errorf("tool submission accepted or failed to locate %s: %v", location, err)
		}
		if _, err := DecodeResultWithFacts(input, "result", body, "original-native-source", nil, nil); err == nil || !strings.Contains(err.Error(), location) {
			t.Errorf("result admission accepted or failed to locate %s: %v", location, err)
		}
	}
}

func TestProposalFormatNamesOneSetOfEntryCoordinates(t *testing.T) {
	input := readinessProposalInput(t, nil)
	batches := publishedFields(t, input)["granularityReview"].(map[string]any)["properties"].(map[string]any)["batches"].(map[string]any)
	if !strings.Contains(batches["description"].(string), "新单元和沿用的单元用同一套位置") {
		t.Fatal("submission format omits the proposal coordinate contract", batches["description"])
	}
}

func TestInheritedCheckpointReferencesRemainResolvedOnRetry(t *testing.T) {
	input := readinessProposalInput(t, nil)
	raw := []byte(`{"findings":[],"granularityReview":{"reason":"verify inherited units","verificationTier":"CHECKPOINT","checkpointGroups":[[1],[2]],"checkpointReason":"verify delivery","removed":[{"reuse":1,"reason":"merged"}]}}`)
	rejected, err := DecodeResultWithFacts(input, "rejected", raw, "native-source", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "须选择 batches 没有沿用的原单元") || rejected.Result == nil || rejected.Result.Review == nil || rejected.Result.Review.GranularityReview == nil {
		t.Fatal("expected conflicting removal rejection", err)
	}
	t.Log("original rejection:", err)
	input.ApprovedPlan = rejected.Result.Review.GranularityReview
	input.PlanRedo = &workflow.PlanRedo{Reason: err.Error(), UnresolvedReferences: rejected.Result.UnresolvedReferences}
	retry := []byte(`{"findings":[],"granularityReview":{}}`)
	if err := submissionError(input, retry, nil, nil); err != nil {
		t.Fatal("valid inherited references obstructed semantic retry", err)
	}
	if _, err := DecodeResultWithFacts(input, "retry", retry, "native-source", nil, nil); err != nil {
		t.Fatal("valid inherited references obstructed result retry", err)
	}
}
