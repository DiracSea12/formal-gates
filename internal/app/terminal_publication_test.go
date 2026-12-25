package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

type terminalCleanupObservation struct {
	vcs.ExecRunner
	observe  func() error
	released bool
}

func (r *terminalCleanupObservation) Run(dir, name string, args ...string) (string, error) {
	if name == "git" && len(args) >= 2 && args[0] == "worktree" && args[1] == "remove" && !r.released {
		return "", errors.New("execution parent still holds the workspace")
	}
	if name == "git" && len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
		if err := r.observe(); err != nil {
			return "", err
		}
	}
	return r.ExecRunner.Run(dir, name, args...)
}

func TestSealWaitsForNativeCleanupVerification(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root, "implementation", "reviewed changes")[0]
	d := completePromotionPipeline(t, nil, root, base)
	delivery, err := d.f.PrepareCandidate("verified delivery")
	if err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("native cleanup observation interrupted")
	runner := &terminalCleanupObservation{}
	d.f.dependencies.ReleaseExecutionParent = func(dir string) {
		if dir != d.f.stateDir {
			t.Fatalf("cleanup released a different run %q", dir)
		}
		runner.released = true
	}
	runner.observe = func() error {
		snapshot, err := d.f.engine.Load()
		if err != nil || !snapshot.State.ResourcesCleaned() {
			return err
		}
		return unavailable
	}
	d.f.vcs = vcs.New(root, runner)
	if _, err := d.f.Drive(); !errors.Is(err, unavailable) {
		t.Fatalf("native observation fixture did not interrupt terminal cleanup: %v", err)
	}
	if !runner.released {
		t.Fatal("cleanup did not release the execution parent")
	}
	if _, err := os.Stat(terminalSummaryPath(d.f.stateDir)); !os.IsNotExist(err) {
		t.Errorf("published terminal summary before native cleanup verification: %v", err)
	}
	shown, err := d.f.Show()
	if err != nil || shown.Status == "COMPLETE" || shown.Next.Kind == workflow.KindComplete {
		t.Fatalf("public status before cleanup verification: %s %s %v", shown.Status, shown.Next.Kind, err)
	}
	d.reopen()
	d.drive()
	if d.run.Status != "COMPLETE" || d.run.PromotedSnapshot != delivery {
		t.Fatalf("reopened original terminal: %s %s", d.run.Status, d.run.PromotedSnapshot)
	}
	if _, err := os.Stat(filepath.Join(d.f.stateDir, "state.json")); !os.IsNotExist(err) {
		t.Fatal("active state survived recovered terminal cleanup", err)
	}
}

// Public terminal status waits for the immutable summary committed by Drive.
func TestAbortPublicationWaitsForCleanup(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := nativeMasterDriver(t)
	for id := range d.run.PendingActions {
		d.receipt(id)
	}
	req := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	d.submit(req)
	token, err := d.f.Freshness(string(req.ID))
	if err != nil {
		t.Fatal(err)
	}
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(req.ID), Token: token, Choice: "abort"}})
	_, stateErr := os.Stat(filepath.Join(d.f.stateDir, "state.json"))
	_, summaryErr := os.Stat(filepath.Join(d.f.stateDir, "terminal-summary.json"))
	_, intentErr := os.Stat(filepath.Join(d.f.stateDir, terminalIntentName))
	t.Logf("submit status=%s next=%s activeState=%v summary=%v intent=%v", d.run.Status, d.run.Next.Kind, stateErr, summaryErr, intentErr)
	if stateErr == nil && os.IsNotExist(summaryErr) && (d.run.Status == "ABORTED" || d.run.Status == "COMPLETE" || d.run.Next.Kind == "COMPLETE") {
		t.Error("Abort was published Complete before cleanup or terminal summary")
	}
	for _, read := range []func() (Run, error){d.f.Show} {
		r, err := read()
		if err != nil {
			t.Fatal(err)
		}
		if stateErr == nil && os.IsNotExist(summaryErr) && (r.Status == "ABORTED" || r.Next.Kind == "COMPLETE") {
			t.Error("read-only projection published uncommitted terminal")
		}
	}
	next, err := d.f.Next()
	if err != nil {
		t.Fatal(err)
	}
	if stateErr == nil && os.IsNotExist(summaryErr) && next.Kind == "COMPLETE" {
		t.Error("Next published uncommitted terminal")
	}
	d.completeWorkerTerminations()
	d.drive()
	_, stateErr = os.Stat(filepath.Join(d.f.stateDir, "state.json"))
	_, summaryErr = os.Stat(filepath.Join(d.f.stateDir, "terminal-summary.json"))
	t.Logf("extra Drive status=%s next=%s activeState=%v summary=%v", d.run.Status, d.run.Next.Kind, stateErr, summaryErr)
	if d.run.Status != "ABORTED" || d.run.Next.Kind != "COMPLETE" || !os.IsNotExist(stateErr) || summaryErr != nil {
		t.Fatal("terminal cleanup did not complete")
	}
	raw, err := os.ReadFile(filepath.Join(d.f.stateDir, "terminal-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var summary TerminalSummary
	if err = json.Unmarshal(raw, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Termination == nil || len(summary.Termination.Decisions) == 0 || summary.Status != "ABORTED" {
		t.Fatal("summary lost original terminal evidence")
	}
	revision := d.run.Revision
	d.reopen()
	d.drive()
	if d.run.Revision != revision {
		t.Fatal("terminal recovery repeated work")
	}
	again, err := os.ReadFile(filepath.Join(d.f.stateDir, "terminal-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(again) {
		t.Fatal("recovery rewrote immutable terminal evidence")
	}
}

// settleAbortForPublication observes original termination and native cleanup
// facts without publishing the terminal summary, leaving its real crash seam.
func settleAbortForPublication(t *testing.T, d *validationDriver) {
	t.Helper()
	for {
		if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
			t.Fatal(err)
		}
		snapshot, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.State.Phase == workflow.PhaseTerminal {
			return
		}
		observedStop := false
		for _, intent := range snapshot.State.ExecutableHostActions(d.f.definition) {
			if intent.Terminate == nil {
				continue
			}
			operation, err := d.f.ExecutionOperation(intent.Terminate.Execution)
			if err != nil {
				t.Fatal(err)
			}
			event := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCancelled, string(d.eventID()))
			if _, _, _, err := d.f.submit(event, "", false); err != nil {
				t.Fatal(err)
			}
			observedStop = true
		}
		if observedStop {
			continue
		}
		progress, err := d.f.driveNative(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !progress {
			t.Fatalf("abort did not settle its native responsibilities: phase=%s pending=%+v", snapshot.State.Phase, snapshot.State.PendingHostActions)
		}
	}
}
