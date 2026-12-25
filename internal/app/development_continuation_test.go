package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestReadOnlyDevelopmentPreparationRetainsNativeContinuation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, receiptFirst := range []bool{true, false} {
		name := "receipt-before-result"
		if !receiptFirst {
			name = "result-before-receipt-reopen"
		}
		t.Run(name, func(t *testing.T) {
			root := testkit.ShortRoot(t)
			base := snapshotRepoCommits(t, root)[0]
			d := nativeMasterAt(t, root, base, nil)
			plan := commandPlan()
			plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{
				{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check the declared source after every edit"},
				{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the complete project"},
				{ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Test the complete project"},
			}
			passPreDevelopmentReviews(t, d, plan)

			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			id, input := d.action("engine.development.batch.v6")
			state := driverState(t, d)
			pending, attempt := state.PendingActions()[id], state.ActiveAttempts()[input.Binding.Task]
			ref := d.run.WorkerMaterials[id]
			material, err := readWorkerMaterial(ref)
			if err != nil || !material.ReadOnly || material.Input.Pending != pending || material.Input.Validation.Binding != input.Binding {
				t.Fatal("issued preparation lost its read-only material or original action/attempt", err)
			}
			workspace := material.Input.Validation.Workspace
			native := vcs.NewNative(workspace.Path, material.Input.VCS, nil).At(workspace.Path, workspace.Handle)
			beforePaths, err := native.ChangedPaths()
			if err != nil {
				t.Fatal(err)
			}
			commands := []string{commandfixture.Shell("printf '%s' 'edit 中文'\r\n", "[Console]::Write('edit 中文')\r\n"), commandfixture.Shell("printf 'project build\\n'", "[Console]::WriteLine('project build')"), commandfixture.Shell("printf 'project tests\\n'", "[Console]::WriteLine('project tests')")}
			progress := worker.DevelopmentContinuation{Commands: commands, Summary: "Prepared the declared calls without changing files", RemainingWork: "Implement the confirmed command and run its approved checks"}
			answer, err := json.Marshal(progress)
			if err != nil {
				t.Fatal(err)
			}
			invocationRequestDirectorySelected, err := fixtureExecution(t, d.f, ref.ActionID)
			request, directory, selected := fixtureNativeRequest(t, invocationRequestDirectorySelected), invocationRequestDirectorySelected.Directory, invocationRequestDirectorySelected.Material
			if err != nil || selected != ref || request["read_only"] != true {
				t.Fatal("native preparation request differs from its issued material", err)
			}
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			originalRequest := readWorkerFile(t, filepath.Join(directory, "native-request.json"))
			if err := os.WriteFile(filepath.Join(directory, "answer.json"), answer, 0600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(answer)
			digest := "sha256:" + hex.EncodeToString(sum[:])
			source := map[string]any{"session": "original-native-session", "answerDigest": digest}
			predecessor := ""
			verify := func(provider, path string, actual map[string]any) (worker.ResultSource, error) {
				if provider != request["provider"] || path != directory || !reflect.DeepEqual(actual, source) || actual["effects"] != nil {
					t.Fatal("native fixture changed original provider, request directory, session or source")
				}
				raw, err := os.ReadFile(filepath.Join(path, "answer.json"))
				if err != nil {
					return worker.ResultSource{}, err
				}
				actualSum := sha256.Sum256(raw)
				if "sha256:"+hex.EncodeToString(actualSum[:]) != actual["answerDigest"] {
					t.Fatal("native fixture source does not bind the original answer bytes")
				}
				return worker.ResultSource{Answer: raw, Digest: digest, Identity: actual["session"].(string), SourceResult: predecessor}, nil
			}
			if err := os.WriteFile(filepath.Join(d.f.admission.Target, "prompts", "actions", "development-worker.md"), []byte("# Subsequent development duty\n\nUser-edited later source.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if receiptFirst {
				d.receipt(id)
			}
			accepted, run, err := d.f.SubmitWorkerResult(d.eventID(), ref, directory, source, verify)
			want := "ACCEPTED"
			if !receiptFirst {
				want = "STAGED"
			}
			if err != nil || accepted.Status != want {
				t.Fatalf("original native preparation = %+v %v", accepted, err)
			}
			d.run = run
			if !receiptFirst {
				staged := driverState(t, d).StagedResults[invocationRequestDirectorySelected.Ref.ExecutionID]
				if staged.PayloadDigest != digest || staged.Validation.Development.Paths != nil || !slices.Equal(staged.Validation.Development.Commands, commands) {
					t.Fatal("staging invented path facts or lost the original preparation")
				}
				d.reopen()
				d.receipt(id)
			}
			state = driverState(t, d)
			first := state.Results[id]
			_, execution, err := state.Execution(invocationRequestDirectorySelected.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if first.PayloadDigest != digest || first.Validation.Status != "CONTINUE" || first.Validation.Binding != input.Binding || first.Validation.Development.Paths != nil || first.Validation.Development.Completion != nil || first.Validation.Development.Summary != progress.Summary || first.Validation.Development.RemainingWork != progress.RemainingWork || !slices.Equal(first.Validation.Development.Commands, commands) || state.PendingActions()[id] != pending || state.ActiveAttempts()[input.Binding.Task].ID != attempt.ID || state.ActiveAttempts()[input.Binding.Task].BusinessFailures != attempt.BusinessFailures || len(state.ActiveAttempts()[input.Binding.Task].Executions) != 1 || len(state.EndedAttempts()) != 0 || len(state.RejectedResults) != 0 {
				t.Fatal("read-only native preparation changed its original obligation or invented completion/path evidence")
			}
			accepted, run, err = d.f.SubmitWorkerResult(d.eventID(), ref, directory, source, verify)
			if err != nil || accepted.Status != "DUPLICATE" {
				t.Fatalf("repeated original preparation = %+v %v", accepted, err)
			}
			d.run = run
			d.reopen()
			d.drive()
			continuedRef := d.run.WorkerMaterials[id]
			continued, err := readWorkerMaterial(continuedRef)
			context, contextErr := d.f.dependencies.ExecutionContext(directory)
			readOnly, readErr := worker.ReadOnly(context)
			sections, sectionErr := worker.ContextSections(context)
			contextBody, _ := json.Marshal(sections)
			if err != nil || contextErr != nil || readErr != nil || sectionErr != nil || readOnly || continuedRef != ref || context.Pending != pending || context.Validation.Binding != input.Binding || !reflect.DeepEqual(context.Validation.Development.Result, &first) || !strings.Contains(string(contextBody), progress.RemainingWork) {
				t.Fatal("persistent preparation did not continue the same writable action with its exact feedback", err)
			}
			if !reflect.DeepEqual(continued, material) || strings.Contains(continued.Prompt, "User-edited later source") {
				t.Fatal("same action continuation replaced its originally signed MD source")
			}
			state = driverState(t, d)
			_, repeated, err := state.Execution(invocationRequestDirectorySelected.Ref)
			if err != nil || !reflect.DeepEqual(state.Results[id], first) || !reflect.DeepEqual(repeated, execution) || state.ActiveAttempts()[input.Binding.Task].ID != attempt.ID || state.ActiveAttempts()[input.Binding.Task].BusinessFailures != attempt.BusinessFailures || len(state.RecoverableResults[id]) != 0 {
				t.Fatal("repeat/reopen changed the preparation, native receipt or original attempt")
			}
			afterPaths, err := native.ChangedPaths()
			if err != nil || !reflect.DeepEqual(afterPaths, beforePaths) {
				t.Fatal("read-only preparation changed the VCS workspace", err)
			}

			// Writable continuation uses the same source-bound native codec and
			// must reject absent terminal facts before admitting any new progress.
			invocationRequestDirectorySelected, err = fixtureExecution(t, d.f, continuedRef.ActionID)
			request, directory, selected = fixtureNativeRequest(t, invocationRequestDirectorySelected), invocationRequestDirectorySelected.Directory, invocationRequestDirectorySelected.Material
			if err != nil || selected != continuedRef || request["read_only"] != true {
				t.Fatal("current context changed the original signed preparation request", err)
			}
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(originalRequest, readWorkerFile(t, filepath.Join(directory, "native-request.json"))) {
				t.Fatal("continuation rewrote its signed request")
			}
			answer = []byte(`{"summary":"Reported writable progress","remainingWork":"Finish the original implementation"}`)
			if err := os.WriteFile(filepath.Join(directory, "answer.json"), answer, 0600); err != nil {
				t.Fatal(err)
			}
			sum = sha256.Sum256(answer)
			digest = "sha256:" + hex.EncodeToString(sum[:])
			source = map[string]any{"session": "original-native-session", "answerDigest": digest}
			predecessor = first.Digest
			ended := fixtureExecutionFact(t, d.f, invocationRequestDirectorySelected, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			accepted, run, _, err = d.f.submitWorkerResult(d.eventID(), continuedRef, directory, source, verify, *ended.Execution)
			if err != nil || accepted.Status != "REJECTED_INVALID_RESULT" {
				t.Fatalf("writable continuation without terminal facts = %+v %v", accepted, err)
			}
			d.run = run
			state = driverState(t, d)
			_, rejected, err := state.Execution(invocationRequestDirectorySelected.Ref)
			if err != nil || !strings.Contains(state.RejectedResults[id].Reason, "original native terminal path facts") || !reflect.DeepEqual(state.Results[id], first) || !reflect.DeepEqual(rejected.Reference, execution.Reference) {
				t.Fatal("writable rejection lost its original evidence or replaced accepted preparation")
			}
		})
	}
}

func TestDevelopmentFailedCheckRetainsIssuedObligation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := nativeMasterDriver(t)
	plan := commandPlan()
	plan.Batches[0].Artifacts = []string{"app.go", "handoff.txt"}
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: commandfixture.Shell("printf 'build: actual source check\\n'; grep -q '^// ready$' app.go", "[Console]::WriteLine('build: actual source check'); if (-not ([IO.File]::ReadAllLines('app.go') -ccontains '// ready')) { exit 1 }")}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: commandfixture.Shell("printf 'tests: actual source check\\n'; grep -q '^// ready$' app.go", "[Console]::WriteLine('tests: actual source check'); if (-not ([IO.File]::ReadAllLines('app.go') -ccontains '// ready')) { exit 1 }")}}
	passPreDevelopmentReviews(t, d, plan)

	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	id, input := d.action("engine.development.batch.v6")
	issued := driverState(t, d).ActiveAttempts()[input.Binding.Task]
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n// unfinished\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "handoff.txt"), []byte("retained delivery\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.receipt(id)
	originalMaterial := d.run.WorkerMaterials[id]
	priorCompletion := batchEvidence(input).Completion
	completion := &worker.Completion{Handoff: priorCompletion.Handoff}
	for _, criterion := range input.Development.Batch.DoD {
		completion.DoD = append(completion.DoD, priorCompletion.DoD[criterion.ID])
	}
	for _, point := range priorCompletion.RequirementResults {
		completion.Requirements = append(completion.Requirements, point.Evidence)
	}
	original := submitDevelopmentSemanticFixture(t, d, originalMaterial, worker.Development{Summary: "delivered edit; approved source checks still own completion", Completion: completion})
	d.drive()
	failed := driverState(t, d)
	var failedReceipt workflow.HostActionReceipt
	for _, receipt := range failed.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.AdapterEvidence == nil {
			continue
		}
		body, _ := json.Marshal(receipt.AdapterEvidence.Values)
		var check workflow.CheckEvidence
		if json.Unmarshal(body, &check) == nil && check.SourceActionID == id && check.ExitCode == 1 {
			failedReceipt = receipt
		}
	}
	if failedReceipt.ActionID == "" {
		t.Fatal("fixture did not observe a real failing approved check")
	}
	if failed.TaskStatusOf(input.Binding.Task) == workflow.TaskTerminal || failed.PendingActions()[id].AttemptID != issued.ID || failed.ActiveAttempts()[input.Binding.Task].ID != issued.ID {
		t.Fatalf("unfinished batch lost its original action/attempt: task=%s pending=%+v attempt=%+v", failed.TaskStatusOf(input.Binding.Task), failed.PendingActions()[id], failed.ActiveAttempts()[input.Binding.Task])
	}
	if _, ok := d.run.WorkerMaterials[id]; !ok {
		t.Fatal("original developer has no completion material after its actual check failure")
	}
	result := failed.Results[id]
	failedBytes, _ := json.Marshal(failedReceipt)
	_, originalExecution, err := failed.Execution(original.Result.Execution)
	if err != nil {
		t.Fatal(err)
	}
	executionBytes, _ := json.Marshal(originalExecution)
	before, _ := json.Marshal(failed)
	d.submit(original)
	if after, _ := json.Marshal(driverState(t, d)); !bytes.Equal(before, after) {
		t.Fatal("duplicate edit changed failed source or original dispatch")
	}
	var group sync.WaitGroup
	errors := make(chan error, 2)
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := d.f.Drive()
			errors <- err
		}()
	}
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	d.reopen()
	d.drive()
	continuation := d.run.WorkerMaterials[id]
	if continuation != originalMaterial {
		t.Fatal("continuation changed the original immutable attempt material")
	}
	body, err := os.ReadFile(continuation.Path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	operation, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	current, err := d.f.dependencies.ExecutionContext(operation.Directory)
	if err != nil {
		t.Fatal(err)
	}
	feedback := current.Validation.Development
	if !reflect.DeepEqual(feedback.Batch, input.Development.Batch) || feedback.Result == nil || feedback.Result.Digest != result.Digest || len(feedback.Checks) != len(input.Development.Batch.Checks) || feedback.Checks[0] == nil || feedback.Checks[1] != nil || feedback.Checks[0].ExitCode != 1 || feedback.Checks[0].Directory == "" {
		t.Fatalf("continuation lacks exact confirmed batch and authentic failed-check feedback: %+v", feedback)
	}
	if current.Validation.Binding != input.Binding || current.Pending.ActionID != id || current.Pending.AttemptID != issued.ID {
		t.Fatal("continuation changed issued work identity")
	}
	stdout, err := os.ReadFile(filepath.Join(feedback.Checks[0].Directory, "stdout.log"))
	if err != nil || !strings.Contains(string(stdout), "build: actual source check") {
		t.Fatalf("original failed stdout: %s %v", stdout, err)
	}
	stderr, err := os.ReadFile(filepath.Join(feedback.Checks[0].Directory, "stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	sections, err := worker.ContextSections(current)
	if err != nil {
		t.Fatal(err)
	}
	if len(sections["checkResults"]) != 1 || len(sections["development"]) != 1 || len(sections["progress"]) != 1 {
		t.Fatal("continuation context lost current batch, failure or unfinished result")
	}
	contextJSON, err := json.Marshal(sections["checkResults"][0])
	if err != nil {
		t.Fatal(err)
	}
	check := deliveredCheck(t, sections, 1)
	if check.ExitCode != feedback.Checks[0].ExitCode || check.Stdout != feedback.Checks[0].Stdout || check.Stderr != feedback.Checks[0].Stderr || check.StdoutText != string(stdout) || check.StderrText != string(stderr) {
		t.Fatal("on-demand continuation lost original failed streams")
	}
	if check.Directory != "" || strings.Contains(string(contextJSON)+check.StdoutText+check.StderrText, input.Workspace.Path) {
		t.Fatal("semantic context exposed program-owned physical workspace")
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n// incomplete change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	next := submitDevelopmentSemanticFixture(t, d, continuation, worker.Development{Summary: "changed original implementation; actual checks still own completion", Completion: completion})
	d.drive()
	second := driverState(t, d)
	if second.Results[id].Digest == result.Digest || second.PendingActions()[id].AttemptID != issued.ID {
		t.Fatal("next failed edit changed dispatch or did not advance source")
	}
	stale := next
	stale.ID = d.eventID()
	payload := *next.Result
	stale.Result = &payload
	stale.Result.PayloadDigest = "late payload based on obsolete feedback"
	priorState, _ := json.Marshal(second)
	if _, _, err := d.f.Submit(stale); err == nil || !strings.Contains(err.Error(), "RECEIPT_CONFLICT") {
		t.Fatalf("late old-feedback result not rejected: %v", err)
	}
	if after, _ := json.Marshal(driverState(t, d)); !bytes.Equal(priorState, after) {
		t.Fatal("old-feedback result changed current source or completed duty")
	}
	awaitDevelopmentJudgment(d)
	mustRuleCases(d, rule(workflow.FindingNew, "the build still fails, so correct the source"))
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\n// ready\n"), 0600); err != nil {
		t.Fatal(err)
	}
	final := submitDevelopmentSemanticFixture(t, d, d.run.WorkerMaterials[id], worker.Development{Summary: "completed original authorized implementation", Completion: completion})
	d.drive()
	completed := driverState(t, d)
	if completed.TaskStatusOf(input.Binding.Task) != workflow.TaskTerminal || completed.PendingActions()[id].ActionID != "" || len(completed.RecoverableResults[id]) != 2 || completed.RecoverableResults[id][0].Digest != result.Digest {
		t.Fatal("actual checks did not settle original batch with retained edit evidence")
	}
	if completed.Results[id].Digest == result.Digest || !slices.Equal(completed.Results[id].Validation.Development.Paths, []string{"app.go", "handoff.txt"}) {
		t.Fatal("new result lost its source identity or programmatically retained delivery paths")
	}
	if receiptBytes, _ := json.Marshal(completed.HostActionReceipts[failedReceipt.ActionID]); !bytes.Equal(receiptBytes, failedBytes) {
		t.Fatal("old failure receipt was overwritten")
	}
	_, retained, err := completed.Execution(original.Result.Execution)
	if err != nil {
		t.Fatal(err)
	}
	if retainedBytes, _ := json.Marshal(retained); !bytes.Equal(retainedBytes, executionBytes) {
		t.Fatal("continuation changed the original stopped execution")
	}
	attempt, ok := completed.AttemptForAction(id)
	if !ok || attempt.ID != issued.ID || len(attempt.Executions) != 3 || attempt.Executions[0].ID == attempt.Executions[1].ID || attempt.Executions[1].ID == attempt.Executions[2].ID {
		t.Fatal("completed edits did not retain the obligation across distinct physical writers")
	}
	passed := 0
	for _, receipt := range completed.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.AdapterEvidence == nil {
			continue
		}
		body, _ := json.Marshal(receipt.AdapterEvidence.Values)
		var check workflow.CheckEvidence
		if json.Unmarshal(body, &check) == nil && check.SourceActionID == id && check.ExitCode == 0 {
			if check.SourceIdentity == feedback.Checks[0].SourceIdentity || check.SourceDigest == feedback.Checks[0].SourceDigest {
				t.Fatal("new checks reused failed immutable source")
			}
			passed++
		}
	}
	if passed != 2 {
		t.Fatalf("approved full checks not executed on new source: %d", passed)
	}
	if issued.BusinessFailures != failed.ActiveAttempts()[input.Binding.Task].BusinessFailures || failed.ActiveAttempts()[input.Binding.Task].BudgetExhausted() {
		t.Fatal("business continuation consumed runtime retry allowance")
	}
	settled, _ := json.Marshal(completed)
	final.ID = d.eventID()
	if acceptance := d.submit(final); acceptance.Status != "DUPLICATE" {
		t.Fatalf("final edit replay: %+v", acceptance)
	}
	next.ID = d.eventID()
	if acceptance := d.submit(next); acceptance.Status != "DUPLICATE" {
		t.Fatalf("new edit replay: %+v", acceptance)
	}
	original.ID = d.eventID()
	if acceptance := d.submit(original); acceptance.Status != "DUPLICATE" {
		t.Fatalf("old edit replay: %+v", acceptance)
	}
	// Fresh event IDs have their own immutable event receipts; business facts
	// and native effects remain identical.
	completed.Events = driverState(t, d).Events
	settled, _ = json.Marshal(completed)
	d.submit(final)
	d.submit(next)
	d.submit(original)
	d.reopen()
	d.drive()
	if after, _ := json.Marshal(driverState(t, d)); !bytes.Equal(settled, after) {
		t.Fatal("duplicate/reopen changed completed batch or repeated native checks")
	}
}

// Semantic worker answers and the native verifier are local test fixtures;
// candidate freezing and approved checks use the normal physical adapters.
func submitDevelopmentSemanticFixture(t *testing.T, d *validationDriver, ref workflow.WorkerMaterial, development any) workflow.Event {
	t.Helper()
	d.receipt(ref.ActionID)
	operation, err := fixtureExecution(t, d.f, ref.ActionID)
	if err != nil || operation.Material != ref {
		t.Fatal("semantic fixture lost original material", err)
	}
	input, err := d.f.dependencies.ExecutionContext(operation.Directory)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(development)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(answer)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	eventID := d.eventID()
	predecessor := worker.SubmissionSource(input)
	resource := input.Validation.Workspace
	paths, err := vcs.NewNative(resource.Path, input.VCS, nil).At(resource.Path, resource.Handle).ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	if paths == nil {
		paths = []string{}
	}
	source := map[string]any{"session": operation.Ref.ExecutionID, "effects": map[string]any{"paths": paths}}
	verify := func(provider, path string, actual map[string]any) (worker.ResultSource, error) {
		if provider != installProvider(operation.Provider) || path != operation.Directory || !reflect.DeepEqual(actual, source) {
			t.Fatal("semantic fixture changed original native source")
		}
		return worker.ResultSource{Answer: answer, Digest: digest, Identity: operation.Ref.ExecutionID, SourceResult: predecessor}, nil
	}
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	accepted, run, _, err := d.f.submitWorkerResult(eventID, ref, operation.Directory, source, verify, *ended.Execution)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("semantic admission = %+v %v", accepted, err)
	}
	d.run = run
	event, err := worker.DecodeResultWithFacts(input, eventID, answer, digest, paths, nil)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = operation.Ref
	event.Result.SourceResult = predecessor
	return event
}

func TestRepairFailedProjectCheckRetainsIssuedObligation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, input, id := nativeRepairReady(t, "P1")
	d.receipt(id)
	issued := driverState(t, d).ActiveAttempts()[input.Binding.Task]
	originalRef, ok := driverState(t, d).ExecutionRef(input.Binding.Task)
	if !ok {
		t.Fatal("repair has no original execution")
	}
	_, originalExecution, err := driverState(t, d).Execution(originalRef)
	if err != nil {
		t.Fatal(err)
	}
	partial := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "read-current-repair", Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "CONTINUE", Development: &workflow.DevelopmentEvidence{Paths: []string{}, Summary: "Read the authorized repair", RemainingWork: "Correct the command output"}}}}
	d.submit(partial)
	d.reopen()
	d.drive()
	if d.run.ValidationInputs[id].Repair.Result == nil || d.run.ValidationInputs[id].Repair.Result.Digest != driverState(t, d).Results[id].Digest {
		t.Fatal("repair continuation lost original progress")
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main(){ missing syntax\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := gateRepairResult(input)
	result.Development.RequirementResults = fixtureImplementedPoints(input.Repair.RequiredPoints, "Report this repair edit; the actual approved checks determine whether it can complete")
	submit := func(body workflow.ValidationResult, digest string) workflow.Event {
		t.Helper()
		event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: digest, SourceResult: driverState(t, d).Results[id].Digest, Validation: &body}}
		if actual := d.submit(event); actual.Status != "ACCEPTED" {
			t.Fatalf("repair edit was not accepted for its original approved checks: %+v", actual)
		}
		d.drive()
		return event
	}
	failedEvent := submit(result, "actual-repair-edit")
	failed := driverState(t, d)
	if failed.PendingActions()[id].AttemptID != issued.ID || failed.TaskStatusOf(input.Binding.Task) == workflow.TaskTerminal {
		t.Fatal("repair PASS removed its original execution before approved checks passed")
	}
	d.submit(failedEvent)
	d.reopen()
	d.drive()
	material := d.run.WorkerMaterials[id]
	body, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	var rendered worker.Material
	if err := json.Unmarshal(body, &rendered); err != nil {
		t.Fatal(err)
	}
	operation, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	current, err := d.f.dependencies.ExecutionContext(operation.Directory)
	if err != nil {
		t.Fatal(err)
	}
	feedback := current.Validation.Repair
	var checks []workflow.CheckEvidence
	for _, check := range current.CheckResults {
		if check.Evidence.SourceActionID == id {
			checks = append(checks, check.Evidence)
		}
	}
	if feedback.Result == nil || feedback.Result.Digest != failed.Results[id].Digest || len(checks) != 1 || checks[0].ExitCode == 0 || checks[0].Stdout.SHA256 == "" || checks[0].Stderr.SHA256 == "" {
		t.Fatalf("original repair has no exact failed native-check feedback: %+v", feedback)
	}
	sections, err := worker.ContextSections(current)
	if err != nil || len(sections["checkResults"]) == 0 || strings.Contains(rendered.Prompt, checks[0].Directory) {
		t.Fatal("repair context did not project original check facts without physical evidence paths", err)
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nimport \"os\"\nfunc main(){if len(os.Args)>1&&os.Args[1]==\"invalid\"{os.Exit(2)}}\n// repaired command\n"), 0600); err != nil {
		t.Fatal(err)
	}
	final := submit(result, "completed-repair-edit")
	completed := driverState(t, d)
	_, retained, err := completed.Execution(originalRef)
	if err != nil {
		t.Fatal(err)
	}
	if completed.TaskStatusOf(input.Binding.Task) != workflow.TaskTerminal || completed.PendingActions()[id].ActionID != "" || completed.ActiveAttempts()[input.Binding.Task].ID != "" || !reflect.DeepEqual(retained.Reference, originalExecution.Reference) || retained.RequestDigest != originalExecution.RequestDigest {
		t.Fatal("successful native full checks did not settle the original repair")
	}
	if len(completed.RecoverableResults[id]) != 2 || completed.RecoverableResults[id][0].Digest != failed.RecoverableResults[id][0].Digest {
		t.Fatal("repair lost its previous original-action evidence")
	}
	before, _ := json.Marshal(completed.HostActionReceipts)
	d.submit(final)
	d.submit(failedEvent)
	d.submit(partial)
	d.reopen()
	d.drive()
	after, _ := json.Marshal(driverState(t, d).HostActionReceipts)
	if !bytes.Equal(before, after) {
		t.Fatal("duplicate/reload re-executed settled repair checks")
	}
}
