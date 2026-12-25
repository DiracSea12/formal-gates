package app

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

// A dependent workspace consumes the gated merge prefix while an unrelated
// child is still running. Reopening uses the same child and workspace proofs.
func TestSplitWorkspaceDependencyStartsFromGatedMergeWithoutWaitingForSibling(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := dependencyMaster(t, true)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(master.f.root, home, "project", driverState(t, master).ConfigurationName(), nil, func(value *settings.Configuration) error {
		value.FlowSelection = nil
		value.QAModes = []string{"blackbox"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	master.drive()
	design, designInput := master.action("engine.qa.design.v6")
	manifest := simpleManifest(designInput)
	master.business(design, workflow.ValidationResult{Binding: designInput.Binding, Status: "PASS", Manifest: &manifest})
	master.drive()
	reviewer, reviewInput := master.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	master.business(reviewer, workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &approved})
	master.drive()
	parent := driverState(t, master)
	if len(parent.SliceChildren) != 2 || parent.SliceChildren["core"] == "" || parent.SliceChildren["slow"] == "" || parent.SliceChildren["dependent"] != "" {
		t.Fatal("creation did not release exactly the dependency-free frontier", parent.SliceChildren)
	}
	var dependentPlan workflow.ChildPreparation
	for _, child := range parent.ChildCreation.Children {
		if child.SliceID == "dependent" {
			dependentPlan = child
		}
	}
	dependentResource := parent.NativeResources[dependentPlan.ResourceID]
	if _, err := os.Stat(dependentResource.Path); !os.IsNotExist(err) {
		t.Fatal("dependent physical workspace exists before its predecessor merge", err)
	}
	child := openDependencyChild(t, master, "core")
	finishDependencyChild(t, child)
	master.drive()
	parent = driverState(t, master)
	if parent.SliceChildren["dependent"] != "" || parent.DevelopmentSnapshot() != "" {
		t.Fatal("dependent bypassed the merge gate or partial merge became final")
	}
	if len(parent.Validation.Waves) == 0 {
		t.Fatal("merged predecessor did not create its validation wave")
	}
	wave := parent.Validation.Waves[len(parent.Validation.Waves)-1]
	if !reflect.DeepEqual(wave.IntegratedSlices, []string{"core"}) || wave.Status != "COLLECTING" {
		t.Fatal("merge gate does not bind the actual integrated prefix", wave)
	}
	gate, input := master.gateAction("merge-gate")
	for _, pending := range master.run.ValidationInputs {
		if pending.Handler == "engine.qa.execution.v4" {
			t.Fatal("segment gate started final QA before all child sources were integrated")
		}
	}
	if input.Gate == nil || input.Gate.Candidate != wave.Candidate || len(input.Gate.Slices) != 1 || input.Gate.Slices[0].SliceID != "core" {
		t.Fatal("intermediate gate lacks its exact merge input", input.Gate)
	}
	issued, err := fixtureExecution(t, master.f, gate)
	if err != nil {
		t.Fatal(err)
	}
	material, err := readWorkerMaterial(issued.Material)
	if err != nil {
		t.Fatal(err)
	}
	if len(material.Input.SourceRefs) == 0 || len(material.Input.CheckResults) == 0 {
		t.Fatal("merge gate omitted its original child execution or checked source")
	}
	for _, source := range material.Input.SourceRefs {
		if source.Execution.RunID != child.f.runID || !source.ToolCalls {
			t.Fatal("merge gate received an unrelated child or lost source tools", source)
		}
	}
	master.reopen()
	master.drive()
	current := driverState(t, master)
	if len(current.Validation.Waves) == 0 {
		t.Fatal("reopening lost the unfinished merge validation wave")
	}
	if current.SliceChildren["dependent"] != "" || current.Validation.Waves[len(current.Validation.Waves)-1].ID != wave.ID {
		t.Fatal("reopening bypassed or duplicated the unfinished merge gate")
	}
	master.business(gate, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	master.drive()
	parent = driverState(t, master)
	if parent.SliceChildren["dependent"] != dependentPlan.RunID || parent.SliceChildren["slow"] == "" || parent.SliceReceipts[parent.SliceChildren["slow"]].Digest != "" {
		t.Fatal("dependent did not start independently of the running slow sibling", parent.SliceChildren)
	}
	proof, exists := parent.ChildWorkspaceProof(dependentPlan)
	if !exists || proof.Resource.Source != wave.Candidate.Identity || proof.Digest != wave.Candidate.Digest || proof.Resource.Identity != wave.Candidate.Identity {
		t.Fatal("dependent workspace did not start from the gated merge result", proof)
	}
	dependent := openDependencyChild(t, master, "dependent")
	if bytes, err := os.ReadFile(filepath.Join(dependent.f.vcs.Root(), "core.go")); err != nil || string(bytes) != "package main\n// core contribution\n" {
		t.Fatal("dependent workspace lost predecessor bytes", err)
	}
	state := driverState(t, dependent)
	if !state.RouteConfirmed || len(state.InheritedDevelopmentPlan().Batches[0].DependsOn) != 0 || state.InitialSnapshot != wave.Candidate.Identity {
		t.Fatal("dependent did not inherit the exact local plan and accepted start")
	}
	master.reopen()
	master.drive()
	if repeated := driverState(t, master); repeated.SliceChildren["dependent"] != dependentPlan.RunID || repeated.NativeResources[dependentPlan.ResourceID] != proof.Resource {
		t.Fatal("reopening replaced an established dependent workspace")
	}
	finishDependencyChild(t, dependent)
	slow := openDependencyChild(t, master, "slow")
	finishDependencyChild(t, slow)
	master.drive()
	if master.run.Validation.Candidate == nil {
		t.Fatalf("complete child set did not reach final validation: wait=%+v operator=%+v actions=%+v intents=%+v state=%s", master.run.Next.Wait, master.run.Next.Operator, master.run.PendingActions, master.run.AdapterIntents, master.f.stateDir)
	}
	for _, slice := range []string{"core", "slow", "dependent"} {
		if bytes, err := (vcs.ExecRunner{}).RunRaw(master.f.root, "git", nil, "show", master.run.Validation.Candidate.Identity+":"+slice+".go"); err != nil || string(bytes) != "package main\n// "+slice+" contribution\n" {
			t.Fatal("final merge lost child content", slice, err)
		}
	}
	passMainlineTargets(t, master)
	master.drive()
	if master.run.Status != "COMPLETE" {
		t.Fatal("segmented merge did not close final delivery", master.run.Status)
	}
}

func dependencyMaster(t *testing.T, gate bool) *validationDriver {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	selection := &workflow.FlowSelection{Disabled: []string{"qa"}}
	if !gate {
		selection.Disabled = append(selection.Disabled, "gate")
	}
	master := nativeMasterAt(t, root, base, nil, selection)
	saveVerificationRoute(t, master, "quality")
	adoptDependencyPlan(t, master, nil)
	return master
}

// adoptDependencyPlan splits the work into core, slow and dependent. Slices
// named in points implement only those requirement points.
func adoptDependencyPlan(t *testing.T, master *validationDriver, points map[string][]string) {
	t.Helper()
	plan := splitCommandPlan("core", "slow", "dependent")
	for i := range plan.Batches {
		batch := &plan.Batches[i]
		if batch.Owner != "master-merge" {
			batch.Artifacts = []string{batch.Owner + ".go"}
		}
		if batch.Owner == "dependent" {
			batch.DependsOn = []string{plan.Batches[0].ID}
		}
		batch.RequirementPoints = points[batch.Owner]
	}
	passPreDevelopmentReviews(t, master, plan)
	master.adoptPlan()
	master.drive()
}

func TestSplitWorkspaceDependencyHonorsDisabledGate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := dependencyMaster(t, false)
	finishDependencyChild(t, openDependencyChild(t, master, "core"))
	master.drive()
	parent := driverState(t, master)
	if parent.SliceChildren["dependent"] == "" || len(parent.Validation.Waves) != 0 {
		t.Fatal("disabled gate created a gate obligation or blocked a merged predecessor")
	}
	dependent := openDependencyChild(t, master, "dependent")
	if bytes, err := os.ReadFile(filepath.Join(dependent.f.vcs.Root(), "core.go")); err != nil || string(bytes) != "package main\n// core contribution\n" {
		t.Fatal("disabled gate lost the actual merged input", err)
	}
}

func TestSplitWorkspaceDependencyUsesItsAcceptedGatePrefix(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := dependencyMaster(t, true)
	finishDependencyChild(t, openDependencyChild(t, master, "core"))
	master.drive()
	if len(master.run.Validation.Waves) == 0 {
		t.Fatal("merged predecessor did not create its validation wave")
	}
	wave := master.run.Validation.Waves[len(master.run.Validation.Waves)-1]
	finishDependencyChild(t, openDependencyChild(t, master, "slow"))
	id, input := master.gateAction("merge-gate")
	master.recordBusinessResult(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	// Finish an already-ready native sibling before joining the new child.
	// This is the adapter/child-publication interruption boundary.
	for {
		if _, _, err := master.f.engine.Drive(runstate.Observation{}); err != nil {
			t.Fatal(err)
		}
		progress, err := master.f.driveNative(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !progress {
			break
		}
	}
	parent := driverState(t, master)
	if !parent.SliceEnteredMainline(parent.SliceChildren["slow"]) || parent.SliceChildren["dependent"] != "" {
		t.Fatal("did not reach the merged-sibling/unpublished-dependent boundary")
	}
	master.reopen()
	master.drive()
	parent = driverState(t, master)
	preparation, found := parent.CreationChildByRun(parent.SliceChildren["dependent"])
	proof, proven := parent.ChildWorkspaceProof(preparation)
	if !found || !proven || proof.Resource.Source != wave.Candidate.Identity || proof.Digest != wave.Candidate.Digest {
		t.Fatal("dependent used an ungated sibling prefix instead of its accepted dependency candidate", proof)
	}
}

func TestSplitWorkspaceDependencyUsesMainlineRepairCandidate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	repairDependencyDelivery(t, false)
}

func TestSplitWorkspaceDependencyKeepsAcceptedRepairWhenGateCloses(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	repairDependencyDelivery(t, true)
}

func repairDependencyDelivery(t *testing.T, closeGate bool) {
	t.Helper()
	master := dependencyMaster(t, true)
	finishDependencyChild(t, openDependencyChild(t, master, "core"))
	master.drive()
	id, input := master.gateAction("merge-gate")
	master.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "core output ordering needs correction"}}})
	master.drive()
	if len(master.run.Validation.Waves) == 0 {
		t.Fatal("failed merge gate did not retain its validation wave")
	}
	wave := master.run.Validation.Waves[len(master.run.Validation.Waves)-1]
	var finding string
	for id, value := range master.run.Validation.Findings {
		if value.WaveID == wave.ID {
			finding = id
		}
	}
	resolveGateFinding(master, finding, wave.ID)
	if driverState(t, master).SliceChildren["dependent"] != "" {
		t.Fatal("failed merge gate released its dependent before repair")
	}
	id, input = master.action("engine.repair.v7")
	const repaired = "package main\n// core contribution\n// corrected ordering\n"
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "core.go"), []byte(repaired), 0600); err != nil {
		t.Fatal(err)
	}
	master.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"core.go"}, Summary: "Correct the documented ordering in the mainline contribution"}})
	if closeGate {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := settings.EditConfiguration(master.f.root, home, "project", driverState(t, master).ConfigurationName(), nil, func(value *settings.Configuration) error {
			value.FlowSelection = &workflow.FlowSelection{Disabled: []string{"qa", "gate"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	master.drive()
	parent := driverState(t, master)
	if parent.SliceChildren["dependent"] == "" {
		t.Fatalf("verified mainline repair did not release dependent: next=%+v inputs=%+v waves=%+v", master.run.Next, master.run.ValidationInputs, parent.Validation.Waves)
	}
	if len(parent.Validation.Waves) == 0 {
		t.Fatal("accepted mainline repair did not retain its validation wave")
	}
	accepted := parent.Validation.Waves[len(parent.Validation.Waves)-1]
	if accepted.Status != "COMPLETE" || accepted.Candidate == wave.Candidate || !reflect.DeepEqual(accepted.IntegratedSlices, []string{"core"}) || len(accepted.SourceTasks) != 1 {
		t.Fatal("stage gate lost its exact repair source and integrated set", accepted)
	}
	dependent := openDependencyChild(t, master, "dependent")
	if state := driverState(t, dependent); state.InitialSnapshot != accepted.Candidate.Identity {
		t.Fatal("dependent used the rejected pre-repair prefix")
	}
	if bytes, err := os.ReadFile(filepath.Join(dependent.f.vcs.Root(), "core.go")); err != nil || string(bytes) != repaired {
		t.Fatal("dependent workspace lost the verified mainline repair", err)
	}
	master.reopen()
	master.drive()
	if current := driverState(t, master); current.SliceChildren["dependent"] != parent.SliceChildren["dependent"] || len(current.Validation.Waves) != len(parent.Validation.Waves) {
		t.Fatal("repair recovery duplicated the accepted stage or child")
	}
	finishDependencyChild(t, dependent)
	finishDependencyChild(t, openDependencyChild(t, master, "slow"))
	master.drive()
	if master.run.Validation.Candidate == nil {
		t.Fatalf("repaired segmented children did not reach final validation: next=%+v inputs=%+v", master.run.Next, master.run.ValidationInputs)
	}
	if bytes, err := (vcs.ExecRunner{}).RunRaw(master.f.root, "git", nil, "show", master.run.Validation.Candidate.Identity+":core.go"); err != nil || string(bytes) != repaired {
		t.Fatal("final merge replaced the mainline correction with the rejected input", err)
	}
	passMainlineTargets(t, master)
	master.drive()
	if master.run.Status != "COMPLETE" {
		t.Fatal("mainline repair did not close segmented delivery", master.run.Status)
	}
}

// mergedDependencyRun has the slice that another depends on merged, its merge
// gate issued, and a further slice still in development. The named slice
// implements the requirement point.
func mergedDependencyRun(t *testing.T, implements string) *answeredRun {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	master := nativeMasterAt(t, root, base, nil, &workflow.FlowSelection{Disabled: []string{"qa"}})
	saveVerificationRoute(t, master, "quality")
	plan := slicePlan("core", "slow", "dependent")
	plan.Batches[2].DependsOn = []string{"core"}
	for i := range plan.Batches {
		plan.Batches[i].RequirementPoints = []string{}
		if plan.Batches[i].Owner == implements {
			plan.Batches[i].RequirementPoints = []string{"AC-001"}
		}
	}
	passPreDevelopmentReviews(t, master, plan)
	master.adoptPlan()
	master.drive()
	r := &answeredRun{validationDriver: master, plan: plan, version: "first", repairs: "ordering.go"}
	r.child("core").settle()
	r.drive()
	r.version = "second"
	return r
}

// A repeated slice that others depend on merges again. A dependent that was
// not released waits for the merge gate of the new content.
func TestRepeatedDependencyRenewsItsMergeGate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, when := range []string{"gate running", "gate passed", "repair running"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			r := mergedDependencyRun(t, "core")
			want := map[string]string{"core.go": developedFile("second", "core"), "slow.go": developedFile("second", "slow"), "dependent.go": developedFile("second", "dependent")}
			switch when {
			case "gate passed":
				r.settle()
			case "repair running":
				r.finding, r.hold = settings.MergeGateID, definition.HandlerRepair
				r.settle()
				want["ordering.go"] = repairedFile
			}
			released := r.state().SliceChildren["dependent"] != ""
			if released != (when == "gate passed") {
				t.Fatal("the dependent was not released by its merge gate", when)
			}
			r.change()
			if !released {
				if r.hold != "" {
					r.hold = ""
					r.settle()
				}
				r.deliver()
				if r.state().SliceChildren["dependent"] != "" {
					t.Fatal("the dependent was released before the new content passed its merge gate")
				}
				r.settle()
				body, err := os.ReadFile(filepath.Join(r.child("dependent").f.vcs.Root(), "core.go"))
				if err != nil || string(body) != want["core.go"] {
					t.Fatalf("the dependent starts from core.go %q, want the new delivery (%v)", body, err)
				}
			}
			r.assertDelivered(4, want)
		})
	}
}

// Changing a requirement that the merged slice does not implement keeps its
// running merge gate, whose result releases the dependent.
func TestKeptDependencyFinishesItsRunningMergeGate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	r := mergedDependencyRun(t, "slow")
	gate, _ := r.gateAction(settings.MergeGateID)
	r.change()
	if _, issued := r.run.ValidationInputs[gate]; !issued {
		t.Fatal("the unchanged content lost its running merge gate")
	}
	r.settle()
	s := r.state()
	if s.SliceChildren["dependent"] == "" {
		t.Fatal("the merge gate did not release the dependent")
	}
	for id, binding := range s.DispatchBindings {
		if id != gate && binding.Task == s.DispatchBindings[gate].Task {
			t.Fatal("the merge gate ran again on the unchanged content")
		}
	}
	r.assertDelivered(3, map[string]string{"core.go": developedFile("first", "core"), "slow.go": developedFile("second", "slow"), "dependent.go": developedFile("second", "dependent")})
}

func openDependencyChild(t *testing.T, master *validationDriver, slice string) *validationDriver {
	t.Helper()
	state := driverState(t, master)
	f, err := testDependencies().Open(master.f.root, state.SliceChildren[slice])
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	child.drive()
	return child
}

func finishDependencyChild(t *testing.T, child *validationDriver) {
	t.Helper()
	state := driverState(t, child)
	batch := state.InheritedDevelopmentPlan().Batches[0]
	action, input := planBatchAction(child, batch.ID)
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, batch.Artifacts[0]), []byte("package main\n// "+batch.Owner+" contribution\n"), 0600); err != nil {
		t.Fatal(err)
	}
	child.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	child.drive()
	if state.FlowNodeEnabled("gate") {
		completeSliceGates(t, child)
	}
	child.drive()
	if driverState(t, child).Phase != workflow.PhaseSliceReady {
		t.Fatal("child did not finish its original selected obligations", child.run.Status)
	}
}
