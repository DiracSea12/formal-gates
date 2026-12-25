package app

import (
	"formal-gates/internal/host"
	"testing"
)

func TestValidationRetryAcceptsOmittedNoteAndReplaysOriginalDecision(t *testing.T) {
	t.Parallel()
	d := stoppedOperation.stop(t)
	ask := d.validationAsk("RETRY")
	var position int
	for index, pending := range d.run.PendingAsks {
		if pending.RequestID == ask.RequestID {
			position = index + 1
		}
	}
	if position == 0 {
		t.Fatal("retry offer is missing")
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: position, Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Event.Decide.Validation == nil || candidate.Event.Decide.Validation.Reason != "" {
		t.Fatal("retry preparation must preserve the absent user note", candidate.Event)
	}
	if err := openIndependentAbortAsk(d.f); err != nil {
		t.Fatal("could not open an independent question", err)
	}
	accepted, run, err := d.f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil {
		t.Fatal("explicit retry decision with no note was rejected", err)
	}
	if accepted.Confirmation != "conversation" || accepted.Revision != candidate.Run.Revision+2 {
		t.Fatal("retry did not consume the original decision after independent progress", accepted)
	}
	d.run = run
	d.reopen()
	replayed, _, err := d.f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || replayed.EventID != accepted.EventID || replayed.Revision != accepted.Revision {
		t.Fatal("reopen did not replay the original empty-note authorization", replayed, err)
	}
	state, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	decision, ok := state.State.Decisions[ask.RequestID]
	if !ok || decision.Choice != "approve" || decision.Validation == nil || decision.Validation.Reason != "" {
		t.Fatal("accepted decision lost its explicit choice or invented a note", decision)
	}
}
