package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func nativeMasterDriver(t *testing.T) *validationDriver {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	return nativeMasterAt(t, root, base, nil)
}

// Child creation consumes the confirmed baseline while preserving the original
// intake and each run's own confirmation history through delivery and cleanup.
func TestChildCreationInheritsConfirmedRequirementAndCoverage(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	inventory := func(source, point string) *workflow.CoverageInventory {
		return &workflow.CoverageInventory{
			Sources: []qa.RequiredSource{{SourceID: source, Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}},
			Points:  []qa.AcceptancePoint{{PointID: point, ObservableBehavior: "records the supported command outcome", Oracle: "outcome record exists"}},
			Links:   []workflow.SourcePoint{{SourceID: source, PointID: point}},
		}
	}
	original, current := inventory("SOL-ORIGINAL", "SP-ORIGINAL"), inventory("SOL-CURRENT", "SP-CURRENT")
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	master := nativeMasterAt(t, root, base, original)
	intake := driverState(t, master).IntakeConfirmationReceipt
	passPreDevelopmentReviews(t, master, splitCommandPlan())
	document := validationDocument + "\n"
	confirmValidationDocument(master, "", current, document, false)
	master.revision = driverState(t, master).RequirementRevision()
	master.drive()
	revised := splitCommandPlan()
	for _, batch := range revised.Batches {
		revised.Notes = append(revised.Notes, developmentplan.PlanNote{Batch: batch.ID, Reason: "The confirmed coverage replaces SP-ORIGINAL with SP-CURRENT for this component"})
	}
	passPreDevelopmentReviews(t, master, revised, review.StartReadiness)
	master.adoptPlan()
	master.drive()
	parent := driverState(t, master)
	confirmed := parent.CurrentIntakeConfirmation()
	if len(parent.SliceChildren) != 2 || parent.ChildCreation.RequirementRevision != master.revision || !reflect.DeepEqual(parent.ChildCreation.Coverage, current) {
		t.Fatal("creation did not freeze the confirmed baseline")
	}
	master.reopen()
	master.drive()
	for _, plan := range parent.ChildCreation.Children {
		f, err := testDependencies().Open(root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Drive(); err != nil {
			t.Fatal(err)
		}
		snap, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		state := snap.State
		if !reflect.DeepEqual(parent.ChildCreation.Intake, confirmed) || !reflect.DeepEqual(state.SliceChild.InheritedIntake, confirmed) || !reflect.DeepEqual(state.CurrentIntakeConfirmation(), confirmed) || state.RequirementGuarantee.RequirementRevision != master.revision || state.RequirementGuarantee.SolutionRevision != confirmed.SolutionRevision {
			t.Fatal("child creation, material and activation do not share the complete confirmation")
		}
		if state.RequirementRevision() != master.revision || state.SliceChild.RequirementRevision != master.revision || !reflect.DeepEqual(state.SliceChild.Coverage, current) || !reflect.DeepEqual(state.IntakeConfirmationReceipt, intake) || len(state.RequirementRevisions) != 1 || state.RequirementRevisions[0].Revision != intake.RequirementRevision || state.RequirementRevisions[0].StateRevision != state.IntakeReceipt.Revision || state.InitialSnapshot != parent.ChildCreation.Source {
			t.Fatalf("child lost its inherited baseline, original intake or local ledger: %+v", state)
		}
	}
	f, err := testDependencies().Open(root, parent.SliceChildren["lane-core"])
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	child.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality", "security"}, Selected: []string{"quality", "security"}}, sliceLanePlan())

	child.drive()
	assertInput := func(input workflow.ValidationInput) {
		t.Helper()
		assertConfirmedMaterial(t, child, input, document)
		if input.Binding.RequirementRevision != master.revision || input.Manifest.Binding.RequirementRevision != master.revision || input.Manifest.Binding.RunID != f.runID || !slices.Contains(input.Manifest.Sources, "SOL-CURRENT") || slices.Contains(input.Manifest.Sources, "SOL-ORIGINAL") || !slices.Contains(input.SourcePoints, current.Links[0]) || !slices.ContainsFunc(input.Manifest.Points, func(point qa.AcceptancePoint) bool { return reflect.DeepEqual(point, current.Points[0]) }) {
			t.Fatal("issued work lost the actual confirmed revision or coverage", input)
		}
	}
	id, input := planBatchAction(child, "command")
	assertInput(input)
	for _, work := range child.run.RequirementWork {
		if work.RequirementRevision != master.revision {
			t.Fatal("work disposition used the original intake instead of its issue baseline")
		}
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Paths = append(evidence.Paths, "app_test.go")
	child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	child.drive()
	for _, gate := range driverState(t, child).SelectedGates {
		id, input := child.gateAction(gate)
		assertInput(input)
		child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	}
	if promotion := driverState(t, child).CandidatePromotion; promotion == nil || promotion.Final == "" || promotion.FinalDigest == "" {
		t.Fatal("confirmed slice omitted its original native promotion")
	}
	child.drive()
	receipt := readSliceReceipt(t, child)
	if receipt.Receipt.RequirementRevision != master.revision || receipt.Receipt.Validation.RequirementRevision != master.revision || receipt.Receipt.ChildRunID != f.runID || receipt.Receipt.MasterRunID != master.f.runID || receipt.Receipt.SliceID != "lane-core" || driverState(t, master).SliceReceipts[f.runID].Digest != receipt.Digest {
		t.Fatal("checkpoint or master receipt lost the confirmed binding")
	}
	child.reopen()
	before := installationFiles(t, child.f.stateDir)
	child.drive()
	if !reflect.DeepEqual(before, installationFiles(t, child.f.stateDir)) {
		t.Fatal("checkpoint replay changed the frozen confirmation evidence")
	}
	other, err := testDependencies().Open(root, parent.SliceChildren["lane-tooling"])
	if err != nil {
		t.Fatal(err)
	}
	otherRun, err := other.Show()
	if err != nil {
		t.Fatal(err)
	}
	sibling := &validationDriver{t: t, f: other, run: otherRun, revision: master.revision, git: other.vcs}
	if err := os.WriteFile(filepath.Join(other.vcs.Root(), "requirements.md"), []byte(document+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	request := testkit.RequestEvent("independent-child-change", workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Change child requirement"})
	if _, _, err = submitDirectUser(t, other, request); err == nil {
		t.Fatal("child independently accepted a requirement change")
	}
	state := driverState(t, sibling)
	if state.RequirementRevision() != master.revision || !reflect.DeepEqual(state.SliceChild.Coverage, current) || !reflect.DeepEqual(state.IntakeConfirmationReceipt, intake) {
		t.Fatal("rejected child change rewrote origin or intake")
	}
	if body, err := os.ReadFile(filepath.Join(root, "requirements.md")); err != nil || string(body) != document {
		t.Fatal("child change modified master artifact", err)
	}
	if err := os.WriteFile(filepath.Join(other.vcs.Root(), "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	sibling.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, sliceLanePlan())

	sibling.drive()
	siblingID, _ := planBatchAction(sibling, "lane-tooling")
	sibling.receipt(siblingID)
	state = driverState(t, sibling)
	pending := state.PendingActions()[siblingID]
	originalAttempt, _ := state.AttemptForAction(siblingID)
	originalExecution, _ := originalAttempt.CurrentExecution()
	abortCreationChild(t, master)
	master.drive()
	if master.run.Status != "ABORTING" {
		t.Fatal("parent ignored the child's outstanding worker responsibility")
	}
	masterCost, siblingCost := master.run.Cost, driverState(t, sibling).Cost
	master.reopen()
	master.drive()
	sibling.reopen()
	state = driverState(t, sibling)
	currentAttempt, _ := state.AttemptForAction(siblingID)
	currentExecution, _ := currentAttempt.CurrentExecution()
	if master.run.Status != "ABORTING" || state.PendingActions()[siblingID] != pending || currentAttempt.ID != originalAttempt.ID || currentExecution.ID != originalExecution.ID || !reflect.DeepEqual(currentExecution.Reference, originalExecution.Reference) || !reflect.DeepEqual(currentExecution.Observed, originalExecution.Observed) {
		t.Fatal("recovery changed the child's outstanding worker identity or responsibility")
	}
	if !reflect.DeepEqual(master.run.Cost, masterCost) || !reflect.DeepEqual(state.Cost, siblingCost) {
		t.Fatal("recovery changed parent or child cumulative costs")
	}
	sibling.completeWorkerTerminations()
	master.drive()
	if master.run.Status != "ABORTED" {
		t.Fatal("confirmation-bound members did not cancel", master.run.Status)
	}
}

func TestChildCancellationUsesFrozenMembersAcrossRequirementControls(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, released := range []bool{false, true} {
		for _, withdrawn := range []bool{false, true} {
			t.Run(fmt.Sprintf("released=%t/topology-withdrawn=%t", released, withdrawn), func(t *testing.T) {
				root := testkit.ShortRoot(t)
				base := snapshotRepoCommits(t, root)[0]
				master := nativeMasterAt(t, root, base, nil)
				passPreDevelopmentReviews(t, master, splitCommandPlan())
				master.drive()
				var original *workflow.State
				if released {
					master.adoptPlan()
					master.drive()
					original = driverState(t, master)
				} else {
					adoptPlanBeforeChildren(t, master)
					original = prepareChildFrontier(t, master)
				}
				document := validationDocument + "\n"
				if err := os.WriteFile(filepath.Join(master.f.root, "requirements.md"), []byte(document), 0o600); err != nil {
					t.Fatal(err)
				}
				revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
				intake, err := intakeFiles{}.prepareConfirmed(root, original.CurrentIntakeConfirmation(), true)
				if err != nil {
					t.Fatal(err)
				}
				children := requirementChildChoices(t, master)
				pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, Children: children, Impact: &workflow.RequirementImpact{ChangedItems: []string{"topology"}}, CandidateRevision: revision, DeltaDigest: "sha256:confirmed-scope", ImpactDigest: "sha256:topology-scope", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoTopology: true}
				for _, work := range master.run.RequirementWork {
					pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "preserve unchanged master obligations"})
				}
				event, err := workflow.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
				if err != nil {
					t.Fatal(err)
				}
				master.submit(event)
				if withdrawn {
					ask := master.run.PendingRequirementAsk
					master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, Children: pkg.Children, WorkDecisions: pkg.WorkDecisions, Impact: pkg.Impact, CandidateRevision: pkg.CandidateRevision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoTopology: true}, BaseRevision: ask.BaseRevision, Reason: "reconsider the confirmed split topology"}}}.WithRequirementDocument(document))
					if driverState(t, master).RouteConfirmed || !reflect.DeepEqual(driverState(t, master).Topology, original.Topology) {
						t.Fatal("normal topology reconsideration did not retain its binding with confirmation suspended")
					}
				}
				master.reopen()
				abortCreationChild(t, master)
				var wg sync.WaitGroup
				errs := make(chan error, 2)
				for range 2 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, err := master.f.Drive()
						errs <- err
					}()
				}
				wg.Wait()
				close(errs)
				for err := range errs {
					if err != nil {
						t.Fatal(err)
					}
				}
				master.reopen()
				master.drive()
				if master.run.Status != "ABORTED" || !reflect.DeepEqual(master.run.Termination.ChildCreation, original.ChildCreation) {
					t.Fatal("cancellation lost its frozen members or did not finish")
				}
				for _, plan := range original.ChildCreation.Children {
					child, err := testDependencies().Open(master.f.root, plan.RunID)
					if err != nil {
						t.Fatal(err)
					}
					run, err := child.Drive()
					if err != nil || run.Status != "ABORTED" || !run.Termination.ResourcesCleaned() {
						t.Fatal("a frozen child remained active after its parent's abort", err)
					}
					r := original.NativeResources[plan.ResourceID]
					if _, err := os.Stat(r.Path); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("frozen child target survived cancellation", err)
					}
					if _, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "show-ref", "--verify", r.Ref); err == nil {
						t.Fatal("frozen child ref survived cancellation")
					}
				}
			})
		}
	}
}

func TestChildWaitingBoundariesPreserveUserDecisions(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, target := range []string{"master-creation", "preparing-child", "slice-checkpoint"} {
		t.Run(target, func(t *testing.T) {
			var f *Application
			control := workflow.ControlAbort
			if target == "slice-checkpoint" {
				child := promotedSlice(t, "selected", OwnerBinding{})
				child.drive()
				f = child.f
			} else {
				master := plannedSplitMaster(t)
				prepared := prepareChildFrontier(t, master)
				f = master.f
				control = workflow.ControlRequestRequirementChange
				if target == "preparing-child" {
					var err error
					f, err = testDependencies().Open(master.f.root, prepared.ChildCreation.Children[0].RunID)
					if err != nil {
						t.Fatal(err)
					}
					control = workflow.ControlAbort
				}
			}
			event := testkit.RequestEvent("user-decision", control, workflow.AskOption{ID: "abort", Label: "Cancel"})
			accepted, _, err := submitDirectUser(t, f, event)
			if err != nil {
				t.Fatal(err)
			}
			f, err = testDependencies().Open(f.root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
			before := installationFiles(t, f.stateDir)
			for _, query := range []func() (Run, error){f.Show} {
				run, err := query()
				if err != nil || run.Next.Kind != workflow.KindAsk || !slices.Contains(run.Next.Ask.Requests, "user-decision") || !slices.Contains(run.AvailableActions, "submit") || len(run.PendingAsks) == 0 {
					t.Fatal("waiting phase swallowed its actual user decision", run.Next, err)
				}
			}
			next, err := f.Next()
			if err != nil || next.Kind != workflow.KindAsk || !slices.Contains(next.Ask.Requests, "user-decision") {
				t.Fatal("Next lost the typed decision boundary", next, err)
			}
			replay, _, err := f.Submit(event)
			if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, installationFiles(t, f.stateDir)) {
				t.Fatal("query or exact Ask replay wrote state", err)
			}
			token, err := f.Freshness("user-decision")
			if err != nil {
				t.Fatal(err)
			}
			decide, err := workflow.NewDecideEvent("user-choice", "user-decision", token, "abort")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := submitDirectUser(t, f, decide); err != nil {
				t.Fatal("visible decision could not be accepted", err)
			}
		})
	}
}

func nativeMasterAt(t *testing.T, root, base string, inventory *workflow.CoverageInventory, selections ...*workflow.FlowSelection) *validationDriver {
	t.Helper()
	return nativeMasterOn(t, root, base, OwnerBinding{}, inventory, selections...)
}

// nativeMasterOn starts the master run controlled by owner; an unbound owner
// controls it from the fixture platform.
func nativeMasterOn(t *testing.T, root, base string, owner OwnerBinding, inventory *workflow.CoverageInventory, selections ...*workflow.FlowSelection) *validationDriver {
	t.Helper()
	provider := cmp.Or(owner.Provider, fixtureProvider)
	document, err := os.ReadFile(filepath.Join(root, "requirements.md"))
	if err != nil {
		t.Fatal(err)
	}
	revision := fmt.Sprintf("%x", sha256.Sum256(document))
	receipt := testReceipt()
	receipt.Coverage = inventory
	receipt.RequirementRevision, receipt.Artifacts[0].Revision = revision, revision
	receipt.SolutionRevision, receipt.SolutionDigest = revision, "sha256:"+revision
	if err := CompleteIntakeClarification(&receipt); err != nil {
		t.Fatal(err)
	}
	var selection *workflow.FlowSelection
	if len(selections) > 0 {
		selection = selections[0]
	}
	admission := testAdmission(t, root, "candidate", "sha256:package", provider)
	ensureEditableConfiguration(t, root)
	if selection != nil {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := settings.EditConfiguration(root, home, "project", "", nil, func(configuration *settings.Configuration) error {
			configuration.FlowSelection = selection
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, Capacity: 16, Owner: owner, Admission: admission, Request: StartRequest{RunID: "validation", Provider: provider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	// The isolated native-project user approves each complete check only when its original concrete call is displayed.
	d := &validationDriver{t: t, f: f, run: run, revision: revision, provider: f.admission.Provider, git: f.vcs}
	retainNativeEvidence(t, f)
	d.drive()
	return d
}

// createdSliceFacade consumes the Controller's actual planned identity. An
// owner source, when supplied, is bound before the child's first dispatch.
func createdSliceFacade(t *testing.T, master *Application, sliceID string, owner OwnerBinding) (*Application, Run, error) {
	t.Helper()
	unlock, err := master.acquireNativeWindow()
	if err != nil {
		return nil, Run{}, err
	}
	window := &heldWindow{unlock: unlock}
	snap, err := master.engine.Load()
	if err == nil && snap.State.ChildCreation == nil {
		var digest string
		digest, err = master.vcs.TreeDigest(snap.State.AcceptedNativeSnapshot())
		if err == nil {
			err = master.engine.PrepareChildren(digest, runstate.Observation{})
		}
		if err == nil {
			snap, err = master.engine.Load()
		}
	}
	var id string
	if err == nil {
		for _, plan := range snap.State.ChildCreation.Children {
			if plan.SliceID != sliceID {
				continue
			}
			id = plan.RunID
			_, _, err = master.prepareChildReleased(window, snap.State, plan, owner)
			break
		}
		if id == "" {
			err = fmt.Errorf("slice is not part of the confirmed topology")
		}
	}
	window.release()
	if err != nil {
		return nil, Run{}, err
	}
	if _, err := master.Drive(); err != nil {
		return nil, Run{}, err
	}
	child, err := master.dependencies.Open(master.root, id)
	if err != nil {
		return nil, Run{}, err
	}
	run, err := child.Show()
	return child, run, err
}

func adoptPlanBeforeChildren(t *testing.T, d *validationDriver) {
	t.Helper()
	run, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.prepareReviewDecisions([]ControlInput{planDecision(t, run, "CONFIRM")})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := submitDirectUser(t, d.f, candidate.Event)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the proposed plan was not accepted", accepted, err)
	}
	d.run = run
	state := driverState(t, d)
	if state.Topology == nil || state.Topology.Decision != "split" || !state.RouteConfirmed || state.ChildCreation != nil || len(state.SliceChildren) != 0 {
		t.Fatal("plan confirmation did not retain the unprepared split boundary")
	}
}

func plannedSplitMaster(t *testing.T) *validationDriver {
	t.Helper()
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, splitCommandPlan())
	adoptPlanBeforeChildren(t, d)
	return d
}

func prepareChildFrontier(t *testing.T, master *validationDriver) *workflow.State {
	t.Helper()
	unlock, err := master.f.acquireNativeWindow()
	if err != nil {
		t.Fatal(err)
	}
	window := &heldWindow{unlock: unlock}
	defer window.release()
	if err := master.f.driveChildren(window, nil); err != nil {
		t.Fatal(err)
	}
	s := driverState(t, master)
	workspaces := map[string]workflow.WorkspaceParameters{}
	for _, intent := range s.PendingHostActions {
		if intent.Step != "children.workspace" {
			continue
		}
		if intent.Adapter == nil || intent.Adapter.Operation != "op.workspace" {
			t.Fatal("child frontier lacks its workspace operation")
		}
		var params workflow.WorkspaceParameters
		if err := decodeNativeParams(intent, &params); err != nil {
			t.Fatal(err)
		}
		if _, duplicate := workspaces[params.Resource.ID]; duplicate {
			t.Fatal("child frontier signed a resource twice")
		}
		workspaces[params.Resource.ID] = params
	}
	if s.ChildCreation == nil || len(s.SliceChildren) != 0 || len(workspaces) != len(s.Topology.Slices) || len(workspaces) != len(s.ChildCreation.Children) {
		t.Fatalf("preparing frontier: %+v", s.ChildCreation)
	}
	for _, plan := range s.ChildCreation.Children {
		params, signed := workspaces[plan.ResourceID]
		if !signed || params.Resource != s.NativeResources[plan.ResourceID] || params.Resource.Owner != s.RunID || params.Resource.Role != "child-target" || params.Resource.Source != s.ChildCreation.Source || params.RequirementRevision != s.ChildCreation.RequirementRevision {
			t.Fatal("child frontier differs from its exact preparation/resource owner")
		}
		child, err := testDependencies().Open(master.f.root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		state, err := child.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if state.State.Phase != workflow.PhasePreparing || state.State.InitialSnapshot != "" || len(state.State.PendingActions()) != 0 {
			t.Fatal("unproven child was unlocked")
		}
	}
	return s
}

func TestControllerCreatesIndependentChildrenFromAcceptedContent(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := filepath.Clean(t.TempDir())
	base := snapshotRepoCommits(t, root)[0]
	content := []byte("startup project content\n")
	if err := os.WriteFile(filepath.Join(root, "startup.txt"), content, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tool"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	runner := vcs.ExecRunner{}
	if _, err := runner.Run(root, "git", "add", "startup.txt", "tool"); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Run(root, "git", "update-index", "--chmod=+x", "tool"); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Run(root, "git", "commit", "-m", "startup contents"); err != nil {
		t.Fatal(err)
	}
	h, err := vcs.New(root, nil).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	d := nativeMasterAt(t, root, base, nil)
	passPreDevelopmentReviews(t, d, splitCommandPlan())

	adoptPlanBeforeChildren(t, d)
	prepared := prepareChildFrontier(t, d)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := d.f.Drive()
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	s := driverState(t, d)
	if len(s.SliceChildren) != 2 || !reflect.DeepEqual(s.ChildCreation, prepared.ChildCreation) {
		t.Fatal("repeated controller changed intent or released a partial map")
	}
	paths := map[string]bool{root: true}
	for _, plan := range s.ChildCreation.Children {
		child, err := testDependencies().Open(root, s.SliceChildren[plan.SliceID])
		if err != nil {
			t.Fatal(err)
		}
		actual, err := child.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		c := actual.State
		if filepath.Dir(c.NativeRoot) != filepath.Join(root, ".gates", "qa-isolation") {
			t.Fatal("child native root lost its shared isolation directory", c.NativeRoot)
		}
		marker := filepath.Join(root, ".gates", "tmp", c.RunID, "lifecycle", "active")
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if _, err := (Dependencies{}).AdmitWorkspaceExecution(c.NativeRoot, map[string]any{"workspace": c.NativeRoot}); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_EXECUTION") {
			t.Fatal("child workspace without its issued reference was not rejected", c.NativeRoot, err)
		}
		if paths[c.NativeRoot] || c.BaseSnapshot != base || c.InitialSnapshot != h || c.Phase != workflow.PhaseDevelopmentParallel || child.root != root || child.admission.Root != root || child.vcs.Root() != c.NativeRoot || child.envelope != d.f.envelope {
			t.Fatalf("child root/identity carrier: %+v", c.SliceChild)
		}
		inherited, err := s.SliceDevelopmentPlan(plan.SliceID)
		if err != nil || !c.RouteConfirmed || c.SliceChild.PlanID != s.ChildCreation.PlanID || c.SliceChild.PlanID == "" || !reflect.DeepEqual(c.InheritedDevelopmentPlan(), inherited) {
			t.Fatal("child lost its exact parent-confirmed development plan", err)
		}
		paths[c.NativeRoot] = true
		body, err := os.ReadFile(filepath.Join(c.NativeRoot, "startup.txt"))
		if err != nil || !bytes.Equal(body, content) {
			t.Fatal("child lost startup content", err)
		}
		mode, err := runner.Run(c.NativeRoot, "git", "ls-tree", h, "tool")
		if err != nil || !strings.HasPrefix(mode, "100755 ") {
			t.Fatal("child lost executable mode", mode, err)
		}
		if _, proven := s.ChildWorkspaceProof(plan); !proven {
			t.Fatal("child has no exact typed workspace proof")
		}
	}
	unrelated := filepath.Join(root, "unrelated")
	if err := os.Mkdir(unrelated, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := (Dependencies{}).AdmitWorkspaceExecution(unrelated, map[string]any{"workspace": unrelated}); err != nil {
		t.Fatal("unrelated workspace became a managed execution", err)
	}
	current, err := d.f.vcs.Resolve()
	if err != nil || current != h {
		t.Fatal("child creation moved parent HEAD")
	}
	before, _ := os.ReadFile(filepath.Join(d.f.stateDir, "state.json"))
	if _, err := d.f.Drive(); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(d.f.stateDir, "state.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("released creation replay rewrote master state")
	}
	plan := s.ChildCreation.Children[0]
	f, err := testDependencies().Open(root, s.SliceChildren[plan.SliceID])
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: d.revision, git: f.vcs}
	child.drive()
	id, input := planBatchAction(child, "command")
	w := input.Workspace.Path
	if w == root || w == f.vcs.Root() || input.Workspace.Source != h {
		t.Fatal("child development did not use an independent source from its accepted startup")
	}
	body, err := os.ReadFile(filepath.Join(w, "startup.txt"))
	if err != nil || !bytes.Equal(body, content) {
		t.Fatal("development source lost startup bytes", err)
	}
	if err := os.WriteFile(filepath.Join(w, "app_test.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if head, err := vcs.New(w, nil).Resolve(); err != nil || head != h {
		t.Fatal("worker changed the issued source HEAD", err)
	}
	child.git = vcs.New(w, nil)
	evidence := batchEvidence(input)
	evidence.Paths = append(evidence.Paths, "app_test.go")
	child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	child.drive()
	completeSliceGates(t, child)
	if promotion := driverState(t, child).CandidatePromotion; promotion == nil || promotion.Final == "" || promotion.FinalDigest == "" {
		t.Fatal("child completion omitted its original native promotion")
	}
	child.drive()
	receipt := readSliceReceipt(t, child)
	if receipt.Receipt.ChildRunID != s.SliceChildren[plan.SliceID] || receipt.Receipt.MasterRunID != d.f.runID || receipt.Receipt.SliceID != plan.SliceID {
		t.Fatal("checkpoint lost the assigned child identity")
	}
	for _, target := range []string{w, f.vcs.Root()} {
		for path, want := range map[string][]byte{"startup.txt": content, "app_test.go": []byte("package main\n")} {
			body, err := runner.RunRaw(target, "git", nil, "show", receipt.Receipt.Snapshot+":"+path)
			if err != nil || !bytes.Equal(body, want) {
				t.Fatalf("delivered blob %s lost its complete bytes: %q (%v)", path, body, err)
			}
		}
		mode, modeErr := runner.Run(target, "git", "ls-tree", receipt.Receipt.Snapshot, "tool")
		tree, treeErr := vcs.New(target, nil).TreeDigest(receipt.Receipt.Snapshot)
		if modeErr != nil || !strings.HasPrefix(mode, "100755 ") || treeErr != nil || tree != receipt.Receipt.Tree {
			t.Fatal("candidate/promotion/checkpoint lost accepted startup mode or tree", target, modeErr, treeErr)
		}
	}
	accepted, err := d.f.engine.Load()
	if err != nil || accepted.State.SliceReceipts[f.runID].Digest != receipt.Digest {
		t.Fatal("master did not accept the actual child checkpoint", err)
	}
	current, err = d.f.vcs.Resolve()
	if err != nil || current != h {
		t.Fatal("child delivery moved parent HEAD", err)
	}
}

func TestPublicStartRejectsChildBeforeRunLockOrWrites(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := splitMaster(t)
	// The master's own advance may already have created its official children.
	children := driverState(t, d).SliceChildren
	opts := sliceChildStart(d, "caller-child", "lane-core", sliceChildReceipt(d.revision))
	if _, _, err := testDependencies().Start(opts); err == nil || !strings.Contains(err.Error(), "master controller") {
		t.Fatal("public child start accepted", err)
	}
	if _, err := os.Stat(filepath.Join(d.f.root, EngineNamespace, "caller-child")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("public child start wrote a prefix")
	}
	if !reflect.DeepEqual(driverState(t, d).SliceChildren, children) {
		t.Fatal("public child start changed the child map")
	}
}

type childWorkspaceInterruption struct {
	vcs.Runner
	point       string
	interrupted bool
}

func (r *childWorkspaceInterruption) Run(dir, command string, args ...string) (string, error) {
	out, err := r.Runner.Run(dir, command, args...)
	if err == nil && !r.interrupted && command == "git" && len(args) > 0 && args[0] == r.point {
		r.interrupted = true
		panic("native process response lost")
	}
	return out, err
}

func TestChildWorkspaceReopenPreservesExecutedPrefixes(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	gc := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(gc) })
	for _, point := range []string{"worktree", "update-ref"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			d := plannedSplitMaster(t)
			before := prepareChildFrontier(t, d)
			r := &childWorkspaceInterruption{Runner: vcs.ExecRunner{}, point: point}
			testkit.WithVCSRunner(d.f.root, r)
			d.f.vcs = vcs.New(d.f.root, r)
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("interruption was not reached")
					}
				}()
				_, _ = d.f.Drive()
			}()
			if !r.interrupted {
				t.Fatal("native side effect was not reached")
			}
			windows := []string{d.f.promotionLockPath()}
			for _, plan := range before.ChildCreation.Children {
				windows = append(windows, filepath.Join(d.f.root, EngineNamespace, plan.RunID, "promotion.lock"))
			}
			for _, path := range windows {
				release, err := coordination.AcquirePath(path, promotionLockDescription)
				if err != nil {
					t.Fatal("native window remained held after stack unwind", err)
				}
				release()
			}
			parent, err := testDependencies().Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parent.Drive(); err != nil {
				t.Fatal(err)
			}
			after, err := parent.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before.ChildCreation, after.State.ChildCreation) || len(after.State.SliceChildren) != 2 {
				t.Fatal("recovery changed planned identities or released partial membership")
			}
			for _, plan := range after.State.ChildCreation.Children {
				if _, proven := after.State.ChildWorkspaceProof(plan); !proven {
					t.Fatal("executed prefix has no original receipt")
				}
			}
		})
	}
}

func TestChildWorkspaceReceiptRejectsWrongContentWithoutRelease(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := plannedSplitMaster(t)
	s := prepareChildFrontier(t, d)
	for _, intent := range s.PendingHostActions {
		if intent.Step != "children.workspace" {
			continue
		}
		var p workflow.WorkspaceParameters
		if err := decodeNativeParams(intent, &p); err != nil {
			t.Fatal(err)
		}
		r := p.Resource
		r.Identity = r.Source
		r.Status = "READY"
		v := workflow.WorkspaceEvidence{ParametersDigest: intent.PayloadDigest, Resource: r, Digest: strings.Repeat("f", 40)}
		values, err := evidenceFields(v)
		if err != nil {
			t.Fatal(err)
		}
		event, err := workflow.NewAdapterHostActionReceiptEvent("wrong-content", intent.ActionID, "op.workspace", s.RunProvider, intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusExecuted, "", "", values)
		if err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(filepath.Join(d.f.stateDir, "state.json"))
		if _, _, err := d.f.Submit(event); err == nil {
			t.Fatal("wrong child source digest accepted")
		}
		after, _ := os.ReadFile(filepath.Join(d.f.stateDir, "state.json"))
		if !bytes.Equal(before, after) {
			t.Fatal("wrong receipt changed creation state")
		}
		break
	}
	if len(driverState(t, d).SliceChildren) != 0 {
		t.Fatal("wrong receipt released children")
	}
}

// interruptNextCommit stops the next commit of f at point, as a lost process does.
func interruptNextCommit(t *testing.T, f *Application, point persistence.FaultPoint) {
	t.Helper()
	once := false
	store, err := persistence.NewStore(f.stateDir, runPersistenceConfig(persistence.Config{PackageDigest: f.envelope.PackageDigest, DefinitionSource: f.envelope.DefinitionSource, InstalledTargetIdentity: f.envelope.InstalledTargetIdentity, AcquireAdmission: f.admission.acquire, FaultInjector: func(at persistence.FaultPoint) error {
		if at == point && !once {
			once = true
			return &persistence.InjectedCrashError{Point: at}
		}
		return nil
	}}))
	if err != nil {
		t.Fatal(err)
	}
	configuration := workflow.Config{NativeRoot: f.root, Definition: f.definition, Registry: definition.WorkflowRegistry(), Capacity: 16}
	engine, err := runstate.New(store, configuration, testDependencies().runSources(f.root, f.admission, f.runtimeFiles))
	if err != nil {
		t.Fatal(err)
	}
	f.store, f.engine = store, engine
}

func TestChildReleaseReopenUsesCommittedMapAfterLostResponse(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, point := range []persistence.FaultPoint{persistence.FaultIntentBefore, persistence.FaultExecuteAfter, persistence.FaultCommitResponseLost} {
		t.Run(string(point), func(t *testing.T) {
			d := plannedSplitMaster(t)
			prepareChildFrontier(t, d)
			unlock, err := d.f.acquireNativeWindow()
			if err != nil {
				t.Fatal(err)
			}
			for {
				progress, err := d.f.driveNative(nil)
				if err != nil {
					unlock()
					t.Fatal(err)
				}
				if !progress {
					break
				}
			}
			unlock()
			interruptNextCommit(t, d.f, point)
			// Interrupt publication before the consumer can advance the released children.
			if _, err := d.f.advanceLocal(nil); !errors.Is(err, persistence.ErrInjectedCrash) {
				t.Fatal("commit interruption did not surface", err)
			}
			parent, err := testDependencies().Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			if point == persistence.FaultCommitResponseLost {
				committed, err := parent.engine.Load()
				if err != nil || len(committed.State.SliceChildren) != 2 {
					t.Fatal("lost response did not leave the original release", err)
				}
				first := committed.State.ChildCreation.Children[0]
				child, err := testDependencies().Open(parent.root, first.RunID)
				if err != nil {
					t.Fatal(err)
				}
				before, err := child.engine.Load()
				if err != nil || before.State.Phase != workflow.PhasePreparing {
					t.Fatal("release response was lost after child activation", err)
				}
				if _, err := child.Drive(); err != nil {
					t.Fatal(err)
				}
				after, err := child.engine.Load()
				if err != nil || after.State.Phase == workflow.PhasePreparing {
					t.Fatal("released child could not activate in its own drive", err)
				}
			}
			if _, err := parent.Drive(); err != nil {
				t.Fatal(err)
			}
			s, err := parent.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(s.State.SliceChildren) != 2 {
				t.Fatal("recovered map is partial")
			}
			for _, id := range s.State.SliceChildren {
				child, err := testDependencies().Open(parent.root, id)
				if err != nil {
					t.Fatal(err)
				}
				after, err := child.engine.Load()
				if err != nil || after.State.Phase == workflow.PhasePreparing {
					t.Fatal("parent recovery did not activate the released child", err)
				}
				if _, err := child.Drive(); err != nil {
					t.Fatal(err)
				}
				actual, err := child.engine.Load()
				if err != nil || actual.State.Phase == workflow.PhasePreparing {
					t.Fatal("committed map did not activate child", err)
				}
			}
		})
	}
}

func abortCreationChild(t *testing.T, child *validationDriver) workflow.Event {
	t.Helper()
	state, err := child.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if state.State.SliceChild == nil {
		for id := range state.State.PendingActions() {
			child.receipt(id)
		}
	}
	request := testkit.RequestEvent("abort-request", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	_, run, err := submitDirectUser(t, child.f, request)
	if err != nil {
		t.Fatal(err)
	}
	var token string
	for _, ask := range run.PendingAsks {
		if ask.RequestID == "abort-request" {
			token = ask.Token
		}
	}
	decide, err := workflow.NewDecideEvent("abort-decision", "abort-request", token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitDirectUser(t, child.f, decide)
	if err != nil {
		t.Fatal(err)
	}
	child.run = run
	if state.State.SliceChild == nil {
		child.completeWorkerTerminations()
	}
	return decide
}

func TestPreparingChildAbortStopsCreationAndMasterAbortCleansTargets(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := plannedSplitMaster(t)
	s := prepareChildFrontier(t, d)
	plan := s.ChildCreation.Children[0]
	child, err := testDependencies().Open(d.f.root, plan.RunID)
	if err != nil {
		t.Fatal(err)
	}
	abortCreationChild(t, &validationDriver{t: t, f: child})
	local, err := child.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	localAuthority, ok := local.State.AbortEvent()
	if !ok {
		t.Fatal("local child abort has no accepted event")
	}
	if _, err := d.f.Drive(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.NativeResources[plan.ResourceID].Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled child acquired a workspace")
	}
	if len(driverState(t, d).SliceChildren) != 0 {
		t.Fatal("cancelled child released the map")
	}
	abortCreationChild(t, d)
	parentAuthority, ok := driverState(t, d).AbortEvent()
	if !ok {
		t.Fatal("parent abort has no accepted event")
	}
	if _, err := d.f.Drive(); err != nil {
		t.Fatal(err)
	}
	for _, p := range s.ChildCreation.Children {
		c, err := testDependencies().Open(d.f.root, p.RunID)
		if err != nil {
			t.Fatal(err)
		}
		run, err := c.Show()
		if err != nil || run.Status != "ABORTED" {
			t.Fatal("orphan preparing child", err)
		}
		want := parentAuthority
		if p.RunID == plan.RunID {
			want = localAuthority
		}
		if !reflect.DeepEqual(run.lastEvent, &want) {
			t.Fatal("preparing cancellation replaced the original accepted authority")
		}
		if _, err := os.Stat(s.NativeResources[p.ResourceID].Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("child target survived master cancellation")
		}
	}
}

func TestPreparingChildDriveUsesParentThenChildWindow(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := plannedSplitMaster(t)
	s := prepareChildFrontier(t, d)
	child, err := testDependencies().Open(d.f.root, s.ChildCreation.Children[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	unparent, err := d.f.acquireNativeWindow()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := child.Drive()
		done <- err
	}()
	unchild, err := child.acquireNativeWindow()
	if err != nil {
		unparent()
		t.Fatal(err)
	}
	unchild()
	unparent()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state, err := child.engine.Load()
	if err != nil || state.State.Phase != workflow.PhasePreparing {
		t.Fatal("unreleased child activated", err)
	}
}

func TestMasterAbortWaitsForReleasedChildEffectsBeforeTargetCleanup(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, inFlight := range []bool{false, true} {
		t.Run(fmt.Sprintf("worker=%t", inFlight), func(t *testing.T) {
			master := splitMaster(t)
			master.drive()
			parent := driverState(t, master)
			children := make([]*validationDriver, len(parent.ChildCreation.Children))
			actions := make([][]string, len(children))
			executions := map[string]workflow.ExecutionRef{}
			var paths []string
			for i, plan := range parent.ChildCreation.Children {
				f, err := testDependencies().Open(master.f.root, plan.RunID)
				if err != nil {
					t.Fatal(err)
				}
				run, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
				children[i] = child
				paths = append(paths, parent.NativeResources[plan.ResourceID].Path)
				if !inFlight {
					continue
				}
				child.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, sliceLanePlan())

				child.drive()
				for id, input := range child.run.ValidationInputs {
					actions[i] = append(actions[i], id)
					paths = append(paths, input.Workspace.Path)
					child.receipt(id)
					execution, exists := driverState(t, child).ExecutionRef(input.Binding.Task)
					if !exists {
						t.Fatal("child receipt omitted its original physical execution")
					}
					executions[id] = execution
				}
				if len(actions[i]) == 0 {
					t.Fatal("child has no actual issued worker")
				}
			}
			parentEvent := abortCreationChild(t, master)
			parentAuthority, ok := driverState(t, master).AbortEvent()
			if !ok {
				t.Fatal("parent cancellation has no actual accepted authority")
			}
			var err error
			master.f, err = testDependencies().Open(master.f.root, master.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			master.drive()
			if inFlight {
				if master.run.Status != "ABORTING" {
					t.Fatal("master ended while child work was in flight")
				}
				for _, path := range paths {
					if _, err := os.Stat(path); err != nil {
						t.Fatal("master removed an active child workspace", err)
					}
				}
				if err := master.f.engine.BeginCleanup(runstate.Observation{}); err == nil {
					t.Fatal("master cleanup accepted without actual child terminal facts")
				}
				for _, child := range children {
					state := driverState(t, child)
					record, ok := state.AbortEvent()
					if state.SliceChild.ParentAbort == nil || !ok || !reflect.DeepEqual(record, parentAuthority) || len(state.ExecutableHostActions(child.f.definition)) == 0 {
						t.Fatal("waiting sibling blocked parent cancellation propagation")
					}
					for _, resource := range state.NativeResources {
						if resource.Ref != "" && resource.Identity != "" {
							if _, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "show-ref", "--verify", resource.Ref); err != nil {
								t.Fatal("cancellation removed a ref before its worker stopped", err)
							}
						}
					}
				}
				var err error
				master.f, err = testDependencies().Open(master.f.root, master.f.runID)
				if err != nil {
					t.Fatal(err)
				}
				master.drive()
				for i := len(children) - 1; i >= 0; i-- {
					child := children[i]
					child.run, err = child.f.Show()
					if err != nil {
						t.Fatal(err)
					}
					for _, action := range actions[i] {
						child.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: action, Execution: executions[action], Provider: child.host(), Outcome: workflow.OutcomeRuntimeError, PayloadDigest: "late-" + action, FailureClass: "TRANSIENT_ENGINE_ERROR"}})
					}
					for _, intent := range child.run.AdapterIntents {
						if intent.Terminate == nil {
							t.Fatal("parent cancellation signed business work")
						}
					}
					child.completeWorkerTerminations()
					master.drive()
					if i != 0 {
						if master.run.Status != "ABORTING" {
							t.Fatal("master ignored another active child")
						}
						for _, plan := range parent.ChildCreation.Children {
							if _, err := os.Stat(parent.NativeResources[plan.ResourceID].Path); err != nil {
								t.Fatal("master cleaned targets before every child ended", err)
							}
						}
					}
				}
			}
			if master.run.Status != "ABORTED" {
				t.Fatal("master cancellation did not finish", master.run.Status)
			}
			for _, plan := range parent.ChildCreation.Children {
				c, err := testDependencies().Open(master.f.root, plan.RunID)
				if err != nil {
					t.Fatal(err)
				}
				run, err := c.Show()
				if err != nil || run.Status != "ABORTED" || run.Termination == nil || !run.Termination.ResourcesCleaned() {
					t.Fatal("released child survived parent cancellation", err)
				}
				if !reflect.DeepEqual(run.lastEvent, &parentAuthority) {
					t.Fatal("child terminal replaced the parent accepted authority")
				}
				if _, copied := run.Termination.Events[string(parentEvent.ID)]; copied {
					t.Fatal("parent acceptance was copied into the child replay ledger")
				}
				before := installationFiles(t, c.stateDir)
				if _, _, err := submitDirectUser(t, c, parentEvent); err == nil {
					t.Fatal("child replay accepted an event accepted only by its parent")
				}
				if _, err := c.Drive(); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(before, installationFiles(t, c.stateDir)) {
					t.Fatal("terminal cancellation replay changed child evidence")
				}
				if _, err := os.Stat(parent.NativeResources[plan.ResourceID].Path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("child target survived cancellation")
				}
				if _, err := (vcs.ExecRunner{}).Run(master.f.root, "git", "show-ref", "--verify", parent.NativeResources[plan.ResourceID].Ref); err == nil {
					t.Fatal("child target ref survived terminal cancellation")
				}
			}
		})
	}
}

func TestMasterAbortWaitsForChildOwnedByAnotherConsumer(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMaster(t)
	state := driverState(t, master)
	obligation := state.ChildCreation.Children[0]
	child, err := testDependencies().Open(master.f.root, obligation.RunID)
	if err != nil {
		t.Fatal(err)
	}
	target := state.NativeResources[obligation.ResourceID].Path
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	type outcome struct {
		result AdvanceResult
		err    error
	}
	wait := func(done <-chan outcome) AdvanceResult {
		t.Helper()
		select {
		case received := <-done:
			if received.err != nil {
				t.Fatal(received.err)
			}
			return received.result
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return AdvanceResult{}
		}
	}
	childWaiting, childDone := make(chan outcome, 1), make(chan outcome, 1)
	resume := make(chan struct{})
	go func() {
		result, err := child.AdmitAndAdvance(ctx, Session{ObserveOnly: true, Subscribe: true, Respond: func(result AdvanceResult, err error) {
			childWaiting <- outcome{result, err}
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}})
		childDone <- outcome{result, err}
	}()
	if run := wait(childWaiting).Run; run.RunID != child.runID || run.Status != "ACTIVE" {
		t.Fatal("independent child consumer did not reach the active boundary", run.RunID, run.Status)
	}
	master.run = decideAbort(t, master.f)
	masterWaiting, masterDone := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		result, err := master.f.AdmitAndAdvance(ctx, Session{
			ObserveOnly: true,
			Subscribe:   true,
			OwnRun:      func(_ string, id string) bool { return id != child.runID },
			Respond:     func(result AdvanceResult, err error) { masterWaiting <- outcome{result, err} },
		})
		masterDone <- outcome{result, err}
	}()
	waiting := wait(masterWaiting)
	if waiting.Run.Status != "ABORTING" || waiting.Children[child.runID].Status != "ABORTING" {
		t.Fatal("master bypassed the child's existing consumer", waiting.Run.Status, waiting.Children[child.runID].Status)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal("master cleaned the child's native target before settlement", err)
	}
	close(resume)
	if childRun := wait(childDone).Run; childRun.Status != "ABORTED" || childRun.Termination == nil || !childRun.Termination.ResourcesCleaned() {
		t.Fatal("existing child consumer did not accept the signed cancellation", childRun.Status)
	}
	if parentRun := wait(masterDone).Run; parentRun.Status != "ABORTED" || parentRun.Termination == nil || !parentRun.Termination.ResourcesCleaned() {
		t.Fatal("master did not resume after child settlement", parentRun.Status)
	}
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("master did not clean the child's exact native target", err)
	}
}

// retainNativeEvidence copies the original state, intents and receipts before
// the scenario's temporary project is removed. It is a test-only evidence sink.
func retainNativeEvidence(t *testing.T, f *Application) {
	t.Helper()
	destination := os.Getenv("FORMAL_GATES_TEST_EVIDENCE")
	if destination == "" {
		return
	}
	t.Cleanup(func() {
		for _, relative := range []string{EngineNamespace, ".gates/tmp"} {
			source := filepath.Join(f.root, relative)
			err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					if os.IsNotExist(err) {
						return nil
					}
					return err
				}
				if entry.IsDir() || !entry.Type().IsRegular() {
					return nil
				}
				name, err := filepath.Rel(f.root, path)
				if err != nil {
					return err
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				target := filepath.Join(destination, t.Name(), name)
				if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
					return err
				}
				return os.WriteFile(target, data, 0600)
			})
			if err != nil {
				t.Error("retain native scenario evidence:", err)
			}
		}
	})
}

// The producer's selected requirement, solution and reference stay together
// through creation, recovery and a subsequent parent confirmation.
func TestChildCreationPreservesPreparedMaterialConfirmation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", changed), func(t *testing.T) {
			root := t.TempDir()
			snapshotRepoCommits(t, root)
			solution, reference := "# Solution\nUse the supported command.\n", "# Reference\nSupported outcome contract.\n"
			for path, body := range map[string]string{"design.md": solution, "reference.md": reference} {
				if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			runner := vcs.ExecRunner{}
			for _, args := range [][]string{{"add", "design.md", "reference.md"}, {"commit", "-m", "Selected material"}} {
				if _, err := runner.Run(root, "git", args...); err != nil {
					t.Fatal(err)
				}
			}
			base, err := vcs.New(root, nil).Resolve()
			if err != nil {
				t.Fatal(err)
			}
			preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "design.md", []string{"reference.md"}, true)
			if err != nil {
				t.Fatal(err)
			}
			ensureEditableConfiguration(t, root)
			f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Capacity: 16, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "validation", Provider: fixtureProvider, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}})
			if err != nil {
				t.Fatal(err)
			}
			master := &validationDriver{t: t, f: f, run: run, revision: preview.Revision, provider: f.admission.Provider, git: f.vcs}
			retainNativeEvidence(t, f)
			master.drive()
			passPreDevelopmentReviews(t, master, splitCommandPlan())
			document := validationDocument
			if changed {
				document += "\n"
				solution += "\n"
				reference += "\n"
				beginValidationRequirementChange(master)
				for path, body := range map[string]string{"design.md": solution, "reference.md": reference} {
					if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
				}
				priorPlan := driverState(t, master).ReadinessProposal()
				confirmValidationDocument(master, "", nil, document, false)
				refreshValidationPlan(master, priorPlan)
				master.revision = driverState(t, master).RequirementRevision()
			}
			current, err := PrepareIntake(root, "requirements.md", "design.md", []string{"reference.md"}, true)
			if err != nil {
				t.Fatal(err)
			}
			current.IntakeCandidate.IntakeID = preview.IntakeCandidate.IntakeID
			current.IntakeCandidate.ClarificationDigest = preview.IntakeCandidate.ClarificationDigest
			master.adoptPlan()
			master.drive()
			parent := driverState(t, master)
			confirmation := parent.CurrentIntakeConfirmation()
			if !reflect.DeepEqual(confirmation, &current.IntakeCandidate) || !reflect.DeepEqual(parent.ChildCreation.Intake, confirmation) {
				t.Fatal("creation changed the prepared confirmation")
			}
			master.reopen()
			master.drive()
			if !reflect.DeepEqual(driverState(t, master).ChildCreation, parent.ChildCreation) {
				t.Fatal("repeated parent preparation changed the material confirmation")
			}
			var children []*validationDriver
			for _, plan := range parent.ChildCreation.Children {
				childFacade, err := testDependencies().Open(root, plan.RunID)
				if err != nil {
					t.Fatal(err)
				}
				childRun, err := childFacade.Drive()
				if err != nil {
					t.Fatal(err)
				}
				child := &validationDriver{t: t, f: childFacade, run: childRun, revision: master.revision, git: childFacade.vcs}
				children = append(children, child)
				state := driverState(t, child)
				metadata, err := childFacade.request()
				if err != nil {
					t.Fatal(err)
				}
				wantActivation := workflow.NewGuaranteeActivation(master.revision, confirmation.SolutionRevision, *current.RequirementDocument)
				if !reflect.DeepEqual(state.IntakeConfirmationReceipt, &preview.IntakeCandidate) || !reflect.DeepEqual(metadata.IntakeConfirmationReceipt, preview.IntakeCandidate) || len(state.RequirementRevisions) != 1 || state.RequirementRevisions[0].Revision != preview.Revision || state.RequirementRevisions[0].StateRevision != state.IntakeReceipt.Revision || !reflect.DeepEqual(state.SliceChild.InheritedIntake, confirmation) || !reflect.DeepEqual(state.CurrentIntakeConfirmation(), confirmation) || !reflect.DeepEqual(state.RequirementGuarantee, wantActivation) {
					t.Fatal("child changed the initial receipt, ledger, inherited confirmation or activation")
				}
				child.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, state.InheritedDevelopmentPlan())
				child.drive()
				id, input := planBatchAction(child, state.InheritedDevelopmentPlan().Batches[0].ID)
				if input.Binding.Generation != 0 || input.Manifest.Binding.SolutionRevision != confirmation.SolutionRevision {
					t.Fatal("initial child work lost its creation epoch or solution")
				}
				assertConfirmedMaterial(t, child, input, document)
				material, err := readWorkerMaterial(child.run.WorkerMaterials[id])
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(material.Input.Intake, confirmation) || !reflect.DeepEqual(material.Input.Materials, current.Materials) {
					t.Fatal("child worker material changed the selected identity or complete source bytes")
				}
			}
			solution += "\n"
			reference += "\n"
			beginValidationRequirementChange(master)
			for path, body := range map[string]string{"design.md": solution, "reference.md": reference} {
				if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			master.run, err = master.f.Show()
			if err != nil {
				t.Fatal(err)
			}
			priorPlan := driverState(t, master).ReadinessProposal()
			confirmValidationDocument(master, "", nil, document+"\n", false)
			refreshValidationPlan(master, priorPlan)
			master.drive()
			latest := driverState(t, master).CurrentIntakeConfirmation()
			if reflect.DeepEqual(latest, confirmation) {
				t.Fatal("cascade fixture did not create a distinct complete confirmation")
			}
			for _, child := range children {
				child.reopen()
				child.drive()
				state := driverState(t, child)
				if !reflect.DeepEqual(state.CurrentIntakeConfirmation(), latest) || !reflect.DeepEqual(state.RequirementRevisions[len(state.RequirementRevisions)-1].Intake, latest) || !reflect.DeepEqual(state.SliceChild.InheritedIntake, confirmation) || !reflect.DeepEqual(state.IntakeConfirmationReceipt, &preview.IntakeCandidate) || state.SliceChild.RequirementRevision != parent.ChildCreation.RequirementRevision || state.SliceChild.ParentChange == nil {
					t.Fatal("parent cascade replaced the creation epoch or failed to select its local confirmation")
				}
				child.reopen()
				child.drive()
				if !reflect.DeepEqual(driverState(t, child).SliceChild.InheritedIntake, confirmation) {
					t.Fatal("repeated recovery changed inherited material")
				}
			}
		})
	}
}
