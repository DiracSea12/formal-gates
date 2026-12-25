package app

import (
	"fmt"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
)

func TestConcurrentChildPreparationReusesEstablishedRun(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	master := plannedSplitMaster(t)
	initial, err := master.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := master.f.prepareChildCreation(initial)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State.ChildCreation == nil || len(snapshot.State.ChildCreation.Children) != 2 {
		t.Fatal("expected two planned children")
	}
	plan := snapshot.State.ChildCreation.Children[0]
	configLock := filepath.Join(home, ".config", "formal-gates", "config.json.lock")
	unlock, err := coordination.AcquirePath(configLock, "hold child startup before publishing")
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	var consumers sync.WaitGroup
	defer func() {
		release()
		consumers.Wait()
	}()

	start := func() (<-chan struct{}, <-chan error) {
		windowReleased, done := make(chan struct{}), make(chan error, 1)
		consumers.Add(1)
		go func() {
			defer consumers.Done()
			window := &heldWindow{}
			if err := window.acquire(master.f); err != nil {
				done <- err
				return
			}
			unlockParent := window.unlock
			window.unlock = func() {
				unlockParent()
				close(windowReleased)
			}
			defer window.release()
			child, _, err := master.f.prepareChildReleased(window, snapshot.State, plan, OwnerBinding{})
			if err == nil && (child == nil || child.runID != plan.RunID) {
				err = fmt.Errorf("child preparation did not join planned run %s", plan.RunID)
			}
			done <- err
		}()
		return windowReleased, done
	}
	_, first := start()
	lockPath := filepath.Join(master.f.root, ".gates", "run-locks", plan.RunID+".lock")
	waitUntilLockHeld(t, lockPath, first)
	secondReleased, second := start()
	select {
	case <-secondReleased:
	case err := <-second:
		t.Fatalf("second consumer did not release its parent window: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("second consumer did not reach child preparation")
	}
	select {
	case err := <-second:
		t.Fatalf("second consumer finished before the first could publish the child: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	for _, done := range []<-chan error{first, second} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("child preparation did not complete after releasing configuration")
		}
	}

	child, err := testDependencies().Open(master.f.root, plan.RunID)
	if err != nil {
		t.Fatal(err)
	}
	created, err := child.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if created.State.SliceChild == nil || created.State.SliceChild.MasterRunID != master.f.runID ||
		created.State.Phase != workflow.PhasePreparing || created.State.InitialSnapshot != "" ||
		len(created.State.PendingActions()) != 0 {
		t.Fatal("competing preparation released the child before the parent joined its workspace")
	}
	if _, err := master.f.Drive(); err != nil {
		t.Fatal(err)
	}
	linked := driverState(t, master)
	if !slices.Contains(linked.Completed, "children.prepare") {
		t.Fatal("parent did not finish preparation for both planned children")
	}
	for _, planned := range snapshot.State.ChildCreation.Children {
		child, err := testDependencies().Open(master.f.root, planned.RunID)
		if err != nil {
			t.Fatal(err)
		}
		current, err := child.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if current.State.SliceChild == nil || current.State.SliceChild.SliceID != planned.SliceID ||
			current.State.SliceChild.MasterRunID != master.f.runID {
			t.Fatalf("planned slice %s lost its original binding", planned.SliceID)
		}
	}
	dirs, err := os.ReadDir(filepath.Join(master.f.root, filepath.FromSlash(EngineNamespace)))
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 3 {
		t.Fatalf("expected master and two planned children, got %d run directories", len(dirs))
	}
}

// TestParentDriveCreatesChildrenWithoutInvertingUserControlLocks runs a parent
// Drive that creates children against a user-control submit in another project.
// Both share the user configuration lock and the user gate lock. The parent is
// stalled on its native window after it holds the gate lock; control then holds
// the configuration lock and waits for the gate lock. Releasing the stall must
// let both finish. The reversed order deadlocks on those two locks.
func TestParentDriveCreatesChildrenWithoutInvertingUserControlLocks(t *testing.T) {
	requireEndToEnd(t)
	other := startValidationDriver(t, nil)
	parent := plannedSplitMaster(t)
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
	candidate, err := other.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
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
		_, _, err := other.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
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
	if snap.State.ChildCreation == nil || len(snap.State.ChildCreation.Children) == 0 || !slices.Contains(snap.State.Completed, definition.StepID("children.prepare")) {
		t.Fatal("parent drive did not record prepared children")
	}
	for _, plan := range snap.State.ChildCreation.Children {
		established, err := runDirectoryEstablished(filepath.Join(parent.f.root, filepath.FromSlash(EngineNamespace), plan.RunID))
		if err != nil || !established {
			t.Fatalf("child %s was not created: %v", plan.RunID, err)
		}
		child, err := testDependencies().Open(parent.f.root, plan.RunID)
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
	parent := plannedSplitMaster(t)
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
	if err := parent.f.engine.PrepareChildren(digest, runstate.Observation{}); err != nil {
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
	parent.run = decideAbort(t, parent.f)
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
	candidate, err := other.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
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
		_, _, err := other.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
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
