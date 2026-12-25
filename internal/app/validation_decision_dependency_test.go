package app

import (
	"formal-gates/internal/host"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func TestQAReopenAndPendingRepairCannotBothApply(t *testing.T) {
	d := postwaveRepairOffer(t)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{1}}})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	positions := map[string]int{}
	for index, ask := range run.PendingAsks {
		if ask.Validation != nil {
			positions[ask.Validation.Kind] = index + 1
		}
	}
	if positions["THAW"] == 0 || positions["REPAIR"] == 0 {
		t.Fatal("expected both the user reopen and the automatic repair authorization", run.PendingAsks)
	}
	thaw := run.PendingAsks[positions["THAW"]-1]
	repair := run.PendingAsks[positions["REPAIR"]-1]
	task := repair.Validation.Binding.Task
	if !slices.Contains(thaw.Validation.QAReopenImpact().PendingRepairs, task) {
		t.Fatal("the reopen did not identify the pending repair it retires")
	}
	for _, selected := range []string{"THAW", "REPAIR"} {
		candidate, err := d.f.PrepareControl(ControlInput{Ask: positions[selected], Choice: "approve"})
		if err != nil {
			t.Fatal(err)
		}
		offers, err := d.f.PrepareControlDecisionGroup(run, &candidate, DecisionNativeForm)
		if err != nil || len(offers) != 1 || offers[0].Preview.Event.Decide.Request != candidate.Event.Decide.Request {
			t.Fatal("the window offered an incompatible decision or discarded the explicitly selected Ask", selected, offers, err)
		}
	}
	group, err := d.f.PrepareControlDecisions(run, []ControlInput{{Ask: positions["THAW"], Choice: "approve"}, {Ask: positions["REPAIR"], Choice: "approve"}})
	if err != nil {
		t.Fatal(err)
	}
	before := driverState(t, d)
	_, _, err = d.f.SubmitUserControl(host.Call{}, group, func(any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), workflow.CodeRequestResolved) || !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("another decision applied to the invalidated repair", err)
	}
	approved, err := d.f.PrepareControl(ControlInput{Ask: positions["THAW"], Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.f.SubmitUserControl(host.Call{}, approved, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	after := driverState(t, d)
	if !after.PendingAsks[repair.RequestID].Resolved || after.Decisions[repair.RequestID].RequestID != "" {
		t.Fatal("reopening QA did not retire its repair without a user decision")
	}
}
