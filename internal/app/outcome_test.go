package app

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestCompletedRunReadsWhatItDelivered(t *testing.T) {
	requireEndToEnd(t)
	if isolatedSnapshotHome(t) {
		return
	}
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := completePromotionPipeline(t, nil, root, base)
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatalf("run status = %s", d.run.Status)
	}

	got := d.f.ReadOutcome(d.run).Outcome
	head, err := vcs.New(root, nil).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	files, err := vcs.ExecRunner{}.Run(root, "git", "diff", "--name-only", base, head)
	if err != nil {
		t.Fatal(err)
	}
	if got.Unread != "" || got.Version != head || !reflect.DeepEqual(got.Committed, strings.Fields(files)) {
		t.Fatalf("outcome = %+v, want version %s with %q", got, head, files)
	}
	var deliverables []string
	for _, batch := range commandPlan().Batches {
		deliverables = append(deliverables, batch.Deliverable)
	}
	if !reflect.DeepEqual(got.Batches, deliverables) {
		t.Fatalf("batches = %q, want %q", got.Batches, deliverables)
	}
	if got.ElapsedMillis == nil || *got.ElapsedMillis <= 0 {
		t.Fatalf("elapsed = %v", got.ElapsedMillis)
	}
}

func TestTerminatedRunReadsWhatItLeaves(t *testing.T) {
	requireEndToEnd(t)
	if isolatedSnapshotHome(t) {
		return
	}
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			var d *validationDriver
			if name == "git" {
				root := t.TempDir()
				d = startValidationDriverAtVCS(t, root, fixtureProvider, nil, snapshotRepoCommits(t, root)[0], nil)
			} else {
				d, _ = startNativeProviderDriver(t, name)
			}
			passPreDevelopmentReviews(t, d, commandPlan())
			recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "quality"}))
			d.drive()
			development, input := d.action("engine.development.batch.v6")
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n\nfunc main() { println() }\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(development, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			d.drive()
			head, err := d.f.vcs.Resolve()
			if err != nil || head == d.run.BaseSnapshot {
				t.Fatalf("development left no commit: %s, %v", head, err)
			}
			if err := os.WriteFile(filepath.Join(d.f.root, "unfinished.go"), []byte("package main\n"), 0600); err != nil {
				t.Fatal(err)
			}
			decideAbort(t, d.f)
			d.completeWorkerTerminations()
			run, err := d.f.Drive()
			if err != nil || run.Status != "ABORTED" {
				t.Fatalf("terminated run = %s, %v", run.Status, err)
			}
			got := d.f.ReadOutcome(run).Outcome
			if got.Unread != "" || got.Version != vcs.Revision(head) || !reflect.DeepEqual(got.Committed, []string{"app.go"}) || !reflect.DeepEqual(got.Pending, []string{"unfinished.go"}) || len(got.Restore) != 2 {
				t.Fatalf("outcome = %+v, want app.go committed up to %s and unfinished.go left", got, vcs.Revision(head))
			}
		})
	}
	t.Run("nothing changed", func(t *testing.T) {
		root := t.TempDir()
		f := startSnapshotRun(t, root, "untouched", snapshotRepoCommits(t, root)[0])
		run, err := abortVerifiedRun(t, f)
		if err != nil || run.Status != "ABORTED" {
			t.Fatalf("terminated run = %s, %v", run.Status, err)
		}
		if got := f.ReadOutcome(run).Outcome; !reflect.DeepEqual(*got, Outcome{}) {
			t.Fatalf("outcome = %+v, want nothing left", *got)
		}
	})
}

// The program can stop between a commit and the synchronization that follows
// it. Terminating the run then still accounts for the commit.
func TestTerminationKeepsTheInterruptedCommit(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"svn", "p4"} {
		for _, operation := range []string{"development", "repair start", "delivery"} {
			t.Run(name+"/"+operation, func(t *testing.T) {
				t.Parallel()
				d, runner := startNativeProviderDriver(t, name)
				passPreDevelopmentReviews(t, d, commandPlan())
				adapter, committed := "op.candidate", "app.go"
				switch operation {
				case "development":
					recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "quality"}))
					d.drive()
					development, input := d.action("engine.development.batch.v6")
					if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package command\n\nfunc Valid(s string) bool { return len(s) > 1 }\n"), 0600); err != nil {
						t.Fatal(err)
					}
					d.recordBusinessResult(development, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
					runner.interruptOperation = "candidate"
				case "repair start":
					// A repair brings the reviewed test files into the project first.
					recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
					d.drive()
					nativeWhiteboxCandidate(t, d)
					passNativeWork(t, d, definition.HandlerQAExecution)
					confirmDevelopmentGateFailure(d, "quality", "P1")
					adapter, committed = "op.workspace", "app_test.go"
					runner.interruptOperation = "workspace"
				case "delivery":
					recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
					d.drive()
					nativeWhiteboxReady(t, d)
					runner.interruptDelivery = true
				}
				if _, err := d.f.Drive(); err == nil || !runner.lost {
					t.Fatalf("the response to the commit was not lost: %v", err)
				}
				intent := nativeIncompleteState(t, d, adapter)
				reopenNativeProviderDriver(t, d, name, runner)

				d.run = decideAbort(t, d.f)
				d.completeWorkerTerminations()
				run, err := d.f.Drive()
				if err != nil || run.Status != "ABORTED" {
					t.Fatalf("terminated run = %s, %v", run.Status, err)
				}
				if receipt := run.Termination.HostActionReceipts[intent.ActionID]; receipt.Status != workflow.HostActionStatusExecuted {
					t.Fatalf("the commit was not accepted: %+v", receipt)
				}
				head, err := d.f.vcs.Resolve()
				if err != nil {
					t.Fatal(err)
				}
				if synchronized, err := d.f.vcs.WithRecords().WorkspaceSynchronized(head); err != nil || !synchronized {
					t.Fatalf("the project is not synchronized with its commit: %t, %v", synchronized, err)
				}
				got := d.f.ReadOutcome(run).Outcome
				if got.Unread != "" || got.Version != vcs.Revision(head) || !slices.Contains(got.Committed, committed) || len(got.Pending) != 0 || len(got.Restore) != 1 {
					t.Fatalf("outcome = %+v, want %s committed up to %s", got, committed, vcs.Revision(head))
				}
			})
		}
	}
}

// A development commit that never happened leaves the files as they are, and
// the run ends on every version control system.
func TestTerminationKeepsUncommittedDevelopment(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, _ := startNativeProviderDriver(t, name)
			passPreDevelopmentReviews(t, d, commandPlan())
			recordNativeRoute(d, routeDecisionForGates([]string{"blackbox", "quality"}))
			d.drive()
			development, input := d.action("engine.development.batch.v6")
			for _, file := range []string{"app.go", "undeclared.go"} {
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, file), []byte("package command\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			d.recordBusinessResult(development, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			if _, err := d.f.Drive(); err == nil || !strings.Contains(err.Error(), "undeclared.go") {
				t.Fatalf("undeclared file did not stop the commit: %v", err)
			}
			d.run = decideAbort(t, d.f)
			d.completeWorkerTerminations()
			run, err := d.f.Drive()
			if err != nil || run.Status != "ABORTED" {
				t.Fatalf("terminated run = %s, %v", run.Status, err)
			}
			got := d.f.ReadOutcome(run).Outcome
			if got.Unread != "" || got.Version != "" || !reflect.DeepEqual(got.Pending, []string{"app.go", "undeclared.go"}) {
				t.Fatalf("outcome = %+v, want both files left uncommitted", got)
			}
		})
	}
}
