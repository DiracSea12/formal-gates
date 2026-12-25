package qa

import (
	"slices"
	"testing"
)

func TestRepeatedSharedPreparationPreservesOutputDeclarations(t *testing.T) {
	contract, reviews := fixtureContract()
	manifest := &contract.Manifests[0]
	manifest.SharedSteps = []SharedStep{
		{ID: "setup", Procedure: "Prepare the build inputs", Artifacts: []string{"prepared"}, Operations: []Operation{{Kind: OperationArgv, Argv: []string{"./setup"}}}},
		{ID: "build", Procedure: "Build the command", Artifacts: []string{"built"}, Operations: []Operation{{Kind: OperationArgv, Argv: []string{"./build"}}}},
	}
	item := &manifest.Cases[0]
	item.SharedSteps = []string{"setup", "build", "setup"}
	item.Operations = []Operation{{Kind: OperationArgv, Argv: []string{"./app", "show"}}}
	reviews[0].SharedStepDecisions = []ReviewDecision{{ID: "setup", Status: StatusPass}, {ID: "build", Status: StatusPass}}
	if _, err := contract.ValidateReviews(reviews); err != nil {
		t.Fatal("repeated shared step should be approved", err)
	}
	plans, err := CaseOperationPlans(*manifest, *item)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		source    string
		artifacts []string
	}{
		{"shared:setup", []string{"built", "prepared"}},
		{"shared:build", []string{"built", "prepared"}},
		{"shared:setup", []string{"built", "prepared"}},
		{"case:" + item.CaseID, nil},
	}
	if len(plans) != len(want) {
		t.Fatalf("got %d operations, want %d", len(plans), len(want))
	}
	for i, expected := range want {
		if plan := plans[i]; plan.Source != expected.source || !slices.Equal(plan.OutputArtifacts, expected.artifacts) {
			t.Errorf("operation %d = %s with outputs %v, want %s with outputs %v", i, plan.Source, plan.OutputArtifacts, expected.source, expected.artifacts)
		}
	}
}
