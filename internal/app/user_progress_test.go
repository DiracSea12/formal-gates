package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func workerNumberForAction(run Run, action string) int {
	ids := []string{}
	for id := range run.WorkerMaterials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for index, id := range ids {
		if id == action {
			return index + 1
		}
	}
	return 0
}
func TestSupplementaryMessageKeepsOriginalActionAndUncertainDeliveryAcrossReopen(t *testing.T) {
	t.Parallel()
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed-registration=%t", delayed), func(t *testing.T) {
			d := newValidationDriver(t, "blackbox")
			action, _ := d.action("engine.development.batch.v6")
			operation := observeWorkerExecution(d, action, delayed)
			d.reopen()
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			text := "Keep the current work.\n原文和空格  "
			message, err := d.f.QueueWorkerMessage(workerNumberForAction(d.run, action), text)
			if err != nil {
				t.Fatal(err)
			}
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if message.ActionID != action || message.AttemptID != before.State.PendingActions()[action].AttemptID || message.Execution != operation.Ref || message.Text != text || message.Status != "PENDING" || !reflect.DeepEqual(snap.State.TaskMessages[message.ID], message) || !reflect.DeepEqual(before.State.Attempts, snap.State.Attempts) || !reflect.DeepEqual(before.State.PendingActions(), snap.State.PendingActions()) || before.State.Guard.UsedRequests != snap.State.Guard.UsedRequests || before.State.Guard.UsedRetries != snap.State.Guard.UsedRetries {
				t.Fatal("message changed execution identity or budget")
			}
			if _, err := d.f.engine.ClaimTaskMessage(workflow.ExecutionRef{RunID: operation.Ref.RunID, Task: operation.Ref.Task, AttemptID: operation.Ref.AttemptID, ExecutionID: "another-execution"}, runstate.Observation{}, false, "", nil); err == nil {
				t.Fatal("another identity claimed user text")
			}
			locator := operation.Ref
			locator.ExecutionID = operation.Locator
			if _, err := d.f.engine.ClaimTaskMessage(locator, runstate.Observation{}, false, "", nil); err == nil {
				t.Fatal("transport locator claimed text intended for its exact execution")
			}
			claimed, err := d.f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, "", nil)
			if err != nil || claimed == nil || claimed.Status != "SENDING" || claimed.ActionID != action || claimed.Execution != operation.Ref || claimed.AttemptID != message.AttemptID || claimed.Text != text {
				t.Fatalf("claim=%+v err=%v", claimed, err)
			}
			reopened, err := testDependencies().Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			pending, err := reopened.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, true, "", nil)
			if err != nil || pending != nil {
				t.Fatalf("uncertain delivery resent: %+v %v", pending, err)
			}
			current, err := reopened.Show()
			if err != nil {
				t.Fatal(err)
			}
			failed := current.TaskMessages[message.ID]
			if failed.Status != "UNKNOWN" || !strings.Contains(failed.Reason, "acknowledgement unavailable") || failed.Text != text {
				t.Fatalf("uncertain delivery lost: %+v", failed)
			}
			second, err := reopened.QueueWorkerMessage(workerNumberForAction(current, action), "one additional instruction")
			if err != nil {
				t.Fatal(err)
			}
			sent, err := reopened.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, "", nil)
			if err != nil || sent == nil || sent.Execution != operation.Ref || sent.ActionID != action || sent.AttemptID != message.AttemptID || sent.Text != second.Text {
				t.Fatalf("second original identity delivery=%+v err=%v", sent, err)
			}
			sent.Status, sent.Source = "ACCEPTED", "original native send success"
			if err := reopened.engine.RecordTaskMessage(*sent, runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			settled, err := reopened.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if err := reopened.engine.RecordTaskMessage(*sent, runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			replayed, err := reopened.engine.Load()
			if err != nil || replayed.Revision != settled.Revision {
				t.Fatal("receipt replay changed state")
			}
			late := *sent
			late.Status = "FAILED"
			late.Reason = "native result unavailable; delivery outcome unknown; not automatically resent"
			if err := reopened.engine.RecordTaskMessage(late, runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			replayed, err = reopened.engine.Load()
			if err != nil || replayed.Revision != settled.Revision || !reflect.DeepEqual(replayed.State.TaskMessages[sent.ID], *sent) {
				t.Fatal("later invocation failure revoked accepted delivery")
			}
		})
	}
}

func TestCancellationKeepsInFlightMessageDeliveryOwner(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"accepted", "failed", "interrupted", "acknowledgement after an unknown outcome"} {
		t.Run(outcome, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox")
			action, _ := d.action("engine.development.batch.v6")
			d.receipt(action)
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Fatal(err)
			}
			text := "Preserve the original instruction.\n原文和空格  "
			message, err := d.f.QueueWorkerMessage(workerNumberForAction(d.run, action), text)
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := d.f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, "", nil)
			if err != nil || claimed == nil || claimed.Status != "SENDING" {
				t.Fatalf("claim=%+v err=%v", claimed, err)
			}
			queued, err := d.f.QueueWorkerMessage(workerNumberForAction(d.run, action), "Still queued")
			if err != nil {
				t.Fatal(err)
			}

			request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
			d.submit(request)
			token, err := d.f.Freshness(string(request.ID))
			if err != nil {
				t.Fatal(err)
			}
			decision, err := testkit.NewDecideEvent(d.eventID(), workflow.RequestID(request.ID), token, "abort")
			if err != nil {
				t.Fatal(err)
			}
			d.submit(decision)
			// The worker keeps polling until the stop reaches it.
			if waiting, err := d.f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, "", nil); err != nil || waiting != nil {
				t.Fatalf("a worker waiting for its stop lost its turn or claimed queued text: %+v %v", waiting, err)
			}
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			d.reopen()
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if _, active := snapshot.State.PendingActions()[action]; active || !reflect.DeepEqual(snapshot.State.TaskMessages[message.ID], *claimed) || snapshot.State.TaskMessages[queued.ID].Status != "FAILED" {
				t.Fatal("cancellation lost the in-flight owner or kept queued text deliverable")
			}
			if remaining, err := d.f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, "", nil); err == nil || remaining != nil {
				t.Fatalf("closed action consumed queued or in-flight text: %+v %v", remaining, err)
			}
			if outcome == "interrupted" {
				unknown := *claimed
				unknown.Status, unknown.Reason = "UNKNOWN", "original native delivery acknowledgement unavailable"
				if err := d.f.engine.RecordTaskMessage(unknown, runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
				snapshot, err = d.f.engine.Load()
				if err != nil || !reflect.DeepEqual(snapshot.State.TaskMessages[message.ID], unknown) {
					t.Fatal("uncertain original delivery lost its text or exact recipient", err)
				}
				return
			}
			receipt := *claimed
			receipt.Status, receipt.Source, receipt.DeliveryID = "ACCEPTED", "original native send success", "message:"+message.ID
			if outcome == "failed" {
				receipt.Status = "FAILED"
				receipt.Reason = "native turn rejected the supplementary message"
			}
			wrong := receipt
			wrong.Execution.ExecutionID = "another-native-execution"
			if err := d.f.engine.RecordTaskMessage(wrong, runstate.Observation{}); err == nil {
				t.Fatal("retired delivery accepted another native session")
			}
			delivery := workflow.TaskMessageDelivery{Execution: receipt.Execution, Status: receipt.Status, Source: receipt.Source, DeliveryID: receipt.DeliveryID, Reason: receipt.Reason}
			if outcome == "acknowledgement after an unknown outcome" {
				unknown := workflow.TaskMessageDelivery{Execution: operation.Ref, Status: "FAILED", Reason: "original acknowledgement unavailable at close"}
				if err := d.f.dependencies.RecordNativeMessage(operation.Directory, message.ID, unknown); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.f.dependencies.RecordNativeMessage(operation.Directory, message.ID, delivery); err != nil {
				t.Fatal(err)
			}
			settled, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(settled.State.TaskMessages[message.ID], receipt) || settled.State.TaskMessages[queued.ID].Status != "FAILED" {
				t.Fatalf("actual delivery outcome differs from original receipt: %+v %v", settled.State.TaskMessages, err)
			}
			if err := d.f.dependencies.RecordNativeMessage(operation.Directory, message.ID, delivery); err != nil {
				t.Fatal(err)
			}
			repeated, err := d.f.engine.Load()
			if err != nil || repeated.Revision != settled.Revision {
				t.Fatal("receipt replay changed state")
			}
		})
	}
}

func TestProgressUsesActualProcessesAndCursorWithoutCallingOrWriting(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	action, _ := d.action("engine.development.batch.v6")
	initial, err := d.f.ProgressSince(0)
	if err != nil || initial.Running != 0 || initial.NotStarted == 0 || initial.ElapsedMillis == nil {
		t.Fatalf("issued-but-not-started progress=%+v err=%v", initial, err)
	}
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	writeProcess := func(directory string) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"pid": os.Getpid(), "started_at": float64(time.Now().Add(-time.Second).UnixNano()) / 1e9})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "process.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeProcess(operation.Directory)
	d.receipt(action)
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	running, err := d.f.ProgressSince(before.Revision)
	if err != nil || running.Running != 1 || running.NativeCalls != initial.NativeCalls+1 || len(running.NewResults) != 0 || len(running.Current) != 1 || running.Current[0].DurationMillis == nil || running.Current[0].Evidence != operation.Directory {
		t.Fatalf("live progress=%+v err=%v", running, err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("running progress read changed original state", err)
	}
	unknown := executionStarted(t, operation)
	unknown.Kind, unknown.EventID, unknown.Reason = workflow.ExecutionUnobservable, string(d.eventID()), "original process observation unavailable"
	d.submit(executionEvent(t, unknown))
	before, err = d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := d.f.ProgressSince(before.Revision)
	if err != nil || stopped.Running != 0 || stopped.Completed != initial.Completed || stopped.Blocked[action] != unknown.Reason {
		t.Fatalf("unknown original execution progress=%+v err=%v", stopped, err)
	}
	after, err = d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("unknown progress read changed original state", err)
	}
	d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	replacement, err := fixtureExecution(t, d.f, action)
	if err != nil || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.ExecutionID == operation.Ref.ExecutionID {
		t.Fatal("replacement lost the original obligation", err)
	}
	writeProcess(replacement.Directory)
	d.receipt(action)
	before, err = d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := d.f.ProgressSince(before.Revision)
	if err != nil || repeated.NativeCalls != initial.NativeCalls+2 || len(repeated.Current) != 1 || repeated.Current[0].Evidence != replacement.Directory || repeated.Current[0].DurationMillis == nil || len(repeated.RepeatedExecutions) != 1 || repeated.RepeatedExecutions[0].Calls != 2 || repeated.Blocked[action] != "" {
		t.Fatalf("replacement progress=%+v err=%v", repeated, err)
	}
	after, err = d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("replacement progress read changed workflow", err)
	}
}

// Incremental results are the original accepted worker results after the
// cursor, in acceptance-revision order; reads across cursor positions and
// reopen never write state.
func TestProgressReportsRevisionIncrementalWorkerResults(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	design, designInput := d.action("engine.qa.design.v6")
	development, developmentInput := d.action("engine.development.batch.v6")
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(design)
	manifest := simpleManifest(designInput)
	first := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: design, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &workflow.ValidationResult{Binding: designInput.Binding, Status: "PASS", Manifest: &manifest}}})
	d.drive()
	d.receipt(development)
	second := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: development, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &workflow.ValidationResult{Binding: developmentInput.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: batchEvidence(developmentInput).Completion, Paths: []string{"app.go"}, Summary: "implemented input checks"}}}})
	d.drive()
	settled, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != "ACCEPTED" || second.Status != "ACCEPTED" || first.Revision >= second.Revision {
		t.Fatalf("worker results=%+v/%+v", first, second)
	}
	attempt, _ := settled.State.AttemptForAction(development)
	execution, _ := attempt.CurrentExecution()
	directory := execution.Directory
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]map[string]any{
		"native-process.json": {"pid": os.Getpid()},
		"process.json":        {"started_at": float64(time.Now().Add(-time.Second).UnixNano()) / 1e9},
		"exit.json":           {"error": "completed action's earlier invocation failed"},
	} {
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	progress, err := d.f.ProgressSince(before.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if message := progress.Blocked[development]; message != "" {
		t.Fatalf("completed action retains a stale native blocker: %s", message)
	}
	want := []ResultProgress{{ActionID: design, Revision: first.Revision, Status: "ACCEPTED"}, {ActionID: development, Revision: second.Revision, Status: "ACCEPTED"}}
	if !reflect.DeepEqual(progress.NewResults, want) || progress.Revision != settled.Revision {
		t.Fatalf("incremental results=%+v want=%+v", progress.NewResults, want)
	}
	tail, err := d.f.ProgressSince(first.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail.NewResults) != 1 || tail.NewResults[0] != want[1] {
		t.Fatalf("middle cursor results=%+v want=%+v", tail.NewResults, want[1])
	}
	current, err := d.f.ProgressSince(progress.Revision)
	if err != nil || len(current.NewResults) != 0 {
		t.Fatalf("current revision results=%+v err=%v", current.NewResults, err)
	}
	if _, err := d.f.ProgressSince(progress.Revision + 1); err == nil || !strings.Contains(err.Error(), "exceeds current revision") {
		t.Fatalf("cursor beyond current revision=%v", err)
	}
	d.reopen()
	reopened, err := d.f.ProgressSince(before.Revision)
	if err != nil || !reflect.DeepEqual(reopened.NewResults, want) {
		t.Fatalf("reopened results=%+v want=%+v err=%v", reopened.NewResults, want, err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(settled, after) {
		t.Fatal("progress reads mutated workflow")
	}
}

func observeWorkerExecution(d *validationDriver, action string, delayed bool) workflow.ExecutionOperation {
	d.t.Helper()
	operation, err := fixtureExecution(d.t, d.f, action)
	if err != nil {
		d.t.Fatal(err)
	}
	if delayed {
		unknown := executionStarted(d.t, operation)
		unknown.Kind, unknown.EventID = workflow.ExecutionStartUncertain, string(d.eventID())
		unknown.Reference = workflow.NativeHandle{}
		unknown.Reason = "native start acknowledgement unavailable"
		d.submit(executionEvent(d.t, unknown))
	}
	d.receipt(action)
	state := driverState(d.t, d)
	attempt, execution, err := state.Execution(operation.Ref)
	if err != nil || attempt.ActionID != action || execution.Reference.Provider != operation.Provider {
		d.t.Fatal("registration lost its original execution", err)
	}
	return operation
}

func TestProgressRespectsObservedExecutionIdentity(t *testing.T) {
	t.Parallel()
	for _, kind := range []workflow.ExecutionObservationKind{workflow.ExecutionStartUncertain, workflow.ExecutionStarted, workflow.ExecutionRunning} {
		t.Run(string(kind), func(t *testing.T) {
			d := newValidationDriver(t, "blackbox")
			action, _ := d.action("engine.development.batch.v6")
			initial, err := d.f.ProgressSince(0)
			if err != nil {
				t.Fatal(err)
			}
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Fatal(err)
			}
			fact := executionStarted(t, operation)
			fact.Kind, fact.EventID = kind, string(d.eventID())
			wantBlocked, calls, running := "", initial.NativeCalls+1, 1
			if kind == workflow.ExecutionStartUncertain {
				fact.Reference = workflow.NativeHandle{}
				fact.Reason = "native start not established"
				wantBlocked, calls, running = fact.Reason, initial.NativeCalls, 0
			}
			d.submit(executionEvent(t, fact))
			d.reopen()
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			progress, err := d.f.ProgressSince(before.Revision)
			if err != nil || progress.Blocked[action] != wantBlocked || progress.Running != running || progress.NativeCalls != calls || len(progress.NewResults) != 0 {
				t.Fatalf("original execution observation misreported: %+v err=%v", progress, err)
			}
			if kind == workflow.ExecutionStartUncertain {
				if _, err := d.f.QueueWorkerMessage(workerNumberForAction(d.run, action), "retain the original worker"); err == nil || !strings.Contains(err.Error(), "MESSAGE_BINDING") {
					t.Fatalf("unregistered execution accepted user text: %v", err)
				}
			}
			after, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("read-only progress or rejected message changed state: %v", err)
			}
		})
	}
}
