package app

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// issuedNotes reads the notes the current worker of a duty finds in its material.
func issuedNotes(d *validationDriver, handler string) []string {
	d.t.Helper()
	state := driverState(d.t, d)
	for action := range d.run.PendingActions {
		input, ok := state.WorkerInput(action, d.f.definition)
		if !ok || input.Handler != handler {
			continue
		}
		sections, err := worker.ContextSections(input)
		if err != nil {
			d.t.Fatal(err)
		}
		if len(sections["notes"]) == 0 {
			return nil
		}
		return sections["notes"][0].(*workflow.DecisionNotes).Notes
	}
	d.t.Fatal("the duty has no issued worker", handler)
	return nil
}

func TestDecisionNoteReachesTheWorkerCarryingItOut(t *testing.T) {
	t.Parallel()
	const note = "用户说明：先核对 README 里的示例命令"
	answer := func(d *validationDriver, kind, choice string, obligations ...string) {
		d.t.Helper()
		ask := d.validationAsk(kind)
		d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: workflow.AskOptionID(choice),
			Validation: &workflow.ValidationDecision{Reason: note, Digest: ask.Validation.Digest, StateRevision: d.run.Revision, Obligations: obligations}}})
	}
	for _, test := range []struct {
		name    string
		handler string
		decide  func(t *testing.T) *validationDriver
	}{
		{"one more repair", definition.HandlerRepair, func(t *testing.T) *validationDriver {
			d := postwaveRepairOffer(t)
			answer(d, "REPAIR", "approve")
			return d
		}},
		{"repeated QA execution", definition.HandlerQAExecution, func(t *testing.T) *validationDriver {
			d := postwaveRepairOffer(t)
			answer(d, "REPAIR", "retry_qa", repairOfferQA(d, d.validationAsk("REPAIR")).Task.String())
			d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
			return d
		}},
		{"one more review round", definition.HandlerReviewWorker, func(t *testing.T) *validationDriver {
			d := newValidationDriver(t, "quality")
			for range 2 {
				continueBusinessNode(d, "product-review")
				d.drive()
				passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
			}
			continueBusinessNode(d, "product-review")
			d.drive()
			grant, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReviewRoundGrant), Choice: "grant", Reason: note})
			if err != nil {
				t.Fatal(err)
			}
			if _, d.run, err = submitControlWithHost(t, d.f, grant); err != nil {
				t.Fatal(err)
			}
			return d
		}},
		{"interrupted execution", definition.HandlerQADesign, func(t *testing.T) *validationDriver {
			d := newValidationDriver(t, "blackbox", "quality")
			id, _ := d.action(definition.HandlerQADesign)
			d.receipt(id)
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			outage := executionStarted(t, operation)
			outage.Kind, outage.Cause = workflow.ExecutionEnded, workflow.ExecutionFailed
			outage.FailureClass, outage.Reason, outage.EventID = definition.FailureUserActionRequired, "the host session closed", string(d.eventID())
			d.submit(executionEvent(t, outage))
			d.drive()
			window := &workflow.ControlUserInput{Session: d.host(), Choice: "fresh", Text: note, Action: "accept"}
			recovery, err := d.f.PrepareControlDecisions(d.run, []ControlInput{{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: "fresh", UserInput: window}})
			if err != nil {
				t.Fatal(err)
			}
			if _, d.run, err = d.f.SubmitUserControl(host.Call{}, recovery, func(any) error { return nil }); err != nil {
				t.Fatal(err)
			}
			return d
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			d := test.decide(t)
			d.reopen()
			d.drive()
			if got := issuedNotes(d, test.handler); !reflect.DeepEqual(got, []string{note}) {
				t.Fatal("the worker cannot read what the user wrote with the decision", got)
			}
		})
	}
}
