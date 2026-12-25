package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestNativeFailureAdmissionPreservesExecutionProgress(t *testing.T) {
	requireEndToEnd(t)
	for _, scenario := range []struct {
		name         string
		continuation bool
		reopen       bool
		pendingCost  bool
		repair       bool
	}{
		{name: "first_observed"},
		{name: "first_cost_pending_reopened", reopen: true, pendingCost: true},
		{name: "continuation_cost_pending", continuation: true, pendingCost: true},
		{name: "continuation_observed_reopened", continuation: true, reopen: true},
		{name: "repair_observed", repair: true},
		{name: "repair_cost_pending_reopened", repair: true, reopen: true, pendingCost: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			var d *validationDriver
			var input workflow.ValidationInput
			var action string
			if scenario.repair {
				d, input, action = nativeRepairReady(t, "P1")
			} else {
				d = nativeMasterDriver(t)
				passPreDevelopmentReviews(t, d, commandPlan())
				d.confirmRoute(routeDecisionForGates([]string{"quality"}))
				d.drive()
				action, input = d.action("engine.development.batch.v6")
			}
			d.receipt(action)
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil || operation.SourceResult != "" {
				t.Fatal("first execution must have no issued predecessor", err)
			}
			firstExecution := operation
			progress := func(summary string) {
				t.Helper()
				event := d.businessEvent(action, workflow.ValidationResult{Binding: input.Binding, Status: "CONTINUE", Development: &workflow.DevelopmentEvidence{Summary: summary, RemainingWork: "Complete the original implementation"}})
				event.Result.SourceResult = driverState(t, d).Results[action].Digest
				d.submit(event)
			}
			if scenario.continuation {
				progress("Read the original contract")
				prior := driverState(t, d).Results[action]
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				d.receipt(action)
				next, err := fixtureExecution(t, d.f, action)
				if err != nil || next.Ref.AttemptID != operation.Ref.AttemptID || next.Ref.ExecutionID == operation.Ref.ExecutionID || next.Material != operation.Material || next.SourceResult != prior.Digest {
					t.Fatal("next execution did not freeze the accepted predecessor under the original obligation", err)
				}
				operation = next
			}
			original, err := d.f.dependencies.ExecutionContext(operation.Directory)
			if err != nil || worker.SubmissionSource(original) != operation.SourceResult {
				t.Fatal("original request differs from its issued predecessor", err)
			}
			progress("Report progress from this native execution")
			before := driverState(t, d)
			prior := before.Results[action]
			if prior.Execution != operation.Ref || prior.Digest == operation.SourceResult {
				t.Fatal("progress did not remain separate from the issued predecessor")
			}
			if scenario.reopen {
				d.reopen()
			}
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID()))
			ended.Execution.Reason = "native invocation failed after reporting progress"
			verify := func(current workflow.ExecutionOperation, fact workflow.ExecutionObservation, _ host.Call) (workflow.ExecutionObservation, error) {
				if current.Ref != operation.Ref || current.RequestDigest != operation.RequestDigest || current.Material != operation.Material || current.SourceResult != operation.SourceResult || !reflect.DeepEqual(fact, *ended.Execution) {
					return workflow.ExecutionObservation{}, fmt.Errorf("observation differs from the original execution and terminal fact")
				}
				return fact, nil
			}
			d.f.dependencies.VerifyExecutionObservation = verify
			statePath := filepath.Join(d.f.stateDir, "state.json")
			saved := readWorkerFile(t, statePath)
			wrong := *ended.Execution
			wrong.RequestDigest = "another-native-request"
			if _, err := observeExecution(d.f, context.Background(), Session{ObserveOnly: true}, operation.Ref, wrong, host.Call{}); err == nil || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
				t.Fatal("unrelated terminal evidence changed persisted state", err)
			}
			var staged workflow.WorkerResult
			if scenario.pendingCost {
				source := workflow.CostSourceRef{Execution: operation.Ref, RunID: d.f.runID, ActionID: action, Provider: operation.Provider, Correlation: operation.Ref.ExecutionID}
				observation := runstate.Observation{Costs: map[workflow.CostSourceRef]workflow.ResolvedCostSource{source: {State: workflow.CostSourcePending}}}
				if _, err := d.f.engine.Submit(ended, observation); err != nil {
					t.Fatal(err)
				}
				state := driverState(t, d)
				staged = state.StagedResults[operation.Ref.ExecutionID]
				_, execution, err := state.Execution(operation.Ref)
				if err != nil || staged.PayloadDigest != nativeTerminationDigest(t, ended.Execution) || staged.SourceResult != operation.SourceResult || !reflect.DeepEqual(execution.Termination(), ended.Execution) || len(state.RecoverableResults[action]) != len(before.RecoverableResults[action]) {
					t.Fatal("pending cost did not retain the generated original failure and termination", err)
				}
				d.reopen()
				observation.Costs[source] = workflow.ResolvedCostSource{State: workflow.CostSourceUnavailable, Reason: "original execution has no usage record"}
				if _, _, err := d.f.engine.Drive(observation); err != nil {
					t.Fatal(err)
				}
				d.run, err = d.f.Show()
				if err != nil {
					t.Fatal(err)
				}
			} else {
				reply, err := observeExecution(d.f, context.Background(), Session{ObserveOnly: true}, operation.Ref, *ended.Execution, host.Call{})
				if err != nil || reply.Acceptance == nil || reply.Acceptance.Status != "ACCEPTED" {
					t.Fatalf("original termination was not accepted: %+v %v", reply.Acceptance, err)
				}
				d.run = reply.Run
			}
			after := driverState(t, d)
			history := after.RecoverableResults[action]
			if !reflect.DeepEqual(after.Results[action], prior) || len(history) != len(before.RecoverableResults[action])+1 || len(after.StagedResults) != 0 {
				t.Fatal("native failure lost accepted progress or failed to settle staged evidence")
			}
			for i, previous := range before.RecoverableResults[action] {
				if !reflect.DeepEqual(history[i], previous) {
					t.Fatal("native failure changed previously accepted evidence")
				}
			}
			recorded := history[len(history)-1]
			_, execution, err := after.Execution(operation.Ref)
			beforeAttempt, _, _ := before.Execution(operation.Ref)
			afterAttempt, _, _ := after.Execution(operation.Ref)
			if err != nil || recorded.Execution != operation.Ref || recorded.SourceResult != operation.SourceResult || recorded.PayloadDigest != nativeTerminationDigest(t, ended.Execution) || recorded.FailureClass != definition.FailureUserActionRequired || recorded.InterruptionReason != ended.Execution.Reason || !reflect.DeepEqual(execution.Termination(), ended.Execution) || execution.SourceResult != operation.SourceResult || afterAttempt.BusinessFailures != beforeAttempt.BusinessFailures || afterAttempt.ID != beforeAttempt.ID {
				t.Fatal("failure changed the original issuance, native fact or business attempt")
			}
			if scenario.pendingCost && !reflect.DeepEqual(recorded, staged) {
				t.Fatal("pairing changed the original staged failure")
			}
			replay := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &recorded.WorkerResultPayload}
			if accepted := d.submit(replay); accepted.Status != "DUPLICATE" {
				t.Fatal("native failure with a new event ID did not retain its original result", accepted)
			}
			repeated := driverState(t, d)
			if !reflect.DeepEqual(repeated.Results, after.Results) || !reflect.DeepEqual(repeated.RecoverableResults, after.RecoverableResults) || !reflect.DeepEqual(repeated.Attempts, after.Attempts) || !reflect.DeepEqual(repeated.RecoveryRecords, after.RecoveryRecords) {
				t.Fatal("new event receipt changed already accepted business evidence")
			}
			for _, reopen := range []bool{false, true} {
				if reopen {
					d.reopen()
				}
				saved = readWorkerFile(t, statePath)
				d.submit(ended)
				if accepted := d.submit(replay); accepted.Status != "DUPLICATE" || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
					t.Fatal("native observation or result replay changed its original evidence", accepted)
				}
				for _, wrongSource := range []string{prior.Digest, "unrelated-predecessor"} {
					wrong := recorded.WorkerResultPayload
					wrong.SourceResult = wrongSource
					if _, _, err := d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &wrong}); err == nil || !strings.Contains(err.Error(), "RECEIPT_CONFLICT") || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
						t.Fatal("generated failure admitted a different predecessor or wrote state", err)
					}
				}
				wrong := recorded.WorkerResultPayload
				wrong.InterruptionReason = "different failure evidence"
				if _, _, err := d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &wrong}); err == nil || !strings.Contains(err.Error(), "RECEIPT_CONFLICT") || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
					t.Fatal("generated failure replay admitted different bytes or wrote state", err)
				}
			}
			if scenario.continuation {
				stale := recorded.WorkerResultPayload
				stale.Execution, stale.SourceResult = firstExecution.Ref, firstExecution.SourceResult
				before := driverState(t, d)
				accepted, _, err := d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &stale})
				if err != nil || accepted.Status != "OBSOLETE_EXECUTION" {
					t.Fatalf("late evidence regained current execution qualification: %+v %v", accepted, err)
				}
				after := driverState(t, d)
				if !reflect.DeepEqual(after.Results, before.Results) || !reflect.DeepEqual(after.RecoverableResults, before.RecoverableResults) || !reflect.DeepEqual(after.Attempts, before.Attempts) {
					t.Fatal("late evidence changed the current execution or accepted evidence")
				}
			}
		})
	}
}

func nativeTerminationDigest(t *testing.T, fact *workflow.ExecutionObservation) string {
	t.Helper()
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(fact); err != nil {
		t.Fatal(err)
	}
	return definition.Digest(encoded.Bytes())
}

func TestNativeFailureAfterCheckpointRetainsIssuedSource(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	d.reviewReady()
	action, input := d.action("engine.qa.execution.v4")
	d.receipt(action)
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil || operation.SourceResult != "" {
		t.Fatal("first QA execution must have no issued checkpoint", err)
	}
	part := executionFor(input)
	part.Records = append([]qa.ExecutionRecord(nil), part.Records[:1]...)
	part.Binding.ActualCaseIDs = []string{part.Records[0].CaseID}
	tool, environment := workflow.ExecutionIdentities(input.ExecutionFacts)
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: action, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "completed original case", Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &part, Tool: tool, Environment: environment, Checkpoint: true}}})
	before := driverState(t, d)
	checkpoint := before.RecoverableResults[action]
	if len(checkpoint) != 1 || checkpoint[0].SourceResult != "" {
		t.Fatal("checkpoint did not retain the original empty predecessor")
	}
	d.reopen()
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID()))
	ended.Execution.Reason = "native execution failed after finishing one case"
	d.submit(ended)
	after := driverState(t, d)
	history := after.RecoverableResults[action]
	if len(history) != 2 || !reflect.DeepEqual(history[0], checkpoint[0]) || history[1].SourceResult != operation.SourceResult || history[1].Execution != operation.Ref || history[1].InterruptionReason != ended.Execution.Reason || !reflect.DeepEqual(after.Validation, before.Validation) {
		t.Fatal("native failure changed checkpoint progress or fabricated its predecessor")
	}
	beforeAttempt, _, _ := before.Execution(operation.Ref)
	afterAttempt, _, _ := after.Execution(operation.Ref)
	if beforeAttempt.ID != afterAttempt.ID || beforeAttempt.BusinessFailures != afterAttempt.BusinessFailures {
		t.Fatal("native failure consumed the checkpoint's original business attempt")
	}
	statePath := filepath.Join(d.f.stateDir, "state.json")
	saved := readWorkerFile(t, statePath)
	d.submit(ended)
	if !bytes.Equal(saved, readWorkerFile(t, statePath)) {
		t.Fatal("checkpoint failure observation did not replay without writes")
	}
}
