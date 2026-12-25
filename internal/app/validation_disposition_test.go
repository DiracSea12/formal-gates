package app

import (
	"fmt"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"reflect"
	"slices"
	"testing"
)

func TestDisposedValidationTargetRetiresEveryRetryDelivery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, delivery := range []string{"staged", "receipted", "terminal", "late-runtime-error"} {
		t.Run(delivery, func(t *testing.T) {
			if testkit.RunLimitedNativePackageTest(t, validationCaseSlots) {
				return
			}
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			id, in := d.gateAction("quality")
			d.receipt(id)
			d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: "TRANSIENT_ENGINE_ERROR", PayloadDigest: "tool-unavailable"}})
			d.drive()
			retry, ri := d.gateAction("quality")
			operation, err := fixtureExecution(t, d.f, retry)
			if err != nil {
				t.Fatal(err)
			}
			result := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: retry, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "completed-gate-retry", Validation: &workflow.ValidationResult{Binding: ri.Binding, Status: "PASS"}}}
			cause := workflow.ExecutionInterrupted
			if delivery == "staged" {
				if a := d.submit(result); a.Status != "STAGED" {
					t.Fatalf("not staged: %+v", a)
				}
			} else {
				d.receipt(retry)
				if delivery == "terminal" {
					cause = workflow.ExecutionCompleted
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, cause, string(d.eventID())))
				}
			}
			d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Target: in.Binding.Task.String()}, "")
			d.reopen()
			_, retired, err := driverState(t, d).Execution(operation.Ref)
			if err != nil || delivery != "terminal" && retired.Termination() != nil || delivery == "terminal" && (retired.Termination() == nil || retired.Termination().Cause != cause) {
				t.Fatal("disposition fabricated a native termination", retired, err)
			}
			if delivery != "terminal" {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, cause, string(d.eventID())))
			}
			if _, pending := d.run.PendingActions[retry]; pending {
				t.Fatal("disposed target retained live retry")
			}
			if delivery == "late-runtime-error" {
				result.Result.Outcome = workflow.OutcomeRuntimeError
				result.Result.FailureClass = "TRANSIENT_ENGINE_ERROR"
				result.Result.Validation = nil
			}
			if delivery == "staged" {
				fact := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
				if received := d.submit(fact); received.Status != "HISTORICAL_EXECUTION" {
					t.Fatal("late original creation was not retained as historical fact", received)
				}
				before := driverState(t, d)
				d.submit(fact)
				if !reflect.DeepEqual(before, driverState(t, d)) {
					t.Fatal("repeated original creation changed state")
				}
			}
			d.submit(result)
			d.submit(result)
			result.ID = d.eventID()
			d.submit(result)
			d.reopen()
			d.drive()
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			state := snapshot.State
			target := state.Validation.Waves[0].Targets[in.Binding.Task.String()]
			if target.Status != "DISPOSED" || target.DispositionReason == "" {
				t.Fatal("late retry changed disposition")
			}
			if _, ended := state.EndedAttempts()[in.Binding.Task]; ended {
				t.Fatal("late evidence recreated retry eligibility")
			}
			if _, current := state.Results[retry]; current {
				t.Fatal("retired result became current")
			}
			if len(state.ObsoleteResults[retry]) != 1 || state.ObsoleteResults[retry][0].PayloadDigest != result.Result.PayloadDigest {
				t.Fatal("late result audit is missing or duplicated")
			}
			_, execution, err := state.Execution(operation.Ref)
			if err != nil || execution.Reference.Provider == "" || execution.Termination() == nil || execution.Termination().Cause != cause {
				t.Fatal("original execution lost its exact identity or native termination", execution, err)
			}
			for _, input := range d.run.ValidationInputs {
				if input.Binding.Task == ri.Binding.Task {
					t.Fatal("disposed task was reissued")
				}
			}
			qa, qi := d.action("engine.qa.execution.v4")
			report := executionFor(qi)
			d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
			d.reopen()
			d.drive()
			if d.run.Validation.Waves[0].Status != "COMPLETE" {
				t.Fatal("independent QA could not finish disposed wave")
			}
		})
	}
}

func TestDispositionSuspendsSignedRepairUntilUserChooses(t *testing.T) {
	t.Parallel()
	for _, retry := range []bool{false, true} {
		for _, choice := range []string{"REPAIR", "DISMISS"} {
			t.Run(fmt.Sprintf("retry=%v/%s", retry, choice), func(t *testing.T) {
				d, finding, wave := validationWithGateFinding(t)
				resolveGateFinding(d, finding, wave)
				id, input := d.action("engine.repair.v7")
				if retry {
					d.receipt(id)
					d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: "TRANSIENT_ENGINE_ERROR", PayloadDigest: "unavailable-workspace"}})
					d.drive()
					id, input = d.action("engine.repair.v7")
				}
				operation, err := fixtureExecution(t, d.f, id)
				if err != nil {
					t.Fatal(err)
				}
				result := gateRepairResult(input)
				delivered := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "verified-repair", Validation: &result}}
				d.submit(delivered)
				request, err := d.f.PrepareControl(ControlInput{
					Request:    workflow.ControlValidation,
					Validation: &ValidationControlInput{Kind: "VALIDATION_DETAIL_DISPOSITION", Remedies: []string{"REPAIR", "DISMISS"}},
				})
				if err != nil || request.Event.Request.Validation.Target != wave {
					t.Fatal("disposition did not bind the current repair", err)
				}
				d.submit(request.Event)
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				d.submit(delivered)
				d.reopen()
				d.drive()
				before, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if before.State.Results[id].Validation != nil || len(d.run.AdapterIntents) != 0 || before.State.StagedResults[operation.Ref.ExecutionID].PayloadDigest != "verified-repair" {
					t.Fatal("undecided repair advanced or lost its staged evidence")
				}
				if _, visible := d.run.ValidationInputs[id]; visible {
					t.Fatal("pending remedy exposes executable repair input")
				}
				ask := d.validationAsk("VALIDATION_DETAIL_DISPOSITION")
				if len(ask.Options) != 2 || ask.Options[0].ID != "REPAIR" || ask.Options[1].ID != "DISMISS" {
					t.Fatal("expected only the requested remedies", ask.Options)
				}
				position := askPosition(t, d.run, workflow.ControlValidation)
				if _, err := d.f.PrepareControl(ControlInput{Ask: position, Choice: "decline"}); err == nil {
					t.Fatal("accepted a decision outside the offered remedies")
				}
				answer, err := d.f.PrepareControl(ControlInput{Ask: position, Choice: choice, Reason: "confirmed the specific disposition"})
				if err != nil {
					t.Fatal(err)
				}
				d.submit(answer.Event)
				d.submit(answer.Event)
				d.reopen()
				d.drive()
				if choice == "REPAIR" {
					d.verifyRepair(result)
					d.materialize()
				}
				after, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				current := after.State.Validation.Waves[0]
				switch choice {
				case "REPAIR":
					if current.Status != "REPAIRED" || after.State.Results[id].Validation == nil || after.State.Results[id].Validation.Development.Summary != result.Development.Summary || len(d.run.AdapterIntents) != 1 {
						t.Fatalf("approved repair lost its original result or frozen-source obligation: wave=%s result=%+v intents=%+v", current.Status, after.State.Results[id], d.run.AdapterIntents)
					}

				case "DISMISS":
					if current.Status != "COMPLETE" || len(d.run.AdapterIntents) != 0 || len(after.State.ObsoleteResults[id]) != 1 {
						t.Fatal("dismissal failed to retain obsolete evidence without materializing repair")
					}
				}
			})
		}
	}
}

func TestValidationDismissalPreservesUnselectedProblem(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	repair := d.validationAsk("REPAIR")
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(repair.RequestID), Token: repair.Token, Choice: "decline",
	}})
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{
		Kind: "VALIDATION_DETAIL_DISPOSITION", Remedies: []string{"REQUEST_REQUIREMENT_CHANGE", "DISMISS"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(request.Event)
	ask := d.validationAsk("VALIDATION_DETAIL_DISPOSITION")
	problems := ask.Validation.Obligations
	if len(problems) != 2 || !slices.Equal(ask.Targets["DISMISS"], problems) {
		t.Fatal("dismissal must offer both outstanding problems", problems, ask.Targets)
	}
	input := ControlInput{Ask: askPosition(t, d.run, workflow.ControlValidation), Choice: "DISMISS"}
	work := d.run.WorkItems()
	if len(work) != 1 || work[0].Kind != WorkDecision {
		t.Fatal("expected one pending disposition", work)
	}
	if _, err := d.f.PrepareWorkReply(work[0].Item, input, []int{len(problems) + 1}); err == nil {
		t.Fatal("accepted an unrelated problem")
	}
	all, err := d.f.PrepareControlDecisions(d.run, []ControlInput{input})
	if err != nil || len(all.Event.Decide.Validation.Obligations) != 0 {
		t.Fatal("an empty selection must retain whole-group dismissal", err)
	}
	input.Reason = "仅驳回第二条"
	reply, err := d.f.PrepareWorkReply(work[0].Item, input, []int{2})
	if err != nil {
		t.Fatal(err)
	}
	input.Validation = &ValidationControlInput{TargetPositions: []int{2}}
	for _, prepare := range []func(ControlInput) (ControlCandidate, error){d.f.PrepareControl, d.f.PrepareCurrentControl} {
		numbered, err := prepare(input)
		if err != nil || !reflect.DeepEqual(numbered.Event.Decide, reply.Event.Decide) {
			t.Fatal("CLI and conversation bound different decisions", err)
		}
	}
	d.submit(reply.Event)
	d.reopen()
	d.drive()
	stored := driverState(t, d).Decisions[ask.RequestID]
	if stored.Choice != "approve" || stored.Validation.Remedy != "DISMISS" || !slices.Equal(stored.Validation.Obligations, problems[1:]) {
		t.Fatal("recorded decision lost the selected problem", stored)
	}
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if current.Status != "REPAIR" || !slices.Equal(current.Repair.Problems, problems[:1]) {
		t.Fatal("unselected problem did not remain due", current.Status, current.Repair)
	}
}

func TestDismissalRetiresSignedRepairBeforeLateResult(t *testing.T) {
	t.Parallel()
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprint(terminal), func(t *testing.T) {
			d, finding, wave := validationWithGateFinding(t)
			resolveGateFinding(d, finding, wave)
			id, input := d.action("engine.repair.v7")
			d.receipt(id)
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			if terminal {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			}
			d.chooseValidation(workflow.ValidationRequest{Kind: "VALIDATION_DETAIL_DISPOSITION", Target: wave, Remedies: []string{"REPAIR", "DISMISS"}}, "DISMISS")
			if !terminal {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			}
			d.reopen()
			d.drive()
			result := gateRepairResult(input)
			ev := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "late-completed-repair", Validation: &result}}
			accepted := d.submit(ev)
			if accepted.Status != "OBSOLETE_RESULT" {
				t.Fatalf("late signed evidence not quarantined: %+v", accepted)
			}
			before, _ := d.f.engine.Load()
			d.submit(ev)
			after, _ := d.f.engine.Load()
			if !reflect.DeepEqual(before, after) {
				t.Fatal("duplicate late evidence changed state")
			}
			d.reopen()
			d.drive()
			snapshot, _ := d.f.engine.Load()
			if !reflect.DeepEqual(snapshot.State.ObsoleteResults[id][0].Validation, &result) || len(snapshot.State.ObsoleteResults[id]) != 1 {
				t.Fatal("retirement lost actual late payload")
			}
			if _, ok := snapshot.State.Results[id]; ok {
				t.Fatal("retired repair became an effective result")
			}
			if d.run.Validation.Waves[0].Status != "COMPLETE" || snapshot.State.Results[id].Validation != nil || len(d.run.AdapterIntents) != 0 {
				t.Fatal("late completion revived a disposed duty")
			}
		})
	}
}

func TestUnavailableTargetDispositionAfterQARerun(t *testing.T) {
	t.Parallel()
	for _, choice := range []string{"send back", "dispose"} {
		t.Run(choice, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			_, qaInput := d.action("engine.qa.execution.v4")
			var target string
			var failedBinding workflow.WorkBinding
			var failures []string
			for i := 0; i < attemptLimit; i++ {
				id, input := d.gateAction("quality")
				failedBinding = input.Binding
				target = input.Binding.Task.String()
				failures = append(failures, id)
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "INVALID"})
				d.drive()
			}
			before := authorizationSnapshot(d)
			d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}})
			decideValidation(d, d.validationAsk("QA_RETRY"), "approve", qaInput.Binding.Task.String())
			d.reopen()
			d.drive()
			current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			if current.ID == failedBinding.WaveID || current.Targets[target] == nil || current.Targets[target].Status != "RUNTIME_ERROR" {
				t.Fatal("QA rerun did not retain the unavailable original gate duty")
			}
			if stopped := awaitStoppedWork(d); stopped.ActionID != failures[len(failures)-1] {
				t.Fatal("the unavailable gate no longer awaits its judgment", stopped)
			}
			var event workflow.Event
			if choice == "dispose" {
				event = d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Target: target}, "")
				if bound := driverState(t, d).PendingAsks[string(event.Decide.Request)].Validation.Binding; bound.WaveID != current.ID || bound.Task != failedBinding.Task {
					t.Fatal("disposition does not bind the current duty and original TaskKey")
				}
			} else {
				sendBackStoppedWork(d)
			}
			d.reopen()
			d.drive()
			if choice == "send back" {
				id, input := d.gateAction("quality")
				if input.Binding != failedBinding || slices.Contains(failures, id) {
					t.Fatal("extra attempt changed the original physical work binding")
				}
				d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
			} else {
				latest := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				if latest.Targets[target].Status != "DISPOSED" || len(d.run.NotGuaranteed) == 0 {
					t.Fatal("exact current disposition was not recorded separately from PASS")
				}
			}
			after := authorizationSnapshot(d)
			for _, action := range failures {
				if !reflect.DeepEqual(before.State.RejectedResults[action], after.State.RejectedResults[action]) || before.State.DispatchBindings[action] != after.State.DispatchBindings[action] || !reflect.DeepEqual(before.State.Attempts[before.State.RejectedResults[action].AttemptID].Executions, after.State.Attempts[before.State.RejectedResults[action].AttemptID].Executions) {
					t.Fatal("authorization rewrote original rejected result, work or receipt")
				}
			}
			if choice == "dispose" {
				assertAuthorizationReplay(d, event)
			}
		})
	}
}

func TestUnavailableTargetDisposalRejectsReplacedQADuty(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	var target string
	for i := 0; i < attemptLimit; i++ {
		id, input := d.action("engine.qa.execution.v4")
		target = input.Binding.Task.String()
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "INVALID"})
		d.drive()
	}
	before := authorizationSnapshot(d)
	d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}})
	decideValidation(d, d.validationAsk("QA_RETRY"), "approve", target)
	d.reopen()
	d.drive()
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if current.Targets[target] != nil {
		t.Fatal("selected QA rerun retained the replaced old duty")
	}
	snapshot := authorizationSnapshot(d)
	event := workflow.Event{ID: d.eventID(), Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Dispose unavailable target"}}, Validation: &workflow.ValidationRequest{Kind: "DISPOSE", Target: target}}}
	if _, _, err := d.f.Submit(event); err == nil || !reflect.DeepEqual(snapshot, authorizationSnapshot(d)) {
		t.Fatal("historical unavailable target was accepted or changed current state")
	}
	for action, rejected := range before.State.RejectedResults {
		if !reflect.DeepEqual(rejected, snapshot.State.RejectedResults[action]) || before.State.DispatchBindings[action] != snapshot.State.DispatchBindings[action] || !reflect.DeepEqual(before.State.Attempts[before.State.RejectedResults[action].AttemptID].Executions, snapshot.State.Attempts[before.State.RejectedResults[action].AttemptID].Executions) {
			t.Fatal("replacing a QA duty rewrote its original failure evidence")
		}
	}
}
