package panel

import (
	"fmt"
	"formal-gates/internal/host"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestGateDeletionWaitsForConfigurationBeforeLockingGate(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, target, _ := gateFixture(t)
	gate := mustGate(t, b, "custom")
	revisions := panelRevisions(t, b)
	paths, err := prompts.GateLockPaths(target, b.Root, b.Home)
	if err != nil || len(paths) == 0 {
		t.Fatalf("gate lock paths: %v", err)
	}
	release, err := settings.LockConfigurations(b.Root, b.Home)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.DeleteGate(gate.ID, gate.Layer, gate.Path, gate.Revision, gate.Layers, revisions)
		done <- err
	}()
	deadline := time.Now().Add(500 * time.Millisecond)
	held := ""
	for time.Now().Before(deadline) && held == "" {
		for _, path := range paths {
			unlock, err := coordination.AcquirePath(path, "test probe")
			if err != nil {
				held = filepath.Base(path)
				break
			}
			unlock()
		}
		if held == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("deletion after configuration unlock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deletion did not resume after configuration unlock")
	}
	if held != "" {
		t.Fatalf("deletion held gate lock %s while waiting for configuration", held)
	}
}

func concurrentGateDeletionAndControl(t *testing.T, b Backend, f *app.Application, candidate app.ControlCandidate, runID string) app.Run {
	t.Helper()
	if _, err := b.CreateGate("concurrent-one", []string{"user"}, "# Concurrent gate\n"); err != nil {
		t.Fatal(err)
	}
	gate := mustGate(t, b, "concurrent-one")
	revisions := panelRevisions(t, b)
	dirs, err := b.gateDirectories()
	if err != nil {
		t.Fatal(err)
	}
	releaseGate, err := prompts.LockGateFiles(filepath.Dir(dirs[prompts.PackageLayer]), b.Root, b.Home)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		run app.Run
		err error
	}
	controlDone := make(chan result, 1)
	go func() {
		accepted, run, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
		if err == nil && accepted.Status != "ACCEPTED" {
			err = fmt.Errorf("control acceptance: %s", accepted.Status)
		}
		controlDone <- result{run: run, err: err}
	}()
	lockPath := filepath.Join(b.Home, ".config", "formal-gates", "config.json.lock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		unlock, err := coordination.AcquirePath(lockPath, "test probe")
		if err != nil {
			break
		}
		unlock()
		if time.Now().After(deadline) {
			releaseGate()
			t.Fatal("control did not acquire configuration lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	deleteDone := make(chan error, 1)
	go func() {
		_, err := b.DeleteGate(gate.ID, gate.Layer, gate.Path, gate.Revision, gate.Layers, revisions)
		deleteDone <- err
	}()
	releaseGate()
	var current app.Run
	select {
	case outcome := <-controlDone:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		current = outcome.run
	case <-time.After(10 * time.Second):
		t.Fatal("control did not complete concurrently with gate deletion")
	}
	select {
	case err := <-deleteDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("gate deletion did not complete concurrently with control")
	}
	if _, err := b.CreateGate("concurrent-two", []string{"user"}, "# Concurrent gate\n"); err != nil {
		t.Fatal(err)
	}
	gate = mustGate(t, b, "concurrent-two")
	revisions = panelRevisions(t, b)
	reopened, err := testDependencies().Open(candidate.Root, runID)
	if err != nil {
		t.Fatal(err)
	}
	releaseConfig, err := settings.LockConfigurations(b.Root, b.Home)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_, err := b.DeleteGate(gate.ID, gate.Layer, gate.Path, gate.Revision, gate.Layers, revisions)
		deleteDone <- err
	}()
	go func() {
		accepted, run, err := reopened.SubmitConversationControl(host.Call{}, candidate)
		if err == nil && accepted.Status != "ACCEPTED" {
			err = fmt.Errorf("replayed control acceptance: %s", accepted.Status)
		}
		controlDone <- result{run: run, err: err}
	}()
	releaseConfig()
	select {
	case outcome := <-controlDone:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reopened control replay did not complete")
	}
	select {
	case err := <-deleteDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("gate deletion did not complete during replay")
	}
	return current
}
