package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// TestProjectGateJoinsRouteCandidatesAndGateMaterial proves that a gate saved in
// the project gate layer joins the route the adopted plan binds and that its
// project content is the rule block of the gate worker material.
func TestProjectGateJoinsRouteCandidatesAndGateMaterial(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	_, projectDir := settings.GateDirs(root, home)
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "project-docs.md"), []byte("Project documentation gate rules\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d := startValidationDriverAt(t, root, fixtureProvider, nil)
	plan := commandPlan()
	passPreDevelopmentReviews(t, d, plan, review.ProductReview)
	var readiness string
	for id, pending := range d.run.PendingActions {
		if pending.ReviewSeries == review.StartReadiness {
			readiness = id
		}
	}
	operation, err := fixtureExecution(t, d.f, readiness)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := readWorkerMaterial(operation.Material)
	if err != nil || !slices.Contains(issued.Input.AvailableRouteCandidates, "project-docs") {
		t.Fatalf("readiness material omitted the current project gate: %v (%v)", issued.Input.AvailableRouteCandidates, err)
	}
	passPreDevelopmentReviews(t, d, plan, review.StartReadiness)
	d.adoptPlan()
	if !d.run.Review.RouteConfirmed || !slices.Contains(d.run.Review.SelectedGates, "project-docs") || !slices.Contains(d.run.Review.SelectedGates, "implementation-quality-gate") {
		t.Fatalf("route gates = %v, want the project gate beside package gates", d.run.Review.SelectedGates)
	}

	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: d.f.runID, Handler: "engine.gate.v3", Provider: fixtureProvider, Pending: workflow.PendingAction{ActionID: "gate-action", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: validationDocument}, Validation: &workflow.ValidationInput{Gate: &workflow.GateInput{Gate: "project-docs"}}}
	ref, _, err := d.f.workerMaterial(driverState(t, d), input)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(ref.Path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(material.Prompt, "[门职责]\nProject documentation gate rules") {
		t.Fatalf("gate material lacks the project gate rules: %s", material.Prompt)
	}
}

func TestPlanAdoptionBindsTheCurrentGateCatalogue(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := startValidationDriver(t, nil)
	passPreDevelopmentReviews(t, d, commandPlan())
	_, project := settings.GateDirs(d.f.root, home)
	writeGateBody(t, project, "new-review", "New review requirements")
	d.adoptPlan()
	if !d.run.Review.RouteConfirmed || !slices.Contains(d.run.Review.SelectedGates, "new-review") {
		t.Fatalf("adopted route gates = %v, want the gate catalogue current at adoption", d.run.Review.SelectedGates)
	}
}
