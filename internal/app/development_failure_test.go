package app

import (
	"bytes"
	"context"
	"encoding/json"
	proofcodec "formal-gates/internal/harness/proof"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestObservedWorkerDeathPreservesContinuedObligation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, role := range []string{"development", "repair"} {
		t.Run(role, func(t *testing.T) {
			var d *validationDriver
			var action string
			var input workflow.ValidationInput
			selectRunner := func() {
				t.Helper()
				home, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				state := driverState(t, d)
				if _, err := settings.EditConfiguration(d.f.root, home, "project", state.ConfigurationName(), nil, func(configuration *settings.Configuration) error {
					if configuration.Execution == nil {
						configuration.Execution = map[string]settings.ExecutionChoice{}
					}
					configuration.Execution[role] = settings.ExecutionChoice{Provider: "zcode"}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				d.provider = "zcode"
				d.drive()
			}
			// A full-access DSH controller takes over the zcode runner's commands.
			root := t.TempDir()
			testkit.ConfigureNativePaths(t, root, host.DeepSeek, host.ZCode)
			owner, caller := dshCommandAuthority(t, false)
			master := nativeMasterOn(t, root, snapshotRepoCommits(t, root)[0], owner, nil)
			master.session = Session{Provider: owner.Provider, Parent: owner.Session, Caller: caller, NativeStart: func() bool { return true }, ReceiveOperations: func() bool { return true }}
			master.f.dependencies.NativeExecutionBinding = harness.NativeBinding
			master.f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) { return os.UserHomeDir() }
			if role == "repair" {
				d, input, action = nativeRepairReadyFrom(t, master, "P1")
				selectRunner()
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main(){ missing syntax\n"), 0600); err != nil {
					t.Fatal(err)
				}
				d.business(action, gateRepairResult(input))
			} else {
				d = master
				plan := commandPlan()
				check := commandfixture.Shell("grep -q '^// ready$' app.go", "if (-not ([IO.File]::ReadAllLines('app.go') -ccontains '// ready')) { exit 1 }")
				plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{
					{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: check},
					{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: check},
				}
				passPreDevelopmentReviews(t, d, plan)

				d.confirmRoute(routeDecisionForGates([]string{"quality"}))
				d.drive()
				action, input = d.action("engine.development.batch.v6")
				selectRunner()
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n// unfinished\n"), 0600); err != nil {
					t.Fatal(err)
				}
				d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			}
			d.drive()
			before := driverState(t, d)
			prior := before.Results[action]
			ref := d.run.WorkerMaterials[action]
			materialBytes := readWorkerFile(t, ref.Path)
			operation, err := fixtureExecution(t, d.f, action, d.session)
			if err != nil || operation.Material != ref || operation.Parent != "" || operation.Provider != "zcode" {
				t.Fatal("continued runner lost its frozen material or native transport", operation, err)
			}
			current, err := d.f.dependencies.ExecutionContext(operation.Directory)
			if err != nil {
				t.Fatal(err)
			}
			var predecessor *workflow.WorkerResult
			var checks []workflow.CheckEvidence
			if role == "repair" {
				predecessor = current.Validation.Repair.Result
				for _, check := range current.CheckResults {
					if check.Evidence.SourceActionID == action {
						checks = append(checks, check.Evidence)
					}
				}
			} else {
				predecessor = current.Validation.Development.Result
				developmentChecks := current.Validation.Development.Checks
				if len(developmentChecks) != 2 || developmentChecks[0] == nil || developmentChecks[1] != nil {
					t.Fatal("failed build must have a receipt and leave the following test check unexecuted")
				}
				checks = append(checks, *developmentChecks[0])
			}
			if prior.Outcome != workflow.OutcomePass || prior.Validation.Status != "PASS" || predecessor == nil || predecessor.Digest != prior.Digest || len(checks) != 1 || checks[0].ExitCode == 0 {
				t.Fatal("fixture lacks a PASS predecessor and its actual failed approved check")
			}
			directory := operation.Directory
			var supervised map[string]any
			decoder := json.NewDecoder(bytes.NewReader(readWorkerFile(t, filepath.Join(directory, "request.json"))))
			decoder.UseNumber()
			if err := decoder.Decode(&supervised); err != nil {
				t.Fatal(err)
			}
			requestBytes := readWorkerFile(t, filepath.Join(directory, "native-request.json"))
			write := func(name string, value any) []byte {
				t.Helper()
				body, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directory, name), body, 0600); err != nil {
					t.Fatal(err)
				}
				return body
			}
			access, err := d.f.dependencies.AdmitWorkspaceExecution(directory, supervised)
			if err != nil {
				t.Fatal(err)
			}
			release := access.Release
			process := exec.Command(os.Args[0], "-test.run=^TestClaimedWorkerProcess$")
			harness.DetachSupervisor(process)
			process.Env = append(os.Environ(), "FORMAL_GATES_CLAIMED_PROCESS=1")
			started := time.Now()
			if err := process.Start(); err != nil {
				release()
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = process.Process.Kill()
				_ = process.Wait()
			})
			write("owner", nil)
			digest, err := proofcodec.CanonicalDigest(supervised)
			if err != nil {
				release()
				t.Fatal(err)
			}
			processBody, err := testkit.WriteProcessEvidence(directory, process.Process.Pid, process.Process.Pid, started, digest)
			if err != nil {
				release()
				t.Fatal(err)
			}
			write("native-process.json", map[string]any{"pid": process.Process.Pid, "pgid": process.Process.Pid})
			release()
			if !harness.NativeJobAlive(directory) {
				t.Fatal("fixture owner does not match its live process")
			}
			operation.Kind = workflow.ExecutionObserve
			observe := func() workflow.ExecutionObservation {
				t.Helper()
				d.f.dependencies.VerifyExecutionObservation = func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
					return harness.VerifyExecutionObservation(operation, fact, caller, harness.ExecutionServices{})
				}
				fact, err := harness.PerformExecution(context.Background(), operation, harness.ExecutionServices{})
				if err != nil {
					t.Fatal(err)
				}
				result, err := d.f.ObserveExecution(context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{})
				if err != nil {
					t.Fatal(err)
				}
				d.run = result.Run
				return fact
			}
			if fact := observe(); fact.Kind != workflow.ExecutionRunning {
				t.Fatal("live original runner was not registered", fact)
			}
			if err := process.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = process.Wait()
			if harness.NativeJobAlive(directory) {
				t.Fatal("fixture process is still alive")
			}
			if _, err := os.Stat(filepath.Join(directory, "exit.json")); !os.IsNotExist(err) {
				t.Fatal("fixture must die without an exit receipt", err)
			}
			d.reopen()
			ended := observe()
			if ended.Kind != workflow.ExecutionEnded || ended.Cause != workflow.ExecutionInterrupted || ended.Source != filepath.Join(directory, "process.json") || ended.Reason == "" {
				t.Fatal("original stopped process was not admitted as an interruption", ended)
			}
			after := driverState(t, d)
			attempt, stopped, err := after.Execution(operation.Ref)
			original, _ := before.AttemptForAction(action)
			if err != nil || stopped.Termination() == nil || !reflect.DeepEqual(*stopped.Termination(), ended) || attempt.ID != original.ID || attempt.BusinessFailures != original.BusinessFailures || after.Guard.UsedRetries != before.Guard.UsedRetries || !reflect.DeepEqual(after.Results[action], prior) || !reflect.DeepEqual(after.RecoverableResults[action], before.RecoverableResults[action]) || !reflect.DeepEqual(after.PendingAsks, before.PendingAsks) {
				t.Fatal("interruption changed the business obligation, predecessor or recovery budget", err)
			}
			replacement, err := fixtureExecution(t, d.f, action, d.session)
			if err != nil || replacement.Ref.ExecutionID == operation.Ref.ExecutionID || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Ref.Task != operation.Ref.Task || replacement.Ref.Generation != operation.Ref.Generation || replacement.Material != ref || replacement.SourceResult != prior.Digest {
				t.Fatal("stopped writer did not continue the same obligation from its original result", replacement, err)
			}
			if !bytes.Equal(materialBytes, readWorkerFile(t, ref.Path)) || !bytes.Equal(requestBytes, readWorkerFile(t, filepath.Join(directory, "native-request.json"))) || !bytes.Equal(processBody, readWorkerFile(t, filepath.Join(directory, "process.json"))) {
				t.Fatal("replacement rewrote original material, request or process evidence")
			}
			d.drive()
			statePath := filepath.Join(d.f.stateDir, "state.json")
			settled := readWorkerFile(t, statePath)
			for range 2 {
				d.reopen()
				if repeated := observe(); !reflect.DeepEqual(repeated, ended) {
					t.Fatal("rereading the original death changed its native fact", repeated)
				}
				d.drive()
				if !bytes.Equal(settled, readWorkerFile(t, statePath)) {
					t.Fatal("repeated reopened observation changed recovery or reran approved checks")
				}
			}
		})
	}
}

func TestDevelopmentNativeFailureRetainsFrozenPredecessor(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, status := range []string{"CONTINUE", "PASS"} {
		t.Run(status, func(t *testing.T) {
			d := nativeMasterDriver(t)
			plan := commandPlan()
			check := commandfixture.Shell("grep -q '^// ready$' app.go", "if (-not ([IO.File]::ReadAllLines('app.go') -ccontains '// ready')) { exit 1 }")
			plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{
				{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: check},
				{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: check},
			}
			passPreDevelopmentReviews(t, d, plan)

			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			action, input := d.action("engine.development.batch.v6")
			progress := &workflow.DevelopmentEvidence{Summary: "Read the declared command contract", RemainingWork: "Deliver its required behavior"}
			if status == "PASS" {
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n// unfinished\n"), 0600); err != nil {
					t.Fatal(err)
				}
				progress = batchEvidence(input)
			}
			d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: status, Development: progress})
			if status == "CONTINUE" {
				original, err := fixtureExecution(t, d.f, action, d.session)
				if err != nil {
					t.Fatal(err)
				}
				d.submit(fixtureExecutionFact(t, d.f, original, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			}
			d.drive()
			d.receipt(action)
			operation, err := fixtureExecution(t, d.f, action, d.session)
			if err != nil {
				t.Fatal(err)
			}
			before := driverState(t, d)
			prior := before.Results[action]
			current, err := d.f.dependencies.ExecutionContext(operation.Directory)
			if err != nil || operation.SourceResult != prior.Digest || current.Validation.Development.Result == nil || current.Validation.Development.Result.Digest != prior.Digest {
				t.Fatal("continuation lost its frozen predecessor", err)
			}
			t.Logf("issued execution=%s predecessor=%q accepted predecessor=%q", operation.Ref.ExecutionID, operation.SourceResult, prior.Digest)
			checks := current.Validation.Development.Checks
			if status == "PASS" && (len(checks) != 2 || checks[0] == nil || checks[0].ExitCode != 1 || checks[1] != nil) {
				t.Fatal("candidate continuation lacks a real failed approved check")
			}
			if worker.SubmissionSource(current) != prior.Digest {
				t.Fatal("native request lost the originally issued predecessor")
			}
			for _, wrong := range []string{"", "another-predecessor"} {
				invalid, err := workflow.NewWorkerResultEvent(d.eventID(), action, current.Provider, workflow.OutcomeRuntimeError, "unrelated-result", definition.FailureUserActionRequired)
				if err != nil {
					t.Fatal(err)
				}
				invalid.Result.Execution, invalid.Result.SourceResult = operation.Ref, wrong
				saved, err := json.Marshal(driverState(t, d))
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := d.f.Submit(invalid); err == nil || !strings.Contains(err.Error(), "RECEIPT_CONFLICT") {
					t.Fatal("missing or wrong predecessor replaced the original result", err)
				}
				after, err := json.Marshal(driverState(t, d))
				if err != nil || !bytes.Equal(saved, after) {
					t.Fatal("rejected predecessor changed persisted business facts", err)
				}
			}
			d.reopen()
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID()))
			ended.Execution.Reason = "native invocation ended without a semantic result"
			accepted := d.submit(ended)
			d.drive()
			if accepted.Status != "ACCEPTED" {
				t.Fatal("reopened original input did not admit its native failure", accepted)
			}
			after := driverState(t, d)
			beforeAttempt, beforeExecution, _ := before.Execution(operation.Ref)
			afterAttempt, afterExecution, err := after.Execution(operation.Ref)
			if err != nil || !reflect.DeepEqual(after.Results[action], prior) || !reflect.DeepEqual(afterExecution.Reference, beforeExecution.Reference) || afterExecution.RequestDigest != beforeExecution.RequestDigest || afterExecution.Termination() == nil || afterExecution.Termination().Cause != workflow.ExecutionFailed || afterAttempt.ID != beforeAttempt.ID || afterAttempt.BusinessFailures != beforeAttempt.BusinessFailures || !reflect.DeepEqual(after.PendingActions()[action], before.PendingActions()[action]) || len(after.RecoverableResults[action]) != 1 {
				t.Fatal("native failure replaced the prior result or original execution identity")
			}
			recorded := after.RecoverableResults[action][0]
			if recorded.SourceResult != prior.Digest || recorded.PayloadDigest != nativeTerminationDigest(t, ended.Execution) || recorded.InterruptionReason != ended.Execution.Reason {
				t.Fatal("recovery lost the original failure proof or predecessor", recorded)
			}
			recoveryCount, checkCount := len(after.RecoveryRecords), len(after.HostActionReceipts)
			failure := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &recorded.WorkerResultPayload}
			if repeated := d.submit(failure); repeated.Status != "DUPLICATE" {
				t.Fatal("repeated native failure was not idempotent", repeated)
			}
			d.reopen()
			if repeated := d.submit(failure); repeated.Status != "DUPLICATE" {
				t.Fatal("reopened failure did not retain its original receipt", repeated)
			}
			replayed := driverState(t, d)
			if len(replayed.RecoveryRecords) != recoveryCount || len(replayed.HostActionReceipts) != checkCount || !reflect.DeepEqual(replayed.RecoverableResults[action], after.RecoverableResults[action]) || !reflect.DeepEqual(replayed.Results[action], prior) {
				t.Fatal("duplicate or reopen repeated recovery or an approved check")
			}
		})
	}
}
