package app

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// Blackbox QA learns from the plan how to call the product and nothing about
// how it is developed. Development and whitebox QA receive no such section.
func TestOnlyBlackboxQAReadsThePublicInterfacesOfThePlan(t *testing.T) {
	t.Parallel()
	plan := commandPlan()
	plan.Batches[0].PublicEntry = "invoice-total <invoice.yaml>"
	plan.Batches[0].Interfaces = "The invoice lists items with name and price; the total is printed as one line."
	plan.Batches[0].Artifacts = append(plan.Batches[0].Artifacts, "src/discount.go")
	d := plannedValidationDriver(t, nil, plan, "blackbox", "whitebox", "quality")

	read := func(state *workflow.State, action string) (map[string][]any, []byte) {
		t.Helper()
		input, issued := state.WorkerInput(action, d.f.definition)
		if !issued {
			t.Fatal("the duty has no issued input", action)
		}
		sections, err := worker.ContextSections(input)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(sections)
		if err != nil {
			t.Fatal(err)
		}
		return sections, raw
	}
	checkBlackbox := func(state *workflow.State, action string, current *developmentplan.GranularityReview) {
		t.Helper()
		batch := current.Batches[0]
		sections, raw := read(state, action)
		if want := []any{map[string]any{"publicEntry": batch.PublicEntry, "interfaces": batch.Interfaces}}; !reflect.DeepEqual(sections["publicInterfaces"], want) {
			t.Fatal("blackbox QA cannot read how to call the product", sections["publicInterfaces"])
		}
		for _, development := range []string{batch.Subtasks[0].Description, batch.Deliverable, batch.DoD[0].Description, batch.StateBoundary, batch.Risk, "src/discount.go"} {
			if bytes.Contains(raw, []byte(development)) {
				t.Fatal("blackbox QA reads how the product is developed", development)
			}
		}
	}
	checkOther := func(action string) {
		t.Helper()
		if sections, _ := read(driverState(t, d), action); sections["publicInterfaces"] != nil {
			t.Fatal("another duty received the blackbox section", action)
		}
	}

	development, issued := d.action(definition.HandlerDevelopmentBatch)
	checkOther(development)
	design, input := qaModeAction(d, definition.HandlerQADesign, qa.ReviewBlackbox)
	checkBlackbox(driverState(t, d), design, plan)

	revised := *plan
	revised.Batches = []developmentplan.DevelopmentBatch{plan.Batches[0]}
	revised.Batches[0].Interfaces += " An item may also carry a discount."
	replanned := driverState(t, d)
	replanned.SettledPlan = &workflow.SettledPlan{Proposal: &revised}
	checkBlackbox(replanned, design, &revised)

	manifest := simpleManifest(input)
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	caseReview, input := qaModeAction(d, definition.HandlerQAReview, qa.ReviewBlackbox)
	checkBlackbox(driverState(t, d), caseReview, plan)
	approved := approvedReview(manifest)
	d.business(caseReview, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &approved})
	d.business(development, workflow.ValidationResult{Binding: issued.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented the discount"}})
	d.materialize()
	d.materialize()

	whitebox, input := qaModeAction(d, definition.HandlerQADesign, qa.ReviewWhitebox)
	checkOther(whitebox)
	manifest = input.Manifest
	manifest.Cases = []qa.AcceptanceCase{{CaseID: "white-valid", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input succeeds"}, {CaseID: "white-invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input is rejected"}}
	manifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-valid"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-invalid"}}
	d.business(whitebox, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	whiteboxReview, input := qaModeAction(d, definition.HandlerQAReview, qa.ReviewWhitebox)
	checkOther(whiteboxReview)
	approved = approvedReview(manifest)
	d.business(whiteboxReview, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &approved})
	d.materialize()
	execution, _ := qaModeAction(d, definition.HandlerQAExecution, qa.ReviewBlackbox)
	checkBlackbox(driverState(t, d), execution, plan)
	execution, _ = qaModeAction(d, definition.HandlerQAExecution, qa.ReviewWhitebox)
	checkOther(execution)
}
