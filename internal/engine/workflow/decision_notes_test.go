package workflow

import (
	"slices"
	"testing"

	"formal-gates/internal/engine/review"
)

func TestReviewNotesListEachUserNoteOnceInDecisionOrder(t *testing.T) {
	t.Parallel()
	typed := func(id string, revision uint64, reason string) RecordedDecision {
		return RecordedDecision{RequestID: id, Revision: revision, Review: &ReviewDecisionPayload{Correction: &review.CorrectionInput{Decision: "DISMISS", Reason: reason}}}
	}
	window := func(id string, revision uint64, text string) RecordedDecision {
		decision := typed(id, revision, "")
		decision.UserInput = &ControlUserInput{Choice: "review-findings", Action: "accept", Text: text}
		return decision
	}
	state := &State{
		Decisions:   map[string]RecordedDecision{},
		PendingAsks: map[string]PendingAsk{"retry": {Validation: &ValidationRequest{Kind: validationRequestRetry, Target: "qa/design"}}},
	}
	for _, decision := range []RecordedDecision{
		typed("third", 12, "后写的说明"),
		window("first", 9, "  一次处置两条意见的说明\n"),
		window("second", 9, "  一次处置两条意见的说明\n"),
		window("blank", 10, "  \n"),
		typed("silent", 11, ""),
		{RequestID: "retry", Revision: 13, Validation: &ValidationDecision{Reason: "另一项任务的说明"}},
	} {
		state.Decisions[decision.RequestID] = decision
	}
	input := WorkerInput{Pending: PendingAction{Task: TaskKey{Node: "review", Step: "product"}}, Review: &WorkerReviewInput{Action: review.ProductReview}}
	if got := state.workNotes(input); got == nil || !slices.Equal(got.Notes, []string{"一次处置两条意见的说明", "后写的说明"}) {
		t.Fatal("the review must read each of its own notes once, in decision order", got)
	}
	state.Decisions["reset"] = RecordedDecision{RequestID: "reset", Control: ControlReset, Choice: "proceed", Revision: 14, Reset: &ResetDecision{Reason: "从头再来", Applied: true, Confirmed: true}}
	if got := state.workNotes(input); got != nil {
		t.Fatal("work started over still reads notes from before the reset", got)
	}
}
