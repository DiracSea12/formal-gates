package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

func TestDevelopmentPlanSubmissionAccountsForDraftUnitsAfterRecovery(t *testing.T) {
	for _, explained := range []bool{false, true} {
		t.Run(map[bool]string{false: "unexplained", true: "explained"}[explained], func(t *testing.T) {
			draft := plannedReviewEvidence(review.StartReadiness, "draft", "", "PASS", "draft", nil).GranularityReview
			omitted := draft.Batches[0]
			omitted.ID, omitted.Subtasks = "additional", []plan.DevelopmentSubtask{{ID: "additional-task", Description: "additional capability"}}
			draft.Batches = append(draft.Batches, omitted)
			e, dir := developmentPreparationEngine(t, draft)
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			action := pendingActionByStep(t, e, "development.plan")
			input := e.LoadMustSucceed(t).State.WorkerInputs(e.cfg.Definition)[action]
			proposal := plannedReviewEvidence(review.StartReadiness, action, "", "PASS", "prepare", nil).GranularityReview
			proposal.Batches[0].RequirementPoints = requirement.PointIDs(input.RequirementPoints)
			if explained {
				proposal.Notes = []plan.PlanNote{{Draft: "additional", Removed: true, Reason: "merged into the first unit"}}
			}
			if _, err := e.Submit(executionStartedEvent(t, e, "plan-spawn", action, "original-worker"), fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			reopened, err := newFixtureEngine(mustStore(t, dir), Config{Definition: e.cfg.Definition, Registry: definition.WorkflowRegistry(), Capacity: 4})
			if err != nil {
				t.Fatal(err)
			}
			result := Event{ID: "plan-result", Kind: KindWorkerResult, Result: &WorkerResultPayload{ActionID: action, Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "sha256:original-proposal", Validation: &ValidationResult{Binding: input.Validation.Binding, Status: OutcomePass, GranularityReview: proposal}}}
			if _, err := reopened.Submit(result, completedResultObservation(t, reopened, &result)); err != nil {
				t.Fatal(err)
			}
			s := reopened.LoadMustSucceed(t).State
			if explained {
				stored, _ := json.Marshal(s.Results[action].Validation.GranularityReview.Notes)
				if string(stored) != `[{"draft":"additional","removed":true,"reason":"merged into the first unit"}]` {
					t.Fatalf("removal reason lost: %s", stored)
				}
			} else {
				if _, accepted := s.Results[action]; accepted {
					t.Fatal("unexplained draft reduction accepted as PASS")
				}
				if rejected := s.RejectedResults[action]; !strings.Contains(rejected.Reason, "draft unit 2 (additional)") {
					t.Fatalf("incomplete result not located: %+v", rejected)
				}
			}
		})
	}
}
