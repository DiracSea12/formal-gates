package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
	"slices"
	"strings"
)

// Choosing a QA retry answers the repair question: it is not asked again while
// that QA runs, and the resulting wave offers its own single authorization.
func TestRepairOfferFollowsUnissuedResponsibility(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	ask := d.validationAsk("REPAIR")
	problems := slices.Clone(ask.Validation.Obligations)
	if len(problems) != 2 {
		t.Fatal("setup must retain both original problems")
	}
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	var qaTarget *workflow.ValidationTarget
	for _, target := range wave.Targets {
		if target.Kind == "QA" {
			qaTarget = target
		}
	}
	if qaTarget == nil {
		t.Fatal("current QA target is missing")
	}
	choice := decideValidation(d, ask, "retry_qa", qaTarget.Task.String())
	d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
	d.reopen()
	d.drive()
	id, input := d.action("engine.qa.execution.v4")
	d.receipt(id)
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, pending := range before.State.PendingAsks {
		if !pending.Resolved {
			t.Fatal("the answered repair question was asked again while its QA retry runs", pending.RequestID)
		}
	}
	report := executionFor(input)
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"}}})
	d.reopen()
	d.drive()
	current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if current.Repair == nil || !reflect.DeepEqual(current.Repair.Problems, problems) {
		t.Fatal("QA retry discarded retained problems")
	}
	var offers []PendingAskFace
	for _, face := range d.run.PendingAsks {
		if face.Validation != nil && face.Validation.Kind == "REPAIR" {
			offers = append(offers, face)
		}
	}
	if len(offers) != 1 || offers[0].Validation.Target != current.ID || offers[0].Validation.Binding.Task != current.Repair.Task || offers[0].Token == "" || !reflect.DeepEqual(offers[0].Validation.Obligations, problems) {
		t.Fatalf("public repair offer does not identify one complete current duty: %+v", offers)
	}
	var summary struct{ Detail *json.RawMessage }
	if err := json.Unmarshal(offers[0].Validation.Summary, &summary); err != nil || summary.Detail == nil {
		t.Fatalf("current authorization lacks its repair summary: %s %v", offers[0].Validation.Summary, err)
	}
	after, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after.State.PendingAsks[ask.RequestID], before.State.PendingAsks[ask.RequestID]) || !reflect.DeepEqual(after.State.Decisions[ask.RequestID], before.State.Decisions[ask.RequestID]) {
		t.Fatal("the next offer rewrote the answered request or its decision evidence")
	}
	if _, err := d.f.Freshness(ask.RequestID); err == nil {
		t.Fatal("answered request still offers a fresh authorization token")
	} else {
		var rejection *workflow.RejectedError
		if !errors.As(err, &rejection) || rejection.Code != workflow.CodeRequestResolved {
			t.Fatalf("answered request freshness: %v", err)
		}
	}
	beforeReplay := after
	d.submit(choice)
	afterReplay, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(afterReplay, beforeReplay) {
		t.Fatalf("recorded QA choice replay changed responsibility: %v", err)
	}
	var readers []*Application
	for i := 0; i < 2; i++ {
		f, err := testDependencies().Open(d.f.root, d.run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		readers = append(readers, f)
	}
	type driveOutcome struct {
		run Run
		err error
	}
	outcomes := make(chan driveOutcome, len(readers))
	for _, f := range readers {
		go func(f *Application) {
			run, err := f.Drive()
			outcomes <- driveOutcome{run, err}
		}(f)
	}
	for range readers {
		outcome := <-outcomes
		if outcome.err != nil || outcome.run.Revision != after.Revision || len(outcome.run.PendingAsks) != 1 || outcome.run.PendingAsks[0].RequestID != offers[0].RequestID {
			t.Fatalf("concurrent unchanged drive duplicated responsibility or authorization: %+v %v", outcome.run, outcome.err)
		}
	}
	decideValidation(d, offers[0], "approve")
	d.reopen()
	d.drive()
	id, input = d.action("engine.repair.v7")
	if input.Binding.WaveID != current.ID || input.Repair == nil || !reflect.DeepEqual(input.Repair.Obligation.Problems, problems) {
		t.Fatal("approved repair lost its actual wave or retained problem input")
	}
	d.business(id, gateRepairResult(input))
	d.reopen()
	d.drive()
	completed, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	result, found := completed.State.Results[id]
	if !found || result.Validation == nil || result.Validation.Binding != input.Binding || !completed.State.PendingAsks[ask.RequestID].Resolved {
		t.Fatal("repair completion or reopen lost actual input or answered request evidence")
	}
}

// exhaustCaseReview designs the black-box cases and spends every attempt to have
// them reviewed.
func exhaustCaseReview(d *validationDriver) {
	d.t.Helper()
	id, in := qaModeAction(d, definition.HandlerQADesign, qa.ReviewBlackbox)
	manifest := simpleManifest(in)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	for range attemptLimit {
		failCaseReviewAttempt(d)
	}
}

func failCaseReviewAttempt(d *validationDriver) {
	d.t.Helper()
	action, _ := qaModeAction(d, definition.HandlerQAReview, qa.ReviewBlackbox)
	reportModelFailure(d, action)
	d.reopen()
	d.drive()
}

// waiveCaseSet is the user's own request to go on without the black-box cases.
func waiveCaseSet(d *validationDriver) workflow.Event {
	d.t.Helper()
	return d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Mode: qa.ReviewBlackbox}, "")
}

func decideValidation(d *validationDriver, ask PendingAskFace, choice string, obligations ...string) workflow.Event {
	d.t.Helper()
	ev := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: workflow.AskOptionID(choice), Validation: &workflow.ValidationDecision{Digest: ask.Validation.Digest, StateRevision: d.run.Revision, Reason: "User accepts these specific snapshot obligations", Obligations: obligations}}}
	d.submit(ev)
	return ev
}

func TestPrewaveWaiverBindsFixedInputsWithoutApprovingCases(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	dev, di := d.action("engine.development.batch.v6")
	exhaustCaseReview(d)
	early := workflow.Event{ID: d.eventID(), Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Approve bound action"}}, Validation: &workflow.ValidationRequest{Kind: "DISPOSE", Mode: qa.ReviewBlackbox}}}
	if _, _, err := submitDirectUser(t, d.f, early); err == nil || !strings.Contains(err.Error(), "开发内容已固定") {
		t.Fatal("cases were waived for unknown future development inputs", err)
	}
	for _, in := range d.run.ValidationInputs {
		if in.Handler != "engine.development.batch.v6" {
			t.Fatalf("unapproved work after the last attempt: %s", in.Handler)
		}
	}
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.materialize()
	awaitStoppedWork(d)
	setBefore := d.run.Validation.Sets[qa.ReviewBlackbox]
	originalHistory := append([]qa.CaseReviewEvidence(nil), setBefore.ReviewHistory...)
	event := waiveCaseSet(d)
	d.submit(event)
	d.reopen()
	d.drive()
	d.materialize()
	if len(stoppedWorks(d)) != 0 {
		t.Fatal("the review of waived cases still awaits a judgment")
	}
	wave := d.run.Validation.Waves[0]
	if len(d.run.NotGuaranteed) == 0 {
		t.Fatal("explicit skip claimed guaranteed coverage")
	}
	set := d.run.Validation.Sets[qa.ReviewBlackbox]
	if set.Status == "FROZEN" || set.Review != nil || !reflect.DeepEqual(set.ReviewHistory, originalHistory) {
		t.Fatal("waiver fabricated or changed review evidence")
	}
	for _, target := range wave.Targets {
		if target.Kind == "QA" && (target.Status != "AUTHORIZED_SKIP" || target.Execution != nil || target.ResultAction != "") {
			t.Fatal("unapproved cases entered execution")
		}
	}
	gate, gi := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	d.drive()
	if d.run.Validation.Waves[0].Status != "COMPLETE" || len(d.run.NotGuaranteed) == 0 {
		t.Fatal("exact waiver failed to complete as not guaranteed")
	}
	revision := d.run.Revision
	d.reopen()
	d.drive()
	if revision != d.run.Revision {
		t.Fatal("waiver replay created work")
	}
}

func TestConversationQARetrySelectsFailedObligation(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.fixtureQAResults = map[string]workflow.CheckEvidence{"normal": {ExitCode: 1, StdoutText: "unexpected valid-input error"}}
	d.reviewReady()
	qaDispatch, qi := d.action("engine.qa.execution.v4")
	report := executionFor(qi)
	for i := range report.Records {
		if report.Records[i].CaseID == "normal" {
			report.Records[i].Result = qa.ExecutedFail
			report.Records[i].Comparison = "documented valid input must exit zero"
		}
	}
	d.business(qaDispatch, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "FAIL", Execution: &report}))
	gate, gi := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	before := authorizationSnapshot(d)
	source := before.State.Validation.Waves[0]
	qaTask, gateTask := qi.Binding.Task.String(), gi.Binding.Task.String()
	if source.Targets[qaTask].Status != "FAIL" || source.Targets[gateTask].Status != "PASS" {
		t.Fatal("QA and gate did not settle with their original results")
	}

	request, err := d.f.PrepareCurrentControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{Kind: "QA_RETRY"}})
	if err != nil {
		t.Fatal(err)
	}
	requestReceipt, run, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	d.reopen()
	ask := d.validationAsk("QA_RETRY")
	position := slices.IndexFunc(d.run.PendingAsks, func(p PendingAskFace) bool { return p.RequestID == ask.RequestID }) + 1
	decision, err := d.f.PrepareCurrentControl(ControlInput{Ask: position, Choice: "approve", Validation: &ValidationControlInput{Obligations: []string{qaTask}}})
	if err != nil {
		t.Fatal(err)
	}
	if ask.RequestID != requestReceipt.RequestID || !slices.Equal(ask.Validation.Obligations, []string{qaTask}) || !slices.Equal(decision.Event.Decide.Validation.Obligations, []string{qaTask}) {
		t.Fatal("approval did not bind the original failed QA on the submitted request")
	}
	d.fixtureQAResults = nil
	_, run, err = d.f.SubmitConversationControl(host.Call{}, decision)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	d.reopen()
	fresh, fi := d.action("engine.qa.execution.v4")
	if fresh == qaDispatch || fi.Binding.Task == qi.Binding.Task || fi.Binding.Candidate != qi.Binding.Candidate {
		t.Fatal("selected QA did not get fresh execution on the same candidate")
	}
	repeated := executionFor(fi)
	d.business(fresh, nativeExecutionResult(fi, workflow.ValidationResult{Binding: fi.Binding, Status: "PASS", Execution: &repeated}))
	d.drive()
	after := authorizationSnapshot(d)
	waves := after.State.Validation.Waves
	if len(waves) != 2 || waves[1].Status != "COMPLETE" || waves[1].Candidate != source.Candidate || waves[1].AuthorizationRequest != ask.RequestID || waves[1].Targets[qaTask] != nil || !reflect.DeepEqual(waves[1].Targets[gateTask], source.Targets[gateTask]) {
		t.Fatal("retry did not replace only the selected QA while carrying the passing gate")
	}
	if !reflect.DeepEqual(after.State.Results[qaDispatch], before.State.Results[qaDispatch]) || !reflect.DeepEqual(after.State.Results[gate], before.State.Results[gate]) {
		t.Fatal("retry rewrote the original QA or gate result")
	}
}

func TestSameCandidateQARetryPreservesUnselectedGateAndEvidence(t *testing.T) {
	t.Parallel()
	for _, arrival := range []string{"pending", "staged", "completed"} {
		t.Run(arrival, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			qa, qi := d.action("engine.qa.execution.v4")
			report := executionFor(qi)
			d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
			gate, gi := d.gateAction("quality")
			issued, ok := driverState(t, d).WorkerInput(gate, d.f.definition)
			if !ok {
				t.Fatal("original gate has no signed point responsibility")
			}
			gateEvent := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: gate, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "original-gate-result", Validation: &workflow.ValidationResult{Binding: gi.Binding, Status: "PASS", RequirementResults: fixtureGatePointDecisions(issued.RequirementPoints, gi.Gate.Candidate.Identity, nil)}}}
			operation, err := fixtureExecution(t, d.f, gate)
			if err != nil {
				t.Fatal(err)
			}
			if arrival == "staged" {
				gateEvent.Result.Execution = operation.Ref
				if accepted := d.submit(gateEvent); accepted.Status != "STAGED" {
					t.Fatalf("original unpaired gate result: %+v", accepted)
				}
			}
			if arrival == "completed" {
				d.receipt(gate)
				if accepted := d.submit(gateEvent); accepted.Status != "ACCEPTED" {
					t.Fatalf("original gate result: %+v", accepted)
				}
			}
			before := d.run.Validation.Waves[0]
			d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}})
			ask := d.validationAsk("QA_RETRY")
			chosen := decideValidation(d, ask, "approve", qi.Binding.Task.String())
			d.submit(chosen)
			d.reopen()
			d.drive()
			fresh, fi := d.action("engine.qa.execution.v4")
			if fresh == qa || fi.Binding.Task == qi.Binding.Task || fi.Binding.Candidate != qi.Binding.Candidate || len(d.run.Validation.Waves) != 2 {
				t.Fatal("same-snapshot rerun did not create exactly one authorized semantic duty")
			}
			current := d.run.Validation.Waves[1]
			if current.AuthorizationRequest != ask.RequestID || current.Candidate != before.Candidate || len(d.run.AdapterIntents) != 0 {
				t.Fatal("QA retry rematerialized candidate or lost request binding")
			}
			if arrival != "completed" {
				d.receipt(gate)
				if arrival == "staged" {
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
				}
				if arrival == "pending" {
					if accepted := d.submit(gateEvent); accepted.Status != "ACCEPTED" {
						t.Fatalf("original pending gate result: %+v", accepted)
					}
				}
			}
			report = executionFor(fi)
			d.business(fresh, workflow.ValidationResult{Binding: fi.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
			d.reopen()
			d.drive()
			current = d.run.Validation.Waves[1]
			if current.Status != "COMPLETE" || current.Targets[gi.Binding.Task.String()].ResultAction != gate {
				t.Fatalf("rerun failed to retain original gate: %+v", current)
			}
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if snap.State.Results[gate].PayloadDigest != "original-gate-result" || !reflect.DeepEqual(snap.State.Results[qa].Validation.Execution, before.Targets[qi.Binding.Task.String()].Execution) {
				t.Fatal("rerun rewrote original evidence")
			}
		})
	}
}

func TestAbortWaitsForSignedEffectsAndPreservesTerminalEvidence(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, delivery := range []string{"receipt-first", "result-first"} {
		t.Run(delivery, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
			actions := make(map[string]workflow.ValidationInput)
			for id, in := range d.run.ValidationInputs {
				actions[id] = in
			}
			operations := map[string]workflow.ExecutionOperation{}
			var staged workflow.Event
			for id, in := range actions {
				operation, err := fixtureExecution(t, d.f, id)
				if err != nil {
					t.Fatal(err)
				}
				operations[id] = operation
				if delivery == "receipt-first" {
					d.submit(fixtureExecutionFact(t, d.f, operations[id], workflow.ExecutionStarted, "", string(d.eventID())))
				}
				if in.Handler == "engine.development.batch.v6" {
					staged = workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "delivered-development", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "completed development"}}}}
				}
			}

			req := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Stop run"})
			d.submit(req)
			token := ""
			for _, ask := range d.run.PendingAsks {
				if ask.RequestID == string(req.ID) {
					token = ask.Token
				}
			}
			decision := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(req.ID), Token: token, Choice: "abort"}}
			d.submit(decision)
			d.submit(decision)
			d.submit(staged)
			d.reopen()
			d.drive()
			if d.run.Status != "ABORTING" || len(d.run.ValidationInputs) != 0 || driverState(t, d).DevelopmentSnapshot() != "" {
				t.Fatal("abort advanced business before effects were reconciled")
			}
			snapshot, loadErr := d.f.engine.Load()
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			for action, raw := range snapshot.State.Results {
				if _, late := actions[action]; late && raw.Validation != nil && raw.Validation.Development != nil {
					t.Fatal("aborted late development entered effective Results")
				}
			}
			if delivery == "result-first" {
				for id := range actions {
					d.submit(fixtureExecutionFact(t, d.f, operations[id], workflow.ExecutionStarted, "", string(d.eventID())))
				}
				d.drive()
			}
			intents := make(map[string]workflow.HostActionIntent)
			for id, intent := range d.run.AdapterIntents {
				intents[id] = intent
			}
			if len(intents) != len(actions) {
				t.Fatalf("termination intents=%d signed actions=%d", len(intents), len(actions))
			}
			for _, intent := range intents {
				if intent.Terminate == nil {
					t.Fatal("abort issued a business host action")
				}
				operation, err := d.f.ExecutionOperation(intent.Terminate.Execution)
				if err != nil {
					t.Fatal(err)
				}
				ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID()))
				d.submit(ended)
				d.submit(ended)
			}
			d.drive()
			if d.run.Status != "ABORTED" {
				t.Fatalf("abort not terminal: %s", d.run.Status)
			}
			if _, err := os.Stat(filepath.Join(d.f.stateDir, "state.json")); !os.IsNotExist(err) {
				t.Fatalf("active state survived cleanup: %v", err)
			}
			bytes, err := os.ReadFile(filepath.Join(d.f.stateDir, "terminal-summary.json"))
			if err != nil {
				t.Fatal(err)
			}
			var summary TerminalSummary
			if err = json.Unmarshal(bytes, &summary); err != nil {
				t.Fatal(err)
			}
			evidence := summary.Termination
			terminations := 0
			if evidence != nil {
				for _, operation := range operations {
					_, native, err := evidence.Execution(operation.Ref)
					if err != nil || native.Termination() == nil || native.Termination().Cause != workflow.ExecutionInterrupted || native.Reference.Provider == "" {
						t.Fatal("terminal summary lost original native execution", native, err)
					}
					terminations++
				}
			}
			expected, marshalErr := json.Marshal(d.run.Termination)
			actual, actualErr := json.Marshal(evidence)
			if marshalErr != nil || actualErr != nil || string(actual) != string(expected) {
				t.Fatal("terminal artifact differs from complete returned execution evidence")
			}
			if evidence == nil || evidence.Decisions[string(req.ID)].EventID != string(decision.ID) || terminations != len(actions) || evidence.ObsoleteResults[staged.Result.ActionID][0].PayloadDigest != "delivered-development" {
				t.Fatal("terminal cleanup lost original authority or effect evidence")
			}
			d.reopen()
			d.drive()
			again, err := os.ReadFile(filepath.Join(d.f.stateDir, "terminal-summary.json"))
			if err != nil || string(again) != string(bytes) {
				t.Fatal("terminal replay changed summary")
			}
		})
	}
}

func postwaveRepairOffer(t *testing.T, prepared ...*validationDriver) *validationDriver {
	t.Helper()
	var d *validationDriver
	if len(prepared) == 0 {
		d = newValidationDriver(t, "blackbox", "quality")
	} else {
		d = prepared[0]
	}
	d.reviewReady()
	malformed := "normal input validation accepts malformed command"
	for exit := 1; exit < 3; exit++ {
		rejectCandidate(d, malformed)
		repairCandidate(d, exit)
	}
	rejectCandidate(d, malformed, "valid command produces a failing exit status")
	d.reopen()
	d.drive()
	return d
}

// rejectCandidate reports and confirms gate failures of the current candidate.
func rejectCandidate(d *validationDriver, problems ...string) {
	d.t.Helper()
	execution, qi := d.action("engine.qa.execution.v4")
	report := executionFor(qi)
	d.business(execution, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report}))
	gate, gi := d.gateAction("quality")
	var findings []review.Finding
	for _, problem := range problems {
		findings = append(findings, review.Finding{Severity: "P1", Message: problem, SeverityRationale: "accepting malformed command violates the core input contract with no workaround", Requirement: "AC-001", NormalPath: "app run malformed-input", ActualError: "exit status zero instead of input rejection", DeferralImpact: "invalid command remains accepted", Locations: []string{"app.go:1"}})
	}
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: findings})
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	var resolutions []workflow.FindingResolution
	for id, finding := range d.run.Validation.Findings {
		if finding.WaveID == wave.ID {
			resolutions = append(resolutions, workflow.FindingResolution{FindingID: id, Decision: "NEW", RootCause: finding.Raw.Message, Severity: "P1", Reason: "reproduced the current candidate behavior"})
		}
	}
	slices.SortFunc(resolutions, func(a, b workflow.FindingResolution) int {
		return strings.Compare(a.FindingID, b.FindingID)
	})
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: resolutions}}})
	d.drive()
}

func repairCandidate(d *validationDriver, exit int) {
	d.t.Helper()
	id, in := d.action("engine.repair.v7")
	if !d.mockNative {
		body := fmt.Sprintf("package main\nimport \"os\"\nfunc main() { if len(os.Args) < 3 || os.Args[1] != \"run\" || os.Args[2] != \"valid\" { os.Exit(%d) } }\n", exit)
		if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte(body), 0600); err != nil {
			d.t.Fatal(err)
		}
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "repair command validation", AffectedCases: []string{"invalid"}}})
	d.materialize()
	d.materialize()
	d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
}

func TestRepairAuthorizationRetainsValidationAndRepairHistory(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	ask := d.validationAsk("REPAIR")
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	state := snapshot.State
	before, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Detail struct {
			WavesUsed int
			History   []struct {
				Wave                string
				RequirementRevision string
				Generation          uint64
				Candidate           qa.ValidationCandidate
				WaveScope           string
				Status              string
				Counted             bool
				Repair              *workflow.ValidationRepair
				Results             []workflow.WorkerResult
				Checks              []workflow.CheckEvidence
			}
		}
	}
	if err := json.Unmarshal(ask.Validation.Summary, &summary); err != nil {
		t.Fatal(err)
	}
	if len(state.Validation.Waves) != 3 || summary.Detail.WavesUsed != 3 || len(summary.Detail.History) != 2 {
		t.Fatal("extra repair offer does not retain the three actual validation rounds")
	}
	for index, prior := range state.Validation.Waves[:2] {
		history := summary.Detail.History[index]
		if !prior.Counted || prior.Status != "REPAIRED" || history.Wave != prior.ID || history.Candidate != prior.Candidate || history.RequirementRevision != prior.RequirementRevision || history.Generation != prior.Generation || history.Status != prior.Status || history.Counted != prior.Counted || history.WaveScope != string(prior.Scope) || !reflect.DeepEqual(history.Repair, prior.Repair) {
			t.Fatalf("historical round or repair responsibility changed: %+v", history)
		}
		actual := map[string]workflow.WorkerResult{}
		for _, result := range history.Results {
			if _, duplicate := actual[result.ActionID]; duplicate {
				t.Fatal("history duplicated an original result")
			}
			actual[result.ActionID] = result
		}
		for _, target := range prior.Targets {
			if target.ResultAction == "" || !reflect.DeepEqual(actual[target.ResultAction], state.Results[target.ResultAction]) {
				t.Fatalf("original validation evidence changed for %s", target.Task.String())
			}
		}
		repairs := map[string]bool{}
		for action, result := range state.Results {
			v := result.Validation
			if v != nil && v.Binding.WaveID == prior.ID && (v.Development != nil || v.GranularityReview != nil) {
				if !reflect.DeepEqual(actual[action], result) {
					t.Fatalf("original repair plan/member/completion changed for %s", action)
				}
				if v.Development != nil {
					repairs[action] = true
				}
			}
		}
		if len(repairs) == 0 || len(history.Checks) == 0 {
			t.Fatal("actual repair completion or executed check evidence missing")
		}
		for _, check := range history.Checks {
			if !repairs[check.SourceActionID] || check.ExitCode != 0 || check.Error != "" || check.SourceIdentity == "" || check.SourceDigest == "" || check.Stdout.SHA256 == "" || check.Stderr.SHA256 == "" {
				t.Fatalf("repair check does not retain its actual source/exit/streams: %+v", check)
			}
			found := false
			for _, receipt := range state.HostActionReceipts {
				if receipt.AdapterOperation != "op.check" || receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterEvidence == nil {
					continue
				}
				var original workflow.CheckEvidence
				raw, err := json.Marshal(receipt.AdapterEvidence.Values)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &original); err != nil {
					t.Fatal(err)
				}
				found = found || reflect.DeepEqual(check, original)
			}
			if !found {
				t.Fatal("history fabricated check evidence absent from original native receipts")
			}
		}
	}
	reopened, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(reopened.State)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("authorization history display changed the original persisted state")
	}
}

func TestExactWaiverAndQARetryPreserveUnselectedProblems(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	ask := d.validationAsk("REPAIR")
	if len(ask.Validation.Obligations) != 2 {
		t.Fatalf("offered problems=%v", ask.Validation.Obligations)
	}
	first, second := ask.Validation.Obligations[0], ask.Validation.Obligations[1]
	wave := d.run.Validation.Waves[2]
	var qaTarget2, gate *workflow.ValidationTarget
	for _, target := range wave.Targets {
		if target.Kind == "QA" {
			qaTarget2 = target
		} else if target.Kind == "GATE" {
			gate = target
		}
	}
	chosen := decideValidation(d, ask, "waive", first)
	d.submit(chosen)
	d.reopen()
	d.drive()
	current := d.run.Validation.Waves[2]
	if current.Status != "REPAIR" || !reflect.DeepEqual(current.Repair.Problems, []string{second}) || current.Targets[gate.Task.String()].Status != "FAIL" {
		t.Fatal("waiver discarded another problem or changed the raw verdict")
	}
	ask = d.validationAsk("REPAIR")
	decideValidation(d, ask, "retry_qa", qaTarget2.Task.String())
	d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
	d.reopen()
	d.drive()
	id, in := d.action("engine.qa.execution.v4")
	report := executionFor(in)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
	d.reopen()
	d.drive()
	current = d.run.Validation.Waves[3]
	if current.Status != "REPAIR" || !reflect.DeepEqual(current.Repair.Problems, []string{second}) || current.Targets[gate.Task.String()].ResultAction != gate.ResultAction || current.Counted {
		t.Fatalf("QA retry lost a remaining gate obligation or counted the snapshot twice: status=%s repair=%+v gateAction=%s expected=%s counted=%t", current.Status, current.Repair, current.Targets[gate.Task.String()].ResultAction, gate.ResultAction, current.Counted)
	}
	ask = d.validationAsk("REPAIR")
	if !reflect.DeepEqual(ask.Validation.Obligations, []string{second}) {
		t.Fatal("already waived problem was reoffered")
	}
	decideValidation(d, ask, "waive", second)
	d.reopen()
	d.drive()
	current = d.run.Validation.Waves[3]
	current = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	var finalGate *workflow.ValidationTarget
	for _, target := range current.Targets {
		if target.Gate == "quality" {
			finalGate = target
		}
	}
	if current.Status != "COMPLETE" || len(d.run.NotGuaranteed) == 0 || finalGate.Status != "FAIL" {
		t.Fatalf("precise waiver state=%s notGuaranteed=%q gate=%s problems=%v", current.Status, d.run.NotGuaranteed, finalGate.Status, "retained raw failures")
	}
	snap, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.State.Results[gate.ResultAction].Validation.Findings) != 2 {
		t.Fatal("waiver or QA rerun rewrote original findings")
	}
	counted := 0
	for _, w := range d.run.Validation.Waves {
		if w.Counted {
			counted++
		}
	}
	if counted != 3 {
		t.Fatalf("same-candidate rerun changed business count: %d", counted)
	}
}

func completeWaivedCandidate(d *validationDriver) {
	d.t.Helper()
	ask := d.validationAsk("REPAIR")
	decideValidation(d, ask, "waive", ask.Validation.Obligations...)
	d.reopen()
	d.drive()
	for id, in := range d.run.ValidationInputs {
		if in.Handler == "engine.qa.execution.v4" {
			report := executionFor(in)
			d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
		}
	}
	d.reopen()
	d.drive()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	if !snapshot.State.FinalValidationComplete(d.f.definition) || len(d.run.NotGuaranteed) == 0 || d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
		d.t.Fatal("waived candidate did not complete required validation")
	}
}

func TestWaivedProblemCoversItsRepeatsOnRedoneAndAddedWork(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"qa-redo", "gate-redo", "route-addition"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			d := postwaveRepairOffer(t)
			completeWaivedCandidate(d)
			old := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			var qaTarget3, gate *workflow.ValidationTarget
			for _, target := range old.Targets {
				if target.Kind == "QA" {
					qaTarget3 = target
				} else if target.Kind == "GATE" {
					gate = target
				}
			}
			var source *workflow.ValidationFinding
			for _, finding := range d.run.Validation.Findings {
				if finding.WaveID == d.run.DispatchBindings[gate.ResultAction].WaveID && len(finding.History) > 0 {
					source = finding
					break
				}
			}
			if change == "route-addition" {
				d.changeRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
				d.drive()
			} else {
				redo := qaTarget3.ResultAction
				if change == "gate-redo" {
					redo = gate.ResultAction
				}
				priorPlan := driverState(t, d).ReadinessProposal()
				confirmValidationWork(d, redo)
				refreshValidationPlan(d, priorPlan)
				materializeUnchangedCandidate(d, old.Candidate)
				d.reopen()
				d.drive()
			}
			if change == "qa-redo" {
				_, scopeInput := d.action("engine.validation.observation.v3")
				if len(scopeInput.Observation.Scopes) != 1 || scopeInput.Observation.Scopes[0].Mode != qa.ReviewBlackbox {
					t.Fatal("QA redo did not issue its original blackbox scope judgment")
				}
				scope := scopeInput.Observation.Scopes[0]
				d.recordExecutionScope(scope.Mode, scope.ApprovedCases...)
				id, in := d.action("engine.qa.execution.v4")
				report := executionFor(in)
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
				d.reopen()
				d.drive()
				latest := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				if latest.Status != "COMPLETE" || len(d.run.NotGuaranteed) == 0 {
					t.Fatal("unrelated QA redo revoked the explicitly carried gate waiver")
				}
				return
			}
			gateName := "quality"
			if change == "route-addition" {
				gateName = "security"
			}
			id, in := d.gateAction(gateName)
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{*source.Raw}})
			latest := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			var findingID string
			for id, f := range d.run.Validation.Findings {
				if f.WaveID == latest.ID && f.Target == in.Binding.Task.String() {
					findingID = id
				}
			}
			resolution := source.History[len(source.History)-1]
			resolution.FindingID = findingID
			resolution.Decision = "SAME_AS"
			resolution.Supersedes = 0
			d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: latest.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
			requireEffectivePass(t, d)
			if len(d.run.NotGuaranteed) == 0 || d.run.Validation.Findings[findingID].History[0].Inherited != "waived" {
				t.Fatal("a repeat of the waived problem lost the waiver it takes over")
			}
		})
	}
}

func TestRuntimeSkipRetainsExactFailedAttemptWithoutGrantingPass(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	var target string
	var failures []string
	for i := 0; i < attemptLimit; i++ {
		id, in := d.gateAction("quality")
		target = in.Binding.Task.String()
		failures = append(failures, id)
		d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "INVALID"})
		d.drive()
	}
	d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Target: target}, "")
	d.reopen()
	d.drive()
	if d.run.Validation.Waves[0].Targets[target].Status != "DISPOSED" || len(d.run.NotGuaranteed) == 0 {
		t.Fatal("runtime skip was not recorded separately from PASS")
	}
	qa, qi := d.action("engine.qa.execution.v4")
	report := executionFor(qi)
	d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
	d.reopen()
	d.drive()
	if d.run.Validation.Waves[0].Status != "COMPLETE" {
		t.Fatal("independent QA did not complete after exact runtime skip")
	}
	for _, id := range failures {
		if d.run.RejectedResults[id].Payload.Validation.Status != "INVALID" {
			t.Fatal("runtime skip changed invalid-result evidence")
		}
	}
}

func TestAbortReconcilesUnknownIdentitiesBeforeCleanup(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
	var ids []string
	for id := range d.run.PendingActions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	operations := map[string]workflow.ExecutionOperation{}
	for _, id := range ids {
		operation, err := fixtureExecution(t, d.f, id)
		if err != nil {
			t.Fatal(err)
		}
		operations[id] = operation
		fact := executionStarted(t, operation)
		fact.Kind, fact.Reference = workflow.ExecutionStartUncertain, workflow.NativeHandle{}
		fact.Reason = "original creation reply unavailable"
		d.submit(executionEvent(t, fact))
	}
	request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Stop run"})
	d.submit(request)
	token := ""
	for _, ask := range d.run.PendingAsks {
		if ask.RequestID == string(request.ID) {
			token = ask.Token
		}
	}
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: token, Choice: "abort"}})
	d.reopen()
	d.drive()
	if d.run.Status != "ABORTING" || len(d.run.PendingActions) != len(ids) || len(d.run.AdapterIntents) != len(ids) {
		t.Fatal("unknown identity was guessed or retired before reconciliation")
	}
	for _, intent := range d.run.AdapterIntents {
		if intent.Terminate == nil {
			t.Fatal("unknown execution produced a non-stop operation")
		}
		_, native, err := driverState(t, d).Execution(intent.Terminate.Execution)
		if err != nil || native.Reference.Provider != "" || native.Observed == nil || native.Observed.Kind != workflow.ExecutionStartUncertain {
			t.Fatal("unknown stop fabricated a handle or lost its issued locator", native, err)
		}
	}
	for _, id := range ids {
		operation := operations[id]
		d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
		d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
		d.reopen()
	}
	d.drive()
	if d.run.Status != "ABORTED" {
		t.Fatal("unique stopped identities did not finish real abort")
	}
	for _, id := range ids {
		_, native, err := d.run.Termination.Execution(operations[id].Ref)
		if err != nil || native.Reference.Provider != fixtureProvider || native.Termination() == nil || native.Termination().Cause != workflow.ExecutionInterrupted {
			t.Fatal("terminal evidence lost original stopped identity", native, err)
		}
	}
}

func TestAbortSettlesOriginalCandidateReceiptWithoutPromotion(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%t", held), func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
			dev, di := d.action("engine.development.batch.v6")
			design, qi := d.action("engine.qa.design.v6")
			manifest := simpleManifest(qi)
			d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
			id, ri := d.action("engine.qa.review.rationale.v2")
			approved := approvedReview(manifest)
			d.business(id, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
			submitDevelopmentBeforeNativeEffect(t, d, dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented input checks"}})
			var intent workflow.HostActionIntent
			for _, value := range d.run.AdapterIntents {
				if value.Adapter != nil && value.Adapter.Operation == "op.candidate" {
					intent = value
				}
			}
			if intent.Adapter == nil {
				t.Fatal("development has no original candidate effect")
			}
			var params workflow.CandidateParameters
			bytes, _ := json.Marshal(intent.Adapter.Params)
			if err := json.Unmarshal(bytes, &params); err != nil {
				t.Fatal(err)
			}
			if params.Stage != "CHECK_SOURCE" {
				t.Fatal("original edit source was not frozen before its programmed checks")
			}
			state := driverState(t, d)
			candidateFacts, complete, err := d.f.nativeEvidence(state, intent, true)
			if err != nil || !complete || candidateFacts.Candidate == nil {
				t.Fatalf("actual original candidate execution: %v", err)
			}
			evidence := *candidateFacts.Candidate
			values, err := candidateFacts.fields()
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), intent.ActionID, "op.candidate", d.host(), intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusExecuted, "", "", values)
			if err != nil {
				t.Fatal(err)
			}
			if held {
				request := testkit.RequestEvent(d.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
				d.submit(request)
				d.submit(receipt)
			}
			request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Stop run"})
			_, d.run, err = submitDirectUser(t, d.f, request)
			if err != nil {
				t.Fatal(err)
			}
			token := ""
			for _, ask := range d.run.PendingAsks {
				if ask.RequestID == string(request.ID) {
					token = ask.Token
				}
			}
			_, d.run, err = submitDirectUser(t, d.f, workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: token, Choice: "abort"}})
			if err != nil {
				t.Fatal(err)
			}
			if !held {
				if original, pending := d.run.AdapterIntents[intent.ActionID]; d.run.Status != "ABORTING" || !pending || !reflect.DeepEqual(original, intent) {
					t.Fatal("unreceipted candidate effect was discarded")
				}
				d.submit(receipt)
			}
			d.submit(receipt)
			d.completeWorkerTerminations()
			d.reopen()
			d.drive()
			if d.run.Status != "ABORTED" || d.run.Termination.Validation.Candidate != nil || driverState(t, d).DevelopmentSnapshot() != "" || len(d.run.Termination.PendingHostActions) != 0 {
				t.Fatal("abort promoted candidate or left its effect unsettled")
			}
			observed := d.run.Termination.HostActionReceipts[intent.ActionID]
			if observed.PayloadDigest != intent.PayloadDigest || observed.AdapterEvidence.Values["identity"] != evidence.Identity {
				t.Fatal("terminal summary lost original candidate receipt values")
			}
		})
	}
}

func qaModeAction(d *validationDriver, handler string, mode qa.ReviewKind) (string, workflow.ValidationInput) {
	d.t.Helper()
	for i := 0; i < 2; i++ {
		for id, in := range d.run.ValidationInputs {
			if in.Handler == handler && in.Manifest.Binding.ReviewKind == mode {
				return id, in
			}
		}
		if i == 0 {
			d.drive()
		}
	}
	d.t.Fatalf("missing %s for %s", handler, mode)
	return "", workflow.ValidationInput{}
}

func TestCaseSetWaiverKeepsOtherModesStrictAndExpiresOnThaw(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "whitebox", "quality")
	dev, di := d.action("engine.development.batch.v6")
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.materialize()
	d.materialize()
	exhaustCaseReview(d)
	waiveCaseSet(d)
	d.reopen()
	d.drive()
	if d.run.Validation.Candidate != nil || len(d.run.Validation.Waves) != 0 {
		t.Fatal("one mode waiver bypassed another mode's review")
	}
	id, in := qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	manifest := in.Manifest
	manifest.Cases = []qa.AcceptanceCase{{CaseID: "white-valid", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input succeeds"}, {CaseID: "white-invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input is rejected"}}
	manifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-valid"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-invalid"}}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	id, in = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewWhitebox)
	approved := approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
	d.materialize()
	id, in = qaModeAction(d, "engine.qa.execution.v4", qa.ReviewWhitebox)
	for _, entry := range in.Whitelist.Entries {
		if entry.ReviewKind != qa.ReviewWhitebox {
			t.Fatal("unapproved waived cases leaked into another mode whitelist")
		}
	}
	report := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.drive()
	if d.run.Validation.Waves[0].Status != "COMPLETE" || len(d.run.NotGuaranteed) == 0 {
		t.Fatal("mixed reviewed/waived modes did not complete faithfully")
	}
	d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
	d.reopen()
	d.drive()
	id, in = qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	m := in.Manifest
	m.Cases[0].Preconditions += "; initialize current command input"
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
	id, in = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	if d.run.Validation.Candidate != nil {
		t.Fatal("old waiver approved a changed case-set")
	}
	approved = approvedReview(in.Manifest)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
	d.drive()
	if d.run.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
		t.Fatal("explicit artifact correction required a duplicate authorization")
	}
}

// A repair first issued after a QA retry keeps that actual wave and its evidence.
func TestRepairAuthorizationAfterQARetryKeepsIssuedWave(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	ask := d.validationAsk("REPAIR")
	if len(ask.Validation.Obligations) != 2 {
		t.Fatalf("offered problems=%v", ask.Validation.Obligations)
	}
	first, second := ask.Validation.Obligations[0], ask.Validation.Obligations[1]
	wave := d.run.Validation.Waves[2]
	var qaTarget4, gate *workflow.ValidationTarget
	for _, target := range wave.Targets {
		if target.Kind == "QA" {
			qaTarget4 = target
		} else if target.Kind == "GATE" {
			gate = target
		}
	}
	chosen := decideValidation(d, ask, "waive", first)
	d.submit(chosen)
	d.reopen()
	d.drive()
	current := d.run.Validation.Waves[2]
	if current.Status != "REPAIR" || !reflect.DeepEqual(current.Repair.Problems, []string{second}) || current.Targets[gate.Task.String()].Status != "FAIL" {
		t.Fatal("waiver discarded another problem or changed the raw verdict")
	}
	ask = d.validationAsk("REPAIR")
	decideValidation(d, ask, "retry_qa", qaTarget4.Task.String())
	d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
	d.reopen()
	d.drive()
	id, in := d.action("engine.qa.execution.v4")
	report := executionFor(in)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
	d.reopen()
	d.drive()
	current = d.run.Validation.Waves[3]
	if current.Status != "REPAIR" || !reflect.DeepEqual(current.Repair.Problems, []string{second}) || current.Targets[gate.Task.String()].ResultAction != gate.ResultAction || current.Counted {
		t.Fatalf("QA retry lost a remaining gate obligation or counted the snapshot twice: status=%s repair=%+v gateAction=%s expected=%s counted=%t", current.Status, current.Repair, current.Targets[gate.Task.String()].ResultAction, gate.ResultAction, current.Counted)
	}
	ask = d.validationAsk("REPAIR")
	if !reflect.DeepEqual(ask.Validation.Obligations, []string{second}) {
		t.Fatal("already waived problem was reoffered")
	}
	issuedWave := current.ID
	decideValidation(d, ask, "approve")
	d.reopen()
	d.drive()
	id, in = d.action("engine.repair.v7")
	if in.Binding.WaveID != issuedWave || in.Repair == nil || !reflect.DeepEqual(in.Repair.Obligation.Problems, []string{second}) {
		t.Fatalf("newly issued repair changed its current obligation: binding=%+v intendedWave=%s input=%+v", in.Binding, issuedWave, in.Repair)
	}
	// The material handed to the executor lists only the problem this repair
	// owes; the waived problem's finding stays as evidence marked waived.
	material, err := readWorkerMaterial(d.issuedMaterial(id))
	if err != nil {
		t.Fatal(err)
	}
	sections, err := worker.ContextSections(material.Input)
	if err != nil {
		t.Fatal(err)
	}
	if len(sections["problems"]) != 1 || len(sections["findings"]) != len(in.Repair.Findings) {
		t.Fatalf("executor material lists problems beyond its obligation: %v", sections["problems"])
	}
	owed := sections["problems"][0].(map[string]any)["findings"].([]int)
	shownWaived := false
	for i, shown := range sections["findings"] {
		history := in.Repair.Findings[i].History
		problem, disposition := history[len(history)-1].ProblemID, shown.(map[string]any)["disposition"]
		switch {
		case problem == second && (disposition != "repair" || !slices.Contains(owed, i+1)):
			t.Fatalf("owed finding %d is shown as %v, owed=%v", i+1, disposition, owed)
		case problem == first && (disposition != "waived" || slices.Contains(owed, i+1)):
			t.Fatalf("waived finding %d is shown as %v, owed=%v", i+1, disposition, owed)
		case problem != second && (disposition == "repair" || slices.Contains(owed, i+1)):
			t.Fatalf("finding %d of another problem is shown as owed: %v", i+1, disposition)
		}
		shownWaived = shownWaived || problem == first
	}
	if !shownWaived {
		t.Fatal("the waived problem's finding was dropped from the evidence")
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "repair input validation", AffectedCases: []string{"invalid"}}})
	d.reopen()
	d.drive()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	result, found := snapshot.State.Results[id]
	if !found || result.Validation == nil || result.Validation.Binding != in.Binding {
		t.Fatal("completed repair lost its actual signed input after recovery")
	}
}

func authorizationSnapshot(d *validationDriver) workflow.Snapshot {
	d.t.Helper()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	return snapshot
}

func repairOfferQA(d *validationDriver, ask PendingAskFace) *workflow.ValidationTarget {
	d.t.Helper()
	for _, wave := range d.run.Validation.Waves {
		if wave.ID == ask.Validation.Binding.WaveID {
			for _, target := range wave.Targets {
				if target.Kind == "QA" {
					return target
				}
			}
		}
	}
	d.t.Fatal("repair offer must display a real source QA target")
	return nil
}

// repeatRepairQA repeats the QA at the user's own request while the repair
// question stays open.
func repeatRepairQA(d *validationDriver) {
	d.t.Helper()
	qa := repairOfferQA(d, d.validationAsk("REPAIR"))
	d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}})
	decideValidation(d, d.validationAsk("QA_RETRY"), "approve", qa.Task.String())
	d.reopen()
	d.drive()
}

func assertResolvedAuthorization(d *validationDriver, prior workflow.PendingAsk, choice workflow.Event) {
	d.t.Helper()
	after := authorizationSnapshot(d)
	retired := after.State.PendingAsks[prior.RequestID]
	if !retired.Resolved || after.State.Decisions[prior.RequestID].EventID != string(choice.ID) || after.State.Decisions[prior.RequestID].Choice != choice.Decide.Choice {
		d.t.Fatal("choice lost its resolved request or actual decision")
	}
	retired.Resolved = prior.Resolved
	if !reflect.DeepEqual(retired, prior) || !reflect.DeepEqual(after.State.Decisions[prior.RequestID].Validation, choice.Decide.Validation) {
		d.t.Fatal("accepted choice rewrote the original request or typed decision")
	}
}

func assertAuthorizationReplay(d *validationDriver, event workflow.Event) {
	d.t.Helper()
	d.reopen()
	d.drive()
	before := authorizationSnapshot(d)
	d.submit(event)
	d.reopen()
	d.drive()
	if after := authorizationSnapshot(d); !reflect.DeepEqual(after, before) {
		d.t.Fatal("recorded choice replay or reopen changed business facts")
	}
	type outcome struct{ err error }
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		reader, err := testDependencies().Open(d.f.root, d.run.RunID)
		if err != nil {
			d.t.Fatal(err)
		}
		go func() {
			if d.mockNative {
				copy := *d
				copy.f = reader
				copy.drive()
				results <- outcome{}
				return
			}
			_, err := reader.Drive()
			results <- outcome{err}
		}()
	}
	for i := 0; i < 2; i++ {
		if result := <-results; result.err != nil {
			d.t.Fatal(result.err)
		}
	}
	if after := authorizationSnapshot(d); !reflect.DeepEqual(after, before) {
		d.t.Fatal("concurrent drive duplicated authorization, work or evidence")
	}
}

func TestRepairChoicesWhileFreshQAIsPending(t *testing.T) {
	t.Parallel()
	for _, choice := range []string{"approve", "waive", "retry_qa"} {
		t.Run(choice, func(t *testing.T) {
			t.Parallel()
			d := postwaveRepairOffer(t)
			repeatRepairQA(d)
			d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
			qaAction, qaInput := d.action("engine.qa.execution.v4")
			d.receipt(qaAction)
			d.reopen()
			d.drive()
			ask := d.validationAsk("REPAIR")
			for _, legal := range []string{"approve", "waive", "retry_qa"} {
				if !slices.ContainsFunc(ask.Options, func(option workflow.AskOption) bool { return string(option.ID) == legal }) {
					t.Fatalf("pending QA lost legal displayed choice %s", legal)
				}
			}
			if ask.Validation.Target == qaInput.Binding.WaveID || len(ask.Validation.Obligations) != 2 {
				t.Fatal("fixture must have an older owed repair and two displayed problems")
			}
			before := authorizationSnapshot(d)
			var selected []string
			if choice == "waive" {
				selected = []string{ask.Validation.Obligations[0]}
			} else if choice == "retry_qa" {
				selected = []string{repairOfferQA(d, ask).Task.String()}
			}
			event := decideValidation(d, ask, choice, selected...)
			assertResolvedAuthorization(d, before.State.PendingAsks[ask.RequestID], event)
			after := authorizationSnapshot(d)
			if !reflect.DeepEqual(before.State.Validation.Findings, after.State.Validation.Findings) || !reflect.DeepEqual(before.State.Results, after.State.Results) {
				t.Fatal("authorization changed actual findings or completed results")
			}
			if choice == "retry_qa" {
				if _, retired := after.State.ObsoleteActions[qaAction]; !retired {
					t.Fatal("retry did not retire the actual current selected QA")
				}
				d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
				fresh, input := d.action("engine.qa.execution.v4")
				if fresh == qaAction || input.Binding.Task == qaInput.Binding.Task || input.Binding.Candidate != qaInput.Binding.Candidate {
					t.Fatal("retry reused the selected execution or changed candidate")
				}
			} else {
				assertOriginalExecutionFacts(t, before.State, after.State, qaAction)
				if !reflect.DeepEqual(before.State.DispatchBindings[qaAction], after.State.DispatchBindings[qaAction]) || after.State.PendingActions()[qaAction].ActionID != qaAction {
					t.Fatal("repair choice cancelled or changed unselected running QA")
				}
				problems := slices.Clone(ask.Validation.Obligations)
				if choice == "waive" {
					problems = problems[1:]
					current := d.validationAsk("REPAIR")
					if !reflect.DeepEqual(current.Validation.Obligations, problems) {
						t.Fatal("partial waiver did not project the exact remaining problem")
					}
					decideValidation(d, current, "approve")
				}
				_, input := d.action("engine.repair.v7")
				if input.Binding.WaveID != ask.Validation.Binding.WaveID || !reflect.DeepEqual(input.Repair.Obligation.Problems, problems) {
					t.Fatal("actual signed repair input differs from current displayed obligations")
				}
			}
			assertAuthorizationReplay(d, event)
		})
	}
}

func TestQARetryReplacesSelectedExecution(t *testing.T) {
	t.Parallel()
	for _, life := range []string{"unissued", "running", "awaiting-result", "completed"} {
		t.Run(life, func(t *testing.T) {
			t.Parallel()
			d := postwaveRepairOffer(t)
			repeatRepairQA(d)
			var operation workflow.ExecutionOperation
			var action string
			var input workflow.ValidationInput
			if life != "unissued" {
				d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
				action, input = d.action("engine.qa.execution.v4")
				d.receipt(action)
				var err error
				operation, err = fixtureExecution(t, d.f, action)
				if err != nil {
					t.Fatal(err)
				}
			}
			if life == "awaiting-result" {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			} else if life == "completed" {
				report := executionFor(input)
				d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
			}
			d.reopen()
			d.drive()
			ask := d.validationAsk("REPAIR")
			before := authorizationSnapshot(d)
			projection := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			if life == "awaiting-result" {
				_, execution, err := before.State.Execution(operation.Ref)
				if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionCompleted || before.State.Results[action].ActionID != "" {
					t.Fatal("fixture did not retain finished native execution awaiting its business result", execution, err)
				}
			}
			if life == "unissued" {
				for _, in := range d.run.ValidationInputs {
					if in.Handler == "engine.qa.execution.v4" {
						t.Fatal("unissued QA already has an actual execution")
					}
				}
			}
			event := decideValidation(d, ask, "retry_qa", repairOfferQA(d, ask).Task.String())
			assertResolvedAuthorization(d, before.State.PendingAsks[ask.RequestID], event)
			after := authorizationSnapshot(d)
			current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			if current.AuthorizationRequest != ask.RequestID || current.Counted || current.Candidate != projection.Candidate {
				t.Fatal("retry lost request authority or counted the same candidate again")
			}
			for key, target := range projection.Targets {
				if target.Kind != "QA" && !reflect.DeepEqual(current.Targets[key], target) {
					t.Fatal("retry replaced unselected current gate evidence")
				}
			}
			if action != "" {
				assertOriginalExecutionFacts(t, before.State, after.State, action)
				if !reflect.DeepEqual(before.State.DispatchBindings[action], after.State.DispatchBindings[action]) || before.State.DispatchIssueRevisions[action] != after.State.DispatchIssueRevisions[action] {
					t.Fatal("replacement rewrote actual dispatch identity or receipt")
				}
				if life == "completed" {
					if !reflect.DeepEqual(before.State.Results[action], after.State.Results[action]) {
						t.Fatal("retry erased a completed selected result")
					}
					if _, retired := after.State.ObsoleteActions[action]; retired {
						t.Fatal("completed execution was retired as still live")
					}
				} else {
					retired, found := after.State.ObsoleteActions[action]
					if !found || retired.Task != input.Binding.Task {
						t.Fatal("retry left selected actual execution active")
					}
					if life == "awaiting-result" && retired.AttemptID != operation.Ref.AttemptID {
						t.Fatal("retirement lost known ended attempt identity")
					}
					if _, ended := after.State.EndedAttempts()[input.Binding.Task]; ended {
						t.Fatal("selected awaiting result remains reusable")
					}
				}
			}
			d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
			fresh, freshInput := d.action("engine.qa.execution.v4")
			if fresh == action || freshInput.Binding.Task == input.Binding.Task {
				t.Fatal("fresh QA continued a replaced execution")
			}
			if action != "" {
				if life == "completed" {
					raw := before.State.Results[action]
					accepted := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: raw.Execution, SourceResult: raw.SourceResult, ActionID: action, Provider: raw.Provider, Outcome: raw.Outcome, PayloadDigest: raw.PayloadDigest, Validation: raw.Validation}})
					if accepted.Status != "DUPLICATE" {
						t.Fatal("completed original result cannot be replayed exactly")
					}
				} else {
					report := executionFor(input)
					accepted := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: action, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "selected-qa-late-result", Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"}}})
					late := authorizationSnapshot(d)
					if accepted.Status != "OBSOLETE_RESULT" || len(late.State.ObsoleteResults[action]) != 1 || late.State.ObsoleteResults[action][0].Validation.Binding != input.Binding || late.State.ObsoleteResults[action][0].PayloadDigest != "selected-qa-late-result" {
						t.Fatal("late selected result was not retained solely as its original obsolete fact")
					}
					if _, effective := late.State.Results[action]; effective {
						t.Fatal("obsolete QA became an effective result")
					}
				}
			}
			report := executionFor(freshInput)
			d.business(fresh, workflow.ValidationResult{Binding: freshInput.Binding, Status: "PASS", Execution: &report, Tool: "app-v1", Environment: "isolated-project"})
			assertAuthorizationReplay(d, event)
		})
	}
}

func TestWaiverKeepsFreshQAResultsInTheirOwnResponsibility(t *testing.T) {
	t.Parallel()
	for _, extent := range []string{"partial", "all"} {
		for _, verdict := range []string{"PASS", "FAIL"} {
			t.Run(extent+"/"+verdict, func(t *testing.T) {
				t.Parallel()
				d := postwaveRepairOffer(t)
				if verdict == "FAIL" {
					d.fixtureQAResults = map[string]workflow.CheckEvidence{"invalid": {ExitCode: 0, StdoutText: "malformed command exits successfully on this fresh execution"}}
				}
				repeatRepairQA(d)
				d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
				qaDispatch3, input := d.action("engine.qa.execution.v4")
				d.receipt(qaDispatch3)
				ask := d.validationAsk("REPAIR")
				before := authorizationSnapshot(d)
				selected := slices.Clone(ask.Validation.Obligations)
				var remaining []string
				if extent == "partial" {
					remaining = selected[1:]
					selected = selected[:1]
				}
				event := decideValidation(d, ask, "waive", selected...)
				assertResolvedAuthorization(d, before.State.PendingAsks[ask.RequestID], event)
				afterWaive := authorizationSnapshot(d)
				if extent == "all" && afterWaive.State.Tasks[ask.Validation.Binding.Task].Status != workflow.TaskTerminal {
					t.Fatal("whole waiver resolved only the request, leaving its unsigned task owed")
				}
				if _, live := afterWaive.State.PendingActions()[qaDispatch3]; !live {
					t.Fatal("waiver cancelled unselected fresh QA")
				}
				report := executionFor(input)
				if verdict == "FAIL" {
					failed := false
					for i := range report.Records {
						if report.Records[i].CaseID == "invalid" && report.Records[i].Provenance == qa.ProvenanceExecuted {
							report.Records[i].Result = qa.ExecutedFail
							report.Records[i].Comparison = "specified invalid-input oracle requires rejection"
							failed = true
						}
					}
					if !failed {
						t.Fatal("fixture must fail a newly executed case, never an inherited row")
					}
				}
				d.business(qaDispatch3, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: verdict, Execution: &report}))
				if verdict == "FAIL" {
					found := false
					for id, finding := range d.run.Validation.Findings {
						if finding.ExecutionFailure != nil && finding.ExecutionFailure.ResultAction == qaDispatch3 {
							resolution := executionFailureResolution(id)
							resolution.RootCause = "fresh execution exposes an independent malformed-command parser failure"
							d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: input.Binding.WaveID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
							finding = d.run.Validation.Findings[id]
							if len(finding.History) != 1 || slices.Contains(ask.Validation.Obligations, finding.History[0].ProblemID) {
								t.Fatal("new QA failure did not retain independent source responsibility")
							}
							remaining = append(remaining, finding.History[0].ProblemID)
							found = true
						}
					}
					if !found {
						t.Fatal("fresh actual FAIL did not create its execution finding")
					}
				}
				d.reopen()
				d.drive()
				slices.Sort(remaining)
				current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				after := authorizationSnapshot(d)
				for id, result := range before.State.Results {
					if !reflect.DeepEqual(after.State.Results[id], result) {
						t.Fatal("waiver or fresh result rewrote original completed evidence")
					}
				}
				for id, finding := range before.State.Validation.Findings {
					if !reflect.DeepEqual(after.State.Validation.Findings[id], finding) {
						t.Fatal("waiver or fresh result rewrote original failure facts")
					}
				}
				if after.State.Results[qaDispatch3].Validation.Binding != input.Binding || !reflect.DeepEqual(after.State.Results[qaDispatch3].Validation.Execution, &report) || !reflect.DeepEqual(after.State.Decisions[ask.RequestID], afterWaive.State.Decisions[ask.RequestID]) {
					t.Fatal("actual fresh result or waiver decision lost its complete content")
				}
				d.fixtureQAResults = nil
				if len(remaining) > 0 {
					if current.Repair == nil || current.Repair.Task != ask.Validation.Binding.Task || !reflect.DeepEqual(current.Repair.Problems, remaining) || current.Counted {
						t.Fatal("fresh result lost unique unsigned plan or exact unwaived obligations")
					}
					offer := d.validationAsk("REPAIR")
					if !reflect.DeepEqual(offer.Validation.Obligations, remaining) {
						t.Fatal("repair authorization omits remaining or fresh obligations")
					}
					decideValidation(d, offer, "approve")
					repair, repairInput := d.action("engine.repair.v7")
					if repairInput.Binding.Task != ask.Validation.Binding.Task || repairInput.Binding.WaveID != current.ID || !reflect.DeepEqual(repairInput.Repair.Obligation.Problems, remaining) {
						t.Fatal("actual repair input differs from unique current plan")
					}
					result := gateRepairResult(repairInput)
					d.business(repair, result)
					if result.Binding.PureP2 {
						d.verifyRepair(result)
					}
					d.reopen()
					d.drive()
					completed := authorizationSnapshot(d).State.Results[repair]
					if !reflect.DeepEqual(completed.Validation, &result) {
						t.Fatal("persisted repair result lost its signed input or development evidence")
					}
				} else {
					d.reopen()
					d.drive()
					current = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
					if current.Status != "COMPLETE" || len(d.run.NotGuaranteed) == 0 || authorizationSnapshot(d).State.Tasks[ask.Validation.Binding.Task].Status != workflow.TaskTerminal {
						t.Fatal("whole waiver with fresh PASS failed to complete required validation as not guaranteed")
					}
				}
				assertAuthorizationReplay(d, event)
			})
		}
	}
}

func TestRepairIssueRemainsBoundWhileFreshQAResultArrives(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	repeatRepairQA(d)
	d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
	qa, qaInput := d.action("engine.qa.execution.v4")
	d.receipt(qa)
	ask := d.validationAsk("REPAIR")
	event := decideValidation(d, ask, "approve")
	repair, input := d.action("engine.repair.v7")
	d.receipt(repair)
	before := authorizationSnapshot(d)
	report := executionFor(qaInput)
	d.business(qa, nativeExecutionResult(qaInput, workflow.ValidationResult{Binding: qaInput.Binding, Status: "PASS", Execution: &report}))
	d.reopen()
	d.drive()
	after := authorizationSnapshot(d)
	actual, actualInput := d.action("engine.repair.v7")
	if actual != repair || !reflect.DeepEqual(actualInput, input) || after.State.DispatchBindings[repair] != before.State.DispatchBindings[repair] || after.State.DispatchIssueRevisions[repair] != before.State.DispatchIssueRevisions[repair] || !reflect.DeepEqual(after.State.PendingAsks[ask.RequestID], before.State.PendingAsks[ask.RequestID]) || !reflect.DeepEqual(after.State.Decisions[ask.RequestID], before.State.Decisions[ask.RequestID]) {
		t.Fatal("fresh QA result moved an already signed repair, request or decision")
	}
	result := gateRepairResult(input)
	d.business(repair, result)
	if result.Binding.PureP2 {
		d.verifyRepair(result)
	}
	d.reopen()
	d.drive()
	if !reflect.DeepEqual(authorizationSnapshot(d).State.Results[repair].Validation, &result) {
		t.Fatal("signed repair completion lost its exact original input and evidence")
	}
	assertAuthorizationReplay(d, event)
}

func TestDeclinedRepairExtensionOffersDisposition(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	prepared := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
	d := postwaveRepairOffer(t, prepared)
	ask := d.validationAsk("REPAIR")
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "decline",
	}})
	d.drive()
	disposition := d.validationAsk("VALIDATION_DETAIL_DISPOSITION")
	if disposition.Validation.Target != ask.Validation.Binding.WaveID || !slices.Equal(disposition.Validation.Obligations, ask.Validation.Obligations) {
		t.Fatal("declining an extra round lost the outstanding repair obligations")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	_, err = settings.EditConfiguration(root, home, "project", "验证", nil, func(c *settings.Configuration) error {
		c.RoundLimits = map[string]int{"repair": 4}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.drive()
	_, repair := d.action("engine.repair.v7")
	if repair.Binding.Task != ask.Validation.Binding.Task || len(d.run.PendingAsks) != 0 {
		t.Fatal("raising the limit did not release the original repair", d.run.PendingAsks)
	}
}

func TestPendingRepairControlChoicesKeepTheirOwnEffects(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, choice := range []string{"decline", "requirement", "abort"} {
		t.Run(choice, func(t *testing.T) {
			t.Parallel()
			var d *validationDriver
			if choice == "abort" {
				root := t.TempDir()
				base := snapshotRepoCommits(t, root)[0]
				prepared := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
				d = postwaveRepairOffer(t, prepared)
			} else {
				d = postwaveRepairOffer(t)
			}
			repeatRepairQA(d)
			d.recordExecutionScope(qa.ReviewBlackbox, "invalid")
			qa, _ := d.action("engine.qa.execution.v4")
			d.receipt(qa)
			ask := d.validationAsk("REPAIR")
			before := authorizationSnapshot(d)
			var event workflow.Event
			if choice == "decline" {
				event = workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "decline"}}
				d.submit(event)
			} else {
				event = decideValidation(d, ask, choice)
			}
			assertResolvedAuthorization(d, before.State.PendingAsks[ask.RequestID], event)
			if choice == "requirement" {
				var request PendingAskFace
				for _, pending := range d.run.PendingAsks {
					if pending.Control == workflow.ControlRequestRequirementChange {
						request = pending
					}
				}
				if request.RequestID == "" {
					t.Fatal("requirement choice did not create its actual confirmation request")
				}
				d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.RequestID), Token: request.Token, Choice: "abort"}})
				if authorizationSnapshot(d).State.RequirementRevision() != before.State.RequirementRevision() {
					t.Fatal("cancelled requirement changed approved requirement")
				}
			}
			if choice != "abort" {
				after := authorizationSnapshot(d)
				if after.State.Tasks[ask.Validation.Binding.Task].Status == workflow.TaskTerminal || !reflect.DeepEqual(after.State.Results, before.State.Results) {
					t.Fatal("control choice fabricated repair completion or rewrote results")
				}
				for _, in := range d.run.ValidationInputs {
					if in.Handler == "engine.repair.v7" {
						t.Fatal("decline or requirement granted repair authorization")
					}
				}
				assertAuthorizationReplay(d, event)
				return
			}
			intents := make(map[string]workflow.HostActionIntent)
			for id, intent := range d.run.AdapterIntents {
				intents[id] = intent
			}
			if len(intents) == 0 || d.run.Status != "ABORTING" {
				t.Fatal("abort did not enter actual termination lifecycle")
			}
			for _, intent := range intents {
				if intent.Terminate == nil {
					t.Fatal("abort emitted a business adapter action")
				}
				operation, err := d.f.ExecutionOperation(intent.Terminate.Execution)
				if err != nil {
					t.Fatal(err)
				}
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			}
			run, err := d.f.Drive()
			if err != nil {
				t.Fatal(err)
			}
			d.run = run
			if d.run.Status != "ABORTED" {
				t.Fatal("abort did not complete actual cleanup")
			}
			path := filepath.Join(d.f.stateDir, "terminal-summary.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var summary TerminalSummary
			if err := json.Unmarshal(raw, &summary); err != nil {
				t.Fatal(err)
			}
			if summary.Termination == nil || summary.Termination.Decisions[ask.RequestID].EventID != string(event.ID) || !reflect.DeepEqual(summary.Termination.Decisions[ask.RequestID].Validation, event.Decide.Validation) {
				t.Fatal("terminal artifact lost actual original decision content")
			}
			d.reopen()
			d.run, err = d.f.Drive()
			if err != nil {
				t.Fatal(err)
			}
			again, err := os.ReadFile(path)
			if err != nil || !reflect.DeepEqual(raw, again) {
				t.Fatal("terminal reopen rewrote durable termination evidence")
			}
		})
	}
}

func TestValidationRemedyChoicesRefreshBeforeFreshnessBinding(t *testing.T) {
	t.Parallel()
	d := postwaveRepairOffer(t)
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY", Target: wave.ID}}})
	prior := d.validationAsk("QA_RETRY")
	if !slices.ContainsFunc(prior.Options, func(option workflow.AskOption) bool { return option.ID == "approve" }) {
		t.Fatal("current QA retry initially has no legal approval")
	}
	priorPosition := slices.IndexFunc(d.run.PendingAsks, func(p PendingAskFace) bool { return p.RequestID == prior.RequestID }) + 1
	scope := &ValidationControlInput{Obligations: prior.Targets["approve"][:1]}
	approval, err := d.f.PrepareCurrentControl(ControlInput{Ask: priorPosition, Choice: "approve", Validation: scope})
	if err != nil {
		t.Fatal(err)
	}
	before := authorizationSnapshot(d)
	ask := d.validationAsk("REPAIR")
	decideValidation(d, ask, "approve")
	d.action("engine.repair.v7")
	after := authorizationSnapshot(d)
	retired := after.State.PendingAsks[prior.RequestID]
	if !retired.Resolved {
		t.Fatal("commit refreshed the old QA retry despite an in-flight repair")
	}
	retired.Resolved = false
	if !reflect.DeepEqual(retired, before.State.PendingAsks[prior.RequestID]) {
		t.Fatal("choice replacement rewrote the retired request evidence")
	}
	if _, decision := after.State.Decisions[prior.RequestID]; decision {
		t.Fatal("choice replacement fabricated user authorization")
	}
	current := d.validationAsk("QA_RETRY")
	if current.RequestID == prior.RequestID || current.Token == "" || len(current.Options) != 1 || current.Options[0].ID != "decline" || len(current.Validation.Obligations) != 0 {
		t.Fatal("current QA retry does not expose only its actual legal choice")
	}
	if _, _, err := d.f.SubmitConversationControl(host.Call{}, approval); err == nil || !reflect.DeepEqual(authorizationSnapshot(d), after) {
		t.Fatal("retired choices were accepted or changed state")
	}
	currentPosition := slices.IndexFunc(d.run.PendingAsks, func(p PendingAskFace) bool { return p.RequestID == current.RequestID }) + 1
	if _, err := d.f.PrepareCurrentControl(ControlInput{Ask: currentPosition, Choice: "approve", Validation: scope}); err == nil {
		t.Fatal("public control accepted the prior approval when no QA could be retried")
	}
	d.reopen()
	d.drive()
	if again := d.validationAsk("QA_RETRY"); again.RequestID != current.RequestID || !reflect.DeepEqual(again.Options, current.Options) {
		t.Fatal("drive refreshed an ineligible choice or duplicated its request")
	}
}

func prepareBothQAModes(d *validationDriver) {
	d.t.Helper()
	dev, devInput := d.action("engine.development.batch.v6")
	d.business(dev, workflow.ValidationResult{Binding: devInput.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.materialize()
	d.materialize()
	black, blackInput := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	blackManifest := simpleManifest(blackInput)
	d.business(black, workflow.ValidationResult{Binding: blackInput.Binding, Status: "PASS", Manifest: &blackManifest})
	black, blackInput = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	blackReview := approvedReview(blackManifest)
	d.business(black, workflow.ValidationResult{Binding: blackInput.Binding, Status: "PASS", Review: &blackReview})
	white, whiteInput := qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	whiteManifest := whiteInput.Manifest
	whiteManifest.Cases = []qa.AcceptanceCase{{CaseID: "white-valid", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input succeeds"}, {CaseID: "white-invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input is rejected"}}
	whiteManifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-valid"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-invalid"}}
	d.business(white, workflow.ValidationResult{Binding: whiteInput.Binding, Status: "PASS", Manifest: &whiteManifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	white, whiteInput = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewWhitebox)
	whiteReview := approvedReview(whiteManifest)
	d.business(white, workflow.ValidationResult{Binding: whiteInput.Binding, Status: "PASS", Review: &whiteReview})
	d.materialize()
}

func TestQARetryKeepsUnselectedQADispatch(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "whitebox", "quality")
	prepareBothQAModes(d)
	black, blackInput := qaModeAction(d, "engine.qa.execution.v4", qa.ReviewBlackbox)
	white, whiteInput := qaModeAction(d, "engine.qa.execution.v4", qa.ReviewWhitebox)
	d.receipt(white)
	before := authorizationSnapshot(d)
	whitePending := d.run.PendingActions[white]
	d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}})
	ask := d.validationAsk("QA_RETRY")
	if !slices.Equal(ask.Validation.Obligations, []string{blackInput.Binding.Task.String(), whiteInput.Binding.Task.String()}) {
		t.Fatalf("retry obligations do not expose both QA modes in stable order: %v", ask.Validation.Obligations)
	}
	event := decideValidation(d, ask, "approve", blackInput.Binding.Task.String())
	after := authorizationSnapshot(d)
	assertOriginalExecutionFacts(t, before.State, after.State, white)
	if !reflect.DeepEqual(d.run.PendingActions[white], whitePending) || !reflect.DeepEqual(d.run.ValidationInputs[white], whiteInput) || before.State.DispatchBindings[white] != after.State.DispatchBindings[white] || before.State.DispatchIssueRevisions[white] != after.State.DispatchIssueRevisions[white] {
		t.Fatal("selected QA retry replaced unselected QA's actual running identity, input or receipt")
	}
	if _, obsolete := after.State.ObsoleteActions[white]; obsolete {
		t.Fatal("unselected QA was retired")
	}
	fresh, freshInput := qaModeAction(d, "engine.qa.execution.v4", qa.ReviewBlackbox)
	if fresh == black || freshInput.Binding.Task == blackInput.Binding.Task {
		t.Fatal("selected blackbox QA was not replaced")
	}
	for _, item := range []struct {
		action string
		input  workflow.ValidationInput
	}{{fresh, freshInput}, {white, whiteInput}} {
		report := executionFor(item.input)
		result := nativeExecutionResult(item.input, workflow.ValidationResult{Binding: item.input.Binding, Status: "PASS", Execution: &report})
		d.business(item.action, result)
		if !reflect.DeepEqual(authorizationSnapshot(d).State.Results[item.action].Validation, &result) {
			t.Fatal("QA result lost its actual frozen input and report")
		}
	}
	gate, gateInput := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gateInput.Binding, Status: "PASS"})
	if current := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]; current.Status != "COMPLETE" || current.Targets[whiteInput.Binding.Task.String()].ResultAction != white {
		t.Fatal("unselected QA did not settle with its original actual result")
	}
	assertAuthorizationReplay(d, event)
}

func TestAbortCleansRejectedCandidateWithUndeclaredChanges(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
	dev, di := d.action("engine.development.batch.v6")
	design, qi := d.action("engine.qa.design.v6")
	manifest := simpleManifest(qi)
	d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &manifest})
	id, ri := d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &approved})
	submitDevelopmentBeforeNativeEffect(t, d, dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented input checks"}})
	var intent workflow.HostActionIntent
	for _, value := range d.run.AdapterIntents {
		if value.Adapter != nil && value.Adapter.Operation == "op.candidate" {
			intent = value
		}
	}
	if intent.Adapter == nil {
		t.Fatal("missing original candidate intent")
	}
	undeclared := filepath.Join(di.Workspace.Path, "unassociated.data")
	if err := os.WriteFile(undeclared, []byte("original rejected artifact\n"), 0600); err != nil {
		t.Fatal(err)
	}
	state := driverState(t, d)
	if _, _, err := d.f.nativeEvidence(state, intent, true); err == nil || err.Error() != "candidate contains undeclared change: unassociated.data" {
		t.Fatal("normal candidate did not reject undeclared change", err)
	}
	prefix, err := observeNativePrefix(d.f.vcs.At(di.Workspace.Path, di.Workspace.Handle))
	if err != nil {
		t.Fatal(err)
	}
	request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Stop run"})
	d.submit(request)
	for _, ask := range d.run.PendingAsks {
		if ask.RequestID == string(request.ID) {
			_, d.run, err = submitDirectUser(t, d.f, workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: ask.Token, Choice: "abort"}})
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if d.run.Status != "ABORTING" {
		t.Fatal("abort was not accepted", d.run.Status)
	}
	d.completeWorkerTerminations()
	d.reopen()
	d.drive()
	if d.run.Status != "ABORTED" || d.run.Termination == nil || len(d.run.Termination.PendingHostActions) != 0 {
		t.Fatal("abort retained rejected native work", d.run.Status)
	}
	terminal := d.run.Termination
	effect := terminal.ReconciledEffects[intent.ActionID]
	if effect.Status != "WITHDRAWN" || effect.Resource == nil || effect.Resource.Resource.ID != di.Workspace.ID || !reflect.DeepEqual(effect.Resource.Prefix, &prefix) {
		t.Fatal("withdrawal lost exact original resource/pending facts", effect)
	}
	if terminal.Validation.Candidate != nil || terminal.DevelopmentSnapshot() != "" {
		t.Fatal("abort accepted the rejected candidate")
	}
	if _, exists := terminal.HostActionReceipts[intent.ActionID]; exists {
		t.Fatal("withdrawal forged a candidate receipt")
	}
	for _, resource := range terminal.NativeResources {
		if resource.Status != "CLEANED" {
			t.Fatal("resource not cleaned", resource.ID, resource.Status)
		}
		if resource.Borrowed {
			if body, err := os.ReadFile(undeclared); err != nil || string(body) != "original rejected artifact\n" {
				t.Fatal("borrowed workspace edits lost", err)
			}
			continue
		}
		if _, err := os.Stat(resource.Path); !os.IsNotExist(err) {
			t.Fatal("cleanup retained original workspace", resource.Path, err)
		}
	}
	d.reopen()
	d.drive()
	if d.run.Status != "ABORTED" {
		t.Fatal("repeated recovery changed terminal abort", d.run.Status)
	}
}

// assertOriginalExecutionFacts compares native evidence independently of retirement controls.
func assertOriginalExecutionFacts(t *testing.T, before, after *workflow.State, action string) {
	t.Helper()
	original, found := before.AttemptForAction(action)
	if !found || len(original.Executions) == 0 {
		t.Fatal("original action has no execution", action)
	}
	current, found := after.AttemptForAction(action)
	if !found || len(current.Executions) != len(original.Executions) {
		t.Fatal("original action lost its executions", action)
	}
	for index, issued := range original.Executions {
		actual := current.Executions[index]
		if actual.ID != issued.ID || actual.RequestDigest != issued.RequestDigest || actual.SourceResult != issued.SourceResult || actual.Directory != issued.Directory || actual.Parent != issued.Parent || actual.Locator != issued.Locator || actual.ClaimRevision != issued.ClaimRevision || !reflect.DeepEqual(actual.Reference, issued.Reference) || !reflect.DeepEqual(actual.Observed, issued.Observed) {
			t.Fatal("authorization changed original native identity or observed evidence", action)
		}
	}
}

// submitDevelopmentBeforeNativeEffect exposes the signed candidate operation before transport executes it.
func submitDevelopmentBeforeNativeEffect(t *testing.T, d *validationDriver, action string, result workflow.ValidationResult) {
	t.Helper()
	d.receipt(action)
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	input, ok := driverState(t, d).WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("development has no current original input")
	}
	result.Development.Completion.RequirementResults = fixtureImplementedPoints(input.RequirementPoints, result.Development.Summary)
	event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{Execution: operation.Ref, ActionID: action, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &result}}
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	accepted, run, _, err := d.f.submit(event, "", false, *ended.Execution)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("development did not retain its original completion", accepted, err)
	}
	d.run = run
}
