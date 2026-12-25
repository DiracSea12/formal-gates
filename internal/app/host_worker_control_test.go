// Native creation refusal must release an already requested control stop.
package app

import (
	"context"
	"encoding/json"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestCreationRefusalAfterControlClosesStopIntent(t *testing.T) {
	requireEndToEnd(t)
	for _, control := range []workflow.ControlKind{workflow.ControlAbort, workflow.ControlReset} {
		t.Run(string(control), func(t *testing.T) {
			f, operation := nativeChildApplication(t, host.Claude, "opus", "max")
			request, err := f.PrepareControl(ControlInput{Request: control})
			if err != nil {
				t.Fatal(err)
			}
			request.Event.Request.Adoption = nil
			_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			choice := "proceed"
			if control == workflow.ControlAbort {
				choice = "abort"
			}
			decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, control), Choice: choice, Reason: "Cancel outstanding creation before its reply arrives"})
			if err != nil {
				t.Fatal(err)
			}
			_, run, err = f.SubmitUserControl(host.Call{}, decision, func(any) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			before, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			pending := 0
			for _, intent := range before.State.PendingHostActions {
				if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
					pending++
				}
			}
			if pending != 1 {
				t.Fatalf("normal precondition: want original stop intent, got %d", pending)
			}
			fact := claudeCreationDenial(t, operation)
			_, err = observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: host.Claude, Session: operation.Parent})
			if err != nil {
				t.Fatal(err)
			}
			f, err = f.dependencies.Open(f.root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
			run, err = f.Drive()
			if err != nil {
				t.Fatal(err)
			}
			after, err := f.currentOrTerminalState()
			if err != nil {
				t.Fatal(err)
			}
			attempt, execution, err := after.State.Execution(operation.Ref)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(map[string]any{"status": run.Status, "control": control, "stopped": attempt.ExecutionStopped(), "execution": execution, "pendingHostActions": after.State.PendingHostActions, "asks": run.PendingAsks})
			t.Log(string(data))
			for _, intent := range after.State.PendingHostActions {
				if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
					t.Errorf("known unstarted execution still owns stop intent %s after replay and Drive", intent.ActionID)
				}
			}
			if control == workflow.ControlAbort && run.Status != "ABORTED" {
				t.Errorf("abort must close without nonexistent child, got %s", run.Status)
			}
			if control == workflow.ControlReset && run.PendingRequirementAsk == nil {
				t.Error("reset never reached preserved-material confirmation")
			}
		})
	}
}
