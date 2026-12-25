package app

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// Waiting submissions re-read the current event/terminal owner. The native
// owner may accept a receipt or finish cleanup before releasing its window.
func TestNativeSubmissionReplaysFactsAcceptedWhileWaiting(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, kind := range []string{"recorded", "mismatch", "terminal-recorded", "terminal-new"} {
		t.Run(kind, func(t *testing.T) {
			f, event := nativeSubmissionFixture(t, "waiting")
			unlock, err := f.acquireNativeWindow()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if unlock != nil {
					unlock()
				}
			}()
			type result struct {
				accepted workflow.Acceptance
				err      error
			}
			done := make(chan result, 1)
			started := make(chan struct{})
			go func() { close(started); a, _, err := f.Submit(event); done <- result{a, err} }()
			<-started
			before, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			select {
			case r := <-done:
				t.Fatalf("new execution observation escaped the native window: %+v", r)
			case <-time.After(time.Second):
			}
			after, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
			if err != nil || string(after) != string(before) {
				t.Fatal("waiting event changed authoritative state")
			}
			var original workflow.Acceptance
			if kind != "terminal-new" {
				admitted := event
				if kind == "mismatch" {
					fact := *event.Execution
					fact.Reason = "original request was declined"
					admitted = executionEvent(t, fact)
				}
				original, err = f.engine.Submit(admitted, runstate.Observation{})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				fact := *event.Execution
				fact.EventID = "original-execution-confirmed-unstarted"
				if _, err := f.engine.Submit(executionEvent(t, fact), runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
			}
			evidencePath := filepath.Join(f.stateDir, "state.json")
			if kind == "terminal-recorded" || kind == "terminal-new" {
				request := testkit.RequestEvent("abort-request", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
				// The native owner records the user's direct cancellation inside its
				// own window, before the waiting submission re-reads the run.
				if _, err = f.engine.Submit(request, runstate.Observation{Confirmation: "USER_INTERACTION", UserConfirmed: true}); err != nil {
					t.Fatal(err)
				}
				token, err := f.Freshness(string(request.ID))
				if err != nil {
					t.Fatal(err)
				}
				decide, err := testkit.NewDecideEvent("abort-decision", workflow.RequestID(request.ID), token, "abort")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.engine.Submit(decide, runstate.Observation{Confirmation: "USER_INTERACTION", UserConfirmed: true}); err != nil {
					t.Fatal(err)
				}
				if _, _, err = f.engine.Drive(runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
				finished, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				summary := f.terminalSummary(finished, ownerInterval{})
				if summary.Status != "ABORTED" {
					t.Fatalf("normal abort did not finish: %s", summary.Status)
				}
				if err = f.finalizeTerminal(summary); err != nil {
					t.Fatal(err)
				}
				evidencePath = terminalSummaryPath(f.stateDir)
			}
			frozen, err := os.ReadFile(evidencePath)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			unlock = nil
			r := <-done
			switch kind {
			case "recorded", "terminal-recorded":
				if r.err != nil || !reflect.DeepEqual(r.accepted, original) {
					t.Fatalf("current exact replay changed acceptance: %+v %v want %+v", r.accepted, r.err, original)
				}
			case "mismatch":
				var rejected *workflow.RejectedError
				if !errors.As(r.err, &rejected) || rejected.Code != workflow.CodeDuplicateEventMismatch {
					t.Fatalf("different payload replay: %v", r.err)
				}
			case "terminal-new":
				if r.err == nil {
					t.Fatal("new event accepted after terminal cleanup")
				}
			}
			unchanged, err := os.ReadFile(evidencePath)
			if err != nil || string(unchanged) != string(frozen) {
				t.Fatal("replay/rejection wrote evidence")
			}
		})
	}
}

func TestAcceptedNativeSubmissionReplayDoesNotWait(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, event := nativeSubmissionFixture(t, "exact-replay")
	original, _, err := f.Submit(event)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := f.acquireNativeWindow()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan error, 1)
	go func() {
		again, _, err := f.Submit(event)
		if err == nil && !reflect.DeepEqual(again, original) {
			err = errors.New("replay acceptance changed")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("exact replay waited for native execution")
	}
	after, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil || string(after) != string(before) {
		t.Fatal("exact replay wrote state")
	}
}

func nativeSubmissionFixture(t *testing.T, runID string) (*Application, workflow.Event) {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	f := startSnapshotRun(t, root, runID, base)
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("fixture did not issue one original worker", run.WorkerMaterials, err)
	}
	for action := range run.WorkerMaterials {
		operation, err := fixtureExecution(t, f, action)
		if err != nil {
			t.Fatal(err)
		}
		fact := executionStarted(t, operation)
		fact.Kind, fact.Reference = workflow.ExecutionStartFailed, workflow.NativeHandle{}
		fact.EventID, fact.Reason = "original-start-failure", "original worker did not start"
		return f, executionEvent(t, fact)
	}
	t.Fatal("fixture did not identify its original worker")
	return nil, workflow.Event{}
}
