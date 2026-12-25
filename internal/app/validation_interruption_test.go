package app

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestSemanticRejectionFeedbackFollowsOriginalRetry(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	id, input := d.action("engine.qa.design.v6")
	for attempt := 0; attempt < attemptLimit; attempt++ {
		manifest := simpleManifest(input)
		manifest.Edges = nil
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
		rejected := driverState(t, d).RejectedResults[id]
		if rejected.Status != "REJECTED_INVALID_RESULT" || rejected.Payload.Outcome != workflow.OutcomePass || rejected.Reason == "" {
			t.Fatal("fixture did not produce an original semantic rejection", rejected)
		}
		if attempt == attemptLimit-1 {
			d.drive()
			sendBackStoppedWork(d)
		}
		d.drive()
		previous := id
		id, input = d.action("engine.qa.design.v6")
		state := driverState(t, d)
		if state.ActiveAttempts()[input.Binding.Task].PreviousAction != previous || input.Interruption == nil || input.Interruption.ActionID != previous || !strings.Contains(input.Interruption.Detail, rejected.Reason) {
			t.Fatal("retry lost its own rejection feedback", input.Interruption)
		}
		refs, _, err := d.f.workerMaterials(state, true)
		if err != nil {
			t.Fatal(err)
		}
		ref := refs[id]
		body, err := os.ReadFile(ref.Path)
		if err != nil {
			t.Fatal(err)
		}
		var material worker.Material
		if err := json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(material.Input.Validation.Interruption, input.Interruption) || !strings.Contains(string(materialContextBytes(t, material)), rejected.Reason) {
			t.Fatal("material lost original retry feedback")
		}
		d.reopen()
		d.drive()
		reopened, _, err := d.f.workerMaterials(driverState(t, d), true)
		if err != nil || reopened[id] != ref {
			t.Fatal("reopen changed original retry material", err)
		}
		after, err := os.ReadFile(ref.Path)
		if err != nil || !bytes.Equal(body, after) {
			t.Fatal("reopen overwrote original retry material", err)
		}
	}
}

func TestInterruptedExecutionKeepsCauseAndCompletedRows(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		name := "normal"
		if held {
			name = "held"
		}
		t.Run(name, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox")
			d.fixtureQAResults = map[string]workflow.CheckEvidence{"invalid": {ExitCode: 0, StdoutText: "invalid input accepted"}}
			d.reviewReady()
			id, input := d.action("engine.qa.execution.v4")
			original := d.run.Attempts[input.Binding.Task]
			full := executionFor(input)
			partial := full
			partial.Records = append([]qa.ExecutionRecord(nil), full.Records[:1]...)
			partial.Binding.ActualCaseIDs = []string{partial.Records[0].CaseID}
			partial.Records[0].Result = qa.ExecutedFail
			partial.Records[0].Comparison = "approved oracle requires rejection with documented output"
			cause := "工具退出 137\nwhile opening the next case fixture  "
			if held {
				cause = "fixture unavailable\n临时目录不存在  "
			} else {
				d.receipt(id)
			}
			interrupted := nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Execution: &partial, Checkpoint: true})
			event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "interrupted-with-complete-case", Validation: &interrupted}}
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			event.Result.Execution = operation.Ref
			d.submit(event)
			if held {
				d.reopen()
				d.receipt(id)
			}
			before, _ := d.f.engine.Load()
			d.submit(event)
			after, _ := d.f.engine.Load()
			if !reflect.DeepEqual(before, after) {
				t.Fatal("duplicate interruption changed evidence or attempt accounting")
			}
			conflicting := event
			payload := *event.Result
			payload.PayloadDigest = "different original checkpoint"
			conflicting.Result = &payload
			_, _, conflict := d.f.Submit(conflicting)
			unchanged, _ := d.f.engine.Load()
			if conflict == nil || !reflect.DeepEqual(after, unchanged) {
				t.Fatal("same event different cause did not reject without writes")
			}

			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID()))
			ended.Execution.Reason = cause
			d.submit(executionEvent(t, *ended.Execution))
			d.reopen()
			d.drive()
			retry, next := d.action("engine.qa.execution.v4")
			if next.Binding != input.Binding || retry != id {
				t.Fatal("physical interruption replaced the business responsibility")
			}
			if !reflect.DeepEqual(next.Completed, partial.Records) || len(next.PendingCases) != 1 || next.PendingCases[0] == partial.Records[0].CaseID {
				t.Fatal("interrupted execution lost completed evidence or fabricated pending work")
			}
			snap, _ := d.f.engine.Load()
			_, previous, err := snap.State.Execution(operation.Ref)
			if err != nil || previous.Termination() == nil || previous.Termination().Reason != cause || snap.State.ActiveAttempts()[input.Binding.Task].BusinessFailures != original.BusinessFailures {
				t.Fatal("original native cause or business budget changed", err)
			}
			d.receipt(retry)
			replacement, err := fixtureExecution(t, d.f, retry)
			if err != nil || replacement.Ref.ExecutionID == operation.Ref.ExecutionID || replacement.Ref.AttemptID != operation.Ref.AttemptID {
				t.Fatal("interrupted execution was not replaced within its original attempt", err)
			}
			remaining := full
			remaining.Records = full.Records[1:]
			remaining.Binding.ActualCaseIDs = []string{remaining.Records[0].CaseID}
			d.business(retry, nativeExecutionResult(next, workflow.ValidationResult{Binding: next.Binding, Status: "PASS", Execution: &remaining}))
			d.reopen()
			d.drive()
			target := d.run.Validation.Waves[0].Targets[input.Binding.Task.String()]
			if target.Status != "FAIL" || len(target.Execution.Records) != 2 || len(d.run.Validation.Findings) != 1 {
				t.Fatal("final completion lost original FAIL or invented premature PASS")
			}
			for _, f := range d.run.Validation.Findings {
				if f.ExecutionFailure == nil || f.ExecutionFailure.ResultAction != retry || f.ExecutionFailure.Cases[0] != partial.Records[0].CaseID {
					t.Fatal("completed cumulative report lost the earlier failed case")
				}
			}
		})
	}
}

func TestExecutionReplacementsKeepEachOriginalInterruption(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	d.reviewReady()
	id, input := d.action("engine.qa.execution.v4")
	d.receipt(id)
	original := d.run.Attempts[input.Binding.Task]
	for _, cause := range []string{"worker tool interrupted\n尚未完成下一项  ", "worker tool interrupted again", ""} {
		operation, err := fixtureExecution(t, d.f, id)
		if err != nil {
			t.Fatal(err)
		}
		ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID()))
		ended.Execution.Reason = cause
		d.submit(executionEvent(t, *ended.Execution))
		snap := driverState(t, d)
		_, execution, err := snap.Execution(operation.Ref)
		if err != nil || execution.Termination() == nil || execution.Termination().Reason != cause {
			t.Fatal("native termination lost its own original cause", err)
		}
		d.reopen()
		if !reflect.DeepEqual(snap, driverState(t, d)) {
			t.Fatal("reopen changed original termination facts")
		}
		d.receipt(id)
		next := d.run.Attempts[input.Binding.Task]
		if next.ID != original.ID || next.BusinessFailures != original.BusinessFailures || next.MaxAttempts != original.MaxAttempts {
			t.Fatal("physical replacement changed the original duty or budget")
		}
	}
}

func TestInvalidCheckpointRowsDoNotReplaceProgress(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	d.reviewReady()
	id, input := d.action("engine.qa.execution.v4")
	d.receipt(id)
	operation, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	report := executionFor(input)
	report.Records[0].CaseID = "unknown"
	event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "invalid-partial", Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report, Checkpoint: true, Tool: "command", Environment: "clean"}}}
	before := driverState(t, d)
	if _, _, err := d.f.Submit(event); err == nil {
		t.Fatal("unknown checkpoint case was accepted")
	}
	if !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("invalid active rows changed progress, execution or budget")
	}
	if _, err := driverState(t, d).WorkerExecutionIdentity(operation.Ref, d.f.definition); err != nil {
		t.Fatal("rejected increment retired its original worker", err)
	}
	event.ID = d.eventID()
	event.Result.Validation = nil
	event.Result.InterruptionReason = "invented native interruption"
	if _, _, err := d.f.Submit(event); err == nil {
		t.Fatal("ordinary semantic result invented a native interruption")
	}
	if !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("invalid interruption changed original evidence")
	}
}

func TestLatestNativeFailureSurvivesInvalidRowsAndEndsAtRedo(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	d.reviewReady()
	id, input := d.action("engine.qa.execution.v4")
	candidate := d.run.Validation.Waves[0].Candidate
	causes := []string{"first tool exit", "second tool exit", "last tool exit with incomplete evidence"}
	for i, cause := range causes {
		d.receipt(id)
		operation, err := fixtureExecution(t, d.f, id)
		if err != nil {
			t.Fatal(err)
		}
		if i == len(causes)-1 {
			bad := executionFor(input)
			bad.Records[0].CaseID = "unknown"
			invalid := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "invalid-partial", Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &bad, Checkpoint: true, Tool: "command", Environment: "clean"}}}
			if _, _, err := d.f.Submit(invalid); err == nil {
				t.Fatal("invalid checkpoint was accepted")
			}
		}
		ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID()))
		ended.Execution.Reason = cause
		// Only a business failure consumes an attempt; host interruptions consume none.
		ended.Execution.FailureClass = definition.FailureAgentRecoverable
		d.submit(executionEvent(t, *ended.Execution))
		d.drive()
		if i < len(causes)-1 {
			id, input = d.action("engine.qa.execution.v4")
		}
	}
	sendBackStoppedWork(d)
	d.drive()
	id, input = d.action("engine.qa.execution.v4")
	if input.Interruption == nil || input.Interruption.InterruptionReason != "last tool exit with incomplete evidence" {
		t.Fatal("controller rejection classification selected a stale cause")
	}
	original := input.Binding.Task
	priorPlan := driverState(t, d).ReadinessProposal()
	confirmValidationWork(d, "")
	refreshValidationPlan(d, priorPlan)
	d.reopen()
	d.drive()
	_, carried := d.action("engine.qa.execution.v4")
	if carried.Binding.Task != original || !reflect.DeepEqual(carried.Interruption, input.Interruption) {
		t.Fatal("explicit CARRY lost original interruption evidence")
	}
	// A later confirmed revision explicitly replaces this QA duty.
	revisedPlan := driverState(t, d).ReadinessProposal()
	confirmValidationDocument(d, id, nil, validationDocument+"\n\n", false)
	refreshValidationPlan(d, revisedPlan)
	d.reopen()
	d.drive()
	if len(d.run.AdapterIntents) > 0 {
		materializeUnchangedCandidate(d, candidate)
	}
	d.drive()
	_, redone := d.action("engine.qa.execution.v4")
	if redone.Binding.Task == original || redone.Interruption != nil {
		t.Fatal("REDO inherited another task's interruption cause")
	}
}
