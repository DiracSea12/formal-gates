package app

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/workflow"
)

// A running developer keeps its signed dispatch and native identity while its
// requirement or plan is revised, including confirmation replay and reopening.
func TestRunningDevelopmentCarryPreservesDispatchAndIdentity(t *testing.T) {
	t.Parallel()
	for _, replan := range []bool{false, true} {
		name := "requirement"
		if replan {
			name = "replan"
		}
		t.Run(name, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			action, input := d.action("engine.development.batch.v6")
			d.receipt(action)
			before := driverState(t, d)
			plan := before.ReadinessProposal()
			if replan {
				choices := make([]WorkChoice, len(d.run.RequirementWork))
				for i := range choices {
					choices[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "the original in-flight work remains applicable"}
				}
				candidate, err := d.f.PrepareReplan(RequirementChangeInput{Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"implementation plan"}, CarryReasons: []string{"the signed developer obligation remains unchanged"}}})
				if err != nil {
					t.Fatal(err)
				}
				accepted, run, err := submitControlWithHost(t, d.f, candidate)
				if err != nil {
					t.Fatal(err)
				}
				d.run = run
				replay, _, err := submitControlWithHost(t, d.f, candidate)
				if err != nil || !reflect.DeepEqual(accepted, replay) {
					t.Fatal("replay changed the original confirmation", err)
				}
			} else {
				confirmValidationWork(d, "")
			}
			refreshValidationPlan(d, plan)
			d.reopen()
			d.drive()
			after := driverState(t, d)
			if after.DispatchBindings[action] != input.Binding {
				t.Fatalf("CARRY binding before=%+v after=%+v", input.Binding, after.DispatchBindings[action])
			}
			if !reflect.DeepEqual(after.ActiveAttempts()[input.Binding.Task], before.ActiveAttempts()[input.Binding.Task]) {
				t.Fatal("CARRY replaced the original attempt")
			}
			if _, obsolete := after.ObsoleteActions[action]; obsolete {
				t.Fatal("CARRY retired the running developer")
			}
			for _, intent := range after.PendingHostActions {
				if intent.Terminate != nil && intent.Terminate.Execution.AttemptID == before.ActiveAttempts()[input.Binding.Task].ID {
					t.Fatal("CARRY requested termination of the running developer")
				}
			}
			worker, issued := after.WorkerInput(action, d.f.definition)
			if !issued || worker.Validation == nil || worker.Validation.Binding != input.Binding {
				t.Fatal("original developer input is no longer admitted")
			}
		})
	}
}
