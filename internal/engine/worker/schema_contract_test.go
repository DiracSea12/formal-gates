package worker

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

func TestPlanChecksUsePublishedPurposes(t *testing.T) {
	batch := itemFields(planFormat(workflow.WorkerInput{Handler: definition.HandlerRepair})["properties"].(map[string]any)["batches"])
	purpose := itemFields(batch["checks"])["purpose"].(map[string]any)
	if !reflect.DeepEqual(purpose["enum"], developmentplan.DevelopmentCheckPurposes()) {
		t.Fatal("check purposes differ from the published contract")
	}
}
