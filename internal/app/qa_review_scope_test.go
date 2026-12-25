package app

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestIncompleteQAReviewRetriesOriginalDutyBeforeAskingUser(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	design, designed := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(designed)
	d.business(design, workflow.ValidationResult{Binding: designed.Binding, Status: "PASS", Manifest: &manifest})
	id, review := d.action(definition.HandlerQAReview)
	task, binding := review.Binding.Task, review.Binding
	for count := 1; count <= attemptLimit; count++ {
		state := driverState(t, d)
		input, found := state.WorkerInput(id, d.f.definition)
		if !found {
			t.Fatal("issued review has no original worker input")
		}
		raw, err := json.Marshal(interruptionReport{InterruptionReason: "审查会话没有命令执行和 CLI/MCP，无法核验当前环境能力"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worker.DecodeSubmission(input, raw, nil, nil); err == nil || !strings.Contains(err.Error(), "当前职责") {
			t.Fatal("a refusal without a judgment or fact was not returned to its worker", err)
		}
		event, err := worker.DecodeResultWithFacts(input, d.eventID(), raw, "original-refusal-"+id, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		d.receipt(id)
		if accepted := d.submit(event); accepted.Status != "REJECTED_INVALID_RESULT" {
			t.Fatal("incomplete review became a user recovery request", accepted)
		}
		before := driverState(t, d)
		d.submit(event)
		if after := driverState(t, d); !reflect.DeepEqual(before, after) {
			t.Fatal("duplicate refusal consumed another business attempt")
		}
		d.reopen()
		d.drive()
		state = driverState(t, d)
		rejected := state.RejectedResults[id]
		if rejected.Task != task || !strings.Contains(rejected.Reason, "当前职责") || !strings.Contains(rejected.Reason, "CLI/MCP") || rejected.Payload.FailureClass != "" {
			t.Fatal("original scope rejection lost its responsibility or readable cause", rejected)
		}
		for _, ask := range d.run.PendingAsks {
			if ask.Control == workflow.ControlRecovery || ask.Validation != nil && ask.Validation.Target == task.String() {
				t.Fatal("review refusal was handed to the user", ask)
			}
		}
		if count == attemptLimit {
			ended := state.EndedAttempts()[task]
			if ended.BusinessFailures != count || !ended.BudgetExhausted() {
				t.Fatal("incomplete review did not consume the bounded business allowance", ended)
			}
			if work := awaitStoppedWork(d); work.ActionID != ended.ActionID || !strings.Contains(work.Stopped.Reason, "当前职责") {
				t.Fatal("the exhausted duty is judged without its original reason", work)
			}
			break
		}
		previous := id
		id, review = d.action(definition.HandlerQAReview)
		attempt := state.ActiveAttempts()[task]
		if id == previous || review.Binding != binding || attempt.PreviousAction != previous || attempt.BusinessFailures != count || review.Interruption == nil || !strings.Contains(review.Interruption.Detail, rejected.Reason) {
			t.Fatal("automatic review retry lost its original task, binding, count or feedback", attempt, review)
		}
	}
}

func TestQAReviewExternalInterruptionPreservesBusinessAllowance(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	design, designed := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(designed)
	d.business(design, workflow.ValidationResult{Binding: designed.Binding, Status: "PASS", Manifest: &manifest})
	id, review := d.action(definition.HandlerQAReview)
	original := driverState(t, d).ActiveAttempts()[review.Binding.Task]
	d.receipt(id)
	operation, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	event := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID()))
	event.Execution.FailureClass, event.Execution.Reason = definition.FailureUserActionRequired, "宿主 stdout 已关闭"
	d.submit(event)
	d.reopen()
	current := driverState(t, d).ActiveAttempts()[review.Binding.Task]
	if current.BusinessFailures != original.BusinessFailures || current.MaxAttempts != original.MaxAttempts || len(driverState(t, d).RejectedResults) != 0 {
		t.Fatal("external interruption consumed a semantic review attempt", current)
	}
}
