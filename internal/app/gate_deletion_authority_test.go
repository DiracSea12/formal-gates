package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

func TestGateDeletionReadsConfirmedChildAuthority(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	master := splitMaster(t)
	f, run, err := semanticValidationFacade(t, sliceChildStart(master, "child-lane-core", "lane-core", sliceChildReceipt(master.revision)))
	if err != nil {
		t.Fatal(err)
	}
	child := &validationDriver{t: t, f: f, run: run, provider: master.host(), git: f.vcs}
	path := filepath.Join(f.admission.Target, "gates", "quality.md")
	state := driverState(t, child)
	if !state.RouteConfirmed || state.InheritedDevelopmentPlan() == nil || !slices.Contains(state.SelectedGates, "quality") {
		t.Fatal("child did not inherit its confirmed parent plan and gate selection")
	}
	route := developmentplan.RouteDecision{Selected: []string{"quality"}}
	child.configureRoute(&route)
	reviseSliceDeliverables(t, master)
	child.reopen()
	child.drive()
	if driverState(t, child).RouteConfirmed {
		t.Fatal("changed child plan retained its route confirmation")
	}
	if err := CheckRetainedGateDeletion(f.root, f.runID, "quality", path, home, nil); err != nil {
		t.Fatalf("unconfirmed child blocked deletion: %v", err)
	}
	plan, err := driverState(t, master).SliceDevelopmentPlan("lane-core")
	if err != nil {
		t.Fatal(err)
	}
	child.confirmSliceRoute(route, plan)
	if err := CheckRetainedGateDeletion(f.root, f.runID, "quality", path, home, nil); err == nil || !strings.Contains(err.Error(), f.runID) {
		t.Fatalf("confirmed child final gate = %v", err)
	}
	if state := driverState(t, master); !state.RouteConfirmed || !slices.Contains(state.SelectedGates, "quality") {
		t.Fatalf("master fixture does not select quality: %+v", state.SelectedGates)
	}
	if err := CheckRetainedGateDeletion(master.f.root, master.f.runID, "quality", path, home, nil); err == nil || !strings.Contains(err.Error(), master.f.runID) {
		t.Fatalf("master's selected gate was not protected: %v", err)
	}
}

func TestRetainedRunProtectsSharedGateAfterUninstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := gateDriver(t, "quality")
	user, _ := settings.GateDirs(d.f.root, home)
	writeGateBody(t, user, "quality", "shared gate")
	path := filepath.Join(user, "quality.md")
	target := d.f.admission.Target
	retired := target + "-removed"
	if err := os.Rename(target, retired); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(retired, target) })
	roots, err := lifecycle.ProjectRoots(lifecycle.ProjectLocations(user))
	if err != nil || !slices.Contains(roots, d.f.root) {
		t.Fatalf("original project was not discoverable from the shared gate layer: %v, %v", roots, err)
	}
	other := t.TempDir()
	if other == d.f.root {
		t.Fatal("fixture does not use distinct projects")
	}
	if err := CheckRetainedGateDeletion(roots[slices.Index(roots, d.f.root)], d.f.runID, "quality", path, home, nil); err == nil || !strings.Contains(err.Error(), d.f.runID) {
		t.Fatalf("retained run did not protect the shared gate: %v", err)
	}
}

func TestRetainedRunProtectsLastUserGateSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	user, project := settings.GateDirs(root, home)
	const id = "project-check"
	writeGateBody(t, user, id, "user gate")
	d := plannedValidationDriverAt(t, root, fixtureProvider, nil, commandPlan(), id)
	path := filepath.Join(user, id+".md")
	if _, err := os.Stat(filepath.Join(d.f.admission.Target, "gates", id+".md")); !os.IsNotExist(err) {
		t.Fatalf("user gate also exists in the installed package: %v", err)
	}
	if err := CheckRetainedGateDeletion(root, d.f.runID, id, path, home, nil); err == nil || !strings.Contains(err.Error(), d.f.runID) {
		t.Fatalf("selected last source was not protected: %v", err)
	}
	writeGateBody(t, project, id, "project gate")
	for _, candidate := range []string{path, filepath.Join(project, id+".md")} {
		if err := CheckRetainedGateDeletion(root, d.f.runID, id, candidate, home, nil); err != nil {
			t.Fatalf("surviving source did not permit deletion of %s: %v", candidate, err)
		}
	}
}

func TestGateDeletionIgnoresTerminalRunSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	d := concludePromoted(t)
	path := filepath.Join(d.f.admission.Target, "gates", "quality.md")
	if state := driverState(t, d); state.Phase != workflow.PhaseTerminal || !state.RouteConfirmed || !slices.Contains(state.SelectedGates, "quality") {
		t.Fatalf("completed fixture lost terminal gate selection: %+v", state)
	}
	if err := CheckRetainedGateDeletion(d.f.root, d.f.runID, "quality", path, home, nil); err != nil {
		t.Fatalf("terminal selection blocked deletion: %v", err)
	}
}
