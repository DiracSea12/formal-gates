package worker

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/requirement"
	"reflect"
	"strings"
	"testing"
)

func TestPlanContextPreservesApprovedAssignmentsAndSelections(t *testing.T) {
	plan := nativePlanForInheritance()
	plan.Batches[0].ID, plan.Batches[1].ID = "batch-a592e34", "batch-9bd710f"
	plan.CheckpointGroups = [][]string{{plan.Batches[1].ID}, {plan.Batches[0].ID}}
	for i := range plan.Batches {
		plan.Batches[i].RequirementPoints = []string{[]string{"first-point", "second-point"}[i]}
		plan.Batches[i].Checks[0].Command = []string{"build first complete project", "build second complete project"}[i]
		plan.Batches[i].Checks[1].Command = ""
		plan.Batches[i].Checks[1].Goal = []string{"first complete suite goal", "second complete suite goal"}[i]
		gate := []string{"complexity-gate", "implementation-quality-gate"}[i]
		plan.Batches[i].Route = &protocol.RouteDecision{Gates: []string{gate}, Selected: []string{gate}}
	}
	if err := protocol.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	input := roleMaterialInput("engine.development.plan.v1", coverage.ReviewBlackbox)
	input.ApprovedPlan = plan
	input.RequirementPoints = []requirement.Point{{ID: "first-point", Text: "first requirement"}, {ID: "second-point", Text: "second requirement"}}
	input.ApprovedChecks = []protocol.DevelopmentCheck{plan.Batches[1].Checks[0], plan.Batches[0].Checks[0]}
	input.ApprovedChecks[0].ID, input.ApprovedChecks[1].ID = "project:approved-second", "project:approved-first"
	input.AvailableRouteCandidates = []string{"implementation-quality-gate", "complexity-gate"}
	before, _ := json.Marshal(input)
	material, err := Render(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	raw, sections := contextBytes(t, material.Input)
	if !reflect.DeepEqual(sections["plan"][0].(map[string]any)["checkpointGroups"], [][]int{{2}, {1}}) {
		t.Fatal("checkpoint groups lost original batch correspondence")
	}
	for i, batch := range plan.Batches {
		visible := sections["batches"][i].(map[string]any)
		if !reflect.DeepEqual(visible["requirementPoints"], batch.RequirementPoints) || !reflect.DeepEqual(visible["requirements"], []int{i + 1}) {
			t.Fatal("approved requirement assignment changed", i)
		}
		checks := visible["checks"].([]any)
		if checks[1].(map[string]any)["goal"] != batch.Checks[1].Goal || checks[1].(map[string]any)["command"] != "" || checks[0].(map[string]any)["reuse"] != 2-i {
			t.Fatal("approved/unbound batch checks lost original values or reuse selection", i)
		}
		route := visible["route"].(map[string]any)
		if !reflect.DeepEqual(route["gates"], batch.Route.Gates) || !reflect.DeepEqual(route["selected"], batch.Route.Selected) || !reflect.DeepEqual(route["selections"], []int{2 - i}) {
			t.Fatal("approved batch route lost original values or published selection", i)
		}
		if strings.Contains(string(raw), batch.ID) {
			t.Fatal("opaque batch identity replaced published position")
		}
		schema, _ := json.Marshal(material.ResultSchema)
		if strings.Contains(material.Prompt, batch.Checks[1].Goal) || bytes.Contains(schema, []byte(batch.Checks[1].Goal)) {
			t.Fatal("plan business text was copied into initial prompt or schema")
		}
	}
	var recovered protocol.WorkerInput
	if err := json.Unmarshal(before, &recovered); err != nil {
		t.Fatal(err)
	}
	recoveredRaw, _ := contextBytes(t, recovered)
	if !bytes.Equal(raw, recoveredRaw) {
		t.Fatal("persisted approved plan changed on-demand business context")
	}
	original, _ := json.Marshal(plan)
	var different protocol.GranularityReview
	if err := json.Unmarshal(original, &different); err != nil {
		t.Fatal(err)
	}
	different.Batches[0].ID, different.Batches[1].ID = different.Batches[1].ID, different.Batches[0].ID
	different.Batches[0].RequirementPoints, different.Batches[1].RequirementPoints = different.Batches[1].RequirementPoints, different.Batches[0].RequirementPoints
	different.Batches[0].Checks, different.Batches[1].Checks = different.Batches[1].Checks, different.Batches[0].Checks
	different.Batches[0].Route, different.Batches[1].Route = different.Batches[1].Route, different.Batches[0].Route
	if err := protocol.ValidateGranularity(&different); err != nil {
		t.Fatal(err)
	}
	recovered.ApprovedPlan = &different
	changed, _ := contextBytes(t, recovered)
	if bytes.Equal(raw, changed) {
		t.Fatal("different valid approved plans have indistinguishable business context")
	}
	var delta Granularity
	if err := json.Unmarshal([]byte(`{"batches":[{"reuse":1,"risk":"current risk"}]}`), &delta); err != nil {
		t.Fatal(err)
	}
	result, err := DecodeGranularity(input, &delta, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	expected := *plan
	expected.Batches = append([]protocol.DevelopmentBatch{}, plan.Batches...)
	expected.Batches[0].Risk = "current risk"
	if !reflect.DeepEqual(result, &expected) {
		t.Fatal("partial edit changed untouched plan assignments or approved values")
	}
	after, _ := json.Marshal(input)
	if !bytes.Equal(before, after) {
		t.Fatal("reading or editing mutated issued input")
	}
	plan.Batches[1].DependsOn = []string{plan.Batches[0].ID}
	plan.CheckpointGroups = [][]string{{plan.Batches[0].ID}, {plan.Batches[1].ID}}
	if err := protocol.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	_, dependent := contextBytes(t, input)
	if !reflect.DeepEqual(dependent["batches"][1].(map[string]any)["dependsOn"], []int{1}) {
		t.Fatal("dependency does not select the original published batch")
	}
}
