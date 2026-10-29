package facade

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/testkit"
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
	child.drive()
	path := filepath.Join(f.admission.Target, "gates", "quality.md")
	if err := f.CheckGateDeletion("quality", path, home, nil); err != nil {
		t.Fatalf("unconfirmed child blocked deletion: %v", err)
	}
	if err := CheckRetainedGateDeletion(f.root, f.runID, "quality", path, home, nil); err != nil {
		t.Fatalf("retained unconfirmed child blocked deletion: %v", err)
	}
	child.confirmSliceRoute(protocol.RouteDecision{Selected: []string{"quality"}}, sliceLanePlan())
	if err := f.CheckGateDeletion("quality", path, home, nil); err == nil || !strings.Contains(err.Error(), f.runID) {
		t.Fatalf("confirmed child final gate = %v", err)
	}
	if err := CheckRetainedGateDeletion(f.root, f.runID, "quality", path, home, nil); err == nil || !strings.Contains(err.Error(), f.runID) {
		t.Fatalf("retained confirmed child final gate = %v", err)
	}
	if state := driverState(t, master); !state.RouteConfirmed || !slices.Contains(state.SelectedGates, "quality") {
		t.Fatalf("master fixture does not select quality: %+v", state.SelectedGates)
	}
	if err := master.f.CheckGateDeletion("quality", path, home, nil); err == nil || !strings.Contains(err.Error(), master.f.runID) {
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
	if state := driverState(t, d); state.Phase != runtime.PhaseTerminal || !state.RouteConfirmed || !slices.Contains(state.SelectedGates, "quality") {
		t.Fatalf("completed fixture lost terminal gate selection: %+v", state)
	}
	if err := d.f.CheckGateDeletion("quality", path, home, nil); err != nil {
		t.Fatalf("terminal selection blocked deletion: %v", err)
	}
}
