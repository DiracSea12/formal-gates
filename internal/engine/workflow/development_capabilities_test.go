package workflow

import (
	"testing"

	"formal-gates/internal/engine/review"
)

func TestDevelopmentPlanRejectsIncapableExecutorBeforeConfirmation(t *testing.T) {
	for _, need := range []string{"NATIVE_COMMAND", "INSTALL_CURRENT_CANDIDATE", "UNAVAILABLE_EXECUTOR"} {
		t.Run(need, func(t *testing.T) {
			e, dir := developmentPreparationEngine(t)
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			action := pendingActionByStep(t, e, "development.plan")
			input := e.LoadMustSucceed(t).State.WorkerInputs(e.cfg.Definition)[action]
			proposal := plannedReviewEvidence(review.StartReadiness, action, "", "PASS", "prepare", nil).GranularityReview
			proposal.Batches[0].ExecutionRequirements = []string{need}
			proposal.Batches[0].RequirementPoints = nil
			for _, point := range input.RequirementPoints {
				proposal.Batches[0].RequirementPoints = append(proposal.Batches[0].RequirementPoints, point.ID)
			}
			if _, err := e.Submit(executionStartedEvent(t, e, "spawn", action, "original-worker"), fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			event := Event{ID: "result", Kind: KindWorkerResult, Result: &WorkerResultPayload{ActionID: action, Provider: testProvider, Outcome: OutcomePass, PayloadDigest: "sha256:proposal", Validation: &ValidationResult{Binding: input.Validation.Binding, Status: OutcomePass, GranularityReview: proposal}}}
			if _, err := e.Submit(event, completedResultObservation(t, e, &event)); err != nil {
				t.Fatal(err)
			}
			reopened, err := newFixtureEngine(mustStore(t, dir), e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			state := reopened.LoadMustSucceed(t).State
			_, accepted := state.Results[action]
			if accepted != (need == "NATIVE_COMMAND") {
				t.Fatalf("duty %s: accepted=%t rejection=%+v", need, accepted, state.RejectedResults[action])
			}
			if accepted && state.Results[action].Validation.GranularityReview.Batches[0].ExecutionRequirements[0] != need {
				t.Fatal("execution requirements lost on persistence/reopen")
			}
		})
	}
}
