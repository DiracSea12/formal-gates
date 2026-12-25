package app

import (
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestPreservedRequirementContinuesPreparedDevelopment(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	configureFlowNodes(t, root, "start-readiness", "product-review", "qa", "gate", "repair")
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{
		Root: root, ArtifactRoot: root,
		Request: StartRequest{
			RunID: "preserved-development", BaseSnapshot: base,
			IntakeConfirmationReceipt: intake.IntakeCandidate,
		},
		Admission: testAdmission(t, root, "target-1", "sha256:package", fixtureProvider),
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision}
	d.drive()
	prepare, preparation := d.action("engine.development.plan.v1")
	proposal := commandPlan()
	proposal.Batches[0].Checks[0].Command = "go build ."
	proposal.Batches[0].Checks[1].Command = "go test -timeout=0 -count=1 ."
	d.business(prepare, workflow.ValidationResult{Binding: preparation.Binding, Status: "PASS", GranularityReview: proposal})
	d.adoptPlan()
	d.drive()
	developer, originalInput := planBatchAction(d, "command")
	original := driverState(t, d)
	if !d.run.FlowProgress.PlanConfirmed || !d.run.Review.RouteConfirmed || original.AcceptedPlan == nil || original.AcceptedPlan.SourceAction != prepare {
		t.Fatal("the original preparation did not become the confirmed development plan")
	}
	issued := original.PendingActions()[developer]
	material := d.run.WorkerMaterials[developer]
	originalMaterial, _, err := worker.ReadMaterialFile(material.Path, material.Digest)
	if err != nil || originalMaterial.Input.Pending != issued || originalMaterial.Input.RequirementDocument.Content != validationDocument {
		t.Fatal("the original issued developer has no readable bound work material", err)
	}

	request, err := f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "requirements.md")
	document := []byte(validationDocument + "\n")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	change, err := f.PrepareControl(ControlInput{
		Request: workflow.ControlRequestRequirementChange,
		Ask:     askPosition(t, d.run, workflow.ControlRequestRequirementChange),
		Requirement: &RequirementChangeInput{
			Classification: workflow.RequirementClassificationPreserved,
			Impact: workflow.RequirementImpact{
				ChangedItems: []string{"document formatting"},
				CarryReasons: []string{"The requirements and development contract remain unchanged."},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pkg := change.Event.Request.Package
	if pkg == nil || pkg.Classification != workflow.RequirementClassificationPreserved || pkg.CandidateRevision == original.RequirementRevision() || pkg.RedoStartReadiness || pkg.RedoProductReview || pkg.RedoRoute || pkg.RedoTopology {
		t.Fatal("the prepared decision does not carry the plan across a new document revision", pkg)
	}
	accepted, confirmed, err := f.SubmitConversationControl(host.Call{}, change)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the material-only requirement revision was not accepted", accepted, err)
	}
	d.run = confirmed
	d.reopen()
	d.drive()
	current := driverState(t, d)
	if current.RequirementRevision() != pkg.CandidateRevision || !d.run.FlowProgress.PlanConfirmed || !d.run.Review.RouteConfirmed || current.AcceptedPlan == nil ||
		current.AcceptedPlan.Current != original.AcceptedPlan.Current || current.AcceptedPlan.SourceAction != prepare {
		t.Fatal("reopening did not preserve the accepted revision, route and original plan")
	}
	for _, pending := range current.PendingActions() {
		if pending.Step == "development.plan" {
			t.Errorf("the preserved revision issued new development preparation: %s", pending.ActionID)
		}
	}
	if current.PendingActions()[developer] != issued || current.DispatchBindings[developer] != originalInput.Binding {
		t.Fatal("the preserved revision replaced the original development dispatch")
	}
	originalAttempt := original.ActiveAttempts()[issued.Task]
	operation, err := fixtureExecution(t, d.f, developer)
	if err != nil || operation.Kind != workflow.ExecutionStart || operation.Ref.RunID != d.run.RunID || operation.Ref.Task != issued.Task ||
		operation.Ref.AttemptID != originalAttempt.ID || operation.Ref.Generation != originalAttempt.Generation {
		t.Fatal("the preserved revision prevented the original development Start", operation.Ref, operation.Kind, err)
	}
	carried := d.run.WorkerMaterials[developer]
	input, _, err := worker.ReadMaterialFile(operation.Material.Path, operation.Material.Digest)
	if err != nil || operation.Material != carried || input.Input.Pending != issued || input.Input.RequirementDocument.Content != string(document) ||
		input.Input.Validation == nil || input.Input.Validation.Binding != originalInput.Binding || !reflect.DeepEqual(input.Input.Validation.Development, originalInput.Development) {
		t.Fatal("the signed Start lost the accepted document or the carried development contract", err)
	}

	implementation := `package main

import "os"

func main() {
	if len(os.Args) != 3 || os.Args[1] != "run" || os.Args[2] != "valid" {
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(filepath.Join(originalInput.Workspace.Path, "app.go"), []byte(implementation), 0o600); err != nil {
		t.Fatal(err)
	}
	d.recordBusinessResult(developer, workflow.ValidationResult{Binding: originalInput.Binding, Status: "PASS", Development: batchEvidence(originalInput)})
	d.drive()
	completed := driverState(t, d)
	result := completed.Results[developer]
	if result.Execution != operation.Ref || result.Validation == nil || result.Validation.Status != "PASS" || result.Validation.Binding != originalInput.Binding ||
		completed.PendingActions()[developer].ActionID != "" || completed.DevelopmentSnapshot() == "" {
		t.Fatal("the original development result did not advance to its accepted snapshot", result)
	}
}
