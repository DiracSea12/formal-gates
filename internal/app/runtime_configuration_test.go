package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestRunsBoundToOneConfigurationReadItsSavedValueAtDispatch(t *testing.T) {
	requireEndToEnd(t)
	first, root := workerMaterialFacade(t)
	req, err := first.request()
	if err != nil {
		t.Fatal(err)
	}
	req.RunID = "shared-second"
	if err := IdentifyIntake(&req.IntakeConfirmationReceipt); err != nil {
		t.Fatal(err)
	}
	second, _, err := startWithSelectedIntake(t, StartOptions{Root: root, Request: req, Admission: &first.admission})
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := first.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	frozen := map[string]string{}
	for _, f := range []*Application{first, second} {
		snapshot, err = f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(snapshot.State.Settings)
		frozen[f.runID] = string(data)
	}
	config := filepath.Join(root, ".gates", "config.json")
	original, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	hold := func() {
		t.Helper()
		run, err := first.Drive()
		if err != nil || len(run.PendingActions) != 0 || run.Next.Wait == nil || run.Next.Wait.Reason != workflow.WaitConfigurationUnavailable || run.Next.Wait.Detail == "" {
			t.Fatalf("configuration fault did not stop and report: %+v %v", run.Next, err)
		}
		before, err := os.ReadFile(filepath.Join(first.stateDir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		shown, err := first.Show()
		after, _ := os.ReadFile(filepath.Join(first.stateDir, "state.json"))
		if err != nil || shown.Next.Wait == nil || shown.Next.Wait.Detail == "" || string(before) != string(after) {
			t.Fatal("Show failed to report without writing", err)
		}
	}
	if err := os.WriteFile(config, []byte(`{"configurations":`), 0600); err != nil {
		t.Fatal(err)
	}
	hold()
	if err := os.WriteFile(config, []byte(`{"configuration":"工作"}`), 0600); err != nil {
		t.Fatal(err)
	}
	hold()
	if err := os.WriteFile(config, original, 0600); err != nil {
		t.Fatal(err)
	}
	choice := settings.ExecutionChoice{Model: "saved-model", ReasoningEffort: "high"}
	if _, err := settings.EditConfiguration(root, home, "project", "工作", nil, func(value *settings.Configuration) error {
		value.Execution = map[string]settings.ExecutionChoice{"product-review": choice}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*Application{first, second} {
		run, err := f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		snap, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		actual, _ := json.Marshal(snap.State.Settings)
		if string(actual) != frozen[f.runID] {
			t.Fatal("library edit changed frozen Values", f.runID)
		}
		if run.Configuration.Name != "工作" || !run.Configuration.Configuration.Execution["product-review"].Equal(choice) || len(snap.State.AppliedConfigurations) != 2 {
			t.Fatal("run did not read the shared named configuration", f.runID, run.Configuration)
		}
		if len(run.PendingActions) != 1 {
			t.Fatal("next dispatch was not issued", f.runID)
		}
		for id := range run.PendingActions {
			execution, known := snap.State.ActionExecutionChoice(id)
			if !known || execution.Model != choice.Model || execution.ReasoningEffort != choice.ReasoningEffort {
				t.Fatal("dispatch record lost the actual saved value", execution)
			}
		}
		if !slices.Equal(snap.State.AppliedConfigurations[1].Changed, []string{"execution.product-review"}) {
			t.Fatal("field-level history lost the execution change")
		}
	}
}

func TestBoundLibraryRequiresExactNamesAndReportsParsingFailure(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	if _, err := configurationLibrary(root)("2"); err == nil {
		t.Fatal("run binding accepted a displayed position")
	}
	path := filepath.Join(root, ".gates", "config.json")
	if err := os.WriteFile(path, []byte(`{"unknown-setting":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil || run.Next.Wait == nil || !strings.Contains(run.Next.Wait.Detail, "unknown") {
		t.Fatal("unknown library fields did not report their cause", run.Next, err)
	}
}

func TestConfigurationWritePreviewsEffectsWithoutChangingRun(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(f.stateDir, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	name := snapshot.State.ConfigurationName()
	_, err = settings.EditConfiguration(root, home, "project", name, nil, func(candidate *settings.Configuration) error {
		candidate.SetFlowNodeEnabled("product-review", false)
		return nil
	}, f.dependencies.ConfigurationWriteGuard(root, nil))
	var required *ConfigurationUserControlRequired
	if !errors.As(err, &required) || len(required.Change.Effects) != 1 || !slices.Equal(required.Change.Effects[0].Nodes, []string{"product-review"}) {
		t.Fatal("candidate preview lost the disabled responsibility", err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	snapshot2, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) || snapshot2.Revision != snapshot.Revision || len(snapshot2.State.Decisions) != len(snapshot.State.Decisions) || len(snapshot2.State.AppliedConfigurations) != len(snapshot.State.AppliedConfigurations) {
		t.Fatal("candidate preview changed run state", err)
	}
}

func TestSelectingAllCurrentOrdinaryGatesKeepsQAWithoutConfirmation(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	name := snapshot.State.ConfigurationName()
	guard := f.dependencies.ConfigurationWriteGuard(root, nil)
	if _, err := settings.EditConfiguration(root, home, "project", name, nil, func(candidate *settings.Configuration) error {
		candidate.SetQAMode(settings.BlackboxQAID, true)
		candidate.SetQAMode(settings.WhiteboxQAID, true)
		return nil
	}, guard); err != nil {
		t.Fatal(err)
	}
	catalogue, err := gateCatalog(f.admission.Target, root)
	if err != nil {
		t.Fatal(err)
	}
	gates := catalogue.RouteCandidates()
	if len(gates) == 0 {
		t.Fatal("fixture has no ordinary gates")
	}
	if _, err := settings.EditConfiguration(root, home, "project", name, nil, func(candidate *settings.Configuration) error {
		candidate.Gates = &gates
		return nil
	}, guard); err != nil {
		t.Fatal("listing every current ordinary gate should save directly", err)
	}
	saved, err := StartConfiguration(root, name)
	if err != nil || saved.Configuration.Gates == nil || !slices.Equal(*saved.Configuration.Gates, gates) ||
		!saved.Configuration.QAModeEnabled(settings.BlackboxQAID) || !saved.Configuration.QAModeEnabled(settings.WhiteboxQAID) {
		t.Fatal("saved configuration did not retain the explicit ordinary gate list and both QA modes", saved.Configuration, err)
	}
	_, err = settings.EditConfiguration(root, home, "project", name, nil, func(candidate *settings.Configuration) error {
		candidate.SetQAMode(settings.BlackboxQAID, false)
		return nil
	}, guard)
	var required *ConfigurationUserControlRequired
	if !errors.As(err, &required) || len(required.Change.Effects) != 1 ||
		!slices.Equal(required.Change.Effects[0].Nodes, []string{"qa-blackbox"}) || len(required.Change.Effects[0].Gates) != 0 {
		t.Fatal("disabling black-box QA should require confirmation of the QA reduction", err)
	}
}

func TestReopenKeepsFrozenValuesAndAppliedConfiguration(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := reopened.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("Open wrote or reset configuration facts", err)
	}
	if after.State.Settings.ConfigurationSource != "" || !reflect.DeepEqual(after.State.Settings.Configuration, settings.Configuration{}) || after.State.ConfigurationName() != "工作" || len(after.State.AppliedConfigurations) != 1 {
		t.Fatal("binding and initial applied snapshot do not have separate owners")
	}
	if after.State.AppliedConfigurations[0].Preview == nil || after.State.AppliedConfigurations[0].Effect == nil {
		t.Fatal("initial snapshot lost its applied content")
	}
}

func TestChildSettingsCarryTheBoundNameWithoutAFrozenSuite(t *testing.T) {
	parent := &workflow.State{Settings: &settings.Effective{ConfigurationName: "工作", Values: settings.Values{Model: "frozen-default"}}}
	inherited := stateSettings(parent)
	if inherited.ConfigurationName != parent.ConfigurationName() || !reflect.DeepEqual(inherited.Configuration, settings.Configuration{}) || inherited.Values.Model != "frozen-default" {
		t.Fatal("child settings did not preserve the sole binding and frozen defaults")
	}
}

func TestChildReadsMasterBoundConfigurationAfterCreation(t *testing.T) {
	requireEndToEnd(t)
	master := nativeMasterDriver(t)
	platform := selectionPlatformFixture(t, "shared-child", true)
	first := saveExecution(t, master.f, ExecutionSelectionInput{Node: "development", Platform: platform.descriptor.ID, Model: "Careful"})
	passPreDevelopmentReviews(t, master, splitCommandPlan())
	master.adoptPlan()
	child, _, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := child.engine.Load()
	if err != nil || before.State.ConfigurationName() != driverState(t, master).ConfigurationName() || !before.State.EffectiveExecutionChoice("development").Equal(first) {
		t.Fatal("child did not inherit the master's binding", err)
	}
	saved := saveExecution(t, master.f, ExecutionSelectionInput{Node: "development", Model: "Fast"})
	reopened, err := testDependencies().Open(child.root, child.runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reopened.engine.Drive(runstate.Observation{}); err != nil {
		t.Fatal(err)
	}
	after, err := reopened.engine.Load()
	if err != nil || !after.State.EffectiveExecutionChoice("development").Equal(saved) || after.State.ConfigurationName() != before.State.ConfigurationName() {
		t.Fatal("child kept a creation execution snapshot instead of reading the bound name", err)
	}
}
