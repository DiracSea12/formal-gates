package app

import (
	"encoding/json"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"reflect"
	"testing"
)

// Invalid worker content ends its execution without completing a semantic review.
func TestReadinessContentUsesFiniteOriginalAttempt(t *testing.T) {
	t.Parallel()
	for _, delivery := range []string{"receipt-first", "result-first", "terminal-first", "carried-result-first"} {
		for _, shape := range []string{"valid", "missing", "bad-dependency"} {
			t.Run(delivery+"/"+shape, func(t *testing.T) {
				d := startValidationDriver(t, nil)
				submitReview := func(id string, kind review.Action, plan *developmentplan.GranularityReview) workflow.Event {
					input, issued := driverState(t, d).WorkerInput(id, d.f.definition)
					if !issued || input.Review == nil {
						t.Fatal("review fixture has no original issued responsibility")
					}
					if plan != nil {
						fixturePlanRequirements(plan, input.RequirementPoints)
					}
					event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), id, fixtureProvider, string(d.eventID()), workflow.ReviewResultEvidence{Action: kind, DispatchID: id, RequirementRevision: input.Review.RequirementRevision, Status: "PASS", GranularityReview: plan, Findings: []review.Finding{}})
					if err != nil {
						t.Fatal(err)
					}
					return event
				}
				var product string
				for id, p := range d.run.PendingActions {
					if p.ReviewSeries == review.ProductReview {
						product = id
					}
				}
				d.receipt(product)
				productResult := submitReview(product, review.ProductReview, nil)
				d.submit(productResult)
				verifyReviewFixture(t, d, productResult)
				d.drive()
				var readiness string
				for id, p := range d.run.PendingActions {
					if p.ReviewSeries == review.StartReadiness {
						readiness = id
					}
				}
				task := d.run.PendingActions[readiness].Task
				plan := commandPlan()
				if shape == "missing" {
					plan = nil
				}
				if shape == "bad-dependency" {
					plan.Batches[0].DependsOn = []string{"missing-batch"}
				}
				deliverReview := func(event *workflow.Event, carry bool) workflow.Acceptance {
					t.Helper()
					action := event.Result.ActionID
					operation, err := fixtureExecution(t, d.f, action)
					if err != nil {
						t.Fatal(err)
					}
					event.Result.Execution = operation.Ref
					if delivery == "receipt-first" || delivery == "terminal-first" {
						d.receipt(action)
					}
					if carry {
						confirmValidationWork(d, "")
						d.reopen()
					}
					if delivery == "terminal-first" {
						ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
						accepted, _, _, err := d.f.submit(*event, "", false, *ended.Execution)
						if err != nil {
							t.Fatal(err)
						}
						return accepted
					}
					accepted, _, err := d.f.Submit(*event)
					if err != nil {
						t.Fatal(err)
					}
					if delivery == "result-first" || delivery == "carried-result-first" {
						d.receipt(action)
					}
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
					return accepted
				}
				event := submitReview(readiness, review.StartReadiness, plan)
				acceptance := deliverReview(&event, delivery == "carried-result-first")
				d.reopen()
				d.drive()
				snap, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("readiness=%s task=%s pending=%t rejected=%+v ended=%+v staged=%d completed=%d", readiness, task, snap.State.PendingActions()[readiness].ActionID != "", snap.State.RejectedResults[readiness], snap.State.EndedAttempts()[task], len(snap.State.StagedResults), snap.State.ReviewSeries.StartReadiness.Completed())
				if shape == "valid" {
					if snap.State.ReviewSeries.StartReadiness.Completed() != 0 || len(d.run.ReviewVerifications) != 1 {
						t.Fatal("completed source bypassed independent plan verification")
					}
					verifyReviewFixture(t, d, event)
					snap, err = d.f.engine.Load()
					if err != nil {
						t.Fatal(err)
					}
					if snap.State.ReviewSeries.StartReadiness.Completed() != 1 {
						t.Fatal("valid plan negative control not accepted")
					}
					return
				}
				if snap.State.RejectedResults[readiness].Status != "REJECTED_INVALID_RESULT" {
					t.Fatalf("invalid completed readiness plan did not close original attempt or enter finite retry")
				}
				original, err := json.Marshal(snap.State.RejectedResults[readiness].Payload.Review.GranularityReview)
				if err != nil {
					t.Fatal(err)
				}
				expected, _ := json.Marshal(plan)
				if string(original) != string(expected) {
					t.Fatal("rejected evidence changed the original plan")
				}
				before, _ := json.Marshal(snap)
				duplicate, _, err := d.f.Submit(event)
				if err != nil {
					t.Fatal(err)
				}
				// Receipt-first already returned the final rejection; result-first keeps its stable original STAGED receipt.
				if duplicate.Status != acceptance.Status {
					t.Fatalf("same-event acceptance changed: %s -> %s", acceptance.Status, duplicate.Status)
				}
				repeated, _ := d.f.engine.Load()
				after, _ := json.Marshal(repeated)
				if string(before) != string(after) {
					t.Fatal("same invalid event rewrote durable state")
				}
				var replacement string
				for id, p := range d.run.PendingActions {
					if p.Task == task {
						replacement = id
					}
				}
				if replacement == "" || replacement == readiness {
					t.Fatal("first invalid result did not create finite replacement for same task")
				}
				if snap.State.ActiveAttempts()[task].BusinessFailures != 1 {
					t.Fatal("first invalid result changed retry count incorrectly")
				}
				// Every remaining business attempt returns the same invalid plan.
				for remaining := attemptLimit - 1; remaining > 0; remaining-- {
					next := submitReview(replacement, review.StartReadiness, plan)
					deliverReview(&next, false)
					d.reopen()
					d.drive()
					for id, p := range d.run.PendingActions {
						if p.Task == task {
							replacement = id
						}
					}
				}
				exhausted, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				ended := exhausted.State.EndedAttempts()[task]
				if !ended.BudgetExhausted() || ended.BusinessFailures != attemptLimit || ended.MaxAttempts != attemptLimit {
					t.Fatalf("invalid plan escaped finite original task budget: %+v", ended)
				}
				if exhausted.State.ReviewSeries.StartReadiness.Completed() != 0 || len(exhausted.State.StagedResults) != 0 {
					t.Fatal("invalid plan counted semantic review or remained staged")
				}
				for _, p := range exhausted.State.PendingActions() {
					if p.Task == task {
						t.Fatal("exhausted task issued without authorization")
					}
				}
				sendBackStoppedWork(d)
				var granted string
				for id, pending := range d.run.PendingActions {
					if pending.Task == task {
						granted = id
					}
				}
				if granted == "" || d.run.Attempts[task].BusinessFailures != attemptLimit || d.run.Attempts[task].MaxAttempts != attemptLimit+1 {
					t.Fatal("extra attempt lost original allowance")
				}
				d.receipt(granted)
				corrected := commandPlan()
				if plan != nil {
					corrected.Notes = []developmentplan.PlanNote{{Batch: corrected.Batches[0].ID, Reason: "Correct the original rejected dependency while retaining the command responsibility and its verification contract."}}
				}
				replacementResult := submitReview(granted, review.StartReadiness, corrected)
				d.submit(replacementResult)
				verifyReviewFixture(t, d, replacementResult)
				completed, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if completed.State.ReviewSeries.StartReadiness.Completed() != 1 || completed.State.ReviewSeries.StartReadiness.FirstPass != true {
					t.Fatal("valid authorized replacement did not establish one effective review")
				}
				if !reflect.DeepEqual(completed.State.RejectedResults[readiness], snap.State.RejectedResults[readiness]) {
					t.Fatal("later success rewrote original invalid plan")
				}

			})
		}
	}
}
