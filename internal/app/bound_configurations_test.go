package app

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestBoundConfigurationsListUnfinishedRunsUnderTheirMaster(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	admission := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if _, err := settings.SaveConfiguration(root, home, "project", "工作", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "工作", nil, func(configuration *settings.Configuration) error {
		configuration.FlowSelection = &settings.FlowSelection{Disabled: []string{"start-readiness", "development", "qa", "gate", "repair"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	master := nativeMasterAt(t, root, base, nil)
	passPreDevelopmentReviews(t, master, splitCommandPlan())
	master.adoptPlan()
	_, child, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{})
	if err != nil || child.MasterRunID != master.f.runID {
		t.Fatal("slice child was not created under its master", child.MasterRunID, err)
	}
	reopened, err := testDependencies().Open(root, child.RunID)
	if err == nil {
		child, err = reopened.Show()
	}
	if err != nil || child.Status == "COMPLETE" || child.Status == "ABORTED" {
		t.Fatal("slice child is not an unfinished run the engine can open", child.Status, err)
	}
	start := func(id string) *Application {
		t.Helper()
		request := StartRequest{RunID: id, BaseSnapshot: base, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt()}
		if err := IdentifyIntake(&request.IntakeConfirmationReceipt); err != nil {
			t.Fatal(err)
		}
		f, _, err := startWithSelectedIntake(t, StartOptions{Root: root, Configuration: "工作", Request: request, Admission: admission})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	start("named-run")
	finished := start("finished-run")
	if run, err := abortVerifiedRun(t, finished); err != nil || run.Status != "ABORTED" {
		t.Fatal("run did not reach its terminal state", run.Status, err)
	}
	broken := filepath.Join(root, EngineNamespace, "broken-run")
	if err := os.MkdirAll(broken, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "request.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	bound, err := testDependencies().BoundConfigurations(root)
	want := map[string][]string{driverState(t, master).ConfigurationName(): {master.f.runID}, "工作": {"named-run"}}
	if err != nil || !reflect.DeepEqual(bound, want) {
		t.Fatalf("bound configurations = %v, want %v (%v)", bound, want, err)
	}
}

func TestConfigurationBindingSurvivesUnavailableGateProjection(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	_, gates := settings.GateDirs(root, home)
	if err := os.MkdirAll(gates, 0700); err != nil {
		t.Fatal(err)
	}
	const invalid = "invalid_gate.md"
	if err := os.WriteFile(filepath.Join(gates, invalid), []byte("Gate draft\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A read-only projection retains the applied configuration; new route and
	// configuration decisions still require the current gates.
	if projected, err := f.Show(); err != nil || !reflect.DeepEqual(projected.Configuration, run.Configuration) {
		t.Fatal("the gate draft replaced the run's applied configuration", err)
	}
	bindings, err := f.dependencies.BoundConfigurations(root)
	if err != nil || !reflect.DeepEqual(bindings[run.Configuration.Name], []string{run.RunID}) {
		t.Fatal("the gate projection erased a valid configuration binding", bindings, err)
	}
	guard := f.dependencies.ConfigurationWriteGuard(root, nil)
	_, err = settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(value *settings.Configuration) error {
		value.RoundLimits = map[string]int{"product-review": 11}
		return nil
	}, guard)
	if err == nil || !strings.Contains(err.Error(), invalid) {
		t.Fatal("a write skipped the affected run's eligibility check", err)
	}
	saved, err := StartConfiguration(root, run.Configuration.Name)
	if err != nil || !reflect.DeepEqual(saved.Configuration, run.Configuration.Configuration) {
		t.Fatal("a failed eligibility check changed the saved value", saved.Configuration, err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "unbound", run.Configuration.Name, nil, guard); err != nil {
		t.Fatal("unbound library copy depended on unrelated gate projection", err)
	}
}
