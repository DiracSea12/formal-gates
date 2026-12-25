package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/plan"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
)

func replacedCheckFixture(t *testing.T) (*Application, workflow.HostActionIntent) {
	t.Helper()
	build := plan.DevelopmentCheck{ID: "build", Purpose: plan.CheckFullBuild, Command: commandfixture.Shell("true", "exit 0")}
	suite := plan.DevelopmentCheck{ID: "suite", Purpose: plan.CheckFullTests, Command: commandfixture.Shell("true", "exit 0")}
	f, state, base := developmentCheckFixture(t, build, suite)
	first := developmentCheckIntent(t, f, state, base, build.ID, build.Command)
	if result := observeDevelopmentCheck(t, f, state, first, true); result.ExitCode != 0 {
		t.Fatal(result)
	}
	unlock, err := f.acquireNativeWindow()
	if err != nil {
		t.Fatal(err)
	}
	completed, err := f.completeNativeIntent(state, first, false)
	if err == nil && completed {
		_, _, err = f.engine.Drive(runstate.Observation{})
	}
	unlock()
	if err != nil || !completed {
		t.Fatal("completed build did not expose the next unclaimed check", err)
	}
	run, err := f.project(nil)
	if err != nil {
		t.Fatal(err)
	}
	checks := fullTestChecks(run)
	if len(checks) != 1 {
		t.Fatalf("expected the original check, got %d", len(checks))
	}
	intent := checks[0]
	var parameters workflow.CheckParameters
	if err := decodeNativeParams(intent, &parameters); err != nil {
		t.Fatal(err)
	}
	choices := make([]WorkChoice, len(run.RequirementWork))
	found := false
	for i, work := range run.RequirementWork {
		choices[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "retain the unchanged obligation"}
		if work.ActionID == parameters.SourceActionID {
			choices[i] = WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "replace the development obligation"}
			found = true
		}
	}
	if !found {
		t.Fatal("the original check source is not an available work choice")
	}
	intake, err := intakeFiles{}.capture(f.root, run.IntakeConfirmationReceipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveIntake(f.stateDir, intake); err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareReplan(RequirementChangeInput{Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"implementation plan"}, CarryReasons: []string{"the requirement remains unchanged"}}})
	if err != nil {
		t.Fatal(err)
	}
	// The process stops after the accepted replan; recovery drives the reopened run.
	admitControlBeforeAdvance(t, f, request)
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if obsolete := snapshot.State.ObsoleteActions[parameters.SourceActionID]; obsolete.ReplacedBy == "" || obsolete.ReplacedBy == parameters.SourceActionID {
		t.Fatal("the real work decision did not replace the source dispatch", obsolete)
	}
	if _, pending := snapshot.State.PendingHostActions[intent.ActionID]; !pending {
		t.Fatal("the original check was lost before recovery")
	}
	reopened, err := testDependencies().Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	return reopened, intent
}

// A reopened run reconciles an unclaimed check whose dispatch was replaced.
func TestSupersededDevelopmentCheckReconcilesAfterReopen(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	reopened, intent := replacedCheckFixture(t)
	unlock, err := reopened.acquireWriteWindow()
	if err != nil {
		t.Fatal(err)
	}
	type driveResult struct {
		run Run
		err error
	}
	done := make(chan driveResult, 1)
	go func() {
		run, err := reopened.Drive()
		done <- driveResult{run, err}
	}()
	select {
	case result := <-done:
		unlock()
		t.Fatalf("concurrent drive crossed the native write window: %v", result.err)
	case <-time.After(100 * time.Millisecond):
	}
	before, err := reopened.engine.Load()
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	if _, pending := before.State.PendingHostActions[intent.ActionID]; !pending {
		unlock()
		t.Fatal("blocked concurrent drive changed the original check")
	}
	unlock()
	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.run.Next.Kind == workflow.KindHostAction {
		t.Fatal("replaced check remained a host action after reconciliation")
	}
	after, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, pending := after.State.PendingHostActions[intent.ActionID]; pending {
		t.Fatal("replaced unclaimed check remains pending")
	}
	effect := after.State.ReconciledEffects[intent.ActionID]
	if effect.Status != "SUPERSEDED" || effect.Intent == nil || effect.Intent.PayloadDigest != intent.PayloadDigest || effect.Resource == nil || !effect.Resource.CheckUnclaimed {
		t.Fatalf("replacement did not retain the original observation: %+v", effect)
	}
	if _, err := reopened.Drive(); err != nil {
		t.Fatal(err)
	}
	repeated, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := repeated.State.ReconciledEffects[intent.ActionID]; got.Revision != effect.Revision || got.ObservationDigest != effect.ObservationDigest {
		t.Fatal("repeated drive changed the original reconciliation")
	}
}

func TestSupersededCheckRetainsPossibleExecution(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, observed := range []string{"request", "unknown"} {
		t.Run(observed, func(t *testing.T) {
			f, intent := replacedCheckFixture(t)
			snapshot, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if observed == "request" {
				var p workflow.CheckParameters
				if err := decodeNativeParams(intent, &p); err != nil {
					t.Fatal(err)
				}
				request, err := f.checkRequest(snapshot.State, intent, p)
				if err != nil {
					t.Fatal(err)
				}
				directory := filepath.Join(f.stateDir, "checks", strings.ReplaceAll(intent.ActionID, ":", "-"))
				if err := os.MkdirAll(directory, 0700); err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(directory, "request.json")
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(path)
			} else {
				event, err := workflow.NewAdapterHostActionReceiptEvent("check-unknown", intent.ActionID, intent.Adapter.Operation, snapshot.State.RunProvider, intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusUnknown, "", "", map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.Submit(event); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if _, err := f.Drive(); err != nil {
					t.Fatal(err)
				}
				current, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if _, pending := current.State.PendingHostActions[intent.ActionID]; !pending {
					t.Fatal("possibly executed check was withdrawn")
				}
				if _, retired := current.State.ReconciledEffects[intent.ActionID]; retired {
					t.Fatal("possibly executed check gained a false retirement")
				}
			}
		})
	}
}
