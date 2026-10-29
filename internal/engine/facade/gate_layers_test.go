package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// TestProjectGateJoinsRouteCandidatesAndGateMaterial proves that a gate saved in
// the project gate layer is offered by the engine's route selection and that its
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
	d := startValidationDriverAt(t, root, DefaultProvider, nil)
	passPreDevelopmentReviews(t, d, commandPlan())
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "one cohesive command"}})
	if offered, err := d.f.RequestWorkflowChoice(); err != nil || !offered {
		t.Fatal("route selection was not offered", offered, err)
	}
	run, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	ask := run.PendingAsks[askPosition(t, run, protocol.ControlSelectRoute)-1]
	if !slices.Contains(ask.RouteGates, "project-docs") || !slices.Contains(ask.RouteGates, "implementation-quality-gate") {
		t.Fatalf("route candidates = %v, want the project gate beside package gates", ask.RouteGates)
	}

	catalog, err := gateCatalog(d.f.admission.Target, d.f.root)
	if err != nil {
		t.Fatal(err)
	}
	input := protocol.WorkerInput{InputCodec: protocol.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: d.f.runID, Handler: "engine.gate.v3", Provider: DefaultProvider, Pending: protocol.PendingAction{ActionID: "gate-action", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: validationDocument}, Validation: &protocol.ValidationInput{Gate: &protocol.GateInput{Gate: "project-docs"}}}
	ref, err := d.f.workerMaterial(input, catalog, true)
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

func TestRouteConfirmationRejectsGateCatalogueChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := startValidationDriver(t, nil)
	passPreDevelopmentReviews(t, d, commandPlan())
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "one cohesive command"}})
	if offered, err := d.f.RequestWorkflowChoice(); err != nil || !offered {
		t.Fatalf("route request: %v, %v", offered, err)
	}
	run, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlSelectRoute), Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	_, project := settings.GateDirs(d.f.root, home)
	writeGateBody(t, project, "new-review", "New review requirements")
	before := readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))
	if _, _, err := submitControlWithHost(t, d.f, candidate); err == nil || !strings.Contains(err.Error(), "gate") {
		t.Fatalf("stale route accepted: %v", err)
	}
	if after := readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json")); !bytes.Equal(before, after) {
		t.Fatal("stale route changed run state")
	}
}
