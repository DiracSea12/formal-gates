package app

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

const (
	recordingText = "命令把成功的输入写入记录文件。"
	recordedPoint = "成功的输入出现在记录文件中。"
	uncovered     = "No case shows what the record holds when writing it is interrupted."
	unprepared    = "The normal case has no preparation that provides the command."
)

// twoRequirements adds a requirement of its own to the command's document.
const twoRequirements = validationDocument + "\n### REQ-002：记录\n\n#### 要求\n" + recordingText + "\n\n#### 验收条件\n- AC-002：" + recordedPoint + "\n\n#### 来源\n用户要求。\n"

// caseReviewRun has a black-box case set of two requirements awaiting its first
// review, in a route that also enables the other kinds.
func caseReviewRun(t *testing.T, others ...string) *validationDriver {
	t.Helper()
	d := startValidationDriver(t, nil)
	reviseRequirement(t, d, twoRequirements, workflow.RequirementClassificationChanged)
	d.completeWorkerTerminations()
	d.drive()
	passPreDevelopmentReviews(t, d, commandPlan())
	d.confirmRoute(routeDecisionForGates(append([]string{"blackbox", "quality"}, others...)))
	d.drive()
	reviseCases(d, func(manifest *qa.AcceptanceManifest) {
		*manifest = simpleManifest(workflow.ValidationInput{Manifest: *manifest})
		recorded := manifest.Cases[0]
		recorded.CaseID, recorded.Steps, recorded.Oracle = "recorded", "run with valid input and read the record", "the record holds the input"
		manifest.Cases[0].SharedSteps = []string{"clean"}
		manifest.SharedSteps = []qa.SharedStep{{ID: "clean", Procedure: "start from an empty record", Operations: manifest.Cases[0].Operations}}
		unrecorded := manifest.Cases[1]
		unrecorded.CaseID, unrecorded.Steps, unrecorded.Oracle = "unrecorded", "run with invalid input and read the record", "the record stays empty"
		for _, added := range []qa.AcceptanceCase{recorded, unrecorded} {
			manifest.Cases = append(manifest.Cases, added)
			manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-002", PointID: "AC-002", CaseID: added.CaseID})
		}
	})
	return d
}

// judgeCases answers the issued review: the given places are rejected and every
// other place owed is approved. It returns the places the review owed.
func judgeCases(d *validationDriver, rejected map[string]string) []string {
	d.t.Helper()
	id, in := d.action(definition.HandlerQAReview)
	result := approvedReview(in.Manifest)
	result.Scope = in.ReviewScope
	var owed []string
	for _, group := range qa.ReviewGroups() {
		rows := *result.Decisions(group)
		for i, row := range rows {
			if carried, ok := in.CarriedReview.Decision(group, row.ID); ok {
				rows[i] = carried
				continue
			}
			owed = append(owed, row.ID)
			if reason := rejected[row.ID]; reason != "" {
				rows[i].Status, rows[i].Reason = qa.StatusFail, reason
			}
		}
	}
	result.SetStatus = result.Verdict()
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: string(result.SetStatus), Review: &result})
	if rejected := d.run.RejectedResults[id]; rejected.Reason != "" {
		d.t.Fatal("the review was not admitted", rejected.Reason)
	}
	d.reopen()
	d.drive()
	slices.Sort(owed)
	return owed
}

// reviseCases submits an edited design. It accepts the findings on the places
// that the edit changes and declines the others.
func reviseCases(d *validationDriver, edit func(*qa.AcceptanceManifest)) {
	d.t.Helper()
	id, in := d.action(definition.HandlerQADesign)
	manifest := in.Manifest
	manifest.Cases, manifest.Edges = slices.Clone(manifest.Cases), slices.Clone(manifest.Edges)
	edit(&manifest)
	var answers []qa.CaseAnswer
	if feedback := in.RevisionInstruction.Review(); feedback != nil {
		for _, finding := range feedback.Findings() {
			place := qa.ReviewPlace(finding.Group, finding.ID)
			changed := qa.ReviewSourceIdentity(manifest, place) != qa.ReviewSourceIdentity(in.Manifest, place)
			answers = append(answers, qa.CaseAnswer{Group: finding.Group, ID: finding.ID, Accept: changed, Reason: "checked against the requirement"})
		}
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Answers: answers})
	if rejected := d.run.RejectedResults[id]; rejected.Reason != "" {
		d.t.Fatal("the revised cases were not admitted", rejected.Reason)
	}
	d.drive()
}

// acceptFindings answers every finding of the reopened design as accepted.
func acceptFindings(input workflow.ValidationInput) []worker.Answer {
	var answers []worker.Answer
	review := input.RevisionInstruction.Review()
	for _, group := range qa.ReviewGroups() {
		for index, id := range input.Manifest.ReviewIDs(group) {
			if row, reviewed := review.Decision(group, id); reviewed && row.Status == qa.StatusFail {
				answers = append(answers, worker.Answer{Kind: group, Entry: index + 1, Accept: true, Reason: "the finding holds"})
			}
		}
	}
	return answers
}

// declineFindings keeps the design as it is against every finding.
func declineFindings(d *validationDriver) {
	d.t.Helper()
	reviseCases(d, func(*qa.AcceptanceManifest) {})
}

// revisePreparation changes only the case at the given position.
func revisePreparation(d *validationDriver, position int) {
	d.t.Helper()
	reviseCases(d, func(manifest *qa.AcceptanceManifest) {
		manifest.Cases[position].Preconditions += "; from a clean record"
	})
}

func rejectRounds(d *validationDriver, rounds int, rejected map[string]string) {
	d.t.Helper()
	for round := range rounds {
		if round > 0 {
			declineFindings(d)
		}
		judgeCases(d, rejected)
	}
}

// DisputeFixture has two rejected places of a case set awaiting the main
// agent's judgment for the public drive command.
func DisputeFixture(t *testing.T, admission Admission) *Application {
	t.Helper()
	d := validationWorkDriver(t, admission, "blackbox", "quality")
	disputeSimpleCases(d, map[string]string{"REQ-001": uncovered, "normal": unprepared})
	return d.f
}

// disputeSimpleCases designs the command's two cases and has the given places
// rejected as often as the limit allows.
func disputeSimpleCases(d *validationDriver, rejected map[string]string) {
	d.t.Helper()
	reviseCases(d, func(manifest *qa.AcceptanceManifest) {
		*manifest = simpleManifest(workflow.ValidationInput{Manifest: *manifest})
	})
	rejectRounds(d, 2, rejected)
}

// disputedCases has the given places rejected as often as the limit allows.
func disputedCases(t *testing.T, rejected map[string]string) *validationDriver {
	t.Helper()
	d := caseReviewRun(t)
	rejectRounds(d, 2, rejected)
	if d.run.Adjudication == nil || len(d.run.Adjudication.Disputes) != len(rejected) {
		t.Fatal("the rejected places do not await a judgment", d.run.Adjudication)
	}
	return d
}

// ruleCases submits one judgment for each disputed place in its order.
func ruleCases(d *validationDriver, judgments ...workflow.FindingJudgment) error {
	d.t.Helper()
	candidate, err := answerJudgments(d, judgments...)
	if err != nil {
		return err
	}
	_, _, _, err = d.f.submit(candidate.Event, "", false)
	d.reopen()
	d.drive()
	return err
}

func mustRuleCases(d *validationDriver, judgments ...workflow.FindingJudgment) {
	d.t.Helper()
	if err := ruleCases(d, judgments...); err != nil {
		d.t.Fatal(err)
	}
}

// requireFrozenCases requires the case set to await nothing but its execution.
func requireFrozenCases(d *validationDriver) {
	d.t.Helper()
	for _, input := range d.run.ValidationInputs {
		if input.Handler != definition.HandlerDevelopmentBatch {
			d.t.Fatal("settled cases still have work", input.Handler)
		}
	}
	if set := d.run.Validation.Sets[qa.ReviewBlackbox]; set.Status != "FROZEN" || d.run.Adjudication != nil || len(d.run.PendingAsks) != 0 {
		d.t.Fatal("the case set is not settled", set.Status, d.run.Adjudication, d.run.PendingAsks)
	}
}

// completeCaseRun finishes development, executes every case but the given ones
// and passes the gate.
func completeCaseRun(d *validationDriver, unexecuted ...string) {
	d.t.Helper()
	finishDevelopment(d)
	d.materialize()
	id, in := d.action(definition.HandlerQAExecution)
	report := executionFor(in)
	var executed, expected []string
	for _, record := range report.Records {
		executed = append(executed, record.CaseID)
	}
	for _, item := range d.run.Validation.Sets[qa.ReviewBlackbox].Manifest.Cases {
		if !slices.Contains(unexecuted, item.CaseID) {
			expected = append(expected, item.CaseID)
		}
	}
	slices.Sort(executed)
	slices.Sort(expected)
	if !slices.Equal(executed, expected) {
		d.t.Fatal("not exactly the cases still to verify were executed", executed)
	}
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.reopen()
	d.drive()
	if waves := d.run.Validation.Waves; waves[len(waves)-1].Status != "COMPLETE" {
		d.t.Fatal("validation did not complete", waves[len(waves)-1].Status)
	}
}

func issuedContext(d *validationDriver, action string) string {
	d.t.Helper()
	input, ok := driverState(d.t, d).WorkerInput(action, d.f.definition)
	if !ok {
		d.t.Fatal("the action has no issued input", action)
	}
	sections, err := worker.ContextSections(input)
	if err != nil {
		d.t.Fatal(err)
	}
	context, err := json.Marshal(sections)
	if err != nil {
		d.t.Fatal(err)
	}
	return string(context)
}

func requireOwed(d *validationDriver, owed []string, want ...string) {
	d.t.Helper()
	slices.Sort(want)
	if !slices.Equal(owed, want) {
		d.t.Fatalf("the review owed %v, want %v", owed, want)
	}
}

// Every judgment is recorded without asking the user, holds for its place alone
// and decides what happens to it next.
func TestCaseRulings(t *testing.T) {
	t.Parallel()
	const reason = "写入中断由发布前检查覆盖"
	for _, decision := range []string{workflow.FindingDismissed, workflow.FindingDeferred, workflow.FindingNew, workflow.FindingRequirement} {
		t.Run(decision, func(t *testing.T) {
			t.Parallel()
			d := disputedCases(t, map[string]string{"normal": unprepared})
			dispute := d.run.Adjudication.Disputes[0]
			if dispute.Position.ID != "normal" || len(dispute.Exchange) != 2 || len(d.run.PendingAsks) != 0 {
				t.Fatal("the place is not handed over with its exchange", dispute, d.run.PendingAsks)
			}
			if err := ruleCases(d, workflow.FindingJudgment{Decision: workflow.FindingReassigned, Reason: reason}); err == nil {
				t.Fatal("a place was left to a kind of case that the run does not have")
			}
			mustRuleCases(d, workflow.FindingJudgment{Decision: decision, Reason: reason})
			if d.run.Adjudication != nil || len(d.run.Review.RuledCases) != 1 {
				t.Fatal("the judgment is not recorded", d.run.Adjudication, d.run.Review.RuledCases)
			}
			reviews := len(d.run.Validation.Sets[qa.ReviewBlackbox].ReviewHistory)
			switch decision {
			case workflow.FindingDismissed, workflow.FindingDeferred:
				requireFrozenCases(d)
				var unexecuted []string
				if decision == workflow.FindingDeferred {
					unexecuted = []string{"normal"}
				}
				completeCaseRun(d, unexecuted...)
				tally := workflow.CaseTally{Kind: qa.ReviewBlackbox, Passed: len(d.run.Validation.Sets[qa.ReviewBlackbox].Manifest.Cases) - len(unexecuted), Unverified: len(unexecuted)}
				if got := driverState(t, d).CaseTallies(); !slices.Equal(got, []workflow.CaseTally{tally}) {
					t.Fatal("the cases are not counted by what became of them", got, tally)
				}
				if len(d.run.Validation.Sets[qa.ReviewBlackbox].ReviewHistory) != reviews {
					t.Fatal("a settled place was reviewed again")
				}
				waived := d.run.WaivedProblems
				if decision == workflow.FindingDismissed && (len(waived) != 0 || len(d.run.NotGuaranteed) != 0) {
					t.Fatal("a finding that does not hold is reported as a gap", waived, d.run.NotGuaranteed)
				}
				if decision == workflow.FindingDeferred && (len(d.run.NotGuaranteed) == 0 || len(waived) != 1 || waived[0].Message != unprepared || waived[0].Reason != reason) {
					t.Fatal("the final result does not state what was left unverified", waived, d.run.NotGuaranteed)
				}
			case workflow.FindingNew:
				design, _ := d.action(definition.HandlerQADesign)
				if context := issuedContext(d, design); !strings.Contains(context, reason) {
					t.Fatal("the designer does not receive the judgment", context)
				}
				revisePreparation(d, 0)
				judgeCases(d, map[string]string{"normal": unprepared})
				again := d.run.Adjudication
				if again == nil || slices.Contains(again.Disputes[0].Decisions, workflow.FindingNew) || len(again.Disputes[0].Exchange) != 3 {
					t.Fatal("a rejected replacement is not judged without another replacement", again)
				}
			case workflow.FindingRequirement:
				if d.run.PendingRequirementAsk == nil {
					t.Fatal("the user is not asked to change the requirement", d.run.PendingAsks)
				}
			}
		})
	}
}

// Rounds are counted for each place, whatever else is rejected beside it.
func TestRejectionsAreCountedForEachPlace(t *testing.T) {
	t.Parallel()
	d := caseReviewRun(t)
	judgeCases(d, map[string]string{"normal": unprepared})
	revisePreparation(d, 0)
	judgeCases(d, map[string]string{"REQ-001": uncovered})
	if d.run.Adjudication != nil {
		t.Fatal("places rejected once each await a judgment", d.run.Adjudication.Disputes)
	}
	declineFindings(d)
	judgeCases(d, map[string]string{"REQ-001": uncovered})
	if d.run.Adjudication == nil || len(d.run.Adjudication.Disputes) != 1 || d.run.Adjudication.Disputes[0].Position.ID != "REQ-001" {
		t.Fatal("the place rejected twice does not await its judgment alone", d.run.Adjudication)
	}
	for _, input := range d.run.ValidationInputs {
		if input.Handler == definition.HandlerQADesign || input.Handler == definition.HandlerQAReview {
			t.Fatal("case work went on before the judgment", input.Handler)
		}
	}
}

// A designer receives the findings it still has to answer and what was left to
// other verification. A reviewer also receives what earlier rounds settled.
func TestDesignerReceivesOnlyOpenExchanges(t *testing.T) {
	t.Parallel()
	t.Run("resolved finding", func(t *testing.T) {
		t.Parallel()
		d := caseReviewRun(t)
		judgeCases(d, map[string]string{"normal": unprepared})
		revisePreparation(d, 0)
		judgeCases(d, map[string]string{"REQ-001": uncovered})
		design, _ := d.action(definition.HandlerQADesign)
		if context := issuedContext(d, design); !strings.Contains(context, uncovered) || strings.Contains(context, unprepared) {
			t.Fatal("the designer does not receive exactly the open finding", context)
		}
		declineFindings(d)
		review, _ := d.action(definition.HandlerQAReview)
		if context := issuedContext(d, review); !strings.Contains(context, uncovered) || !strings.Contains(context, unprepared) {
			t.Fatal("the reviewer does not receive every earlier round", context)
		}
	})
	const settled = "写入中断不在本类用例内验证"
	for decision, shown := range map[string]bool{workflow.FindingDismissed: false, workflow.FindingDeferred: true} {
		t.Run(decision, func(t *testing.T) {
			t.Parallel()
			d := disputedCases(t, map[string]string{"REQ-001": uncovered, "normal": unprepared})
			mustRuleCases(d,
				workflow.FindingJudgment{Decision: workflow.FindingNew, Reason: "换故障注入"},
				workflow.FindingJudgment{Decision: decision, Reason: settled})
			design, _ := d.action(definition.HandlerQADesign)
			if context := issuedContext(d, design); !strings.Contains(context, uncovered) || strings.Contains(context, settled) != shown {
				t.Fatal("the designer does not receive exactly what still applies", context)
			}
		})
	}
}

// The conversation shows every judgment once, also when the next one follows
// before the first was shown.
func TestEveryRulingIsShownOnce(t *testing.T) {
	t.Parallel()
	d := disputedCases(t, map[string]string{"normal": unprepared})
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingNew, Reason: "换故障注入"})
	revisePreparation(d, 0)
	judgeCases(d, map[string]string{"normal": unprepared})
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDismissed, Reason: "命令自带断开点"})
	var shown []string
	for len(d.run.Review.UntoldRulings) != 0 {
		shown = append(shown, d.run.Review.UntoldRulings[0].Ruling.Decision)
		if told, err := d.f.AcknowledgeRulings(d.run.rulingShow().Item); !told || err != nil {
			t.Fatal(told, err)
		}
		d.reopen()
		d.drive()
	}
	if !slices.Equal(shown, []string{workflow.FindingNew, workflow.FindingDismissed}) {
		t.Fatal("a judgment was not shown exactly once", shown)
	}
}

// The user keeps the requirement, so the place is judged again without that choice.
func TestKeptRequirementIsJudgedAgain(t *testing.T) {
	t.Parallel()
	d := disputedCases(t, map[string]string{"normal": unprepared})
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingRequirement, Reason: "两处原文矛盾"})
	ask := d.run.PendingRequirementAsk
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Choice: "abort", Token: ask.Token}})
	d.reopen()
	d.drive()
	if d.run.Adjudication == nil || slices.Contains(d.run.Adjudication.Disputes[0].Decisions, workflow.FindingRequirement) {
		t.Fatal("the place is not judged again", d.run.Adjudication)
	}
}

// Reopening the case set is how the user overturns a judgment.
func TestReopenedCasesOverturnTheRuling(t *testing.T) {
	t.Parallel()
	d := disputedCases(t, map[string]string{"normal": unprepared})
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "两类用例都做不到"})
	requireFrozenCases(d)
	d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
	d.reopen()
	d.drive()
	revisePreparation(d, 0)
	if owed := judgeCases(d, nil); !slices.Contains(owed, "normal") || len(d.run.WaivedProblems) != 0 {
		t.Fatal("the judgment outlived the user's decision", owed, d.run.WaivedProblems)
	}
	requireFrozenCases(d)
}

// Findings of the product review and the proposed plan stay with the user's own window.
func TestReviewFindingsNeedTheUsersWindow(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, d *validationDriver) {
		t.Helper()
		ask := d.run.PendingAsks[askPosition(t, d.run, workflow.ControlReviewFindingDecision)-1]
		if options, err := d.f.ConversationOptions(d.run, ask); err != nil || len(options) != 0 {
			t.Fatal("the conversation offers the decision", options, err)
		}
		candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReviewFindingDecision), Choice: "dismiss"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := d.f.SubmitConversationControl(host.Call{}, candidate); err == nil || !strings.Contains(err.Error(), "USER_WINDOW_REQUIRED") {
			t.Fatal("the conversation decided the finding", err)
		}
		group, err := d.f.PendingDecisions(d.run, DecisionConversation, nil)
		if err != nil || len(group.Offers) != 1 {
			t.Fatal("a host without a form is not told to use the window", err)
		}
	}
	t.Run("product review", func(t *testing.T) {
		t.Parallel()
		d := startValidationDriver(t, nil)
		var id string
		for key, pending := range d.run.PendingActions {
			if pending.ReviewSeries == review.ProductReview {
				id = key
			}
		}
		d.receipt(id)
		event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), id, d.host(), "product-review", workflow.ReviewResultEvidence{
			Action: review.ProductReview, DispatchID: id, RequirementRevision: d.revision, Status: "PASS",
			Findings: []review.Finding{{Severity: "P2", Title: "命令标题缺少输入行为", Message: "Clarify the title", NormalPath: "Read the requirement", ActualError: "The title does not identify the command behavior"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		d.submit(event)
		verifyReviewFixture(t, d, event)
		refused(t, d)
	})
	t.Run("proposed plan", func(t *testing.T) {
		t.Parallel()
		d := startValidationDriver(t, nil)
		passPreDevelopmentReviews(t, d, commandPlan())
		if d.run.Review.PlanProposal == nil {
			t.Fatal("the plan is not awaiting a decision")
		}
		refused(t, d)
	})
}

func TestRulingEndsWithTheMeaningOfItsPoint(t *testing.T) {
	t.Parallel()
	for _, classification := range []string{workflow.RequirementClassificationChanged, workflow.RequirementClassificationPreserved} {
		t.Run(classification, func(t *testing.T) {
			t.Parallel()
			d := disputedCases(t, map[string]string{"REQ-002": uncovered})
			mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDismissed, Reason: "记录在写入完成后才出现"})
			requireFrozenCases(d)
			reviseRequirement(t, d, strings.Replace(twoRequirements, recordedPoint, "成功的输入出现在记录文件的最后一行。", 1), classification)
			d.drive()
			if classification == workflow.RequirementClassificationPreserved {
				requireFrozenCases(d)
				return
			}
			refreshValidationPlan(d, commandPlan())
			d.drive()
			revisePreparation(d, 2)
			requireOwed(d, judgeCases(d, map[string]string{"REQ-002": uncovered}), "REQ-002", "AC-002", "recorded", "unrecorded")
			if d.run.Adjudication != nil {
				t.Fatal("a first rejection under the new meaning awaits a judgment", d.run.Adjudication)
			}
			d.action(definition.HandlerQADesign)
		})
	}
}

func TestCaseReviewOwesOnlyWhatARevisionConcerns(t *testing.T) {
	t.Parallel()
	for name, revision := range map[string]struct {
		edit func(*qa.AcceptanceManifest)
		owed []string
	}{
		"one case": {func(manifest *qa.AcceptanceManifest) {
			added := manifest.Cases[2]
			added.CaseID, added.Steps = "interrupted", "interrupt the run and read the record"
			manifest.Cases = append(manifest.Cases, added)
			manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-002", PointID: "AC-002", CaseID: added.CaseID})
		}, []string{"REQ-002", "AC-002", "interrupted"}},
		"one mapping": {func(manifest *qa.AcceptanceManifest) {
			manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-002", PointID: "AC-002", CaseID: "invalid"})
		}, []string{"REQ-001", "REQ-002", "AC-001", "AC-002", "invalid"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := caseReviewRun(t)
			requireOwed(d, judgeCases(d, map[string]string{"AC-002": uncovered}), "REQ-001", "REQ-002", "AC-001", "AC-002", "normal", "invalid", "recorded", "unrecorded", "clean")
			reviseCases(d, revision.edit)
			requireOwed(d, judgeCases(d, nil), revision.owed...)
			requireFrozenCases(d)
		})
	}
}

func TestRewordedRequirementEndsItsRejection(t *testing.T) {
	t.Parallel()
	d := disputedCases(t, map[string]string{"REQ-002": uncovered})
	reviseRequirement(t, d, strings.Replace(twoRequirements, recordingText, recordingText+"写入中断由白盒验证。", 1), workflow.RequirementClassificationPreserved)
	d.drive()
	if d.run.Adjudication != nil {
		t.Fatal("the rejections of the previous text still await a judgment", d.run.Adjudication)
	}
	requireOwed(d, judgeCases(d, map[string]string{"REQ-002": uncovered}), "REQ-002")
	if d.run.Adjudication != nil {
		t.Fatal("the rejections of the previous text still count")
	}
	declineFindings(d)
	judgeCases(d, map[string]string{"REQ-002": uncovered})
	if d.run.Adjudication == nil {
		t.Fatal("two rejections of the current text do not await a judgment")
	}
}

// The designer answers a suggestion to an approved case, and what it changes on
// that advice is not reviewed again.
func TestSuggestedChangeNeedsNoReview(t *testing.T) {
	t.Parallel()
	const suggestion = "drop the read-back"
	for name, test := range map[string]struct{ adopted, rejected bool }{
		"adopted":                    {true, false},
		"declined":                   {false, false},
		"adopted beside a rejection": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := caseReviewRun(t)
			id, in := d.action(definition.HandlerQAReview)
			review := approvedReview(in.Manifest)
			review.CaseDecisions[0].SuggestedChange = suggestion
			if test.rejected {
				review.CaseDecisions[1].Status, review.SetStatus = qa.StatusFail, qa.StatusFail
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: string(review.SetStatus), Review: &review})
			d.reopen()
			d.drive()
			_, in = d.action(definition.HandlerQADesign)
			if findings := in.RevisionInstruction.Review().Findings(); len(findings) != map[bool]int{false: 1, true: 2}[test.rejected] {
				t.Fatal("the designer does not answer every finding", findings)
			}
			reviseCases(d, func(manifest *qa.AcceptanceManifest) {
				if test.adopted {
					manifest.Cases[0].Steps = "run directly"
				}
				if test.rejected {
					manifest.Cases[1].Preconditions += "; from a clean record"
				}
			})
			if test.rejected {
				requireOwed(d, judgeCases(d, nil), "REQ-001", "AC-001", "invalid")
			}
			requireFrozenCases(d)
			set := d.run.Validation.Sets[qa.ReviewBlackbox]
			if len(set.ReviewHistory) != map[bool]int{false: 1, true: 2}[test.rejected] || (set.Manifest.Cases[0].Steps == "run directly") != test.adopted {
				t.Fatal("the answered suggestion was reviewed again or lost", len(set.ReviewHistory), set.Manifest.Cases[0].Steps)
			}
			completeCaseRun(d)
			listed := slices.ContainsFunc(d.run.DeferredProblems, func(problem workflow.ProblemDisposition) bool {
				return problem.Severity == "P3" && problem.Message == suggestion
			})
			if listed == test.adopted || len(d.run.NotGuaranteed) != 0 {
				t.Fatal("the final result does not list exactly the declined suggestion", d.run.DeferredProblems, d.run.NotGuaranteed)
			}
		})
	}
}

func TestRestartedCaseReviewStartsOver(t *testing.T) {
	t.Parallel()
	d := disputedCases(t, map[string]string{"REQ-002": uncovered})
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "两类用例都做不到"})
	requireFrozenCases(d)
	continueBusinessNode(d, "qa-review:BLACKBOX")
	d.drive()
	owed := judgeCases(d, map[string]string{"REQ-002": uncovered})
	requireOwed(d, owed, "REQ-001", "REQ-002", "AC-001", "AC-002", "normal", "invalid", "recorded", "unrecorded", "clean")
	if d.run.Adjudication != nil {
		t.Fatal("rejections before the restart still count", d.run.Adjudication)
	}
}

// A place that a judgment leaves to the white-box cases reaches their design and
// review. Cases that were already approved are reviewed for it first and are
// designed again only when they do not cover it.
func TestReassignedCaseIsNotExecuted(t *testing.T) {
	t.Parallel()
	d := caseReviewRun(t, "whitebox")
	rejectRounds(d, 2, map[string]string{"normal": unprepared})
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingReassigned, Reason: "由白盒注入故障"})
	for _, row := range d.run.Validation.Sets[qa.ReviewBlackbox].Review.CaseDecisions {
		if row.Waived != (row.ID == "normal") {
			t.Fatal("not exactly the reassigned case leaves the execution", row)
		}
	}
	finishDevelopment(d)
	d.materialize()
	id, in := qaModeAction(d, definition.HandlerQADesign, qa.ReviewWhitebox)
	manifest := in.Manifest
	for _, number := range []string{"001", "002"} {
		manifest.Cases = append(manifest.Cases, qa.AcceptanceCase{CaseID: "white-" + number, Scenario: "FAILURE", TestRef: "app_test.go::TestFailure" + number, Oracle: "specified input outcome"})
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-" + number, PointID: "AC-" + number, CaseID: "white-" + number})
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	id, in = qaModeAction(d, definition.HandlerQAReview, qa.ReviewWhitebox)
	approved := approvedReview(in.Manifest)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
	d.materialize()
	d.reportQAExecution(qa.ReviewBlackbox, false)
	d.reportQAExecution(qa.ReviewWhitebox, false)
	want := []workflow.CaseTally{{Kind: qa.ReviewBlackbox, Passed: 3, Reassigned: 1, Later: qa.ReviewWhitebox}, {Kind: qa.ReviewWhitebox, Passed: 2}}
	if got := driverState(t, d).CaseTallies(); !slices.Equal(got, want) {
		t.Fatal("the cases are not counted by what became of them", got)
	}
}

func TestReassignedPlaceReachesWhitebox(t *testing.T) {
	t.Parallel()
	const reason = "inject a write failure"
	for name, test := range map[string]struct{ approved, covered bool }{
		"designed afterwards":           {},
		"covered by approved cases":     {approved: true, covered: true},
		"not covered by approved cases": {approved: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := caseReviewRun(t, "whitebox")
			design := func(scenario string, requirements ...string) (issued string) {
				t.Helper()
				id, in := qaModeAction(d, definition.HandlerQADesign, qa.ReviewWhitebox)
				issued = issuedContext(d, id)
				manifest := in.Manifest
				for _, number := range requirements {
					id := "white-" + number + "-" + scenario
					manifest.Cases = append(manifest.Cases, qa.AcceptanceCase{CaseID: id, Scenario: scenario, TestRef: "app_test.go::Test" + scenario + number, Oracle: "specified input outcome"})
					manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-" + number, PointID: "AC-" + number, CaseID: id})
				}
				result := workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest}
				if len(requirements) != 0 {
					result.Development = &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}
				}
				if instruction := in.RevisionInstruction.Review(); instruction != nil {
					for _, finding := range instruction.Findings() {
						result.Answers = append(result.Answers, qa.CaseAnswer{Group: finding.Group, ID: finding.ID, Accept: true, Reason: "added"})
					}
				}
				d.business(id, result)
				d.drive()
				if refusal := d.run.RejectedResults[id].Reason; refusal != "" {
					t.Fatal("the white-box design was refused", refusal)
				}
				d.materialize()
				return issued
			}
			review := func(rejected ...string) workflow.ValidationInput {
				t.Helper()
				id, in := qaModeAction(d, definition.HandlerQAReview, qa.ReviewWhitebox)
				review := approvedReview(in.Manifest)
				for _, group := range qa.ReviewGroups() {
					rows := *review.Decisions(group)
					for i := range rows {
						if carried, ok := in.CarriedReview.Decision(group, rows[i].ID); ok {
							rows[i] = carried
						}
					}
				}
				review.Scope = in.ReviewScope
				for i, row := range review.SourceDecisions {
					if slices.Contains(rejected, row.ID) {
						review.SourceDecisions[i].Status, review.SourceDecisions[i].Reason, review.SetStatus = qa.StatusFail, uncovered, qa.StatusFail
					}
				}
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: string(review.SetStatus), Review: &review})
				d.drive()
				return in
			}
			if test.approved {
				finishDevelopment(d)
				d.materialize()
				design("FAILURE", "001", "002")
				review()
			}
			rejectBlackbox := func() {
				t.Helper()
				id, in := qaModeAction(d, definition.HandlerQAReview, qa.ReviewBlackbox)
				review := approvedReview(in.Manifest)
				review.SourceDecisions[1].Status, review.SourceDecisions[1].Reason, review.SetStatus = qa.StatusFail, uncovered, qa.StatusFail
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Review: &review})
				d.reopen()
				d.drive()
			}
			rejectBlackbox()
			declineFindings(d)
			rejectBlackbox()
			mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingReassigned, Reason: reason})
			if status := d.run.Validation.Sets[qa.ReviewBlackbox].Status; status != "FROZEN" {
				t.Fatal("the black-box cases are not settled", status)
			}
			if test.approved {
				var rejected []string
				if !test.covered {
					rejected = []string{"REQ-002"}
				}
				reviewed := review(rejected...)
				if carried := reviewed.CarriedReview; len(reviewed.Reassigned["REQ-002"]) != 1 || len(carried.CaseDecisions) != 2 || len(carried.PointDecisions) != 2 || len(carried.SourceDecisions) != 1 {
					t.Fatal("the white-box review does not judge exactly what was left to it", reviewed.Reassigned, carried)
				}
			} else {
				finishDevelopment(d)
				d.materialize()
			}
			if !test.covered {
				scenario, added := "FAILURE", []string{"001", "002"}
				if test.approved {
					scenario, added = "BOUNDARY", []string{"002"}
				}
				if issued := design(scenario, added...); !strings.Contains(issued, reason) {
					t.Fatal("the white-box designer does not take over what was left to it", issued)
				}
				review()
			}
			if set := d.run.Validation.Sets[qa.ReviewWhitebox]; set.Status != "FROZEN" {
				t.Fatal("the white-box cases are not settled", set.Status)
			}
		})
	}
}

// sharedPreparation has the cases of REQ-001 rejected as often as the limit
// allows, the last time after they were moved to "baseline", an approved step that
// only they use.
func sharedPreparation(t *testing.T, rejected map[string]string, others ...string) *validationDriver {
	t.Helper()
	d := caseReviewRun(t, others...)
	judgeCases(d, map[string]string{"normal": unprepared, "invalid": unprepared})
	reviseCases(d, addBaseline)
	last := map[string]string{"normal": unprepared, "invalid": unprepared}
	maps.Copy(last, rejected)
	judgeCases(d, last)
	if d.run.Adjudication == nil || len(d.run.Adjudication.Disputes) != 2 {
		t.Fatal("not exactly the two cases await a judgment", d.run.Adjudication)
	}
	return d
}

// A case is judged by the first review that approves the shared steps it uses.
// Until then only the step goes back to the designer or awaits a judgment.
func TestCasesAwaitTheSharedStepTheyUse(t *testing.T) {
	t.Parallel()
	const broken, opinion = "The preparation does not start.", "The case accepts an empty baseline."
	revisedWithStep := func(t *testing.T) (*validationDriver, map[string]string) {
		t.Helper()
		d := caseReviewRun(t)
		rejectRounds(d, 2, map[string]string{"normal": unprepared, "invalid": unprepared})
		rewrite := workflow.FindingJudgment{Decision: workflow.FindingNew, Reason: "与改动前的命令对比"}
		mustRuleCases(d, rewrite, rewrite)
		reviseCases(d, addBaseline)
		rejected := map[string]string{"normal": opinion, "invalid": opinion, "baseline": broken}
		judgeCases(d, rejected)
		requireOnlyStepReturned(d, "baseline", opinion)
		return d, rejected
	}
	repairStep := func(d *validationDriver) {
		reviseCases(d, func(manifest *qa.AcceptanceManifest) {
			manifest.SharedSteps = slices.Clone(manifest.SharedSteps)
			manifest.SharedSteps[1].Procedure += " in a directory of its own"
		})
	}
	t.Run("approved with the repaired step", func(t *testing.T) {
		t.Parallel()
		d, _ := revisedWithStep(t)
		repairStep(d)
		requireOwed(d, judgeCases(d, nil), "REQ-001", "AC-001", "normal", "invalid", "baseline")
		requireFrozenCases(d)
	})
	t.Run("rejected after the step was repaired", func(t *testing.T) {
		t.Parallel()
		d, _ := revisedWithStep(t)
		repairStep(d)
		judgeCases(d, map[string]string{"normal": opinion})
		if d.run.Adjudication == nil || len(d.run.Adjudication.Disputes) != 1 {
			t.Fatal("not exactly the rejected case awaits a judgment", d.run.Adjudication)
		}
		if dispute := d.run.Adjudication.Disputes[0]; dispute.Position.ID != "normal" || slices.Contains(dispute.Decisions, workflow.FindingNew) {
			t.Fatal("the case is not judged without another replacement", dispute.Position, dispute.Decisions)
		}
	})
	t.Run("step rejected up to the limit", func(t *testing.T) {
		t.Parallel()
		d, rejected := revisedWithStep(t)
		repairStep(d)
		judgeCases(d, rejected)
		if d.run.Adjudication == nil || len(d.run.Adjudication.Disputes) != 1 || d.run.Adjudication.Disputes[0].Position.ID != "baseline" {
			t.Fatal("not exactly the step awaits a judgment", d.run.Adjudication)
		}
		mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDismissed, Reason: "准备步骤可以运行"})
		requireOwed(d, judgeCases(d, nil), "normal", "invalid")
		requireFrozenCases(d)
	})
}

func addBaseline(manifest *qa.AcceptanceManifest) {
	baseline := manifest.SharedSteps[0]
	baseline.ID, baseline.Procedure = "baseline", "build the command as it was before the change"
	manifest.SharedSteps = append(slices.Clone(manifest.SharedSteps), baseline)
	for i := range 2 {
		manifest.Cases[i].SharedSteps = []string{"clean", "baseline"}
	}
}

// requireOnlyStepReturned requires the designer to answer for the step alone while
// it still reads what the review said of the cases.
func requireOnlyStepReturned(d *validationDriver, step, opinion string) {
	d.t.Helper()
	if d.run.Adjudication != nil {
		d.t.Fatal("a judgment is asked for before the step is repaired", d.run.Adjudication.Disputes)
	}
	id, in := d.action(definition.HandlerQADesign)
	if findings := in.RevisionInstruction.Review().Findings(); len(findings) != 1 || findings[0].Group != qa.ReviewSharedStep || findings[0].ID != step {
		d.t.Fatal("not exactly the step went back to the designer", findings)
	}
	if !strings.Contains(issuedContext(d, id), opinion) {
		d.t.Fatal("the designer does not see what the review said of the cases")
	}
}

func TestSharedStepEndsWithTheCasesThatUseIt(t *testing.T) {
	t.Parallel()
	first := workflow.FindingJudgment{Decision: workflow.FindingReassigned, Reason: "白盒核对正常输入"}
	second := workflow.FindingJudgment{Decision: workflow.FindingReassigned, Reason: "白盒核对无效输入"}
	t.Run("all reassigned", func(t *testing.T) {
		t.Parallel()
		d := sharedPreparation(t, nil, "whitebox")
		mustRuleCases(d, first, second)
		requireFrozenCases(d)
		finishDevelopment(d)
		d.materialize()
		_, in := qaModeAction(d, definition.HandlerQADesign, qa.ReviewWhitebox)
		var owed []string
		for _, ruling := range in.Reassigned["REQ-001"] {
			owed = append(owed, ruling.Reason)
		}
		if !slices.Equal(owed, []string{first.Reason, second.Reason}) || len(in.Reassigned) != 1 {
			t.Fatal("the white-box cases do not take over each judgment once", in.Reassigned)
		}
		if len(d.run.Review.RuledCases) != 2 {
			t.Fatal("the user is not told exactly the two judgments", d.run.Review.RuledCases)
		}
	})
	t.Run("all left unverified", func(t *testing.T) {
		t.Parallel()
		d := sharedPreparation(t, nil)
		const reason = "两类用例都做不到"
		mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: reason}, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: reason})
		requireFrozenCases(d)
		completeCaseRun(d, "normal", "invalid")
		if len(d.run.WaivedProblems) != 2 || len(d.run.DeferredProblems) != 0 {
			t.Fatal("the final result does not list exactly the two cases", d.run.WaivedProblems, d.run.DeferredProblems)
		}
	})
	t.Run("one case still uses it", func(t *testing.T) {
		t.Parallel()
		d := sharedPreparation(t, nil)
		mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "本次不验证"}, workflow.FindingJudgment{Decision: workflow.FindingDismissed, Reason: "用例本身没有问题"})
		requireFrozenCases(d)
		completeCaseRun(d, "normal")
	})
	t.Run("overturned after another review", func(t *testing.T) {
		t.Parallel()
		d := sharedPreparation(t, map[string]string{"AC-001": uncovered})
		mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "本次不验证"}, workflow.FindingJudgment{Decision: workflow.FindingDeferred, Reason: "本次不验证"})
		reviseCases(d, func(manifest *qa.AcceptanceManifest) {
			added := manifest.Cases[0]
			added.CaseID, added.Steps, added.SharedSteps = "repeated", "run twice with valid input", []string{"clean"}
			manifest.Cases = append(manifest.Cases, added)
			manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: added.CaseID})
		})
		requireOwed(d, judgeCases(d, nil), "REQ-001", "AC-001", "repeated")
		requireFrozenCases(d)
		d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
		d.reopen()
		d.drive()
		revisePreparation(d, 0)
		if owed := judgeCases(d, nil); !slices.Contains(owed, "normal") || !slices.Contains(owed, "baseline") {
			t.Fatal("the step is not judged again with the case that uses it", owed)
		}
	})
}
