package app

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// stoppedWork is validation work that waits for the user.
type stoppedWork struct {
	name, kind string
	stop       func(*testing.T) *validationDriver
	// failAgain spends the attempt the user approved.
	failAgain func(*validationDriver)
}

var (
	// The program's own operation has no worker that could be sent back.
	stoppedOperation = stoppedWork{
		name: "operation", kind: "RETRY",
		stop: func(t *testing.T) *validationDriver {
			d, _ := candidateAtStage(t, "DEVELOPMENT")
			failCandidate(d)
			failCandidate(d)
			return d
		},
		failAgain: failCandidate,
	}
	stoppedRepair = stoppedWork{
		name: "repair", kind: "REPAIR",
		stop: func(t *testing.T) *validationDriver { return postwaveRepairOffer(t) },
		failAgain: func(d *validationDriver) {
			repairCandidate(d, 3)
			rejectCandidate(d, "the repaired command prints no reason")
		},
	}
)

func finishDevelopment(d *validationDriver) {
	d.t.Helper()
	action, input := d.action("engine.development.batch.v6")
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.materialize()
	d.drive()
}

// failCandidate fails the operation that stores the developed content.
func failCandidate(d *validationDriver) {
	d.t.Helper()
	candidateFailure(d.t, d, onlyCandidate(d.t, d, "DEVELOPMENT"), definition.FailureTransientEngine)
	d.reopen()
	d.drive()
}

// answerAsk records the user's choice for the open question and drives on.
func answerAsk(d *validationDriver, control workflow.ControlKind, choice string) {
	d.t.Helper()
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(d.t, d.run, control), Choice: choice, Reason: "用户决定"})
	if err != nil {
		d.t.Fatal(err)
	}
	if _, d.run, err = d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		d.t.Fatal(err)
	}
	d.drive()
}

func requireNoQuestion(d *validationDriver, kind string) {
	d.t.Helper()
	d.reopen()
	d.drive()
	for _, ask := range d.run.PendingAsks {
		if ask.Validation != nil && ask.Validation.Kind == kind {
			d.t.Fatal("a settled question is still asked", kind, ask.RequestID)
		}
	}
}

func TestKeptBlockLeadsToItsQuestion(t *testing.T) {
	t.Parallel()
	d := stoppedOperation.stop(t)
	target := d.validationAsk("RETRY").Validation.Target
	answerAsk(d, workflow.ControlValidation, "decline")
	requireNoQuestion(d, "RETRY")
	if boundary := (AdvanceResult{Run: d.run}).Boundary(); boundary != BoundaryBlocked {
		t.Fatal("the run did not stop at the kept block", boundary)
	}
	if (AdvanceResult{Run: d.run}).NeedsDrive(nil, false) {
		t.Fatal("only the user can go on from a kept block")
	}
	if kept := keptQuestions(d); len(d.run.Next.Operator.Facts) != 1 || len(kept) != 1 || kept[0].Kind != "RETRY" || kept[0].Target != target {
		t.Fatal("the kept block does not lead to its question", d.run.Next.Operator.Facts, kept)
	}
}

// keptQuestions are the questions of the kept blocks the run reports.
func keptQuestions(d *validationDriver) []*workflow.ValidationRequest {
	var kept []*workflow.ValidationRequest
	for _, fact := range d.run.Next.Operator.Facts {
		if question := d.run.ValidationRequests[fact.Key].Validation; question != nil {
			kept = append(kept, question)
		}
	}
	return kept
}

// A kept block is not a reason to stop while other work can still finish.
func TestKeptBlockWaitsForOtherWork(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	developer, input := d.action("engine.development.batch.v6")
	d.business(developer, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.drive()
	failCandidate(d)
	failCandidate(d)
	answerAsk(d, workflow.ControlValidation, "decline")
	requireNoQuestion(d, "RETRY")
	if kept := keptQuestions(d); len(d.run.PendingActions) != 1 || len(kept) != 0 {
		t.Fatal("the kept block hid the running designer", d.run.PendingActions, kept)
	}
}

func TestKeptRepairIsNotOfferedAgain(t *testing.T) {
	t.Parallel()
	d := stoppedRepair.stop(t)
	answerAsk(d, workflow.ControlValidation, "decline")
	requireNoQuestion(d, "REPAIR")
	if !d.run.PendingAsks[0].Validation.IsDetailDisposition() {
		t.Fatal("the outstanding problems lost their remaining remedies", d.run.PendingAsks)
	}
}

func TestAbandonedRevisionAsksTheQuestionAgain(t *testing.T) {
	t.Parallel()
	for _, work := range []stoppedWork{stoppedOperation, stoppedRepair} {
		t.Run(work.name, func(t *testing.T) {
			t.Parallel()
			d := work.stop(t)
			before := d.validationAsk(work.kind)
			answerAsk(d, workflow.ControlValidation, "requirement")
			requireNoQuestion(d, work.kind)
			answerAsk(d, workflow.ControlRequestRequirementChange, "abort")
			if again := d.validationAsk(work.kind); again.RequestID == before.RequestID || again.Validation.Digest != before.Validation.Digest {
				t.Fatal("the unchanged question was not asked again", again.RequestID)
			}
		})
	}
}

func TestAdoptedRevisionSettlesTheQuestion(t *testing.T) {
	t.Parallel()
	for _, answered := range []bool{true, false} {
		t.Run(map[bool]string{true: "chosen in the question", false: "asked for in the conversation"}[answered], func(t *testing.T) {
			t.Parallel()
			d := stoppedOperation.stop(t)
			if answered {
				answerAsk(d, workflow.ControlValidation, "requirement")
			}
			writeDocument(t, d, changedDocument())
			revision, err := d.f.PrepareControl(revisionInput(workflow.RequirementClassificationChanged))
			if err != nil {
				t.Fatal(err)
			}
			if _, d.run, err = d.f.SubmitUserControl(host.Call{}, revision, func(any) error { return nil }); err != nil {
				t.Fatal(err)
			}
			requireNoQuestion(d, "RETRY")
			if revised := driverState(t, d).RequirementRevision(); revised != revision.Intake.Revision {
				t.Fatal("the revision was not adopted", revised)
			}
		})
	}
}

func TestApprovedAttemptThatFailsAsksAgain(t *testing.T) {
	t.Parallel()
	for _, work := range []stoppedWork{stoppedOperation, stoppedRepair} {
		t.Run(work.name, func(t *testing.T) {
			t.Parallel()
			d := work.stop(t)
			before := d.validationAsk(work.kind)
			answerAsk(d, workflow.ControlValidation, "approve")
			requireNoQuestion(d, work.kind)
			work.failAgain(d)
			d.drive()
			if again := d.validationAsk(work.kind); again.Validation.Digest == before.Validation.Digest {
				t.Fatal("a new failure kept the answered question's identity", again.RequestID)
			}
		})
	}
}

// Validation questions name their own duty, candidate and case set. Other work
// moving on leaves them alone; a change of their own content replaces them.
func TestValidationDecisionsFollowTheirDisplayedContent(t *testing.T) {
	// asked displays the choice for the only open validation question. Elsewhere
	// answers the same question first.
	asked := func(t *testing.T, shown displayedDecision, choice string) displayedDecision {
		t.Helper()
		var err error
		if shown.run, err = shown.f.Show(); err != nil {
			t.Fatal(err)
		}
		input := ControlInput{Ask: askPosition(t, shown.run, workflow.ControlValidation), Choice: choice, Reason: "用户决定"}
		shown.elsewhere = func() {
			t.Helper()
			input.Reason = "在另一处说明"
			other, err := shown.f.PrepareControl(input)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := shown.f.SubmitUserControl(host.Call{}, other, func(any) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
		return showDecision(t, shown, input)
	}
	// requested opens the question the user asks for.
	requested := func(t *testing.T, shown displayedDecision, input ValidationControlInput) displayedDecision {
		t.Helper()
		request, err := shown.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &input})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := shown.f.SubmitConversationControl(host.Call{}, request); err != nil {
			t.Fatal(err)
		}
		return shown
	}
	reopening := func(category string) ValidationControlInput {
		return ValidationControlInput{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: category, Cases: []int{1}}
	}
	reissued := func(handler string) func(*testing.T, displayedDecision, *workflow.State, occurrence) {
		return func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
			t.Helper()
			shown.reopen()
			shown.action(handler)
			if shown.developer != "" {
				checkDeveloperResult(t, shown, state, finished(during))
			}
		}
	}
	answered := refused("the question is answered elsewhere", decidedElsewhere, workflow.CodeRequestResolved)
	form := map[string]decisionChannel{"form": inUserWindow}
	both := map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow}
	runDecisionRows(t, []decisionRow{{
		name: "repairing once more",
		show: func(t *testing.T) displayedDecision {
			return asked(t, displayedDecision{validationDriver: postwaveRepairOffer(t)}, "approve")
		},
		channels:    form,
		occurrences: []occurrence{question, answered},
		check:       reissued("engine.repair.v7"),
	}, {
		name: "reopening designed cases",
		show: func(t *testing.T) displayedDecision {
			shown := developingRun(t)
			design, input := qaModeAction(shown.validationDriver, "engine.qa.design.v6", qa.ReviewBlackbox)
			manifest := simpleManifest(input)
			shown.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
			return asked(t, requested(t, shown, reopening("CASE_EXECUTABILITY")), "approve")
		},
		channels: form,
		occurrences: []occurrence{writing, finishing, question, answered,
			refused("the cases are reopened for another reason", func(t *testing.T, shown displayedDecision) {
				original := shown.candidate.Event.Decide.Request
				shown = requested(t, shown, reopening("EXTERNAL_BEHAVIOR"))
				run, err := shown.f.Show()
				if err != nil {
					t.Fatal(err)
				}
				position := slices.IndexFunc(run.PendingAsks, func(ask PendingAskFace) bool { return ask.RequestID != string(original) })
				other, err := shown.f.PrepareControl(ControlInput{Ask: position + 1, Choice: "approve"})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := shown.f.SubmitUserControl(host.Call{}, other, func(any) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}, workflow.CodeStaleFreshness)},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
			if affected := state.Validation.Sets[qa.ReviewBlackbox].AffectedCases; !slices.Equal(affected, []string{"normal"}) {
				t.Fatal("the displayed case was not reopened", affected)
			}
			checkDeveloperResult(t, shown, state, finished(during))
		},
	}, {
		name: "dismissing a problem left unrepaired",
		show: func(t *testing.T) displayedDecision {
			d := postwaveRepairOffer(t)
			answerAsk(d, workflow.ControlValidation, "decline")
			if _, err := d.f.RequestWorkflowChoice(); err != nil {
				t.Fatal(err)
			}
			return asked(t, displayedDecision{validationDriver: d}, "DISMISS")
		},
		channels:    form,
		occurrences: []occurrence{question, answered},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			wave := state.Validation.Waves[len(state.Validation.Waves)-1]
			if wave.Status != "COMPLETE" || !state.PendingAsks[string(shown.candidate.Event.Decide.Request)].Resolved {
				t.Fatal("the dismissed problem still blocks its candidate", wave.Status)
			}
		},
	}, {
		name: "retrying a failed execution",
		show: func(t *testing.T) displayedDecision {
			d := newValidationDriver(t, "blackbox", "quality")
			d.fixtureQAResults = map[string]workflow.CheckEvidence{"normal": {ExitCode: 1, StdoutText: "unexpected valid-input error"}}
			d.reviewReady()
			execution, input := d.action("engine.qa.execution.v4")
			report := executionFor(input)
			for i := range report.Records {
				if report.Records[i].CaseID == "normal" {
					report.Records[i].Result = qa.ExecutedFail
					report.Records[i].Comparison = "documented valid input must exit zero"
				}
			}
			d.business(execution, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Execution: &report}))
			gate, gi := d.gateAction("quality")
			shown := displayedDecision{validationDriver: d, finishDeveloper: func() {
				d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			}}
			return asked(t, requested(t, shown, ValidationControlInput{Kind: "QA_RETRY"}), "approve")
		},
		channels:    both,
		occurrences: []occurrence{question, {name: "the gate reports", happen: developerFinishes}, answered},
		check:       reissued("engine.qa.execution.v4"),
	}, {
		name: "waiving an unavailable gate",
		show: func(t *testing.T) displayedDecision {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			for range 2 {
				gate, input := d.gateAction("quality")
				d.business(gate, workflow.ValidationResult{Binding: input.Binding, Status: "INVALID"})
				d.drive()
			}
			execution, input := d.action("engine.qa.execution.v4")
			report := executionFor(input)
			shown := displayedDecision{validationDriver: d, finishDeveloper: func() {
				d.business(execution, nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report}))
			}}
			gate, gi := d.gateAction("quality")
			shown.design = gi.Binding.Task.String()
			targets := slices.Sorted(maps.Keys(d.run.Validation.Waves[0].Targets))
			shown = asked(t, requested(t, shown, ValidationControlInput{Kind: "DISPOSE", Target: slices.Index(targets, shown.design) + 1}), "approve")
			shown.elsewhere = func() {
				d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			}
			return shown
		},
		channels: form,
		occurrences: []occurrence{question, {name: "the execution reports", happen: developerFinishes},
			refused("the gate recovers and reports", decidedElsewhere, "skip requires an unavailable validation target")},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			if status := state.Validation.Waves[0].Targets[shown.design].Status; status != "DISPOSED" {
				t.Fatal("the unavailable gate still blocks its candidate", status)
			}
		},
	}, {
		name: "releasing work past the token cap",
		show: func(t *testing.T) displayedDecision {
			root := t.TempDir()
			writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
			d := plannedValidationDriverAt(t, root, meteredProvider, nil, commandPlan(), "blackbox")
			shown := displayedDecision{validationDriver: d}
			shown.developer, _ = d.action("engine.development.batch.v6")
			shown.design, _ = d.action("engine.qa.design.v6")
			d.receipt(shown.developer)
			operation, err := fixtureExecution(t, d.f, shown.design)
			if err != nil {
				t.Fatal(err)
			}
			d.receipt(shown.design)
			transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
			writeTranscript(t, transcript, []string{`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":14,"output_tokens":7}}}`})
			bindMeteredSource(t, d.f, operation, transcript)
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			if _, err := fixtureExecution(t, d.f, shown.design); err == nil {
				t.Fatal("the token cap did not stop the replacement")
			}
			return asked(t, shown, "continue")
		},
		channels: both,
		occurrences: []occurrence{question, answered,
			refused("another worker uses up a retry", func(_ *testing.T, shown displayedDecision) {
				reportModelFailure(shown.validationDriver, shown.developer)
			}, workflow.CodeRequestResolved)},
		check: func(t *testing.T, shown displayedDecision, _ *workflow.State, _ occurrence) {
			if _, err := fixtureExecution(t, shown.f, shown.design); err != nil {
				t.Fatal("the released work did not start", err)
			}
		},
	}})
}
