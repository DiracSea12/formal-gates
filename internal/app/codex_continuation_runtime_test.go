package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/vcs"
)

// This optional setup reuses the accepted development preparation fixture.
// The stock host and the production consumer execute the two native turns.
func TestCodexPrepareContinuationFixture(t *testing.T) {
	dependencies := testDependencies()
	base := os.Getenv("FORMAL_GATES_CODEX_ADMISSION_OUTPUT")
	if base == "" || os.Getenv("FORMAL_GATES_CODEX_ADMISSION_PREPARE") == "" {
		t.Skip("requires the explicitly authorized native continuation fixture")
	}
	var fixture struct{ Root string }
	body, err := os.ReadFile(filepath.Join(base, "fixture.json"))
	if err != nil || json.Unmarshal(body, &fixture) != nil {
		t.Fatal("original fixture is unavailable", err)
	}
	f, err := dependencies.Open(fixture.Root, "native-codex")
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: run.IntakeConfirmationReceipt.RequirementRevision, provider: "codex", git: vcs.New(fixture.Root, nil)}
	plan := commandPlan()
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check the complete native fixture source after an edit"}, {ID: "project-build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the complete native fixture project"}}
	passPreDevelopmentReviews(t, d, plan)

	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, _ := d.action("engine.development.batch.v6")
	material := d.run.WorkerMaterials[action]
	value, err := readWorkerMaterial(material)
	if err != nil || !value.ReadOnly {
		t.Fatal("original read-only preparation was not issued", err)
	}
	commands := []string{"go vet ./...", "go build -o " + filepath.ToSlash(filepath.Join(base, "native-command.exe")) + " ."}
	data, _ := json.Marshal(map[string]any{"action": action, "attempt": material.AttemptID, "material": material, "commands": commands})
	if err := os.WriteFile(filepath.Join(base, "continuation.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}
