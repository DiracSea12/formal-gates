package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// stopRun leaves a run that admits every report and cannot go on: its terminal
// record is half written. It returns the start of the reason.
func stopRun(t *testing.T, f *Application) string {
	t.Helper()
	if err := os.WriteFile(terminalIntentPath(f.stateDir), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	return "unexpected end of JSON input"
}

// What a worker and its runner report is answered for itself. The run's own
// failure stays on the run, and its drive reports it.
func TestReportsAreAnsweredForTheirOwnInputWhenTheRunCannotGoOn(t *testing.T) {
	f, session := executionApplication(t, "zcode")
	operation := onlyExecution(t, executionAdvance(t, f, session))
	fact := executionStarted(t, operation)
	dependencies := f.dependencies
	dependencies.PerformExecution = func(context.Context, workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		return fact, nil
	}
	dependencies.WorkerResultEvidence = func(_, directory string, value map[string]any) (worker.ResultSource, error) {
		answer, err := json.Marshal(value["answer"])
		if err != nil || directory != operation.Directory || value["identity"] != operation.Ref.ExecutionID {
			return worker.ResultSource{}, errors.New("the reader received another result")
		}
		return worker.ResultSource{Identity: operation.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
	}
	source := func(identity string) string {
		path := filepath.Join(operation.Directory, "source.json")
		body, err := json.Marshal(map[string]any{"identity": identity, "answer": json.RawMessage(`{"findings":[]}`)})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stopped := stopRun(t, f)
	if err := dependencies.ExecutionObserved(t.Context(), operation.Directory); err != nil {
		t.Fatal("the run's failure refused the start of an unrelated worker", err)
	}
	if err := dependencies.ExecutionObserved(t.Context(), operation.Directory, source("another-execution")); err == nil || err.Error() != "the reader received another result" {
		t.Fatal("a refused submission was not answered with its own problem", err)
	}
	accepted := source(operation.Ref.ExecutionID)
	if err := dependencies.ExecutionObserved(t.Context(), operation.Directory, accepted); err != nil {
		t.Fatal("an accepted submission was answered with the run's failure", err)
	}
	fact.Kind, fact.Cause, fact.EventID, fact.SourceResult = workflow.ExecutionEnded, workflow.ExecutionCompleted, "runner-original-end", accepted
	if err := dependencies.ExecutionObserved(t.Context(), operation.Directory); err != nil {
		t.Fatal("an admitted end was answered with the run's failure", err)
	}
	if result := driverStateOf(t, f).Results[operation.Material.ActionID]; result.Execution != operation.Ref {
		t.Fatal("the submission was not retained", result)
	}
	run, err := f.Drive()
	if err == nil || strings.Count(err.Error(), stopped) != 1 || run.Blocked[f.runID] != err.Error() {
		t.Fatal("the drive lost the run's failure", run.Blocked, err)
	}
}

func driverStateOf(t *testing.T, f *Application) *workflow.State {
	t.Helper()
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.State
}

// A run whose delivery check cannot be read has nothing left to do for its own
// failure. The conversation hears the reason once; its drive then waits for
// the case designer who still works, and returns when that worker ends.
func TestUnreadableCheckIsReportedOnceAndEndsTheWaitWithTheLastWorker(t *testing.T) {
	requireEndToEnd(t)
	d := nativeMasterDriver(t)
	plan := commandPlan()
	slow := commandfixture.Shell("sleep 3", "Start-Sleep -Seconds 3")
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: slow}, {ID: "suite", Purpose: developmentplan.CheckFullTests, Command: slow}}
	passPreDevelopmentReviews(t, d, plan)
	d.confirmRoute(routeDecisionForGates([]string{"quality", "blackbox"}))
	d.drive()
	design, designInput := d.action(definition.HandlerQADesign)
	development, input := planBatchAction(d, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main // delivered input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := simpleManifest(designInput)
	operation, events := endedReport(t, d, design, workflow.ValidationResult{Binding: designInput.Binding, Status: "PASS", Manifest: &manifest})
	d.business(development, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	var check string
	for id, intent := range driverState(t, d).PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
			check = filepath.Join(d.f.checkDirectory(id), "request.json")
		}
	}
	if body, err := os.ReadFile(check); err != nil || !bytes.HasPrefix(body, []byte("{")) {
		t.Fatal("the delivery's check was not started", check, err)
	}
	if err := os.WriteFile(check, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	const stopped = "unexpected EOF"

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	requests := make(chan AdvanceRequest)
	type reply struct {
		AdvanceResult
		err error
	}
	send := func(script bool, events ...workflow.Event) <-chan reply {
		t.Helper()
		replies := make(chan reply, 1)
		session := Session{Provider: operation.Provider, Parent: operation.Parent, ClaimOnly: script,
			ReceiveOperations: func() bool { return true },
			Respond:           func(result AdvanceResult, err error) { replies <- reply{result, err} }}
		select {
		case requests <- AdvanceRequest{Owner: d.f, Session: session, Events: events}:
		case <-ctx.Done():
			t.Fatal("the connection did not accept the call")
		}
		return replies
	}
	wait := func(replies <-chan reply, missing string) reply {
		t.Helper()
		select {
		case result := <-replies:
			return result
		case <-ctx.Done():
			t.Fatal(missing)
			return reply{}
		}
	}
	explains := func(result reply) bool {
		return result.Boundary() == BoundaryBlocked && strings.Contains(result.Blocked[d.f.runID], stopped)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = d.f.AdmitAndAdvance(ctx, Session{Subscribe: true, ObserveOnly: true, Requests: requests})
	}()
	defer func() { cancel(); <-done }()

	for repeated, silent := range []bool{false, true, true} {
		if script := wait(send(true), "a script's call was not answered"); script.err != nil || script.Silent != silent || !explains(script) {
			t.Fatal("a script's call must succeed and tell the parent a new reason once", repeated, script.Silent, script.Blocked, script.err)
		}
	}
	// The script only asked the parent for a drive; the drive tells the reason.
	if first := wait(send(false), "the drive did not return the reason"); first.err != nil || first.Silent || !explains(first) {
		t.Fatal("the drive lost the run's failure", first.Blocked, first.err)
	}
	waiting := send(false)
	if script := wait(send(true), "a script's call waited with the drive"); script.err != nil || !script.Silent {
		t.Fatal("a script told the parent what its waiting drive returns", script.Blocked, script.err)
	}
	select {
	case early := <-waiting:
		t.Fatal("the drive repeated its reason while a worker still ran", early.Blocked, early.err)
	case <-time.After(time.Second):
	}
	if report := wait(send(true, events...), "the last worker's end was not answered"); report.err != nil || !report.Silent || report.Acceptance == nil || report.Acceptance.Status != "ACCEPTED" {
		t.Fatal("the last worker's end was not simply admitted", report.Acceptance, report.err)
	}
	if last := wait(waiting, "the drive kept waiting for a check that cannot go on"); last.err != nil || !explains(last) {
		t.Fatal("the drive ended without the reason", last.Blocked, last.err)
	}
}
