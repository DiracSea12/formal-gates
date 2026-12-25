package app

import (
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"testing"
)

// A baseline is established by a valid FULL review, including after invalid incremental evidence.
func TestFirstReviewRequiresFullBaseline(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"normal", "result-first", "held"} {
		t.Run(order, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox")
			id, in := d.action("engine.qa.design.v6")
			m := simpleManifest(in)
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
			id, in = d.action("engine.qa.review.rationale.v2")
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			started := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			r := approvedReview(m)
			r.Scope = qa.ScopeAffected
			var request workflow.Event
			if order == "held" {
				request = holdRequirement(t, d)
			}
			if order != "result-first" {
				d.submit(started)
			}
			event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Execution: operation.Ref, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "original-incremental-without-baseline", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r}}}
			var a workflow.Acceptance
			if order == "normal" {
				var run Run
				a, run, _, err = d.f.submit(event, "", false, *ended.Execution)
				if err != nil {
					t.Fatal(err)
				}
				d.run = run
			} else {
				a = d.submit(event)
			}
			if order == "result-first" {
				d.reopen()
				d.submit(started)
			}
			if order != "normal" {
				d.submit(ended)
			}
			if order == "held" {
				d.reopen()
				releaseRequirement(t, d, request)
			}
			d.reopen()
			d.drive()
			s, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			set := d.run.Validation.Sets[qa.ReviewBlackbox]
			t.Logf("first review acceptance=%s status=%s count=%d", a.Status, set.Status, len(set.ReviewHistory))
			if order == "normal" && a.Status != "REJECTED_INVALID_RESULT" || set.Status == "FROZEN" || len(set.ReviewHistory) != 0 {
				t.Fatal("initial AFFECTED review established a baseline")
			}
			rejected := s.State.RejectedResults[id]
			if rejected.Payload.Validation == nil || rejected.Payload.Validation.Review.Scope != qa.ScopeAffected || rejected.Payload.PayloadDigest != "original-incremental-without-baseline" {
				t.Fatal("invalid original review facts were lost")
			}
			next, input := d.action("engine.qa.review.rationale.v2")
			if next == id || input.Binding.Task != in.Binding.Task {
				t.Fatal("invalid scope did not retain finite original task")
			}
			full := approvedReview(input.Manifest)
			d.business(next, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &full})
			d.reopen()
			d.drive()
			set = d.run.Validation.Sets[qa.ReviewBlackbox]
			if set.Status != "FROZEN" || len(set.ReviewHistory) != 1 || set.ReviewHistory[0].Review.Scope != qa.ScopeFull {
				t.Fatal("valid full retry did not establish the original baseline")
			}
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if snap.State.Results[next].Validation.Binding != input.Binding || snap.State.RejectedResults[id].Payload.Validation.Review.Scope != qa.ScopeAffected {
				t.Fatal("retry rewrote original input or rejection")
			}
			revision := d.run.Revision
			d.reopen()
			d.drive()
			if d.run.Revision != revision {
				t.Fatal("reopen repeated review work")
			}
		})
	}
}
