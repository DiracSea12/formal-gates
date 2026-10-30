package panel

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
)

func TestIntakeWindowProjectsOnlyItsCurrentRequirementPlan(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, home := t.TempDir(), panelHome(t)
	plan := `{"reason":"One command boundary","batches":[{"id":"command","subtasks":[{"id":"input","description":"Validate input"}],"deliverable":"Validated command","publicEntry":"app run","artifacts":["app.go"],"interfaces":"Command arguments","stateBoundary":"No durable state","risk":"Invalid input","dod":[{"id":"contract","description":"Valid and invalid inputs satisfy their outcomes"}],"checks":[{"id":"tests","goal":"Verify the public command"}],"rollback":"Revert command","recovery":"Retry original source","handoff":"Record command outcomes","contextCost":"One command"}]}`
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement+"\n## 方案\n\n```formal-gates-plan\n"+plan+"\n```\n")
	preview, err := facade.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	save := func(path string, preview facade.IntakePreview) {
		t.Helper()
		data, err := json.Marshal(preview.IntakeCandidate)
		if err != nil {
			t.Fatal(err)
		}
		putJSON(t, path, string(data))
	}
	candidate := filepath.Join(root, "original-intake.json")
	save(candidate, preview)
	server, _, _ := startPanelServer(t, Backend{Root: root, Home: home})
	window, err := server.NewWindow(root, candidate, "", "")
	if err != nil {
		t.Fatal(err)
	}
	read := func(id string) map[string]any {
		t.Helper()
		return bodyJSON(t, panelGet(t, server, "/api/window?window="+id))
	}
	view := read(window.ID)
	var actual protocol.FlowProgress
	body, _ := json.Marshal(view["flow"])
	if err := json.Unmarshal(body, &actual); err != nil || actual.PlanConfirmed || actual.PlanSource != "draft" || len(actual.DevelopmentBatches) != 1 || actual.DevelopmentBatches[0].ID != "command" || actual.PlanRevision != preview.Flow.PlanRevision {
		t.Fatalf("window lost the real intake proposal: %+v %v", actual, err)
	}
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement+"\n## 方案\n\n```formal-gates-plan\n"+strings.Replace(plan, `"id":"command"`, `"id":"updated-command"`, 1)+"\n```\n")
	if stale := read(window.ID); stale["superseded"] != true || stale["flow"] != nil {
		t.Fatal("changed material displayed the superseded route", stale)
	}
	fresh, err := facade.PrepareIntake(root, "requirements.md", "", nil, true)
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
