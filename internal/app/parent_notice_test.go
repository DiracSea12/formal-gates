package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// parentConnection opens the connection of one parent conversation and
// returns what each later call or report over it is answered.
func parentConnection(t *testing.T, f *Application) func(Session, ...workflow.Event) AdvanceResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	requests, done := make(chan AdvanceRequest), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.AdmitAndAdvance(ctx, Session{Subscribe: true, ObserveOnly: true, Requests: requests})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return func(session Session, events ...workflow.Event) AdvanceResult {
		t.Helper()
		replies := make(chan AdvanceResult, 1)
		session.ReceiveOperations = func() bool { return true }
		session.Respond = func(result AdvanceResult, err error) {
			if err != nil {
				t.Error(err)
			}
			replies <- result
		}
		select {
		case requests <- AdvanceRequest{Owner: f, Session: session, Events: events}:
		case <-ctx.Done():
			t.Fatal("the connection did not accept the call")
		}
		select {
		case result := <-replies:
			return result
		case <-ctx.Done():
			t.Fatal("the call was not answered")
		}
		return AdvanceResult{}
	}
}

func requireWorkingRun(t *testing.T, reply AdvanceResult) {
	t.Helper()
	if reply.Run.Next.Operator == nil {
		t.Fatal("the run lacks nothing", reply.Run.Next)
	}
	if reply.Boundary() != string(workflow.KindWait) || !reply.Silent {
		t.Fatal("the parent was told that a working run stopped", reply.Boundary(), reply.Silent, reply.Blocked, reply.Run.Next.Operator.Facts)
	}
}

// The comparison that supplies the missing decision is itself executing, so
// what the run lacks does not stop it yet.
func TestRunDoesNotReportAStopWhileItsWorkerExecutes(t *testing.T) {
	t.Parallel()
	d := gateImpactBoundary(t)
	if boundary := (AdvanceResult{Run: d.run}).Boundary(); boundary != BoundaryBlocked {
		t.Fatal("a run that lacks a decision has not stopped", boundary)
	}
	action, _ := d.action("engine.validation.observation.v3")
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	script := Session{Provider: operation.Provider, Parent: operation.Parent, ClaimOnly: true}
	answer := parentConnection(t, d.f)
	answer(script)
	requireWorkingRun(t, answer(script, fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))))
	saved, err := d.f.ControlRunStates()
	if err != nil {
		t.Fatal(err)
	}
	if !(AdvanceResult{Run: saved[0]}).NeedsDrive(nil, false) {
		t.Fatal("the executing work has nobody waiting for it")
	}
}

// A master that waits for its slices goes on while one of them executes.
func TestMasterDoesNotReportAStopWhileItsSliceExecutes(t *testing.T) {
	requireEndToEnd(t)
	master := gatedSlicesMaster(t)
	core := receiptChild(t, master, "core", "lane-core")
	action, _ := core.gateAction("security")
	operation, err := fixtureExecution(t, core.f, action)
	if err != nil {
		t.Fatal(err)
	}
	script := Session{Provider: operation.Provider, Parent: operation.Parent, ClaimOnly: true}
	answer := parentConnection(t, master.f)
	reply := answer(script)
	for len(reply.Operations) != 0 {
		reply = answer(script)
	}
	requireWorkingRun(t, reply)
}

// A connection tells its parent once that a decision waits for the user,
// whether a drive or a script's reply said it first. The outcome that only
// asks to show the decision again adds nothing; another decision does.
func TestConnectionTellsAPendingDecisionOnce(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"drive", "script"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			d := stoppedOperation.stop(t)
			shown := make(chan struct{}, 16)
			answer := parentConnection(t, d.f)
			call := func(script bool) AdvanceResult {
				t.Helper()
				return answer(Session{Provider: fixtureProvider, Parent: "fixture-controller", ClaimOnly: script,
					Interact: func(context.Context, *Application, Run, func()) (bool, error) {
						shown <- struct{}{}
						return false, UndisplayedDecisions{errors.New("show the pending decision first")}
					}})
			}
			if reply := call(first == "script"); reply.Silent || reply.Boundary() != string(workflow.KindAsk) {
				t.Fatal("the pending decision was not told", reply.Boundary(), reply.Silent)
			}
			<-shown
			for repeated := range 2 {
				if reply := call(true); !reply.Silent || reply.Boundary() != string(workflow.KindAsk) {
					t.Fatal("the same decision was told again", repeated, reply.Boundary(), reply.Silent, reply.Blocked)
				}
			}
			if _, _, err := submitDirectUser(t, d.f, testkit.RequestEvent("abort-request", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "abort"})); err != nil {
				t.Fatal(err)
			}
			if reply := call(true); reply.Silent {
				t.Fatal("another decision was not told", reply.Run.PendingAsks)
			}
		})
	}
}
