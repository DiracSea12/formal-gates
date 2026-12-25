package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestChildCreationPreservesIdentityAcrossConfigurationEdits(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, window := range []string{"unchanged", "before-plan", "after-plan", "between-children", "restored"} {
		t.Run(window, func(t *testing.T) {
			d := plannedSplitMaster(t)
			parent := driverState(t, d)
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			edit := func(enabled bool, model string) {
				t.Helper()
				_, err := settings.EditConfiguration(d.f.root, home, "project", parent.ConfigurationName(), nil, func(c *settings.Configuration) error {
					c.SetFlowNodeEnabled("repair", enabled)
					if model != "" {
						if c.Execution == nil {
							c.Execution = map[string]settings.ExecutionChoice{}
						}
						c.Execution["development"] = settings.ExecutionChoice{Provider: d.host(), Model: model}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if window == "before-plan" {
				edit(false, "")
			}
			digest, err := d.f.vcs.TreeDigest(parent.AcceptedNativeSnapshot())
			if err != nil {
				t.Fatal(err)
			}
			if err := d.f.engine.PrepareChildren(digest, runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			parent = driverState(t, d)
			creation := parent.ChildCreation
			bootstrapped := map[string]*workflow.State{}
			activated := map[string]*workflow.State{}
			prepare := func(plan workflow.ChildPreparation) {
				t.Helper()
				child, err := d.f.prepareChild(parent, plan, OwnerBinding{})
				if err != nil {
					t.Fatal(err)
				}
				if err := d.f.finishChildBootstrap(child); err != nil {
					t.Fatal(err)
				}
				if _, err := child.Drive(); err != nil {
					t.Fatal(err)
				}
				snapshot, err := child.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if snapshot.State.Phase != workflow.PhasePreparing || len(snapshot.State.PendingActions()) != 0 || len(snapshot.State.Decisions) != 0 {
					t.Fatal("an unreleased child dispatched work or fabricated a decision")
				}
				bootstrapped[plan.RunID] = snapshot.State
			}
			if window == "between-children" {
				prepare(creation.Children[0])
			}
			if window == "after-plan" || window == "between-children" || window == "restored" {
				edit(false, "")
			}
			if window == "between-children" {
				prepare(creation.Children[1])
				if bootstrapped[creation.Children[0].RunID].FlowNodeEnabled("repair") == bootstrapped[creation.Children[1].RunID].FlowNodeEnabled("repair") {
					t.Fatal("siblings did not sample different library values")
				}
			}
			if window == "restored" {
				for _, plan := range creation.Children {
					prepare(plan)
				}
				edit(true, "")
			}
			enabled := window == "unchanged" || window == "restored"
			for attempt := 0; attempt < 2; attempt++ {
				d.reopen()
				d.drive()
				current := driverState(t, d)
				if len(current.SliceChildren) != 2 || !reflect.DeepEqual(current.ChildCreation, creation) {
					t.Fatal("recovery changed the creation plan or released a partial member set")
				}
				for _, plan := range creation.Children {
					if current.SliceChildren[plan.SliceID] != plan.RunID {
						t.Fatal("recovery changed a planned child identity")
					}
					child, err := testDependencies().Open(d.f.root, plan.RunID)
					if err != nil {
						t.Fatal(err)
					}
					snapshot, err := child.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
					s := snapshot.State
					if s.RunID != plan.RunID || s.ConfigurationName() != parent.ConfigurationName() || s.NativeRoot != current.NativeResources[plan.ResourceID].Path || s.Phase != workflow.PhaseDevelopmentParallel {
						t.Fatal("released child lost its origin or activation boundary")
					}
					if s.FlowNodeEnabled("repair") != enabled || len(s.Decisions) != 0 {
						t.Fatal("activation did not apply the latest library value through the ordinary path")
					}
					for _, attempt := range s.ActiveAttempts() {
						if execution, exists := attempt.CurrentExecution(); exists && execution.ClaimRevision != 0 {
							t.Fatal("child activation froze execution without its native parent receiver")
						}
					}
					if original := activated[plan.RunID]; original != nil {
						if !reflect.DeepEqual(original.Tasks, s.Tasks) || !reflect.DeepEqual(original.Attempts, s.Attempts) {
							t.Fatal("repeated child activation replaced its issued task or attempt")
						}
					} else {
						activated[plan.RunID] = s
					}
					if original := bootstrapped[plan.RunID]; original != nil {
						if original.StartedAt != s.StartedAt || original.NativeRoot != s.NativeRoot || original.NativeHandle != s.NativeHandle || !reflect.DeepEqual(original.SliceChild, s.SliceChild) {
							t.Fatal("activation replaced the established child")
						}
					} else {
						bootstrapped[plan.RunID] = s
					}
				}
			}
			edit(enabled, "shared-child-model")
			var children []*validationDriver
			for _, plan := range creation.Children {
				child, err := testDependencies().Open(d.f.root, plan.RunID)
				if err != nil {
					t.Fatal(err)
				}
				run, err := child.Show()
				if err != nil {
					t.Fatal(err)
				}
				driver := &validationDriver{t: t, f: child, run: run, revision: d.revision, git: child.vcs}
				driver.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, driverState(t, driver).InheritedDevelopmentPlan())
				driver.drive()
				action, input := planBatchAction(driver, driverState(t, driver).InheritedDevelopmentPlan().Batches[0].ID)
				state := driverState(t, driver)
				choice, known := state.ActionExecutionChoice(action)
				if !known || choice.Model != "shared-child-model" || input.Binding.Task != state.PendingActions()[action].Task {
					t.Fatal("activated child did not dispatch from its current bound library")
				}
				children = append(children, driver)
			}
			edit(enabled, "updated-child-model")
			for _, child := range children {
				before := driverState(t, child)
				action, _ := planBatchAction(child, driverState(t, child).InheritedDevelopmentPlan().Batches[0].ID)
				pending := before.PendingActions()[action]
				attempt, _ := before.AttemptForAction(action)
				if execution, exists := attempt.CurrentExecution(); exists && execution.ClaimRevision != 0 {
					t.Fatal("the rebind fixture already claimed its worker")
				}
				child.reopen()
				child.drive()
				after := driverState(t, child)
				choice, known := after.ActionExecutionChoice(action)
				if !known || choice.Model != "updated-child-model" || after.PendingActions()[action] != pending || after.ActiveAttempts()[pending.Task].ID != before.ActiveAttempts()[pending.Task].ID {
					t.Fatal("library rebind changed the unclaimed worker's task or attempt identity")
				}
				if !reflect.DeepEqual(before.Decisions, after.Decisions) || !reflect.DeepEqual(before.PendingAsks, after.PendingAsks) || after.ConfigurationName() != parent.ConfigurationName() || after.StartedAt != bootstrapped[child.f.runID].StartedAt {
					t.Fatal("library edit created a control or rebuilt a child")
				}
			}
		})
	}
}

func TestSharedExecutionConfigurationUpdatesOnlyUnclaimedChild(t *testing.T) {
	requireEndToEnd(t)
	root := testkit.ShortRoot(t)
	testkit.ConfigureNativePaths(t, root, host.DeepSeek, host.Codex, host.Claude)
	base := snapshotRepoCommits(t, root)[0]
	owner, caller := dshCommandAuthority(t, false)
	ensureEditableConfiguration(t, root)
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{
		Root: root, ArtifactRoot: root, Capacity: 16, Owner: owner,
		Admission: testAdmission(t, root, "candidate", "sha256:package", owner.Provider),
		Request:   StartRequest{RunID: "validation", Provider: owner.Provider, BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.dependencies.NativeConfigRoot = harness.NativeConfigRoot
	f.dependencies.NativeExecutionBinding = harness.NativeBinding
	session := Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller, NativeStart: func() bool { return true }, ReceiveOperations: func() bool { return true }}
	master := &validationDriver{t: t, f: f, run: run, revision: intake.Revision, git: f.vcs, session: session}
	master.drive()
	plan := splitCommandPlan()
	passPreDevelopmentReviews(t, master, plan)
	master.adoptPlan()

	issue := func(slice, batch string) (*validationDriver, string) {
		t.Helper()
		f, run, err := createdSliceFacade(t, master.f, slice, OwnerBinding{})
		if err != nil {
			t.Fatal(err)
		}
		child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs, session: session}
		child.confirmSliceRoute(developmentplan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, plan)
		child.drive()
		action, _ := planBatchAction(child, batch)
		return child, action
	}
	claimed, claimedAction := issue("lane-core", "command")
	queued, queuedAction := issue("lane-tooling", "lane-tooling")
	name := driverState(t, claimed).ConfigurationName()
	if driverState(t, queued).ConfigurationName() != name {
		t.Fatal("the two children must use the same named configuration")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	guard := master.f.dependencies.ConfigurationWriteGuard(master.f.root, nil)
	edit := func(choice settings.ExecutionChoice) error {
		_, err := settings.EditConfiguration(master.f.root, home, "project", name, nil, func(config *settings.Configuration) error {
			if config.Execution == nil {
				config.Execution = map[string]settings.ExecutionChoice{}
			}
			config.Execution["development"] = choice
			return nil
		}, guard)
		return err
	}
	requireChoice := func(child *validationDriver, action string, want settings.ExecutionChoice) {
		t.Helper()
		got, known := driverState(t, child).ActionExecutionChoice(action)
		if !known || !got.Equal(want) {
			t.Fatalf("action %q execution choice = %+v, want %+v", action, got, want)
		}
	}
	original := settings.ExecutionChoice{
		Provider: host.Codex, Model: "gpt-6.1-terra", ReasoningEffort: "low",
		Options: map[string]string{"model_context_window": "262000"},
	}
	next := settings.ExecutionChoice{Provider: host.Claude, Model: "claude-haiku", ReasoningEffort: "high"}
	if err := edit(original); err != nil {
		t.Fatal("saving the original execution choice", err)
	}
	claimed.drive()
	queued.drive()
	claimed.receipt(claimedAction)
	requireChoice(claimed, claimedAction, original)
	requireChoice(queued, queuedAction, original)
	if err := edit(next); err != nil {
		t.Fatal("saving the execution choice for the unclaimed sibling", err)
	}
	saved, err := StartConfiguration(master.f.root, name)
	if err != nil || !saved.Configuration.Execution["development"].Equal(next) {
		t.Fatal("the shared library did not save the new execution choice", saved.Configuration, err)
	}
	claimed.reopen()
	claimed.drive()
	if !slices.ContainsFunc(claimed.run.NodeStates, func(node workflow.ExecutionNodeState) bool {
		return node.Node == "development" && node.Running && !node.Editable
	}) {
		t.Fatal("claimed development must remain read-only in the run")
	}
	requireChoice(claimed, claimedAction, original)
	replaceFixtureExecution(t, claimed, claimedAction)
	requireChoice(claimed, claimedAction, original)
	queued.reopen()
	queued.drive()
	requireChoice(queued, queuedAction, next)
	queued.receipt(queuedAction)
	requireChoice(queued, queuedAction, next)
}

func TestCompletedChildConfigurationLeavesMasterContinuation(t *testing.T) {
	requireEndToEnd(t)
	master := dependencyMaster(t, true)
	child := openDependencyChild(t, master, "core")
	finishDependencyChild(t, child)
	if !slices.ContainsFunc(child.run.NodeStates, func(node workflow.ExecutionNodeState) bool {
		return node.Node == "development" && node.Completed && !node.Editable
	}) {
		t.Fatal("completed child development must remain read-only before integration")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	name := driverState(t, master).ConfigurationName()
	guard := master.f.dependencies.ConfigurationWriteGuard(master.f.root, nil)
	edit := func(node, model string) error {
		_, err := settings.EditConfiguration(master.f.root, home, "project", name, nil, func(config *settings.Configuration) error {
			if config.Execution == nil {
				config.Execution = map[string]settings.ExecutionChoice{}
			}
			config.Execution[node] = settings.ExecutionChoice{Model: model}
			return nil
		}, guard)
		return err
	}
	_, err = settings.EditConfiguration(master.f.root, home, "project", name, nil, func(config *settings.Configuration) error {
		config.SetFlowNodeEnabled("development", false)
		return nil
	}, guard)
	if err == nil || !strings.Contains(err.Error(), "outstanding QA, gate, or repair work cannot be saved with the development node disabled") {
		t.Fatalf("expected a route change that prevents the master from continuing to be rejected, got %v", err)
	}
	if err := edit("development", "gpt-6.1-terra"); err != nil {
		t.Fatal("a completed child blocked saving the model for future development", err)
	}
	if err := edit("qa-blackbox", "gpt-6.1-terra"); err != nil {
		t.Fatal("a child waiting for integration blocked an edit to disabled QA while the master could continue", err)
	}
	master.drive()
	if !driverState(t, master).SliceEnteredMainline(child.f.runID) {
		t.Fatal("master did not accept the completed child into the mainline")
	}
	if err := edit("development", "gpt-6.2-sol"); err != nil {
		t.Fatal("an integrated child blocked an edit for unfinished master and sibling development", err)
	}
}

func TestRestoringConfigurationPreviewsChildReductionsUnderMaster(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	other := t.TempDir()
	const name = "shared"
	initial := settings.DefaultConfiguration()
	initial.SetFlowNodeEnabled("qa", false)
	initial.Gates = &[]string{"quality"}
	if _, err := settings.WriteConfiguration(root, home, "user", name, initial, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "user", name, nil); err != nil {
		t.Fatal(err)
	}
	master := nativeMasterAt(t, root, snapshotRepoCommits(t, root)[0], nil)
	plan := splitCommandPlan()
	passPreDevelopmentReviews(t, master, plan)
	master.adoptPlan()
	f, run, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, revision: master.revision, git: f.vcs}
	child.drive()
	dependencies := master.f.dependencies
	approved := dependencies.ConfigurationWriteGuard(other, func(ConfigurationChange) error { return nil })
	if _, err := settings.EditConfiguration(other, home, "user", name, nil, func(value *settings.Configuration) error {
		value.SetFlowNodeEnabled("gate", false)
		return nil
	}, approved); err != nil {
		t.Fatal(err)
	}
	if bound := driverState(t, master).ConfigurationName(); bound != name {
		t.Fatalf("master bound %q rather than %q", bound, name)
	}
	if saved, err := StartConfiguration(root, name); err != nil || saved.Configuration.FlowNodeRuns("gate") {
		t.Fatal("the master library did not expose the changed user configuration", saved.Configuration, err)
	}
	if _, err := master.f.advanceLocal(nil); err != nil {
		t.Fatal(err)
	}
	current := driverState(t, master).AppliedConfiguration()
	childConfiguration := driverState(t, child).AppliedConfiguration()
	if current.FlowNodeRuns("gate") || !childConfiguration.FlowNodeRuns("gate") {
		t.Fatalf("expected master gate disabled and child gate enabled, got master=%t child=%t", current.FlowNodeRuns("gate"), childConfiguration.FlowNodeRuns("gate"))
	}
	otherBindings := func() (map[string][]string, error) { return dependencies.BoundConfigurations(other) }
	if _, err := settings.RenameConfiguration(other, home, "user", name, "different", otherBindings, nil, approved); err != nil {
		t.Fatal(err)
	}
	guard := dependencies.ConfigurationWriteGuard(root, nil)
	_, err = settings.WriteConfiguration(root, home, "project", name, current, false, nil, guard)
	var required *ConfigurationUserControlRequired
	if !errors.As(err, &required) || required.Change.Before != nil || len(required.Change.Effects) != 1 ||
		required.Change.Effects[0].RunID != master.f.runID || !slices.Equal(required.Change.Effects[0].Nodes, []string{"gate"}) {
		t.Fatal("restoring the name did not require approval of the child reduction under its master", err)
	}
}

func TestChildCreationRejectsDifferentConfigurationBinding(t *testing.T) {
	requireEndToEnd(t)
	d := plannedSplitMaster(t)
	parent := driverState(t, d)
	digest, err := d.f.vcs.TreeDigest(parent.AcceptedNativeSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.f.engine.PrepareChildren(digest, runstate.Observation{}); err != nil {
		t.Fatal(err)
	}
	parent = driverState(t, d)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	name, err := settings.SaveConfiguration(d.f.root, home, "project", "other-child-binding", parent.ConfigurationName(), nil)
	if err != nil {
		t.Fatal(err)
	}
	input := *parent
	input.Settings = stateSettings(parent)
	input.Settings.ConfigurationName = name
	plan := parent.ChildCreation.Children[0]
	child, err := d.f.prepareChild(&input, plan, OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.f.finishChildBootstrap(child); err != nil {
		t.Fatal(err)
	}
	actual, err := child.engine.Load()
	if err != nil || actual.State.ConfigurationName() != name {
		t.Fatal("negative child was not actually created under the other binding", err)
	}
	if _, err := child.Drive(); err == nil || !strings.Contains(err.Error(), "child creation origin differs from its master") {
		t.Fatal("a differently bound child accepted parent authority", err)
	}
	before, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		d.reopen()
		_, err := d.f.Drive()
		if err == nil || !strings.Contains(err.Error(), "child preparation does not prove the planned child") || len(driverState(t, d).SliceChildren) != 0 {
			t.Fatal("a different child binding was released", err)
		}
	}
	after, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("rejected child binding was rebuilt or rewritten", err)
	}
}
