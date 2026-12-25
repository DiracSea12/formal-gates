package app

import (
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

func TestAdoptedFindingRevisionKeepsDiscardedWorkInConversation(t *testing.T) {
	t.Parallel()
	for _, severity := range []string{"P1", "P2"} {
		t.Run(severity, func(t *testing.T) {
			d := materialFindingDriver(t, severity)
			state := driverState(t, d)
			digest := state.ReviewSeries.ProductReview.RawCandidates[0].Findings[0].Digest
			source := workflow.RequirementSourceReviewFindingP2
			if severity == "P1" {
				source = workflow.RequirementSourceReviewFindingP1
			}
			task := workflow.TaskKey{Node: "development", Step: "batch"}
			work := workflow.RequirementWorkDecision{Disposition: workflow.RequirementWorkRedo, Work: workflow.RequirementWork{ActionID: "worker", Task: task, IssuedRevision: 1}}
			for _, effect := range []string{"started work", "completed work", "child work"} {
				t.Run(effect, func(t *testing.T) {
					change := workflow.RequirementDecisionPackage{Source: source, Classification: workflow.RequirementClassificationChanged, FindingDigests: []string{digest}, WorkDecisions: []workflow.RequirementWorkDecision{work}}
					state.Tasks[task] = workflow.Task{Status: workflow.TaskRunning}
					delete(state.Results, "worker")
					if effect == "completed work" {
						state.Tasks[task] = workflow.Task{Status: workflow.TaskTerminal}
						state.Results["worker"] = workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Outcome: workflow.OutcomePass}}
					}
					if effect == "child work" {
						change.WorkDecisions = nil
						change.Children = []workflow.ChildRequirementDecision{{ChildRunID: "child", WorkDecisions: []workflow.RequirementWorkDecision{work}}}
					}
					event := workflow.Event{Request: &workflow.RequestPayload{Control: workflow.ControlRequestRequirementChange, Package: &change}}
					if !state.UserControlRequired(event) {
						t.Fatal("discarding work skipped the user's decision")
					}
					f := &Application{}
					if err := f.validateConversationControl(state, event); err != nil {
						t.Fatal("adopted finding revision required a window", err)
					}
					state.PendingAsks["revision"] = workflow.PendingAsk{Control: workflow.ControlRequestRequirementChange, Package: &change}
					decision := workflow.Event{Decide: &workflow.DecidePayload{Request: "revision", Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{}}}
					if !state.UserControlRequired(decision) {
						t.Fatal("pending revision skipped the user's decision")
					}
					if err := f.validateConversationControl(state, decision); err != nil {
						t.Fatal("pending adopted finding revision required a window", err)
					}
				})
			}
		})
	}
}

// The program opens the revision that carries out an adopted finding; the
// pending revision itself still belongs to the user.
func TestAdoptedFindingRevisionOpensWithoutUserWindow(t *testing.T) {
	t.Parallel()
	d := materialFindingDriver(t, "P2")
	run := d.run
	if run.PendingRequirementAsk == nil || run.PendingRequirementAsk.Package != nil || len(run.ReviewCorrections) != 1 {
		t.Fatal("adopted finding did not open its revision", run.PendingRequirementAsk)
	}
	state := driverState(t, d)
	for _, choice := range []workflow.AskOptionID{"proceed", "abort"} {
		decision := workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(run.PendingRequirementAsk.RequestID), Choice: choice}}
		if !state.UserControlRequired(decision) {
			t.Fatal("opening the revision decided it", choice)
		}
	}
}

// Adopting a finding agrees to revise the requirement its way, whatever its
// severity and whether or not that changes the meaning.
func TestAdoptedFindingRevisionNeedsOnlyItsFinding(t *testing.T) {
	t.Parallel()
	for _, severity := range []string{"P1", "P2"} {
		for name, changed := range map[string]bool{"wording": false, "meaning": true} {
			t.Run(severity+"/"+name, func(t *testing.T) {
				d := materialFindingDriver(t, severity)
				document := validationDocument
				if changed {
					document = changedDocument()
				}
				candidate := prepareMaterialRevision(t, d, document, "# 方案\n完整说明\n", findingRevision(d.run, changed))
				accepted, run, err := d.f.SubmitControl(host.Call{}, candidate, nil)
				if err != nil || accepted.Confirmation != string(host.ConfirmationAdoptedFindings) || run.PendingRequirementAsk != nil || len(run.ReviewCorrections) != 0 {
					t.Fatal("carrying out the adopted finding asked the user again", accepted, err)
				}
			})
		}
	}
}

// Findings dismissed before development and adopted during it owe a revision
// that discards the running batch, so the answer awaits the user. Deciding a
// finding anew meanwhile returns the revision to the main agent.
func TestAnsweredRevisionAwaitingTheUserFollowsItsFindings(t *testing.T) {
	t.Parallel()
	for choice, owed := range map[string]int{"DISMISS": 1, "RESEVERITIZE": 2} {
		t.Run(choice, func(t *testing.T) {
			shown := dismissBoth(t, questioned(t))
			d := shown.validationDriver
			d.drive()
			passPreDevelopmentReviews(t, d, commandPlan(), review.StartReadiness)
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			answer(t, shown, corrected(1))
			answer(t, shown, corrected(2))
			d.drive()
			writeDocument(t, d, changedDocument())
			prepared, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: findingRevision(d.run, true)})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := d.f.SubmitControl(host.Call{}, prepared, nil); err == nil {
				t.Fatal("discarding issued work was adopted without the user")
			}
			if _, _, err := SaveOriginalCandidate(d.f.controlPayloadDirectory(d.run), prepared); err != nil {
				t.Fatal(err)
			}
			if waiting, err := d.f.pendingRevision(d.run); err != nil || waiting == nil {
				t.Fatal("the answered revision does not await the user", err)
			}
			input := corrected(1)
			input.Choice = choice
			if choice == "RESEVERITIZE" {
				input.Severity, input.SeverityRationale = "P1", "命令无法使用"
			}
			answer(t, shown, input)
			run, err := d.f.Show()
			if err != nil || len(run.ReviewCorrections) != owed {
				t.Fatal("the revision does not follow the current findings", run.ReviewCorrections, err)
			}
			if waiting, err := d.f.pendingRevision(run); err != nil || waiting != nil {
				t.Fatal("an answer to other findings still awaits the user", err)
			}
		})
	}
}

func TestChangedAdoptedFindingRevisionCommitsConversationOnce(t *testing.T) {
	t.Parallel()
	for _, severity := range []string{"P1", "P2"} {
		t.Run(severity, func(t *testing.T) {
			d := materialFindingDriver(t, severity)
			candidate := prepareMaterialRevision(t, d, validationDocument+"\n补齐说明。\n", "# 方案\n完整说明\n", findingRevision(d.run, true))
			if eligible, err := d.f.ConversationControlEligible(candidate); err != nil || !eligible {
				t.Fatal("changed adopted finding revision is not conversation eligible", err)
			}
			accepted, run, err := d.f.SubmitConversationControl(host.Call{}, candidate)
			if err != nil || accepted.Confirmation != "conversation" || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != candidate.Event.Request.Package.CandidateRevision {
				t.Fatal("conversation did not adopt the complete changed revision", accepted, err)
			}
			state := driverState(t, d)
			_, disposition, _, found := review.FindingDecision(state.ReviewSeries, candidate.Event.Request.Package.FindingDigests[0])
			if !found || disposition != "CONFIRM" {
				t.Fatal("revision lost the original finding decision")
			}
			reopened, err := testDependencies().Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			replay, _, err := reopened.SubmitConversationControl(host.Call{}, candidate)
			if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(state, driverState(t, d)) {
				t.Fatal("recovered conversation revision changed its receipt or state", err)
			}
		})
	}
}

func TestRequirementConversationUsesCompletedBusinessFacts(t *testing.T) {
	task := workflow.TaskKey{Node: "development", Step: "batch"}
	choice := workflow.RequirementWorkDecision{Disposition: workflow.RequirementWorkRedo, Work: workflow.RequirementWork{Task: task, ActionID: "worker", ResultDigest: "quarantined-result"}}
	change := workflow.RequirementDecisionPackage{Source: workflow.RequirementSourceUserInitiated, WorkDecisions: []workflow.RequirementWorkDecision{choice}}
	state := &workflow.State{Results: map[string]workflow.WorkerResult{}}
	state.Tasks = map[workflow.TaskKey]workflow.Task{task: {Status: workflow.TaskRunning}}
	f := &Application{definition: &definition.CompiledDefinition{}}
	check := func(want bool) {
		t.Helper()
		got, err := f.requirementNeedsUserWindow(state, &change)
		if err != nil || got != want {
			t.Fatalf("completed impact = %t, want %t: %v", got, want, err)
		}
	}
	check(false)
	// Terminal transport without an accepted result can still await its result.
	state.Tasks[task] = workflow.Task{Status: workflow.TaskTerminal}
	check(false)
	state.Results["worker"] = workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Outcome: workflow.OutcomePass, Validation: &workflow.ValidationResult{Status: "CONTINUE"}}}
	check(false)
	state.Results["worker"] = workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Outcome: workflow.OutcomePass, Validation: &workflow.ValidationResult{Status: "PASS", Checkpoint: true}}}
	check(false)
	state.Results["worker"] = workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Outcome: workflow.OutcomePass, Validation: &workflow.ValidationResult{Status: "PASS"}}}
	check(true)
	change.WorkDecisions[0].Disposition = workflow.RequirementWorkCarry
	check(false)
	change.RedoProductReview = true
	check(false)
	state.ReviewSeries.ProductReview.FirstPass = true
	check(true)
	change.RedoProductReview = false
	// Reconfirming the route follows from the decision itself.
	change.RedoRoute = true
	state.RouteConfirmed = true
	check(false)
	change.RedoRoute = false
	// Redoing started work against the program's derivation is the user's window.
	change.WorkDecisions[0].Disposition, change.WorkDecisions[0].Work.IssuedRevision = workflow.RequirementWorkRedo, 1
	delete(state.Results, "worker")
	check(true)
	change.WorkDecisions[0].Disposition = workflow.RequirementWorkCarry
	change.Source, change.FindingDigests = workflow.RequirementSourceReviewFindingP2, []string{"unresolved"}
	check(true)
}

func TestRequirementConversationUsesCompletedDevelopmentChecks(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	build := plan.DevelopmentCheck{ID: "source-build", Purpose: plan.CheckFullBuild, Command: commandfixture.Shell("printf build", "[Console]::Write('build')")}
	f, state, base := developmentCheckFixture(t, build)
	var work workflow.RequirementWork
	for _, candidate := range state.RequirementWork(f.definition) {
		if result, ok := state.Results[candidate.ActionID]; ok && result.Validation != nil && result.Validation.Development != nil {
			work = candidate
			break
		}
	}
	if work.ActionID == "" {
		t.Fatal("the original accepted development work was not retained")
	}
	// The changed meaning derives this redo; only its completion needs the window.
	points, _ := requirement.ProjectPoints(state.Validation.Document)
	change := workflow.RequirementDecisionPackage{Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationChanged, Impact: &workflow.RequirementImpact{ChangedPoints: requirement.PointIDs(points)}, WorkDecisions: []workflow.RequirementWorkDecision{{Work: work, Disposition: workflow.RequirementWorkRedo}}}
	if required, err := f.requirementNeedsUserWindow(state, &change); err != nil || required {
		t.Fatal("unfinished development checks were treated as a completed node", err)
	}
	intent := developmentCheckIntent(t, f, state, base, build.ID, build.Command)
	if evidence := observeDevelopmentCheck(t, f, state, intent, true); evidence.ExitCode != 0 {
		t.Fatal(evidence)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	current, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if required, err := f.requirementNeedsUserWindow(current.State, &change); err != nil || !required {
		t.Fatal("completed development was reopened without a user window", err)
	}
}

func TestRequirementConversationProtectsFrozenChildCandidate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child := controlChildren(t)
	child.confirmSliceRoute(plan.RouteDecision{Gates: []string{"quality"}, Selected: []string{"quality"}}, sliceLanePlan())
	child.drive()
	id, input := planBatchAction(child, "command")
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	evidence := batchEvidence(input)
	evidence.Paths = append(evidence.Paths, "app_test.go")
	child.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: evidence})
	child.drive()
	actual := driverState(t, child)
	if actual.Validation == nil || actual.Validation.Candidate == nil {
		t.Fatal("the real child did not freeze its candidate")
	}
	for _, wave := range actual.Validation.Waves {
		if wave.Status == "COMPLETE" {
			t.Fatal("the validation wave completed before the candidate boundary")
		}
	}
	choices := requirementChildChoices(t, master)
	for i := range choices {
		if choices[i].ChildRunID == child.f.runID {
			choices[i].CandidateDisposition = workflow.RequirementWorkRedo
		}
	}
	state, err := master.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	change := workflow.RequirementDecisionPackage{Source: workflow.RequirementSourceUserInitiated, Children: choices}
	if required, err := master.f.requirementNeedsUserWindow(state.State, &change); err != nil || !required {
		t.Fatal("frozen child candidate was reopened without a user window", err)
	}
}

func TestConversationAbortKeepsTheOriginalDecision(t *testing.T) {
	d := startValidationDriver(t, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, pending, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, pending, workflow.ControlAbort), Choice: "abort", Reason: "The user cancelled this run in chat."})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := d.f.SubmitConversationControl(host.Call{}, decision)
	if err != nil || accepted.Confirmation != "conversation" {
		t.Fatal("chat cancellation was not accepted", accepted, err)
	}
	state, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	decisionFact, aborted := state.State.AbortDecision()
	if !aborted || decisionFact.EventID != string(decision.Event.ID) || run.RunID != d.run.RunID {
		t.Fatal("original cancellation did not become the run's terminal authority", decisionFact)
	}
	before, _ := d.f.engine.Load()
	reopened, err := testDependencies().Open(d.f.root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	replay, _, err := reopened.SubmitConversationControl(host.Call{}, decision)
	after, _ := reopened.engine.Load()
	if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, after) {
		t.Fatal("cancellation replay changed the accepted decision", err)
	}
}

func TestConversationThawRequiresWindowAfterDesignCompletes(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	id, input := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	manifest := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	current, err := d.f.Show()
	if err != nil || current.Validation.Sets[qa.ReviewBlackbox].Status != "REVIEW" {
		t.Fatal("completed design did not reach its review", err)
	}
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{1}}})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal("the thaw request itself should not reopen the design", err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, pending, workflow.ControlValidation), Choice: "approve", Reason: "Reopen the accepted design."})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := d.f.engine.Load()
	if _, _, err := d.f.SubmitConversationControl(host.Call{}, decision); err == nil || !strings.Contains(err.Error(), "确认窗口") {
		t.Fatal("completed design reopened without its original user window", err)
	}
	after, _ := d.f.engine.Load()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("refused thaw changed the accepted design")
	}
}

func TestNativeThawReplyAdmitsThroughReopenedRun(t *testing.T) {
	d, original := prepareThawDecision(t)
	if err := openIndependentAbortAsk(d.f); err != nil {
		t.Fatal(err)
	}
	requestID := string(original.Event.Decide.Request)
	reopened, err := testDependencies().Open(d.f.root, original.Run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := reopened.Show()
	if err != nil {
		t.Fatal(err)
	}
	decision, err := reopened.PrepareControl(ControlInput{Ask: askPosition(t, current, workflow.ControlValidation), Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	archive := d.f.controlPayloadDirectory(decision.Run)
	position, err := SaveOriginalControlCandidate(archive, decision)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := OriginalPayloadPaths(archive)
	if err != nil || len(paths) < position {
		t.Fatal("original candidate was not archived", paths, err)
	}
	body, err := os.ReadFile(paths[position-1])
	if err != nil {
		t.Fatal(err)
	}
	var saved ControlCandidate
	if err := json.Unmarshal(body, &saved); err != nil {
		t.Fatal(err)
	}
	answer := &workflow.ControlUserInput{Session: "original-session", Action: "accept", Choice: "accept", Text: "原说明", ContentDigest: definition.Digest([]byte(`{"reason":"原说明"}`))}
	acceptance, _, err := reopened.SubmitNativeControlReply(host.Call{}, saved, answer, func(any) error { return nil })
	if err != nil || acceptance.EventID != string(decision.Event.ID) || acceptance.Revision != decision.Run.Revision+1 {
		t.Fatal("original reply did not submit against the reopened run", acceptance, err)
	}
	reopened, err = testDependencies().Open(d.f.root, decision.Run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := recordedUserDecision(reopened, requestID)
	if err != nil || recorded == nil || recorded.EventID != acceptance.EventID || !reflect.DeepEqual(recorded.UserInput, answer) ||
		recorded.Validation == nil || recorded.Validation.Digest != decision.Event.Decide.Validation.Digest {
		t.Fatal("engine did not preserve the exact native reply and its decision basis", recorded, err)
	}
	after, err := reopened.Show()
	if err != nil || !reflect.DeepEqual(after.Validation.Sets[qa.ReviewBlackbox].AffectedCases, []string{"normal"}) {
		t.Fatal("approved case did not remain reopened after reading the persisted result", err)
	}
}

func prepareThawDecision(t *testing.T) (*validationDriver, ControlCandidate) {
	t.Helper()
	d := newValidationDriver(t, "blackbox", "quality")
	id, input := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	manifest := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{1}}})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, pending, workflow.ControlValidation), Choice: "approve", Reason: "Reopen the accepted design."})
	if err != nil {
		t.Fatal(err)
	}
	return d, decision
}

func openIndependentAbortAsk(f *Application) error {
	other, err := f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		return err
	}
	other.Event.Request.Adoption = nil
	_, _, err = f.SubmitConversationControl(host.Call{}, other)
	return err
}

// Waiving QA or quality-gate obligations is a user decision made in the
// conversation; ordinary host permission still cannot make it.
func TestConversationWaiverIsAcceptedAsUserDecision(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	dev, di := d.action("engine.development.batch.v6")
	exhaustCaseReview(d)
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.materialize()
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Validation: &ValidationControlInput{Kind: "DISPOSE", Mode: qa.ReviewBlackbox}})
	if err != nil {
		t.Fatal(err)
	}
	_, current, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, current, workflow.ControlValidation), Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := d.f.engine.Load()
	if _, _, err := d.f.SubmitControl(host.Call{}, decision, func(any) error { return nil }); err == nil {
		t.Fatal("host permission waived QA obligations")
	}
	if after, _ := d.f.engine.Load(); !reflect.DeepEqual(before, after) {
		t.Fatal("refused host waiver changed the run")
	}
	accepted, _, err := d.f.SubmitConversationControl(host.Call{}, decision)
	if err != nil || accepted.Status != "ACCEPTED" || accepted.Confirmation != "conversation" {
		t.Fatal("the user's conversation waiver was not accepted", accepted, err)
	}
}
