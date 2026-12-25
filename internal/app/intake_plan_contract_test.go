package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
)

func TestIntakeRejectsRouteMissingFullBuildContract(t *testing.T) {
	root := t.TempDir()
	plan := commandPlan()
	for i := range plan.Batches {
		plan.Batches[i].Checks = []developmentplan.DevelopmentCheck{{ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Run project tests"}}
	}
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(planDocument(t, plan)), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := PrepareIntake(root, "requirements.md", "", nil, true)
	if err == nil || !strings.Contains(err.Error(), "FULL_BUILD") || !strings.Contains(err.Error(), plan.Batches[0].ID) {
		t.Fatal("intake accepted a route the technical review contract rejects", err)
	}
	content := []byte(planDocument(t, plan))
	// Frozen receipts are read by byte identity. A stricter precheck contract
	// must not invalidate the unchanged source of an already reviewed plan.
	original := &IntakeConfirmationReceipt{RequirementSource: "requirements.md", RequirementRevision: RequirementContentRevision(content)}
	original.Artifacts = []IntakeArtifact{{Path: "requirements.md", Revision: original.RequirementRevision}}
	if _, err := (intakeFiles{}).prepareConfirmed(root, original, true); err != nil {
		t.Fatal("reading an unchanged frozen source reapplied new-candidate validation", err)
	}
	plan.Batches[0].Checks = append(plan.Batches[0].Checks, developmentplan.DevelopmentCheck{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the project"})
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(planDocument(t, plan)), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil || len(preview.Flow.DevelopmentBatches) != len(plan.Batches) {
		t.Fatal("valid route failed the same intake contract", err)
	}
}
