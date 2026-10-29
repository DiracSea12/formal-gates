package facade

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/prompts"
)

// TestParentDriveCreatesChildrenWithoutInvertingUserControlLocks runs a parent
// Drive that creates children against a user-control submit in another project.
// Both share the user configuration lock and the user gate lock. The parent is
// stalled on its native window after it holds the gate lock; control then holds
// the configuration lock and waits for the gate lock. Releasing the stall must
// let both finish. The reversed order deadlocks on those two locks.
func TestParentDriveCreatesChildrenWithoutInvertingUserControlLocks(t *testing.T) {
	requireEndToEnd(t)
	other := startValidationDriver(t, nil)
	parent := splitMaster(t)
	if parent.f.root == other.f.root {
		t.Fatal("lock regression requires two project roots")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(filepath.Join(parent.f.root, filepath.FromSlash(EngineNamespace)))
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 {
		t.Fatalf("parent already has child runs: %d", len(before))
	}
	candidate, err := other.f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	gateLock := sharedUserGateLock(t, parent.f.admission.Target, parent.f.root, home)
	configLock := filepath.Join(home, ".config", "formal-gates", "config.json.lock")

	releaseNative, err := coordination.AcquirePath(parent.f.promotionLockPath(), "parent write stall")
	if err != nil {
		t.Fatal(err)
	}
	released := false
	releaseStall := func() {
		if !released {
			released = true
			releaseNative()
		}
	}
	defer releaseStall()

	driveDone := make(chan error, 1)
	go func() {
		_, err := parent.f.Drive()
		driveDone <- err
	}()
	waitUntilLockHeld(t, gateLock, driveDone)

	controlDone := make(chan error, 1)
	go func() {
		_, _, err := other.f.SubmitUserControl(candidate, func(any) error { return nil })
		controlDone <- err
	}()
	waitUntilLockHeld(t, configLock, controlDone)
	releaseStall()

	deadline := time.Now().Add(8 * time.Second)
	var driveErr, controlErr error
	gotDrive, gotControl := false, false
	for !gotDrive || !gotControl {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("parent drive and user control did not both finish")
		}
		select {
		case driveErr = <-driveDone:
			gotDrive = true
		case controlErr = <-controlDone:
			gotControl = true
		case <-time.After(remaining):
			t.Fatal("parent drive and user control did not both finish")
		}
	}
	if driveErr != nil {
		t.Fatal(driveErr)
	}
	if controlErr != nil {
		t.Fatal(controlErr)
	}
	snap, err := parent.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if snap.State.ChildCreation == nil || len(snap.State.ChildCreation.Children) == 0 || !slices.Contains(snap.State.Completed, authoring.StepID("children.prepare")) {
		t.Fatal("parent drive did not record prepared children")
	}
	for _, plan := range snap.State.ChildCreation.Children {
		established, err := runDirectoryEstablished(filepath.Join(parent.f.root, filepath.FromSlash(EngineNamespace), plan.RunID))
		if err != nil || !established {
			t.Fatalf("child %s was not created: %v", plan.RunID, err)
		}
		child, err := Open(parent.f.root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := child.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if actual.State.ConfigurationName() != snap.State.ConfigurationName() {
			t.Fatalf("child %s lost the configuration binding", plan.RunID)
		}
	}
}

func sharedUserGateLock(t *testing.T, target, root, home string) string {
	t.Helper()
	paths, err := prompts.GateLockPaths(target, root, home)
	if err != nil {
		t.Fatal(err)
	}
	marker := strings.ToLower(filepath.Join(".config", "formal-gates", "gates"))
	for _, path := range paths {
		folded := strings.ToLower(path)
		if strings.Contains(folded, marker) && strings.HasSuffix(folded, ".edit.lock") {
			return path
		}
	}
	t.Fatalf("user gate lock not in %v", paths)
	return ""
}

// TestParentCancelPreparesUnestablishedChildWithoutInvertingUserControlLocks
// is the cancellation side of the same two locks. The parent Drive already
// holds the user gate lock, and each planned child directory exists without
// an established run, so cancel must prepare the child. Another project
// holds the shared user configuration lock and waits for that gate lock.
// Both projects use this process's user home. Releasing the native stall lets
// both return. Taking the configuration lock while the gate lock is still
// held deadlocks. The directory remains; start reports that it already exists.
func TestParentCancelPreparesUnestablishedChildWithoutInvertingUserControlLocks(t *testing.T) {
	requireEndToEnd(t)
	other := startValidationDriver(t, nil)
	parent := splitMaster(t)
	if parent.f.root == other.f.root {
		t.Fatal("lock regression requires two project roots")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	state := driverState(t, parent)
	digest, err := parent.f.vcs.TreeDigest(state.AcceptedNativeSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.f.engine.PrepareChildren(digest, protocol.Observation{}); err != nil {
		t.Fatal(err)
	}
	state = driverState(t, parent)
	if state.ChildCreation == nil || len(state.ChildCreation.Children) == 0 {
		t.Fatal("parent has no planned children")
	}
	for _, plan := range state.ChildCreation.Children {
		dir := filepath.Join(parent.f.root, EngineNamespace, plan.RunID)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	abortRun(t, parent)
	state = driverState(t, parent)
	if _, aborted := state.AbortDecision(); !aborted || state.ChildCreation == nil {
		t.Fatal("cancel regression requires an aborted parent plan")
	}
	for _, plan := range state.ChildCreation.Children {
		dir := filepath.Join(parent.f.root, EngineNamespace, plan.RunID)
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("child directory %s is missing: %v", plan.RunID, err)
		}
		established, err := runDirectoryEstablished(dir)
		if err != nil || established {
			t.Fatalf("child %s is already an established run: %v", plan.RunID, err)
		}
	}
	candidate, err := other.f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	gateLock := sharedUserGateLock(t, parent.f.admission.Target, parent.f.root, home)
	configLock := filepath.Join(home, ".config", "formal-gates", "config.json.lock")

	releaseNative, err := coordination.AcquirePath(parent.f.promotionLockPath(), "parent write stall")
	if err != nil {
		t.Fatal(err)
	}
	released := false
	releaseStall := func() {
		if !released {
			released = true
			releaseNative()
		}
	}
	defer releaseStall()

	driveDone := make(chan error, 1)
	go func() {
		_, err := parent.f.Drive()
		driveDone <- err
	}()
	waitUntilLockHeld(t, gateLock, driveDone)

	controlDone := make(chan error, 1)
	go func() {
		_, _, err := other.f.SubmitUserControl(candidate, func(any) error { return nil })
		controlDone <- err
	}()
	waitUntilLockHeld(t, configLock, controlDone)
	releaseStall()

	deadline := time.Now().Add(8 * time.Second)
	var driveErr, controlErr error
	gotDrive, gotControl := false, false
	for !gotDrive || !gotControl {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("parent cancel and user control did not both finish")
		}
		select {
		case driveErr = <-driveDone:
			gotDrive = true
		case controlErr = <-controlDone:
			gotControl = true
		case <-time.After(remaining):
			t.Fatal("parent cancel and user control did not both finish")
		}
	}
	if controlErr != nil {
		t.Fatal(controlErr)
	}
	if driveErr == nil || !strings.Contains(driveErr.Error(), "engine start: run ") || !strings.Contains(driveErr.Error(), "already exists") || strings.Contains(driveErr.Error(), "legacy") {
		t.Fatalf("cancel start did not report the unestablished child directory: %v", driveErr)
	}
	for _, plan := range state.ChildCreation.Children {
		dir := filepath.Join(parent.f.root, EngineNamespace, plan.RunID)
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("half-started child directory %s was removed: %v", plan.RunID, err)
		}
		established, err := runDirectoryEstablished(dir)
		if err != nil || established {
			t.Fatalf("half-started child %s was adopted: %v", plan.RunID, err)
		}
	}
}

func waitUntilLockHeld(t *testing.T, path string, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("finished before %s was held: %v", path, err)
		default:
		}
		unlock, err := coordination.AcquirePath(path, "test probe")
		if err != nil {
			return
		}
		unlock()
		if time.Now().After(deadline) {
			t.Fatalf("lock was not acquired: %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
