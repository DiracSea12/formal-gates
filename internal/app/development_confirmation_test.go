package app

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

// Requirement replacement retires the proposed plan and prepares a current one
// without losing its source evidence or replay authority.
func TestRequirementChangeRetiresPendingPlanConfirmation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	configureFlowNodes(t, root, "product-review", "start-readiness", "qa", "gate", "repair")
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "development-confirmation", BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate}, Admission: testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run}
	d.drive()
	originalAction, originalInput := d.action("engine.development.plan.v1")
	d.business(originalAction, workflow.ValidationResult{Binding: originalInput.Binding, Status: "PASS", GranularityReview: commandPlan()})
	original := driverState(t, d)
	originalResult := original.Results[originalAction]
	var pending []string
	for id, ask := range original.PendingAsks {
		if !ask.Resolved {
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 || d.run.Review.PlanProposal == nil {
		t.Fatal("the prepared plan was not offered")
	}
	document := strings.Replace(validationDocument, "正常输入成功", "正常输入返回 HI", 1)
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	choices := make([]WorkChoice, len(d.run.RequirementWork))
	for i := range choices {
		choices[i] = WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "The changed output requires a current implementation plan"}
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationChanged, Redo: []string{"route"}, Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"public command output"}, TransitiveImpacts: []string{"development plan"}}}})
	if err != nil {
		t.Fatal(err)
	}
	{
		event := candidate.Event
		request := *event.Request
		pkg := *request.Package
		request.Package, event.Request = &pkg, &request
		pkg.RedoRoute = false
		before, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := submitFixtureEvent(t, d.f, event); err == nil || !strings.Contains(err.Error(), "must also redo route") {
			t.Fatalf("missing plan refresh was not rejected: %v", err)
		}
		after, err := d.f.engine.Load()
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("rejected revision changed state", err)
		}
	}
	accepted, changed, err := submitControlWithHost(t, d.f, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Revision != candidate.Run.Revision+1 || changed.PendingRequirementAsk != nil || len(changed.PendingAsks) != 0 {
		t.Fatal("complete revision did not atomically retire its pending decisions")
	}
	d.run = changed
	state := driverState(t, d)
	for _, id := range pending {
		want := original.PendingAsks[id]
		want.Resolved = true
		if !reflect.DeepEqual(state.PendingAsks[id], want) {
			t.Fatal("retirement changed the original Ask")
		}
	}
	if !reflect.DeepEqual(state.ObsoleteResults[originalAction], workflow.WorkerResultHistory{originalResult}) {
		t.Fatal("retirement changed the original result")
	}
	d.drive()
	freshAction, freshInput := d.action("engine.development.plan.v1")
	if freshAction == originalAction || freshInput.Binding.Task == originalInput.Binding.Task || freshInput.Binding.Generation <= originalInput.Binding.Generation || freshInput.Binding.RequirementRevision != candidate.Event.Request.Package.CandidateRevision {
		t.Fatal("replacement preparation lost its new binding")
	}
	material := d.run.WorkerMaterials[freshAction]
	d.reopen()
	replay, replayed, err := submitControlWithHost(t, d.f, candidate)
	if err != nil || !reflect.DeepEqual(replay, accepted) || !reflect.DeepEqual(replayed.WorkerMaterials, d.run.WorkerMaterials) {
		t.Fatal("replay changed preparation", err)
	}
	d.drive()
	if d.run.WorkerMaterials[freshAction] != material || len(d.run.WorkerMaterials) != 1 || len(d.run.PendingAsks) != 0 || d.run.Validation.Document.Content != document {
		t.Fatal("recovery changed current preparation")
	}
	plan := commandPlan()
	plan.Batches[0].Deliverable = "Command returns HI for valid input and rejects invalid input"
	d.business(freshAction, workflow.ValidationResult{Binding: freshInput.Binding, Status: "PASS", GranularityReview: plan})
	for _, ask := range d.run.PendingAsks {
		if ask.Control != workflow.ControlReviewFindingDecision {
			t.Fatal("plan opened a separate topology confirmation")
		}
	}
	d.adoptPlan()
	state = driverState(t, d)
	if !state.RouteConfirmed || state.ReadinessProposal() == nil || !reflect.DeepEqual(state.ReadinessProposal().Batches, plan.Batches) {
		t.Fatal("adoption did not bind the current plan")
	}
	if requested, err := d.f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("adopted plan asked again", err)
	}
}
