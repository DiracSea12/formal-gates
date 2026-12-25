package worker

import (
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

func TestCompletedRepairCarriesApprovedEditChecksWithoutCopyingCommands(t *testing.T) {
	edit := plan.DevelopmentCheck{ID: "low-cost", Purpose: plan.CheckEdit, Command: "project-check 'exact value'"}
	tests := plan.DevelopmentCheck{ID: "tests", Purpose: plan.CheckFullTests, Command: "project-tests"}
	undelivered := []plan.DevelopmentCheck{{ID: "later", Purpose: plan.CheckFullBuild, Command: "build-later-batch"}, {ID: "later-edit", Purpose: plan.CheckEdit, Command: "check-later-batch"}}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.v7", Provider: "host", Pending: workflow.PendingAction{ActionID: "repair"}, ApprovedChecks: append([]plan.DevelopmentCheck{edit, tests}, undelivered...), RepairChecks: []plan.DevelopmentCheck{tests, edit}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
	if attached := EditCheckDefinitions(input); !reflect.DeepEqual(attached, input.RepairChecks) {
		t.Fatalf("a repair edits under %+v, want its wave's checks", attached)
	}
	value := Repair{Summary: "Restored behavior", Completion: &Completion{DoD: []string{"Behavior restored"}, Handoff: "Ready"}, GranularityReview: &Granularity{Reason: "One repair", VerificationTier: "FINAL", Batches: []Batch{repairBatch()}}}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	original, err := DecodeResultWithPaths(input, "result", raw, "original-source", []string{"source.ext"})
	if err != nil {
		t.Fatal(err)
	}
	if inherited := original.Result.Validation.GranularityReview.Batches[0].Checks; !reflect.DeepEqual(inherited, input.RepairChecks) {
		t.Fatalf("a repair unit inherits its wave's checks, got %+v", inherited)
	}
	stored, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var recovered workflow.WorkerInput
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	replay, err := DecodeResultWithPaths(recovered, "result", raw, "original-source", []string{"source.ext"})
	if err != nil || !reflect.DeepEqual(original, replay) {
		t.Fatalf("restored check contract changed: %v", err)
	}
}
