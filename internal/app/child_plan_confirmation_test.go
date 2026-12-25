package app

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

func TestChildPlanReevaluationReusesConfirmedContract(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	master := nativeMasterAt(t, root, base, nil, &workflow.FlowSelection{Disabled: []string{"product-review", "start-readiness"}})
	refreshValidationPlan(master, splitCommandPlan())
	master.adoptPlan()
	master.drive()
	f, err := testDependencies().Open(root, master.run.SliceChildren["lane-core"])
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, revision: master.revision, git: f.vcs}
	child.drive()
	initial := driverState(t, child)
	if !initial.RouteConfirmed || initial.InheritedDevelopmentPlan() == nil {
		t.Fatal("child lacks its initial inherited plan")
	}
	slice := initial.SliceChild.SliceID
	masterPlan := driverState(t, master).ReadinessProposal()
	readopt := func(document string, proposal *plan.GranularityReview) {
		t.Helper()
		confirmValidationDocument(master, "", nil, document, true)
		refreshValidationPlan(master, proposal)
		master.drive()
		if driverState(t, master).SliceChildren[slice] != child.f.runID {
			t.Fatal("retaining the slice's topology changed its run identity")
		}
		child.revision = master.revision
		child.reopen()
		child.drive()
	}
	checkReused := func(before *workflow.State) {
		t.Helper()
		after := driverState(t, child)
		if !after.RouteConfirmed || !reflect.DeepEqual(before.AcceptedPlan, after.AcceptedPlan) || after.RequirementRevision() != master.revision {
			t.Fatal("the unchanged projected plan failed to resume with its original confirmation and new requirement")
		}
		for id, ask := range after.PendingAsks {
			if _, existed := before.PendingAsks[id]; !existed && ask.Control == workflow.ControlSelectRoute {
				t.Fatal("reevaluating the same plan issued another confirmation", id)
			}
		}
	}
	readopt(validationDocument+"\n", masterPlan)
	checkReused(initial)

	restored := driverState(t, master).ReadinessProposal()
	for i := range masterPlan.Batches {
		batch := &masterPlan.Batches[i]
		if batch.Owner == slice {
			batch.Deliverable += "; include the confirmed input diagnostics"
			masterPlan.Notes = append(masterPlan.Notes, plan.PlanNote{Batch: batch.ID, Reason: "The changed input diagnostics belong to the same slice and dependencies."})
			restored.Notes = append(restored.Notes, plan.PlanNote{Batch: batch.ID, Reason: "The unchanged confirmed requirement already covers input diagnostics."})
		}
	}
	readopt(validationDocument+"\n\n", masterPlan)
	old := child.run.PendingAsks[askPosition(t, child.run, workflow.ControlSelectRoute)-1]
	before := driverState(t, child)
	readopt(validationDocument+"\n\n\n", restored)
	checkReused(before)
	for _, ask := range child.run.PendingAsks {
		if ask.RequestID == old.RequestID {
			t.Fatal("an unanswered confirmation for the superseded plan still blocks the current plan")
		}
	}

	readopt(validationDocument+"\n\n\n\n", masterPlan)
	position := askPosition(t, child.run, workflow.ControlSelectRoute)
	candidate, err := child.f.PrepareControl(ControlInput{Ask: position, Choice: "approve"})
	if err != nil || candidate.Event.RouteDecision() == nil || !reflect.DeepEqual(candidate.Run.Review.ReadinessProposal, initial.InheritedDevelopmentPlan()) {
		t.Fatal("the changed child plan did not display the original contract alongside its replacement", err)
	}
	if _, child.run, err = submitControlWithHost(t, child.f, candidate); err != nil {
		t.Fatal(err)
	}
	changed := driverState(t, child)
	if !changed.RouteConfirmed || changed.AcceptedPlan.Current == initial.AcceptedPlan.Current {
		t.Fatal("the changed child contract did not take effect after confirmation")
	}

	readopt(validationDocument+"\n\n\n\n\n", masterPlan)
	checkReused(changed)
	child.reopen()
	child.drive()
	checkReused(changed)

	for i := range masterPlan.Batches {
		if batch := &masterPlan.Batches[i]; batch.Owner == slice {
			batch.Risk += "; diagnostics may expose input"
			masterPlan.Notes = append(masterPlan.Notes, plan.PlanNote{Batch: batch.ID, Reason: "The risk description names the diagnostics."})
		}
	}
	readopt(validationDocument+"\n\n\n\n\n\n", masterPlan)
	described := driverState(t, child)
	if !described.RouteConfirmed || described.ReadinessProposal() == nil || described.AcceptedPlan.Current == changed.AcceptedPlan.Current {
		t.Fatal("a changed description did not reach the child plan without a decision")
	}
	for id, ask := range described.PendingAsks {
		if ask.Control == workflow.ControlSelectRoute && !ask.Resolved {
			t.Fatal("a changed description asked the child for confirmation", id)
		}
	}
}

func TestChildReplanAtSameRequirementAppliesOriginalWorkDecision(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, scenario := range []struct {
		name         string
		changesBatch bool
	}{
		{name: "reconfirm"},
		{name: "change-batch", changesBatch: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			replanChildAtSameRequirement(t, scenario.changesBatch)
		})
	}
}

func replanChildAtSameRequirement(t *testing.T, changesBatch bool) {
	t.Helper()
	root := t.TempDir()
	baseSnapshot := snapshotRepoCommits(t, root)[0]
	master := startValidationDriverAtVCS(t, root, fixtureProvider, nil, baseSnapshot, nil)
	passPreDevelopmentReviews(t, master, splitCommandPlan())
	master.adoptPlan()
	master.drive()
	f, err := testDependencies().Open(root, master.run.SliceChildren["lane-core"])
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, revision: master.revision, git: f.vcs}
	child.drive()
	action, input := planBatchAction(child, "command")
	base := driverState(t, child).RequirementRevision()
	run, err := master.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var choices []ChildChoice
	for _, current := range run.RequirementChildren {
		choice := ChildChoice{
			Route: workflow.RequirementWorkCarry, Candidate: workflow.RequirementWorkCarry,
			Receipt: workflow.RequirementWorkCarry, Reason: "This revision retains the confirmed slice and its obligations.",
		}
		if current.ChildRunID == child.f.runID {
			choice.Route = workflow.RequirementWorkRedo
			choice.Reason = "Reevaluate this slice's route and restart the command batch after reviewing the same requirements."
			choice.Work = make([]WorkChoice, len(current.WorkDecisions))
			found := false
			for i, work := range current.WorkDecisions {
				if work.Work.ActionID == action {
					choice.Work[i] = WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: choice.Reason}
					found = true
				}
			}
			if !found {
				t.Fatal("the original child work is missing from the bound decision")
			}
		}
		choices = append(choices, choice)
	}
	change := RequirementChangeInput{Children: choices}
	proposal := driverState(t, master).ReadinessProposal()
	if changesBatch {
		change.Impact.ChangedItems = []string{"Report the original command input alongside the diagnostics"}
		for i := range proposal.Batches {
			batch := &proposal.Batches[i]
			if batch.ID == "command" {
				batch.Deliverable += "; report the command input alongside the diagnostics"
				proposal.Notes = append(proposal.Notes, plan.PlanNote{Batch: batch.ID, Reason: change.Impact.ChangedItems[0]})
			}
		}
	}
	replan, err := master.f.PrepareReplan(change)
	if err != nil {
		t.Fatal(err)
	}
	if _, master.run, err = submitControlWithHost(t, master.f, replan); err != nil {
		t.Fatal(err)
	}
	if changesBatch {
		refreshValidationPlan(master, proposal)
		master.drive()
	}
	if !reflect.DeepEqual(run.Review.Topology, master.run.Review.Topology) || !reflect.DeepEqual(run.SliceChildren, master.run.SliceChildren) {
		t.Fatal("replanning under the same requirements changed the confirmed split or its identities")
	}
	child.reopen()
	child.drive()
	if changesBatch {
		candidate, err := child.f.PrepareControl(ControlInput{Ask: askPosition(t, child.run, workflow.ControlSelectRoute), Choice: "approve"})
		if err != nil || candidate.Event.RouteDecision() == nil || candidate.Run.Review.ReadinessProposal == nil {
			t.Fatal("replanning did not offer the changed child development contract", err)
		}
		if _, child.run, err = submitControlWithHost(t, child.f, candidate); err != nil {
			t.Fatal(err)
		}
		child.drive()
	}
	if state := driverState(t, child); state.RequirementRevision() != base || !state.RouteConfirmed {
		t.Fatal("reconfirming the same route changed the confirmed source or asked again")
	}
	newAction, newInput := planBatchAction(child, "command")
	if newAction == action || newInput.Binding.Task == input.Binding.Task {
		t.Fatal("the child's confirmed REDO left the old command dispatch current")
	}
}
