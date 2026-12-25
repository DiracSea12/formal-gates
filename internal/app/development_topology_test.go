package app

import (
	"formal-gates/internal/host"
	"reflect"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

// The technical review's plan reaches the user as one item, whatever number of
// units it changes; the program binds the adopted plan without a separate
// topology or route question.
func TestPlanDecisionReplacesTheTopologyConfirmation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, multiple := range []bool{false, true} {
		t.Run(map[bool]string{false: "single-workspace", true: "multiple-workspaces"}[multiple], func(t *testing.T) {
			d := nativeMasterDriver(t)
			plan := commandPlan()
			if multiple {
				base := plan.Batches[0]
				plan.Batches = nil
				for _, owner := range []string{"parser-workspace", "format-workspace", "master-merge"} {
					unit := base
					unit.ID, unit.Owner = owner, owner
					unit.Subtasks = []developmentplan.DevelopmentSubtask{{ID: owner + "-contract", Description: "Implement the confirmed ownership contract"}}
					plan.Batches = append(plan.Batches, unit)
				}
			}
			passPreDevelopmentReviews(t, d, plan)
			if requested, err := d.f.RequestWorkflowChoice(); err != nil || requested {
				t.Fatal("a separate topology confirmation was requested", err)
			}
			run, err := d.f.Show()
			if err != nil || run.Review.PlanProposal == nil || len(run.Review.PlanProposal.Differences) != len(plan.Batches) || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlReviewFindingDecision {
				t.Fatal("the plan was not offered as one item", err, run.Review.PlanProposal, run.PendingAsks)
			}
			candidate, err := d.f.prepareReviewDecisions([]ControlInput{planDecision(t, run, "CONFIRM")})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
				t.Fatal(err)
			}
			state, err := d.f.engine.Load()
			if err != nil || !state.State.RouteConfirmed || state.State.Topology == nil || (state.State.Topology.Decision == "split") != multiple {
				t.Fatal("the adopted plan did not bind the topology and route", err)
			}
			if requested, err := d.f.RequestWorkflowChoice(); err != nil || requested {
				t.Fatal("the adopted plan was confirmed again", err)
			}
			shown, err := d.f.Show()
			if err != nil || len(shown.PendingAsks) != 0 || shown.Review.PlanProposal != nil || shown.Review.ReadinessProposal == nil || !reflect.DeepEqual(shown.Review.ReadinessProposal.Batches, plan.Batches) {
				t.Fatal("the adopted plan differs from the decided proposal", err)
			}
		})
	}
}
