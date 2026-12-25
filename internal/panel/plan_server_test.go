package panel

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestIntakeWindowProjectsOnlyItsCurrentRequirementPlan(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, home := t.TempDir(), panelHome(t)
	plan := `{"reason":"One command boundary","batches":[{"id":"command","subtasks":[{"id":"input","description":"Validate input"}],"deliverable":"Validated command","publicEntry":"app run","artifacts":["app.go"],"interfaces":"Command arguments","stateBoundary":"No durable state","risk":"Invalid input","dod":[{"id":"contract","description":"Valid and invalid inputs satisfy their outcomes"}],"checks":[{"id":"build","goal":"Build the complete app command from project source","purpose":"FULL_BUILD"},{"id":"tests","goal":"Verify the public command"}],"rollback":"Revert command","recovery":"Retry original source","handoff":"Record command outcomes","contextCost":"One command"}]}`
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement+"\n## 方案\n\n```formal-gates-plan\n"+plan+"\n```\n")
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	save := func(path string, preview app.IntakePreview) {
		t.Helper()
		data, err := json.Marshal(preview.IntakeCandidate)
		if err != nil {
			t.Fatal(err)
		}
		putJSON(t, path, string(data))
	}
	candidate := filepath.Join(root, "original-intake.json")
	save(candidate, preview)
	server, _, _ := startPanelServer(t, Backend{Application: testDependencies(), Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	read := func(id string) map[string]any {
		t.Helper()
		return bodyJSON(t, panelGet(t, server, "/api/window?window="+id))
	}
	view := read(window.ID)
	if view["solutionSource"] != "requirements.md" {
		t.Fatal("same-document solution lost its projected source", view["solutionSource"])
	}
	var displayed app.IntakeConfirmationReceipt
	displayedBytes, err := json.Marshal(view["intake"])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(displayedBytes, &displayed); err != nil || !reflect.DeepEqual(displayed, preview.IntakeCandidate) {
		t.Fatal("selection lost its exact bound material versions", displayed, err)
	}
	var actual workflow.FlowProgress
	body, _ := json.Marshal(view["flow"])
	if err := json.Unmarshal(body, &actual); err != nil || actual.PlanConfirmed || actual.PlanSource != "draft" || len(actual.DevelopmentBatches) != 1 || actual.DevelopmentBatches[0].ID != "command" || actual.PlanRevision != preview.Flow.PlanRevision {
		t.Fatalf("window lost the real intake proposal: %+v %v", actual, err)
	}
	unit := actual.DevelopmentBatches[0]
	if unit.Deliverable != "Validated command" || unit.ContextCost != "One command" || len(unit.Subtasks) != 1 || unit.Subtasks[0].Description != "Validate input" {
		t.Fatal("intake API lost the canonical unit contract", unit)
	}
	reopened, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if restored := read(reopened.ID); !reflect.DeepEqual(restored["flow"], view["flow"]) {
		t.Fatal("reopening the same intake changed its original route")
	}
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement+"\n## 方案\n\n```formal-gates-plan\n"+strings.Replace(plan, `"id":"command"`, `"id":"updated-command"`, 1)+"\n```\n")
	if stale := read(window.ID); stale["flow"] != nil {
		t.Fatal("changed material displayed the superseded route", stale)
	}
	fresh, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	updated := filepath.Join(root, "updated-intake.json")
	save(updated, fresh)
	current, err := server.NewWindow(root, updated, "", "")
	if err != nil {
		t.Fatal(err)
	}
	view = read(current.ID)
	body, _ = json.Marshal(view["flow"])
	if err := json.Unmarshal(body, &actual); err != nil || len(actual.DevelopmentBatches) != 1 || actual.DevelopmentBatches[0].ID != "updated-command" || actual.PlanRevision == preview.Flow.PlanRevision {
		t.Fatal("reopening after precheck reused another revision's route", actual, err)
	}
}
