package app

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// A development worker whose sandbox refuses a required operation reports it
// once; the user decides, in chat, how the duty continues.
func TestHostPermissionDenialAsksUserBeforeAnyRetry(t *testing.T) {
	for _, choice := range []string{"fresh", "abort"} {
		t.Run(choice, func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox", "quality")
			action, _ := d.action(definition.HandlerDevelopmentBatch)
			d.receipt(action)
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Fatal(err)
			}
			const reason = "go build ./... failed: spawnSync go EPERM"
			answer, err := json.Marshal(interruptionReport{InterruptionReason: reason, BlockingFact: workflow.BlockingHostPermissionDenied})
			if err != nil {
				t.Fatal(err)
			}
			source := map[string]any{"identity": operation.Ref.ExecutionID, "answer": string(answer)}
			verify := func(_, directory string, supplied map[string]any) (worker.ResultSource, error) {
				if directory != operation.Directory || supplied["identity"] != operation.Ref.ExecutionID || supplied["answer"] != string(answer) {
					return worker.ResultSource{}, fmt.Errorf("source differs from the original invocation")
				}
				return worker.ResultSource{Identity: operation.Ref.ExecutionID, Answer: answer, Digest: definition.Digest(answer)}, nil
			}
			accepted, run, err := d.f.SubmitWorkerResult(d.eventID(), operation.Material, operation.Directory, source, verify)
			if err != nil || accepted.Status != "STAGED" {
				t.Fatal("worker's original report was not staged", accepted, err)
			}
			d.run = run
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			d.drive()

			state := driverState(t, d)
			attempt, _, err := state.Execution(operation.Ref)
			if err != nil || attempt.Ended || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 {
				t.Fatal("the denied environment was retried or counted as a business failure", attempt.BusinessFailures, len(attempt.Executions), err)
			}
			if _, rejected := state.RejectedResults[action]; rejected {
				t.Fatal("the denial was handled as an invalid result")
			}
			recoveries := 0
			for _, ask := range d.run.PendingAsks {
				if ask.Control == workflow.ControlRecovery {
					recoveries++
				}
			}
			if recoveries != 1 {
				t.Fatal("the denial did not produce exactly one recovery decision", d.run.PendingAsks)
			}
			var record workflow.RecoveryRecord
			for _, candidate := range state.RecoveryRecords {
				if candidate.ActionID == action && candidate.Action == workflow.RecoveryAsk {
					record = candidate
				}
			}
			if record.Class != definition.FailureUserActionRequired || record.BlockingFact != workflow.BlockingHostPermissionDenied || record.InterruptionReason != reason {
				t.Fatalf("recovery lost the worker's structured cause: %+v", record)
			}

			decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: choice})
			if err != nil {
				t.Fatal(err)
			}
			decided, run, err := d.f.SubmitConversationControl(host.Call{}, decision)
			if err != nil || decided.Confirmation != "conversation" {
				t.Fatal("the recovery decision was not accepted from chat", decided, err)
			}
			d.run = run
			if choice == "abort" {
				if _, aborted := driverState(t, d).AbortDecision(); !aborted {
					t.Fatal("chat abort did not end the run")
				}
				return
			}
			d.drive()
			fresh, err := fixtureExecution(t, d.f, action)
			if err != nil || fresh.Ref == operation.Ref || fresh.Ref.AttemptID != operation.Ref.AttemptID || fresh.Kind != workflow.ExecutionStart {
				t.Fatalf("a fresh execution was not issued for the same duty: %+v %v", fresh.Ref, err)
			}
			replaced, _, err := driverState(t, d).Execution(fresh.Ref)
			if err != nil || len(replaced.Executions) != 2 || replaced.BusinessFailures != 0 {
				t.Fatal("the fresh execution was not the duty's single replacement", len(replaced.Executions), err)
			}
		})
	}
}
