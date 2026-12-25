package app

import (
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

// Revisions derive child work from each child's own plan without numbered choices.
func TestRequirementPreparationDerivesChildWork(t *testing.T) {
	requireEndToEnd(t)
	master := nativeMasterDriver(t)
	plan := splitCommandPlan()
	passPreDevelopmentReviews(t, master, plan)
	master.adoptPlan()
	master.drive()
	originalChildren := map[string]*workflow.State{}
	for _, id := range driverState(t, master).SliceChildren {
		f, err := testDependencies().Open(master.f.root, id)
		if err != nil {
			t.Fatal(err)
		}
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		child := &validationDriver{t: t, f: f, run: run, git: f.vcs}
		child.drive()
		originalChildren[id] = driverState(t, child)
	}
	barrier, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := master.f.SubmitConversationControl(host.Call{}, barrier); err != nil {
		t.Fatal(err)
	}
	before := driverState(t, master)
	intake, err := intakeFiles{}.capture(master.f.root, before.CurrentIntakeConfirmation())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveIntake(master.f.stateDir, intake); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run, err := master.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	input := RequirementChangeInput{
		Classification: workflow.RequirementClassificationPreserved,
		Impact:         workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"all child work remains valid"}},
	}
	obligations := 0
	for _, child := range run.RequirementChildren {
		obligations += len(child.WorkDecisions)
		input.Children = append(input.Children, ChildChoice{Route: workflow.RequirementWorkCarry, Receipt: workflow.RequirementWorkCarry, Candidate: workflow.RequirementWorkCarry, Reason: "unchanged child material meaning"})
	}
	t.Logf("established children=%d child work obligations=%d", len(input.Children), obligations)
	if len(input.Children) != 2 || obligations != 2 {
		t.Fatal("fixture must have two current child development obligations")
	}
	candidate, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &input})
	if err != nil {
		t.Fatal("public revision without per-child numbered work choices:", err)
	}
	pkg := candidate.Event.Request.Package
	if pkg.RedoRoute || pkg.RedoTopology || pkg.RedoStartReadiness {
		t.Fatal("preserved revision reopens the split plan")
	}
	for _, child := range pkg.Children {
		for _, work := range child.WorkDecisions {
			if work.Disposition != workflow.RequirementWorkCarry || work.Reason == "" {
				t.Fatal("child work was not derived", work)
			}
		}
	}
	// Changing AC-001 redoes the work that implements it in both child plans.
	document := strings.ReplaceAll(validationDocument, "正常输入成功，错误输入拒绝。", "正常输入成功并输出诊断，错误输入拒绝。")
	if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	changedInput := input
	changedInput.Classification = workflow.RequirementClassificationChanged
	changed, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &changedInput})
	if err != nil {
		t.Fatal(err)
	}
	changedPkg := changed.Event.Request.Package
	if !reflect.DeepEqual(changedPkg.Impact.ChangedPoints, []string{"AC-001"}) || !changedPkg.RedoTopology || !changedPkg.RedoStartReadiness {
		t.Fatal("changed requirement did not derive its exact impact and redo", changedPkg)
	}
	for _, child := range changedPkg.Children {
		want := workflow.RequirementWorkRedo
		for _, work := range child.WorkDecisions {
			if work.Disposition != want {
				t.Fatal("child's own plan was not used", child.SliceID, work)
			}
		}
	}
	if required, err := master.f.requirementNeedsUserWindow(before, changedPkg); err != nil || required {
		t.Fatal("derived child redo was treated as a deviation", required, err)
	}
	if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	deviating := input
	deviating.Children = append([]ChildChoice(nil), input.Children...)
	deviating.Children[0].Work = []WorkChoice{{Disposition: workflow.RequirementWorkRedo}}
	if _, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &deviating}); err == nil || !strings.Contains(err.Error(), "needs its reason") {
		t.Fatal("unreasoned child deviation was accepted", err)
	}
	deviating.Children[0].Work[0].Reason = "replace the ongoing child implementation"
	deviation, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &deviating})
	if err != nil {
		t.Fatal(err)
	}
	if required, err := master.f.requirementNeedsUserWindow(before, deviation.Event.Request.Package); err != nil || !required {
		t.Fatal("discarding ongoing child progress skipped the user's window", required, err)
	}
	if _, _, err := master.f.SubmitConversationControl(host.Call{}, deviation); err == nil {
		t.Fatal("conversation bypassed protection for ongoing child work")
	}
	unchanged := driverState(t, master)
	if !reflect.DeepEqual(before, unchanged) {
		t.Fatal("rejected deviation changed authoritative state")
	}
	accepted, _, err := master.f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil {
		t.Fatal(err)
	}
	after := driverState(t, master)
	if !after.RouteConfirmed || !reflect.DeepEqual(before.Topology, after.Topology) || !reflect.DeepEqual(before.SliceChildren, after.SliceChildren) {
		t.Fatal("preserved revision discarded the original split plan")
	}
	reopened, err := testDependencies().Open(master.f.root, master.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	replay, _, err := reopened.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || !reflect.DeepEqual(accepted, replay) {
		t.Fatal("recovery lost the original revision acceptance", err)
	}
	for _, choice := range pkg.Children {
		child, err := testDependencies().Open(master.f.root, choice.ChildRunID)
		if err != nil {
			t.Fatal(err)
		}
		state, err := child.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if state.State.RequirementRevision() != pkg.CandidateRevision || !state.State.RouteConfirmed || !reflect.DeepEqual(state.State.CurrentIntakeConfirmation(), pkg.Intake) {
			t.Fatal("parent adoption did not carry the child revision, material receipt and route")
		}
		for _, work := range choice.WorkDecisions {
			original, exists := originalChildren[choice.ChildRunID].DispatchBindings[work.Work.ActionID]
			if !exists || !reflect.DeepEqual(state.State.DispatchBindings[work.Work.ActionID], original) {
				t.Fatal("carried child changed the original dispatch binding", work.Work.ActionID)
			}
		}
	}
}
