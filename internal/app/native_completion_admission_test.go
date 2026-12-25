package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestNativeCompletionWithoutSubmissionRetainsRetryWithPendingCost(t *testing.T) {
	requireEndToEnd(t)
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, operation)
	executionAdvance(t, f, session, executionEvent(t, started))
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed-without-submission"
	ended.Reason = "native invocation exited without structured output"
	source := workflow.CostSourceRef{Execution: operation.Ref, RunID: f.runID, ActionID: operation.Material.ActionID, Provider: operation.Provider, Correlation: operation.Ref.ExecutionID}
	input := runstate.Observation{Costs: map[workflow.CostSourceRef]workflow.ResolvedCostSource{source: {State: workflow.CostSourcePending}}}
	if _, err := f.engine.Submit(executionEvent(t, ended), input); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	rejected := snapshot.State.RejectedResults[source.ActionID]
	attempt, _, err := snapshot.State.Execution(operation.Ref)
	if err != nil || len(snapshot.State.StagedResults) != 0 || rejected.Status != "REJECTED_INCOMPLETE_RESULT" || !attempt.Ended || attempt.BusinessFailures != 1 {
		t.Fatal("pending cost postponed the missing-submission failure or occupied the submission slot", err)
	}
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	input.Costs[source] = workflow.ResolvedCostSource{State: workflow.CostSourceReady, Usage: workflow.TokenUsage{InputCacheMissTokens: 17, OutputTokens: 5}}
	if _, _, err := f.engine.Drive(input); err != nil {
		t.Fatal(err)
	}
	snapshot, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, _, err = snapshot.State.Execution(operation.Ref)
	usage := snapshot.State.Cost.Dispatches[operation.Ref.ExecutionID]
	if err != nil || len(snapshot.State.StagedResults) != 0 || !reflect.DeepEqual(snapshot.State.RejectedResults[source.ActionID], rejected) || !attempt.Ended || attempt.BusinessFailures != 1 || usage.Source != workflow.CostTranscript || usage.InputCacheMissTokens != 17 || usage.OutputTokens != 5 {
		t.Fatal("resolved cost changed the original missing submission or counted its failure again", err)
	}
}

func TestSubmittedInvalidResultRetainsCostWait(t *testing.T) {
	requireEndToEnd(t)
	f, session := executionApplication(t, host.Codex)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, operation)
	executionAdvance(t, f, session, executionEvent(t, started))
	result := workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: operation.Material.ActionID, Provider: operation.Provider, Outcome: workflow.OutcomePass, PayloadDigest: "original-submitted-output", InvalidReason: "submitted evidence lacks a required field"}
	source := workflow.CostSourceRef{Execution: operation.Ref, RunID: f.runID, ActionID: result.ActionID, Provider: operation.Provider, Correlation: operation.Ref.ExecutionID}
	input := runstate.Observation{Costs: map[workflow.CostSourceRef]workflow.ResolvedCostSource{source: {State: workflow.CostSourcePending}}}
	accepted, err := f.engine.Submit(workflow.Event{ID: "submitted-invalid-result", Kind: workflow.KindWorkerResult, Result: &result}, input)
	if err != nil || accepted.Status != "STAGED" {
		t.Fatal("early submitted evidence was not retained", accepted, err)
	}
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed-with-submission"
	if _, err := f.engine.Submit(executionEvent(t, ended), input); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	staged := snapshot.State.StagedResults[operation.Ref.ExecutionID]
	attempt, _, err := snapshot.State.Execution(operation.Ref)
	if err != nil || !reflect.DeepEqual(staged.WorkerResultPayload, result) || len(snapshot.State.RejectedResults) != 0 || attempt.Ended || attempt.BusinessFailures != 0 {
		t.Fatal("completion replaced early evidence or bypassed its pending cost", err)
	}
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	input.Costs[source] = workflow.ResolvedCostSource{State: workflow.CostSourceUnavailable, Reason: "original execution has no usage record"}
	if _, _, err := f.engine.Drive(input); err != nil {
		t.Fatal(err)
	}
	snapshot, err = f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	rejected := snapshot.State.RejectedResults[result.ActionID]
	attempt, _, err = snapshot.State.Execution(operation.Ref)
	if err != nil || len(snapshot.State.StagedResults) != 0 || rejected.Status != "REJECTED_INVALID_RESULT" || !reflect.DeepEqual(rejected.Payload, staged) || !attempt.Ended || attempt.BusinessFailures != 1 {
		t.Fatal("original submission was classified as missing or settled more than once", err)
	}
}

func TestNativeCompletionWithoutSubmissionPreservesIssuedEvidence(t *testing.T) {
	requireEndToEnd(t)
	for _, scenario := range []struct {
		name         string
		repair       bool
		continuation bool
		reopen       bool
	}{
		{name: "development_first"},
		{name: "development_continued_reopened", continuation: true, reopen: true},
		{name: "repair_first_reopened", repair: true, reopen: true},
		{name: "repair_continued", repair: true, continuation: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			var d *validationDriver
			var action string
			var input workflow.ValidationInput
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
			var previousEnding workflow.Event
			if scenario.continuation {
				d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "CONTINUE", Development: &workflow.DevelopmentEvidence{Summary: "Read the original implementation contract", RemainingWork: "Complete the original implementation"}})
				prior := driverState(t, d).Results[action]
				previousEnding = fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
				d.submit(previousEnding)
				if len(driverState(t, d).RejectedResults) != 0 {
					t.Fatal("completed execution with accepted progress was treated as missing its submission")
				}
				d.receipt(action)
				next, err := fixtureExecution(t, d.f, action)
				if err != nil || next.Ref.AttemptID != operation.Ref.AttemptID || next.Ref.ExecutionID == operation.Ref.ExecutionID || next.SourceResult != prior.Digest || next.Material != operation.Material {
					t.Fatal("continuation did not freeze the accepted predecessor under the original obligation", err)
				}
				operation = next
			}
			original, err := d.f.dependencies.ExecutionContext(operation.Directory)
			if err != nil || worker.SubmissionSource(original) != operation.SourceResult {
				t.Fatal("original request differs from its issued predecessor", err)
			}
			request := readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))
			material := readWorkerFile(t, operation.Material.Path)
			statePath := filepath.Join(d.f.stateDir, "state.json")
			answer := []byte(`{"interruptionReason":"native invocation exited without structured output"}`)
			source := map[string]any{"sourceResult": "different-issued-predecessor"}
			provider := fixtureNativeRequest(t, operation)["provider"]
			verifySource := func(actualProvider, directory string, supplied map[string]any) (worker.ResultSource, error) {
				if actualProvider != provider || directory != operation.Directory || !reflect.DeepEqual(source, supplied) {
					return worker.ResultSource{}, fmt.Errorf("submission differs from its original native request")
				}
				return worker.ResultSource{Identity: operation.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer), SourceResult: supplied["sourceResult"].(string)}, nil
			}
			saved := readWorkerFile(t, statePath)
			if _, _, err := d.f.SubmitWorkerResult(d.eventID(), operation.Material, operation.Directory, source, verifySource); err == nil || !strings.Contains(err.Error(), "native submission does not follow the current accepted result") || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
				t.Fatal("submission with an unrelated predecessor changed authoritative state", err)
			}
			before := driverState(t, d)
			beforeAttempt, _, err := before.Execution(operation.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if scenario.reopen {
				d.reopen()
			}
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			ended.Execution.Reason = "native invocation exited without structured output"
			verify := func(current workflow.ExecutionOperation, fact workflow.ExecutionObservation, _ host.Call) (workflow.ExecutionObservation, error) {
				if current.Ref != operation.Ref || current.RequestDigest != operation.RequestDigest || current.Material != operation.Material || current.SourceResult != operation.SourceResult || !reflect.DeepEqual(fact, *ended.Execution) {
					return workflow.ExecutionObservation{}, fmt.Errorf("observation differs from its original request and native terminal fact")
				}
				return fact, nil
			}
			d.f.dependencies.VerifyExecutionObservation = verify
			observe := func() AdvanceResult {
				t.Helper()
				result, err := observeExecution(d.f, context.Background(), Session{ObserveOnly: true}, operation.Ref, *ended.Execution, host.Call{})
				if err != nil || result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" {
					t.Fatalf("original completion was not accepted: %+v %v", result.Acceptance, err)
				}
				d.run = result.Run
				return result
			}
			accepted := observe().Acceptance
			after := driverState(t, d)
			rejected := after.RejectedResults[action]
			afterAttempt, execution, err := after.Execution(operation.Ref)
			if err != nil || rejected.Status != "REJECTED_INCOMPLETE_RESULT" || rejected.Payload.Execution != operation.Ref || rejected.Payload.SourceResult != operation.SourceResult || rejected.Payload.FailureClass != definition.FailureAgentRecoverable || rejected.Payload.InterruptionReason != ended.Execution.Reason || !strings.Contains(rejected.Reason, ended.Execution.Reason) || rejected.Payload.Validation != nil || rejected.Payload.Review != nil {
				t.Fatalf("missing submission did not retain its classification and original evidence: %+v %v", rejected, err)
			}
			var terminalBytes bytes.Buffer
			encoder := json.NewEncoder(&terminalBytes)
			encoder.SetEscapeHTML(false)
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(ended.Execution); err != nil {
				t.Fatal(err)
			}
			digest := fmt.Sprintf("sha256:%x", sha256.Sum256(terminalBytes.Bytes()))
			if rejected.Payload.PayloadDigest != digest || !reflect.DeepEqual(execution.Termination(), ended.Execution) || execution.SourceResult != operation.SourceResult || afterAttempt.BusinessFailures != beforeAttempt.BusinessFailures+1 || !afterAttempt.Ended || !reflect.DeepEqual(after.Results, before.Results) || !reflect.DeepEqual(after.RecoverableResults, before.RecoverableResults) {
				t.Fatal("missing submission changed the original termination, result, or business failure count")
			}
			public, err := d.f.Show()
			if err != nil || !reflect.DeepEqual(public.RejectedResults[action], rejected) {
				t.Fatal("public rejection differs from the original admitted evidence", err)
			}
			if !bytes.Equal(request, readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))) || !bytes.Equal(material, readWorkerFile(t, operation.Material.Path)) {
				t.Fatal("failure admission rewrote original signed material or native request")
			}
			for _, reopen := range []bool{false, true} {
				if reopen {
					d.reopen()
					d.f.dependencies.VerifyExecutionObservation = verify
				}
				saved = readWorkerFile(t, statePath)
				if repeated := observe(); !reflect.DeepEqual(repeated.Acceptance, accepted) || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
					t.Fatal("original completion replay changed its acceptance or persisted state")
				}
				if scenario.continuation {
					d.submit(previousEnding)
					if !bytes.Equal(saved, readWorkerFile(t, statePath)) {
						t.Fatal("prior execution replay changed current evidence or consumed another failure")
					}
				}
				wrong := *ended.Execution
				wrong.RequestDigest = "different-original-request"
				if _, err := observeExecution(d.f, context.Background(), Session{ObserveOnly: true}, operation.Ref, wrong, host.Call{}); err == nil || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
					t.Fatal("mismatched native completion changed authoritative state", err)
				}
			}
		})
	}
}
