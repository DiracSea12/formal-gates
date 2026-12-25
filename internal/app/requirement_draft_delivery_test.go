package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// Once the plan is settled, a revised draft is ordinary requirement text: the
// technical review gets it with the document and its revision, sees the edit
// among the material changes and still works from the current plan.
func TestDraftRevisedAfterThePlanIsOnlyAMaterialChange(t *testing.T) {
	d := newValidationDriver(t)
	accepted := driverState(t, d).AcceptedPlan
	current := accepted.Contracts[accepted.Current].Proposal
	draft := commandPlan()
	extra := commandPlan().Batches[0]
	extra.ID = "relay-gaps"
	extra.Subtasks[0].ID = "relay-contract"
	extra.Deliverable = "relay-gaps complete"
	draft.Batches = append(draft.Batches, extra)
	document := planDocument(t, draft)
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	work := make([]WorkChoice, len(d.run.RequirementWork))
	for i := range work {
		work[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "existing obligation retained"}
	}
	candidate, err := d.f.PrepareControl(ControlInput{
		Request: workflow.ControlRequestRequirementChange,
		Requirement: &RequirementChangeInput{
			Classification: workflow.RequirementClassificationPreserved,
			Redo:           []string{"start-readiness", "route"},
			Work:           work,
			Impact: workflow.RequirementImpact{
				ChangedItems: []string{"route draft adds relay capability"},
				CarryReasons: []string{"product semantics unchanged"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, d.run, err = submitControlWithHost(t, d.f, candidate)
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.drive()
	for id, pending := range d.run.PendingActions {
		if pending.ReviewSeries != review.StartReadiness {
			continue
		}
		body, err := os.ReadFile(d.run.WorkerMaterials[id].Path)
		if err != nil {
			t.Fatal(err)
		}
		var material worker.Material
		if err = json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		input := material.Input
		if input.RequirementDocument.Content != document || input.Review.RequirementRevision != candidate.Event.Request.Package.CandidateRevision || input.Intake.RequirementRevision != input.Review.RequirementRevision {
			t.Fatal("new bytes/revision not delivered together")
		}
		sections, err := worker.ContextSections(input)
		if err != nil {
			t.Fatal(err)
		}
		if len(sections["draft"]) != 0 {
			t.Fatal("a draft that is no longer the plan was offered as one", sections["draft"])
		}
		if input.ApprovedPlan == nil || !reflect.DeepEqual(input.ApprovedPlan.Batches, current.Batches) || len(sections["batches"]) != len(current.Batches) {
			t.Fatal("the review does not start from the current plan", input.ApprovedPlan)
		}
		if input.PlanRedo == nil || len(input.PlanRedo.Material) != 1 || !strings.Contains(fmt.Sprint(input.PlanRedo.Material[0].Hunks), extra.Deliverable) {
			t.Fatal("the edit is not among the material changes", input.PlanRedo)
		}
		return
	}
	t.Fatal("technical review not issued")
}
