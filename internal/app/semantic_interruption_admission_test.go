package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestWorkerInterruptionDoesNotAskUserBeforeBusinessRetryExhaustion(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	manifest.Cases[0].Operations = nil
	d.reviewReadyWithManifest(manifest)
	compareQACase(t, d, "invalid", 2, "rejected invalid input")
	action, issued := d.action(definition.HandlerQAExecution)
	gate, sibling := d.action(definition.HandlerGate)
	if len(issued.CommandCases) != 1 || issued.CommandCases[0] != "normal" || len(issued.ExecutionFacts) != 1 || issued.ExecutionFacts[0].CaseID != "invalid" {
		t.Fatal("fixture must retain both the pending command and the completed native case")
	}
	binding := issued.Binding
	frozen := driverState(t, d).Validation.Sets[qa.ReviewBlackbox]
	const reason = "The approved steps and oracle did not arrive from workspace context."
	answer, err := json.Marshal(interruptionReport{InterruptionReason: reason})
	if err != nil {
		t.Fatal(err)
	}
	for count := 1; count <= attemptLimit; count++ {
		d.receipt(action)
		operation, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		context, err := d.f.dependencies.ExecutionContext(operation.Directory)
		if err != nil || context.Validation == nil || context.Validation.Binding != binding || !jsonValuesEqual(context.Validation.Manifest, issued.Manifest) {
			t.Fatal("issued context did not return the original approved material", err)
		}
		source := map[string]any{"identity": operation.Ref.ExecutionID, "answer": string(answer), "sourceResult": operation.SourceResult}
		provider := fixtureNativeRequest(t, operation)["provider"]
		verify := func(actualProvider, directory string, supplied map[string]any) (worker.ResultSource, error) {
			if actualProvider != provider || directory != operation.Directory || supplied["identity"] != operation.Ref.ExecutionID || supplied["answer"] != string(answer) || supplied["sourceResult"] != operation.SourceResult {
				return worker.ResultSource{}, fmt.Errorf("source differs from the original invocation")
			}
			return worker.ResultSource{Identity: operation.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer), SourceResult: operation.SourceResult}, nil
		}
		accepted, run, err := d.f.SubmitWorkerResult(d.eventID(), operation.Material, operation.Directory, source, verify)
		if err != nil || accepted.Status != "STAGED" {
			t.Fatal("worker's original report was not staged", accepted, err)
		}
		d.run = run
		d.reopen()
		d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
		d.reopen()
		d.drive()
		after := driverState(t, d)
		for _, ask := range d.run.PendingAsks {
			if ask.Control == workflow.ControlRecovery || ask.Validation != nil && ask.Validation.Target == binding.Task.String() {
				t.Fatal("worker's report was handed to the user", ask)
			}
		}
		rejected := after.RejectedResults[action]
		original, _, err := after.Execution(operation.Ref)
		if err != nil || original.BusinessFailures != count || rejected.Payload.Execution != operation.Ref || rejected.Payload.InterruptionReason != reason || rejected.Payload.PayloadDigest != definition.Digest(answer) {
			t.Fatal("unfinished submission did not consume one original business attempt", original.BusinessFailures, rejected.Status, err)
		}
		if !slices.ContainsFunc(after.RecoveryRecords, func(record workflow.RecoveryRecord) bool {
			return record.ActionID == action && record.Class == definition.FailureAgentRecoverable && record.InterruptionReason == reason
		}) {
			t.Fatal("recovery mislabeled the original semantic failure as external")
		}
		if !reflect.DeepEqual(after.Validation.Sets[qa.ReviewBlackbox], frozen) {
			t.Fatal("the original approved case set changed during recovery")
		}
		replayID := d.eventID()
		if replay, _, err := d.f.SubmitWorkerResult(replayID, operation.Material, operation.Directory, source, verify); err != nil || replay.Status != "DUPLICATE" {
			t.Fatal("replayed worker report did not resolve to its original acceptance", replay, err)
		}
		repeated := driverState(t, d)
		if !reflect.DeepEqual(after.RejectedResults, repeated.RejectedResults) || !reflect.DeepEqual(after.Attempts, repeated.Attempts) || !reflect.DeepEqual(after.RecoveryRecords, repeated.RecoveryRecords) {
			t.Fatal("replayed worker report rewrote business evidence or counted twice")
		}
		if replay, _, err := d.f.SubmitWorkerResult(replayID, operation.Material, operation.Directory, source, verify); err != nil || replay.Status != "DUPLICATE" || !reflect.DeepEqual(repeated, driverState(t, d)) {
			t.Fatal("exact replay changed the accepted state", replay, err)
		}
		d.reopen()
		if count == 1 {
			d.business(gate, workflow.ValidationResult{Binding: sibling.Binding, Status: "PASS"})
			if driverState(t, d).Results[gate].Outcome != workflow.OutcomePass {
				t.Fatal("the sibling obligation could not advance during QA recovery")
			}
		}
		if count == attemptLimit {
			if work := awaitStoppedWork(d); work.ActionID != action || work.Stopped.Reason == "" {
				t.Fatal("the exhausted business duty is not judged", work)
			}
			break
		}
		previous := action
		action, issued = d.action(definition.HandlerQAExecution)
		if action == previous || issued.Binding != binding || issued.Interruption == nil || issued.Interruption.InterruptionReason != reason {
			t.Fatal("automatic retry changed duties or lost its original feedback", issued.Interruption)
		}
	}
}

func TestWorkerComparisonCheckpointRetainsVerifiedComparisons(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	d.fixtureQAResults = map[string]workflow.CheckEvidence{"invalid": {ExitCode: 0, StdoutText: "invalid input accepted"}}
	d.reviewReady()
	action, issued := d.action(definition.HandlerQAExecution)
	d.receipt(action)
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	input, err := d.f.dependencies.ExecutionContext(operation.Directory)
	if err != nil || input.Validation == nil || len(input.Validation.ExecutionFacts) != 2 || input.Validation.ExecutionFacts[0].CaseID != "invalid" || input.Validation.ExecutionFacts[0].Operations[0].Evidence.ExitCode != 0 {
		t.Fatal("original worker context must carry two completed checks", err)
	}
	answer, err := json.Marshal(worker.ExecutionJudgments{InterruptionReason: "Comparison work stopped after one case", Execution: worker.Execution{Records: []worker.Observation{{Case: 2, Result: qa.ExecutedFail, Comparison: "The invalid input exited normally instead of being rejected."}}}})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, d.eventID(), answer, definition.Digest(answer), nil, nil)
	if err != nil || event.Result.Validation == nil || !event.Result.Validation.Checkpoint || len(event.Result.Validation.Execution.Records) != 1 {
		t.Fatal("semantic report lost its comparison checkpoint", err)
	}
	compared := event.Result.Validation.Execution.Records[0]
	event.Result.Execution = operation.Ref
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatal("the original live worker could not record comparison progress", accepted)
	}
	state := driverState(t, d)
	_, live, err := state.Execution(operation.Ref)
	if err != nil || live.Termination() != nil || !slices.ContainsFunc(state.RecoverableResults[action], func(result workflow.WorkerResult) bool {
		return result.Execution == operation.Ref && result.FailureClass == "" && result.Validation != nil && result.Validation.Checkpoint
	}) {
		t.Fatal("comparison progress did not preserve the original live native worker", err)
	}
	d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	d.reopen()
	action, next := d.action(definition.HandlerQAExecution)
	if action != operation.Material.ActionID || next.Binding != issued.Binding || !reflect.DeepEqual(next.Completed, []qa.ExecutionRecord{compared}) || len(next.PendingCases) != 1 || next.PendingCases[0] == compared.CaseID {
		t.Fatal("continuing the original command lost or repeated a verified comparison")
	}
	remaining := executionFor(next)
	remaining.Records = slices.DeleteFunc(remaining.Records, func(row qa.ExecutionRecord) bool { return row.CaseID == compared.CaseID })
	remaining.Binding.ActualCaseIDs = next.PendingCases
	d.business(action, nativeExecutionResult(next, workflow.ValidationResult{Binding: next.Binding, Status: "PASS", Execution: &remaining}))
	d.drive()
	target := d.run.Validation.Waves[0].Targets[issued.Binding.Task.String()]
	if target.Status != "FAIL" || len(target.Execution.Records) != 2 || len(d.run.Validation.Findings) != 1 {
		t.Fatal("settled comparison lost the preserved case failure", target.Status, len(target.Execution.Records), len(d.run.Validation.Findings))
	}
}

func TestSubmittedInterruptionAfterProgressRetainsSemanticSource(t *testing.T) {
	requireEndToEnd(t)
	for _, scenario := range []struct {
		name         string
		continuation bool
		repair       bool
		recovered    bool
	}{
		{name: "development"},
		{name: "development_continuation", continuation: true},
		{name: "development_recovered", recovered: true},
		{name: "repair", repair: true},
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
				action, input = d.action(definition.HandlerDevelopmentBatch)
			}
			d.receipt(action)
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil || operation.SourceResult != "" {
				t.Fatal("first execution has an unexpected predecessor", err)
			}
			progress := func() {
				t.Helper()
				event := d.businessEvent(action, workflow.ValidationResult{Binding: input.Binding, Status: "CONTINUE", Development: &workflow.DevelopmentEvidence{Summary: "Reviewed the original requirements", RemainingWork: "Implement the command"}})
				event.Result.SourceResult = driverState(t, d).Results[action].Digest
				d.submit(event)
			}
			if scenario.continuation {
				progress()
				prior := driverState(t, d).Results[action]
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				d.receipt(action)
				operation, err = fixtureExecution(t, d.f, action)
				if err != nil || operation.SourceResult != prior.Digest {
					t.Fatal("continuation lost its issued predecessor", err)
				}
			}
			progress()
			before := driverState(t, d)
			prior := before.Results[action]
			if prior.Execution != operation.Ref || prior.Digest == operation.SourceResult {
				t.Fatal("accepted progress did not change the semantic predecessor")
			}
			d.reopen()
			current, err := d.f.dependencies.ExecutionContext(operation.Directory)
			if err != nil || worker.SubmissionSource(current) != prior.Digest {
				t.Fatal("reopened semantic context lost its accepted progress", err)
			}
			answer := []byte(`{"interruptionReason":"The original compiler is unavailable after reviewing the requirements"}`)
			if _, err := worker.DecodeSubmission(current, answer, nil, nil); err != nil {
				t.Fatal(err)
			}
			source := map[string]any{"identity": operation.Ref.ExecutionID, "answer": string(answer), "sourceResult": prior.Digest}
			provider := fixtureNativeRequest(t, operation)["provider"]
			verify := func(actualProvider, directory string, supplied map[string]any) (worker.ResultSource, error) {
				if actualProvider != provider || directory != operation.Directory || supplied["identity"] != operation.Ref.ExecutionID || supplied["answer"] != string(answer) {
					return worker.ResultSource{}, fmt.Errorf("proof request differs from the original invocation and answer")
				}
				return worker.ResultSource{Identity: supplied["identity"].(string), Answer: []byte(supplied["answer"].(string)), Digest: definition.Digest(answer), SourceResult: supplied["sourceResult"].(string)}, nil
			}
			statePath := filepath.Join(d.f.stateDir, "state.json")
			for _, wrong := range []string{operation.SourceResult, "unrelated-predecessor"} {
				source["sourceResult"] = wrong
				saved := readWorkerFile(t, statePath)
				if _, _, err := d.f.SubmitWorkerResult(d.eventID(), operation.Material, operation.Directory, source, verify); err == nil || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
					t.Fatal("wrong semantic predecessor was admitted or changed state", err)
				}
			}
			source["sourceResult"] = prior.Digest
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			var submitted workflow.WorkerResult
			if scenario.recovered {
				encoded, err := json.Marshal(source)
				if err != nil {
					t.Fatal(err)
				}
				ended.Execution.SourceResult = filepath.Join(operation.Directory, "source.json")
				if err := os.WriteFile(ended.Execution.SourceResult, encoded, 0600); err != nil {
					t.Fatal(err)
				}
				d.f.dependencies.WorkerResultEvidence = verify
				result, err := d.f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, ended)
				if err != nil || len(result.Blocked) != 0 {
					t.Fatal("recovered original submission was not admitted", result.Blocked, err)
				}
				d.run = result.Run
				history := driverState(t, d).RecoverableResults[action]
				if len(history) != len(before.RecoverableResults[action])+1 {
					t.Fatal("recovery did not settle the original semantic submission")
				}
				submitted = history[len(history)-1]
			} else {
				accepted, run, err := d.f.SubmitWorkerResult(d.eventID(), operation.Material, operation.Directory, source, verify)
				if err != nil || accepted.Status != "STAGED" {
					t.Fatalf("valid submitted interruption was not staged: %+v %v", accepted, err)
				}
				d.run = run
				submitted = driverState(t, d).StagedResults[operation.Ref.ExecutionID]
				d.reopen()
				d.submit(ended)
			}
			if submitted.PayloadDigest != definition.Digest(answer) || submitted.SourceResult != prior.Digest || submitted.Execution != operation.Ref || submitted.InterruptionReason != "The original compiler is unavailable after reviewing the requirements" {
				t.Fatal("admission changed the original submitted evidence")
			}
			after := driverState(t, d)
			history := after.RecoverableResults[action]
			if len(history) != len(before.RecoverableResults[action])+1 || !reflect.DeepEqual(history[len(history)-1], submitted) || !reflect.DeepEqual(after.Results[action], prior) || len(after.StagedResults) != 0 {
				t.Fatal("settlement lost the original interruption or changed accepted progress")
			}
			originalAttempt, _, _ := before.Execution(operation.Ref)
			settledAttempt, _, _ := after.Execution(operation.Ref)
			if settledAttempt.ID != originalAttempt.ID || settledAttempt.BusinessFailures != originalAttempt.BusinessFailures {
				t.Fatal("semantic interruption consumed a business failure")
			}
			replayID := d.eventID()
			accepted, _, err := d.f.SubmitWorkerResult(replayID, operation.Material, operation.Directory, source, verify)
			if err != nil || accepted.Status != "DUPLICATE" {
				t.Fatal("submitted interruption with a new event ID lost its original result", accepted, err)
			}
			repeated := driverState(t, d)
			if !reflect.DeepEqual(repeated.Results, after.Results) || !reflect.DeepEqual(repeated.RecoverableResults, after.RecoverableResults) || !reflect.DeepEqual(repeated.Attempts, after.Attempts) || !reflect.DeepEqual(repeated.RecoveryRecords, after.RecoveryRecords) {
				t.Fatal("new event receipt changed already accepted business evidence")
			}
			for _, reopen := range []bool{false, true} {
				if reopen {
					d.reopen()
				}
				saved := readWorkerFile(t, statePath)
				accepted, _, err := d.f.SubmitWorkerResult(replayID, operation.Material, operation.Directory, source, verify)
				if err != nil || accepted.Status != "DUPLICATE" || !bytes.Equal(saved, readWorkerFile(t, statePath)) {
					t.Fatal("submitted interruption replay changed its receipt or state", accepted, err)
				}
			}
		})
	}
}
