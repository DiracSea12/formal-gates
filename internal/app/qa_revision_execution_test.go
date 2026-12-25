package app

import (
	"encoding/json"
	"formal-gates/internal/host"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// interruptionReport is a duty's own account of why it could not be completed.
type interruptionReport struct {
	InterruptionReason string `json:"interruptionReason"`
	BlockingFact       string `json:"blockingFact,omitempty"`
}

func reportQAInvocationInterruption(t *testing.T, d *validationDriver, action string, report interruptionReport) {
	t.Helper()
	d.receipt(action)
	issued, ok := driverState(t, d).WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("missing issued execution")
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(issued, d.eventID(), raw, definition.Digest(raw), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
}

func approveQAInvocationRevision(t *testing.T, d *validationDriver, cases ...int) workflow.Event {
	t.Helper()
	request, err := validationRequestFromRun(d.run, &ValidationControlInput{Kind: "QA_ARTIFACT_REPAIR", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: cases})
	if err != nil {
		t.Fatal(err)
	}
	approval := d.chooseValidation(*request, "")
	d.drive()
	d.completeWorkerTerminations()
	d.reopen()
	d.drive()
	return approval
}

func TestQARevisionKeepsInterruptedInvocationThroughReview(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	normal := manifest.Cases[0].Operations
	manifest.Cases[0].Operations = nil
	d.reviewReadyWithManifest(manifest)
	compareQACase(t, d, "invalid", 2, "rejected invalid input")
	action, execution := d.action(definition.HandlerQAExecution)
	if !slices.Equal(execution.CommandSources, []string{"case:normal"}) || len(execution.ExecutionFacts) != 1 || execution.ExecutionFacts[0].CaseID != "invalid" {
		t.Fatal("expected a missing case invocation and an independent receipt")
	}
	const reason = "The documented converter is unavailable on PATH."
	report := interruptionReport{InterruptionReason: reason, BlockingFact: "TOOL_UNAVAILABLE"}
	reportQAInvocationInterruption(t, d, action, report)
	d.drive()
	sendBackStoppedWork(d)
	retry, next := d.action(definition.HandlerQAExecution)
	if next.Interruption == nil || next.Interruption.InterruptionReason != reason || next.Binding != execution.Binding {
		t.Fatal("the interrupted invocation lost its original execution binding")
	}
	d.receipt(retry)
	operation, err := fixtureExecution(t, d.f, retry)
	if err != nil {
		t.Fatal(err)
	}
	const platformLog = "host.stderr contains private platform details"
	outage := executionStarted(t, operation)
	outage.Kind, outage.Cause = workflow.ExecutionEnded, workflow.ExecutionFailed
	outage.FailureClass, outage.Reason, outage.EventID = definition.FailureUserActionRequired, platformLog, string(d.eventID())
	d.submit(executionEvent(t, outage))
	d.drive()
	recovery, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = d.f.SubmitConversationControl(host.Call{}, recovery); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.drive()
	d.receipt(retry)
	operation, err = fixtureExecution(t, d.f, retry)
	if err != nil || operation.Ref == outage.Ref || operation.Ref.AttemptID != outage.Ref.AttemptID {
		t.Fatal("the replacement lost the original attempt", err)
	}
	failure := executionStarted(t, operation)
	failure.Kind, failure.TurnID = workflow.ExecutionTurnFailed, "unfinished-invocation"
	failure.FailureClass, failure.Reason = definition.FailureAgentRecoverable, "private platform log"
	d.submit(executionEvent(t, failure))
	approval := approveQAInvocationRevision(t, d, 1)
	readRevision := func(id string) map[string]any {
		t.Helper()
		op, err := fixtureExecution(t, d.f, id)
		if err != nil {
			t.Fatal(err)
		}
		context := managedQAContext(t, d, op)
		current := context("revision", 1)
		want := map[string]any{
			"missingCalls":      map[string]any{"cases": []any{float64(1)}},
			"reported":          map[string]any{"blockingFact": report.BlockingFact, "interruptionReason": reason},
			"noValidSubmission": true,
		}
		if !reflect.DeepEqual(current["executionInterruption"], want) || !reflect.DeepEqual(current["affectedCases"], []any{float64(1)}) {
			t.Fatal("revision lost the approved execution evidence", current)
		}
		body, err := json.Marshal(current)
		if err != nil || strings.Contains(string(body), platformLog) || strings.Contains(string(body), failure.Reason) || strings.Contains(string(body), action) || strings.Contains(string(body), approval.Decide.Validation.Reason) {
			t.Fatal("revision leaked a platform log, internal identity or audit note", string(body), err)
		}
		return current
	}
	id, input := d.action(definition.HandlerQADesign)
	original := readRevision(id)
	d.reopen()
	d.drive()
	if again, repeated := d.action(definition.HandlerQADesign); again != id || !reflect.DeepEqual(input.RevisionInstruction, repeated.RevisionInstruction) || !reflect.DeepEqual(readRevision(again), original) {
		t.Fatal("reopening changed an issued revision")
	}
	updated := input.Manifest
	updated.Cases = slices.Clone(updated.Cases)
	updated.Cases[0].Steps = "Run the public command with valid input prepared by the built-in converter."
	before := driverState(t, d)
	response := d.submit(d.businessEvent(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &updated}))
	after := driverState(t, d)
	if response.Status != "REJECTED_INVALID_RESULT" || !strings.Contains(after.RejectedResults[id].Reason, "operations") || !reflect.DeepEqual(before.Validation, after.Validation) {
		t.Fatal("a text-only correction did not return to its author before review", response, after.RejectedResults[id].Reason)
	}
	d.reopen()
	d.drive()
	corrected, correction := d.action(definition.HandlerQADesign)
	if correction.Binding != input.Binding || !reflect.DeepEqual(readRevision(corrected), original) {
		t.Fatal("rejecting the incomplete invocation changed the approved revision")
	}
	updated.Cases[0].Operations = normal
	d.business(corrected, workflow.ValidationResult{Binding: correction.Binding, Status: "PASS", Manifest: &updated})
	review, ri := d.action(definition.HandlerQAReview)
	if !reflect.DeepEqual(readRevision(review), original) || !reflect.DeepEqual(ri.Manifest.Cases[0].Operations, normal) {
		t.Fatal("independent review did not receive the original interruption and the proposed invocation")
	}
	rejected := approvedReview(ri.Manifest)
	rejected.SetStatus, rejected.SourceDecisions[0].Status, rejected.PointDecisions[0].Status = qa.StatusFail, qa.StatusFail, qa.StatusFail
	rejected.CaseDecisions[0].Status, rejected.CaseDecisions[0].Reason = qa.StatusFail, "Explain how the actual invocation supplies the valid input without a converter."
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &rejected})
	returned, repair := d.action(definition.HandlerQADesign)
	if readRevision(returned)["feedback"] == nil {
		t.Fatal("the execution evidence displaced independent review feedback")
	}
	final := repair.Manifest
	final.Cases[0].Steps = "Use the built-in valid input directly with app run valid."
	d.business(returned, workflow.ValidationResult{Binding: repair.Binding, Status: "PASS", Manifest: &final})
	review, ri = d.action(definition.HandlerQAReview)
	accepted := approvedReview(ri.Manifest)
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &accepted})
	d.reopen()
	d.drive()
	_, current := d.action(definition.HandlerQAExecution)
	observed := slices.IndexFunc(current.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == "normal" })
	if current.Binding.WaveID == execution.Binding.WaveID || len(current.CommandSources) != 0 || observed < 0 || len(current.ExecutionFacts[observed].Operations) != 1 {
		t.Fatal("the revised invocation did not execute on the new wave", current.CommandSources, current.ExecutionFacts)
	}
	fact := current.ExecutionFacts[observed].Operations[0]
	want, err := json.Marshal(normal[0].Argv)
	if err != nil || !reflect.DeepEqual(fact.Parameters.QA.Operation, normal[0]) || fact.Evidence.Invocation != string(want) || fact.Evidence.ExitCode != 0 {
		t.Fatal("the receipt did not preserve the exact approved invocation", fact, err)
	}
	approveQAInvocationRevision(t, d, 1)
	_, revised := d.action(definition.HandlerQADesign)
	if revised.RevisionInstruction.Execution != nil {
		t.Fatal("a new invocation without an interruption inherited an old report")
	}
}

func TestQARevisionUsesApprovedMissingCommandsAfterRetry(t *testing.T) {
	const original = "I could not prepare the two invocations together."
	const remaining = "The remaining preparation requires an unavailable converter."
	for _, tc := range []struct {
		name                    string
		checkpoint, interrupted bool
		selected                []int
		want                    []string
		reason                  string
	}{
		{name: "all missing despite single retry", selected: []int{1, 2}, want: []string{"case:invalid", "case:normal"}, reason: original},
		{name: "prior report retired by progress", checkpoint: true, selected: []int{1, 2}},
		{name: "current report after progress", checkpoint: true, interrupted: true, selected: []int{1, 2}, want: []string{"shared:prepare", "case:normal"}, reason: remaining},
		{name: "selected call already supplied", checkpoint: true, interrupted: true, selected: []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox")
			_, design := d.action(definition.HandlerQADesign)
			manifest := simpleManifest(design)
			invalid := manifest.Cases[1].Operations
			manifest.Cases[0].Operations, manifest.Cases[1].Operations = nil, nil
			if tc.checkpoint {
				manifest.SharedSteps = []qa.SharedStep{{ID: "prepare", Procedure: "Convert the valid input with the documented converter."}}
				manifest.Cases[0].SharedSteps = []string{"prepare"}
			}
			d.reviewReadyWithManifest(manifest)
			action, initial := d.action(definition.HandlerQAExecution)
			if len(initial.CommandCases) < 2 {
				t.Fatal("missing issued invocations")
			}
			reportQAInvocationInterruption(t, d, action, interruptionReport{InterruptionReason: original})
			retry, next := d.action(definition.HandlerQAExecution)
			if !slices.Equal(next.CommandSources, []string{"case:invalid"}) {
				t.Fatal("expected a single retry for the original invocation", next.CommandSources)
			}
			if tc.checkpoint {
				raw, err := json.Marshal(map[string]any{"commands": []numberedCall{{Case: 2, Operations: invalid}}})
				if err != nil {
					t.Fatal(err)
				}
				submitQAAnswer(t, d, retry, raw)
				d.reopen()
				d.drive()
				compareQACase(t, d, "invalid", 2, "rejected invalid input")
				active, pending := d.action(definition.HandlerQAExecution)
				if active != retry || pending.SourceResult == "" || !slices.Equal(pending.CommandSources, []string{"shared:prepare", "case:normal"}) {
					t.Fatal("the original checkpoint did not advance to the remaining invocation", pending.CommandSources)
				}
				if tc.interrupted {
					reportQAInvocationInterruption(t, d, active, interruptionReport{InterruptionReason: remaining, BlockingFact: "TOOL_UNAVAILABLE"})
				}
			}
			approveQAInvocationRevision(t, d, tc.selected...)
			designID, input := d.action(definition.HandlerQADesign)
			evidence := input.RevisionInstruction.Execution
			if tc.want == nil {
				if evidence != nil {
					t.Fatal("unrelated interruption entered the approved revision", evidence)
				}
				return
			}
			if evidence == nil || !slices.Equal(evidence.CommandSources, tc.want) || evidence.InterruptionReason != tc.reason {
				t.Fatal("wrong missing calls or stale report", evidence)
			}
			op, err := fixtureExecution(t, d.f, designID)
			if err != nil {
				t.Fatal(err)
			}
			value := managedQAContext(t, d, op)("revision", 1)["executionInterruption"].(map[string]any)
			want := map[string]any{"cases": []any{float64(1), float64(2)}}
			if tc.checkpoint {
				want = map[string]any{"cases": []any{float64(1)}, "sharedSteps": []any{float64(1)}}
			}
			if calls := value["missingCalls"]; !reflect.DeepEqual(calls, want) {
				t.Fatal("revision renumbered the original cases or preparation", calls)
			}
		})
	}
}

func TestQARevisionKeepsNativeFailureSeparateFromWorkerReports(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	manifest.Cases[0].Operations = nil
	d.reviewReadyWithManifest(manifest)
	compareQACase(t, d, "invalid", 2, "rejected invalid input")
	action, _ := d.action(definition.HandlerQAExecution)
	d.receipt(action)
	op, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	failure := executionStarted(t, op)
	failure.Kind, failure.Cause = workflow.ExecutionEnded, workflow.ExecutionFailed
	failure.EventID, failure.FailureClass = string(d.eventID()), definition.FailureAgentRecoverable
	failure.Reason = "private execution diagnostic"
	d.submit(executionEvent(t, failure))
	_, next := d.action(definition.HandlerQAExecution)
	if next.Interruption == nil || next.Interruption.InterruptionReason != failure.Reason {
		t.Fatal("expected a native interruption with the same failure class as a worker report")
	}
	approveQAInvocationRevision(t, d, 1)
	id, input := d.action(definition.HandlerQADesign)
	evidence := input.RevisionInstruction.Execution
	if evidence == nil || !evidence.NoValidSubmission || evidence.InterruptionReason != "" || !slices.Equal(evidence.CommandSources, []string{"case:normal"}) {
		t.Fatal("a native failure was lost or treated as a worker report", evidence)
	}
	op, err = fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	revision := managedQAContext(t, d, op)("revision", 1)
	current := revision["executionInterruption"].(map[string]any)
	if current["reported"] != nil || current["noValidSubmission"] != true {
		t.Fatal("the revision attributed a platform diagnostic to the worker", current)
	}
}

func TestQARevisionRunsTheRecoveredInvocations(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := nativeQACheckDriver(t, func(m *qa.AcceptanceManifest) {
		version, invalid := &m.Cases[0], &m.Cases[1]
		version.Operations, invalid.Operations = nil, nil
		version.PublicEntry, version.Steps, version.Oracle = "git --version", "Capture the version", "Print the Git version and exit zero"
		invalid.PublicEntry, invalid.Steps, invalid.Oracle = "git --no-such-option", "Invoke Git with an unknown option", "Name the invalid option on stderr and exit nonzero"
	})
	action, original := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return len(v.CommandCases) == 2 })
	reportQAInvocationInterruption(t, d, action, interruptionReport{InterruptionReason: "Unable to prepare the calls for this shell."})
	approveQAInvocationRevision(t, d, 1, 2)
	design, revision := d.action(definition.HandlerQADesign)
	if !reflect.DeepEqual(revision.RevisionInstruction.Execution.CommandSources, original.CommandSources) {
		t.Fatal("the approved revision lost an interrupted call")
	}
	submitQAAnswer(t, d, design, []byte(`{"checkpoint":true,"cases":[{"case":1},{"case":2,"operations":[{"kind":"ARGV","argv":["git","--no-such-option"]}]}]}`))
	d.reopen()
	resumed, input := d.action(definition.HandlerQADesign)
	if resumed != design || input.SourceResult == "" || len(input.Manifest.Cases[0].Operations) != 0 || len(input.Manifest.Cases[1].Operations) != 1 {
		t.Fatal("the checkpoint failed to retain only the supplied invocation", input.SourceResult)
	}
	observer := qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell(
		"version=$(git --version) && test -n \"$version\" && echo \"$version\"",
		"$version = git --version; if (!$version) { exit 1 }; [Console]::Write($version)",
	)}
	raw, err := json.Marshal(map[string]any{"cases": []any{
		map[string]any{"case": 1, "operations": []qa.Operation{observer}, "oracle": "Print the Git version and exit zero"},
		map[string]any{"case": 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	submitQAAnswer(t, d, resumed, raw)
	review, issued := d.action(definition.HandlerQAReview)
	if !reflect.DeepEqual(issued.Manifest.Cases[0].Operations, []qa.Operation{observer}) || !reflect.DeepEqual(issued.Manifest.Cases[1], input.Manifest.Cases[1]) {
		t.Fatal("the reviewer did not receive both real calls")
	}
	accepted := approvedReview(issued.Manifest)
	d.business(review, workflow.ValidationResult{Binding: issued.Binding, Status: "PASS", Review: &accepted})
	d.reopen()
	_, execution := awaitQAInput(t, d, func(v workflow.ValidationInput) bool { return len(v.ExecutionFacts) == 2 })
	if execution.Binding.WaveID == original.Binding.WaveID || len(execution.CommandCases) != 0 {
		t.Fatal("the revised wave requested invocations again", execution.CommandSources)
	}
	for _, fact := range execution.ExecutionFacts {
		if len(fact.Operations) != 1 {
			t.Fatal("unexpected operation count", fact)
		}
		op := fact.Operations[0]
		switch fact.CaseID {
		case "normal":
			if !reflect.DeepEqual(op.Parameters.QA.Operation, observer) || op.Evidence.ExitCode != 0 || !strings.Contains(op.Evidence.StdoutText, "git version ") {
				t.Fatal("the approved observer did not capture Git's actual version", op)
			}
		case "invalid":
			if !slices.Equal(op.Parameters.QA.Operation.Argv, []string{"git", "--no-such-option"}) || op.Evidence.ExitCode == 0 || !strings.Contains(op.Evidence.StderrText, "--no-such-option") {
				t.Fatal("the retained invocation did not capture the rejected Git option", op)
			}
		default:
			t.Fatal("unexpected case", fact.CaseID)
		}
	}
}

// failedNegativeCase executes two cases of which the second fails, because it
// calls the command of the first. It returns the operations the second needs.
func failedNegativeCase(t *testing.T, comparison string) (*validationDriver, []qa.Operation) {
	t.Helper()
	d := newValidationDriver(t, "blackbox")
	_, design := d.action(definition.HandlerQADesign)
	m := simpleManifest(design)
	original := m.Cases[1].Operations
	m.Cases[1].Operations = m.Cases[0].Operations
	d.reviewReadyWithManifest(m)
	action, input := d.action(definition.HandlerQAExecution)
	report := executionFor(input)
	for i, row := range report.Records {
		if row.CaseID == "invalid" {
			report.Records[i].Result = qa.ExecutedFail
			report.Records[i].Comparison = comparison
		}
	}
	d.business(action, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Execution: &report}))
	return d, original
}

// A reopened case that passed comes with the user's reason alone.
func TestReopenedPassedCaseShowsNoFailure(t *testing.T) {
	t.Parallel()
	d, _ := failedNegativeCase(t, "The negative case exited zero.")
	approval := approveQAInvocationRevision(t, d, 1)
	id, revision := d.action(definition.HandlerQADesign)
	if !slices.Equal(revision.AffectedCases, []string{"normal"}) || strings.Contains(issuedContext(d, id), "failedRuns") {
		t.Fatal("the designer sees a failure of a case that was not reopened", revision.AffectedCases)
	}
	if notes := issuedNotes(d, definition.HandlerQADesign); !slices.Equal(notes, []string{approval.Decide.Validation.Reason}) {
		t.Fatal("the designer does not see why the user reopened the case", notes)
	}
}

// The user may reopen a failed case instead of having the failure judged. The
// designer sees the failure and the user's reason, and the review follows as
// usual.
func TestReopenedFailedCaseIsRevisedThroughIndependentReview(t *testing.T) {
	t.Parallel()
	const comparison = "The negative case called valid input and exited zero."
	d, original := failedNegativeCase(t, comparison)
	approval := approveQAInvocationRevision(t, d, 2)
	read := func(id string) map[string]any {
		t.Helper()
		op, err := fixtureExecution(t, d.f, id)
		if err != nil {
			t.Fatal(err)
		}
		r := managedQAContext(t, d, op)("revision", 1)
		if !reflect.DeepEqual(r["affectedCases"], []any{float64(2)}) || r["executionInterruption"] != nil {
			t.Fatal("the reopening lost its scope or is reported as a missing call", r)
		}
		return r
	}
	id, revision := d.action(definition.HandlerQADesign)
	failures, _ := read(id)["failedRuns"].([]any)
	if len(failures) != 1 {
		t.Fatal("the designer does not see the one failure of the reopened case", failures)
	}
	failure := failures[0].(map[string]any)
	if !reflect.DeepEqual(failure["cases"], []any{float64(2)}) || !reflect.DeepEqual(failure["comparisons"], []any{comparison}) {
		t.Fatal("the failure does not name its case and its difference", failure)
	}
	if run := failure["run"].(string); !strings.Contains(run, "退出码：0") || !strings.Contains(run, "完整输出：") {
		t.Fatal("the designer does not see what the failed case ran", run)
	}
	if notes := issuedNotes(d, definition.HandlerQADesign); !slices.Equal(notes, []string{approval.Decide.Validation.Reason}) {
		t.Fatal("the designer does not see why the user reopened the case", notes)
	}
	if !slices.Equal(revision.AffectedCases, []string{"invalid"}) {
		t.Fatal("wrong revision scope", revision.AffectedCases)
	}
	updated := revision.Manifest
	updated.Cases = slices.Clone(updated.Cases)
	updated.Cases[1].Operations = original
	d.business(id, workflow.ValidationResult{Binding: revision.Binding, Status: "PASS", Manifest: &updated})
	review, ri := d.action(definition.HandlerQAReview)
	if read(review)["feedback"] != nil || !reflect.DeepEqual(ri.Manifest.Cases[1].Operations, original) {
		t.Fatal("review lost replacement or received previous review feedback")
	}
	rejected := approvedReview(ri.Manifest)
	rejected.SetStatus, rejected.SourceDecisions[0].Status, rejected.PointDecisions[0].Status = qa.StatusFail, qa.StatusFail, qa.StatusFail
	rejected.CaseDecisions[1].Status, rejected.CaseDecisions[1].Reason = qa.StatusFail, "Specify the observable rejection status."
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &rejected})
	returned, _ := d.action(definition.HandlerQADesign)
	if read(returned)["feedback"] == nil {
		t.Fatal("the designer does not see the rejection")
	}
}
