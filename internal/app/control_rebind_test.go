package app

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// displayedDecision is one prepared decision in front of the user, with the
// work that was running when it was shown.
type displayedDecision struct {
	*validationDriver
	candidate         ControlCandidate
	developer, design string
	development       workflow.ExecutionOperation
	finishDeveloper   func()
	document          string
	elsewhere         func()
}

type decisionChannel func(displayedDecision, func()) error

func inConversation(shown displayedDecision, during func()) error {
	during()
	_, run, err := shown.f.SubmitConversationControl(host.Call{}, shown.candidate)
	shown.run = run
	return err
}

func inUserWindow(shown displayedDecision, during func()) error {
	_, run, err := shown.f.SubmitUserControl(host.Call{}, shown.candidate, func(any) error { during(); return nil })
	shown.run = run
	return err
}

func throughHost(shown displayedDecision, during func()) error {
	_, run, err := shown.f.SubmitControl(host.Call{}, shown.candidate, func(any) error { during(); return nil })
	shown.run = run
	return err
}

// occurrence is something that happens to the run between showing a decision
// and submitting it.
type occurrence struct {
	name   string
	happen func(*testing.T, displayedDecision)
	// refusal is the reason the decision goes back to the user; empty when
	// nothing the user saw has changed.
	refusal string
}

func developerWrites(t *testing.T, shown displayedDecision) {
	t.Helper()
	shown.submit(fixtureExecutionFact(t, shown.f, shown.development, workflow.ExecutionRunning, "", string(shown.eventID())))
}

func developerFinishes(_ *testing.T, shown displayedDecision) { shown.finishDeveloper() }

// developmentIsSettled also freezes the finished work as the batch's candidate.
func developmentIsSettled(_ *testing.T, shown displayedDecision) {
	shown.finishDeveloper()
	shown.materialize()
}

func nothingHappens(*testing.T, displayedDecision) {}

func unrelatedQuestionOpens(t *testing.T, shown displayedDecision) {
	t.Helper()
	if err := openIndependentAbortAsk(shown.f); err != nil {
		t.Fatal(err)
	}
}

func decidedElsewhere(_ *testing.T, shown displayedDecision) { shown.elsewhere() }

func configurationIsEdited(t *testing.T, shown displayedDecision) {
	t.Helper()
	run, err := shown.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(shown.f.root, home, "project", run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
		configuration.Gates = &[]string{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	shown.drive()
}

func anotherRequirementIsConfirmed(t *testing.T, shown displayedDecision) {
	t.Helper()
	path := filepath.Join(shown.f.root, "requirements.md")
	displayed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeDocument(t, shown.validationDriver, validationDocument+"\n\n")
	revision, err := shown.f.PrepareControl(revisionInput(workflow.RequirementClassificationPreserved))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := shown.f.SubmitConversationControl(host.Call{}, revision); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, displayed, 0600); err != nil {
		t.Fatal(err)
	}
}

func runIsCancelled(t *testing.T, shown displayedDecision) {
	t.Helper()
	abort, err := shown.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := shown.f.SubmitConversationControl(host.Call{}, abort); err != nil {
		t.Fatal(err)
	}
}

func materialIsEdited(t *testing.T, shown displayedDecision) {
	writeDocument(t, shown.validationDriver, shown.document+"\n补充一句。\n")
}

func writeDocument(t *testing.T, d *validationDriver, document string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
}

func revisionInput(classification string) ControlInput {
	return ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{
		Classification: classification,
		Impact:         workflow.RequirementImpact{ChangedItems: []string{"exit status"}, TransitiveImpacts: []string{"command"}, CarryReasons: []string{"The other behavior is unchanged."}},
	}}
}

// showDecision prepares the input as the decision the user reads.
func showDecision(t *testing.T, shown displayedDecision, input ControlInput) displayedDecision {
	t.Helper()
	var err error
	if shown.candidate, err = shown.f.PrepareControl(input); err != nil {
		t.Fatal(err)
	}
	return shown
}

// developingRun has a developer and a QA designer at work. The developer's
// complete result is ready to arrive at any moment.
func developingRun(t *testing.T) displayedDecision {
	t.Helper()
	d := newValidationDriver(t, "blackbox", "quality")
	developer, input := d.action("engine.development.batch.v6")
	design, _ := d.action("engine.qa.design.v6")
	event := d.businessEvent(developer, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	event.ID = d.eventID()
	operation, err := fixtureExecution(t, d.f, developer)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = operation.Ref
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	return displayedDecision{validationDriver: d, developer: developer, design: design, development: operation, finishDeveloper: func() {
		t.Helper()
		if _, _, _, err := d.f.submit(event, "", false, *ended.Execution); err != nil {
			t.Fatal(err)
		}
	}}
}

func openRevision(t *testing.T, shown displayedDecision) {
	t.Helper()
	request, err := shown.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, shown.run, err = shown.f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
}

func changedDocument() string {
	return strings.Replace(validationDocument, "错误输入拒绝。", "错误输入退出码非零。", 1)
}

// showRevision displays the complete revision of the edited document.
func showRevision(t *testing.T, shown displayedDecision, classification string) displayedDecision {
	t.Helper()
	shown.document = validationDocument + "\n"
	if classification == workflow.RequirementClassificationChanged {
		shown.document = changedDocument()
	}
	writeDocument(t, shown.validationDriver, shown.document)
	return showDecision(t, shown, revisionInput(classification))
}

// checkRevision requires the confirmed document and exactly the displayed redo:
// a redone worker loses its duty and result, a carried one keeps both.
func checkRevision(t *testing.T, shown displayedDecision, state *workflow.State, redone ...string) {
	t.Helper()
	if state.RequirementRevision() != shown.candidate.Intake.Revision || state.RequirementBarrierActive() {
		t.Fatal("the displayed document is not the confirmed requirement", state.RequirementRevision())
	}
	confirmed := state.RequirementRevisions[len(state.RequirementRevisions)-1]
	var recorded []string
	for _, choice := range confirmed.WorkDecisions {
		if choice.Disposition == workflow.RequirementWorkRedo {
			recorded = append(recorded, choice.Work.Task.String())
		}
	}
	var displayed []string
	for _, choice := range shown.candidate.Event.Request.Package.WorkDecisions {
		if choice.Disposition == workflow.RequirementWorkRedo {
			displayed = append(displayed, choice.Work.Task.String())
		}
	}
	slices.Sort(recorded)
	slices.Sort(displayed)
	if !slices.Equal(recorded, displayed) || len(recorded) != len(redone) {
		t.Fatal("the recorded redo differs from the display", recorded, displayed)
	}
	for _, action := range []string{shown.developer, shown.design} {
		if action == "" {
			continue
		}
		_, retired := state.ObsoleteActions[action]
		if retired != slices.Contains(redone, action) {
			t.Fatal("the redone work differs from the display", action, retired)
		}
		if _, kept := state.Results[action]; retired && kept {
			t.Fatal("redone work kept its result", action)
		}
	}
}

func checkDeveloperResult(t *testing.T, shown displayedDecision, state *workflow.State, finished bool) {
	t.Helper()
	if _, accepted := state.Results[shown.developer]; accepted != finished {
		t.Fatal("the developer's result was not preserved", accepted)
	}
}

func finished(after occurrence) bool { return strings.HasPrefix(after.name, "the developer finishes") }

var (
	untouched  = occurrence{name: "nothing changes", happen: nothingHappens}
	writing    = occurrence{name: "the developer keeps writing", happen: developerWrites}
	finishing  = occurrence{name: "the developer finishes", happen: developerFinishes}
	settling   = occurrence{name: "the developer finishes and the work is settled", happen: developmentIsSettled}
	question   = occurrence{name: "an unrelated question opens", happen: unrelatedQuestionOpens}
	configured = occurrence{name: "the configuration changes", happen: configurationIsEdited, refusal: "保存配置已变化"}
	revised    = occurrence{name: "another requirement is confirmed", happen: anotherRequirementIsConfirmed, refusal: workflow.CodeStaleFreshness}
)

func refused(name string, happen func(*testing.T, displayedDecision), refusal string) occurrence {
	return occurrence{name: name, happen: happen, refusal: refusal}
}

type decisionRow struct {
	name        string
	show        func(*testing.T) displayedDecision
	channels    map[string]decisionChannel
	occurrences []occurrence
	// check examines the run right after the decision was accepted.
	check func(*testing.T, displayedDecision, *workflow.State, occurrence)
}

// The rule for every decision and every channel: progress that leaves the
// displayed content alone never sends the user back, and changed content is
// never accepted. The displayed candidate stays as it was and replays its receipt.
func runDecisionRows(t *testing.T, rows []decisionRow) {
	for _, row := range rows {
		for channel, submit := range row.channels {
			for _, during := range row.occurrences {
				t.Run(row.name+"/"+channel+"/"+during.name, func(t *testing.T) {
					shown := row.show(t)
					displayed := controlDigest(shown.candidate)
					var before workflow.Snapshot
					err := submit(shown, func() {
						during.happen(t, shown)
						var err error
						if before, err = shown.f.engine.Load(); err != nil {
							t.Fatal(err)
						}
					})
					after, loadErr := shown.f.engine.Load()
					if loadErr != nil {
						t.Fatal(loadErr)
					}
					if during.refusal != "" {
						if err == nil || !strings.Contains(err.Error(), during.refusal) || !reflect.DeepEqual(before, after) {
							t.Fatalf("changed content was not returned to the user for %q: %v", during.refusal, err)
						}
						return
					}
					if err != nil {
						t.Fatal("unchanged content was refused:", err)
					}
					record, recorded := after.State.Events[string(shown.candidate.Event.ID)]
					if !recorded || record.Acceptance.Revision != before.Revision+1 {
						t.Fatal("the decision was not adopted once on the current run", record.Acceptance)
					}
					if controlDigest(shown.candidate) != displayed {
						t.Fatal("adopting the decision rewrote the displayed candidate")
					}
					err = submit(shown, func() {})
					replayed, loadErr := shown.f.engine.Load()
					if err != nil || loadErr != nil || !reflect.DeepEqual(replayed, after) {
						t.Fatal("the displayed candidate did not replay its receipt", err, loadErr)
					}
					row.check(t, shown, after.State, during)
				})
			}
		}
	}
}

func TestRequirementRevisionFollowsItsDisplayedContent(t *testing.T) {
	runDecisionRows(t, []decisionRow{{
		name: "opening a revision",
		show: func(t *testing.T) displayedDecision {
			return showDecision(t, developingRun(t), ControlInput{Request: workflow.ControlRequestRequirementChange})
		},
		channels: map[string]decisionChannel{"conversation": inConversation},
		occurrences: []occurrence{writing, finishing, question, revised,
			refused("another revision opens", func(t *testing.T, shown displayedDecision) {
				developerWrites(t, shown)
				openRevision(t, shown)
			}, "请用 drive 处理它交回的对应工作项")},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
			ask := state.PendingAsks[string(shown.candidate.Event.ID)]
			if ask.Resolved || ask.Package != nil || ask.BaseRevision != shown.revision || !state.RequirementBarrierActive() {
				t.Fatal("the revision did not open on the confirmed requirement", ask)
			}
			checkDeveloperResult(t, shown, state, finished(during))
			if len(state.ObsoleteActions) != 0 {
				t.Fatal("opening a revision retired work", state.ObsoleteActions)
			}
		},
	}, {
		name: "a changed revision while issuance is frozen",
		show: func(t *testing.T) displayedDecision {
			shown := developingRun(t)
			openRevision(t, shown)
			return showRevision(t, shown, workflow.RequirementClassificationChanged)
		},
		channels: map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: []occurrence{untouched, writing, finishing,
			refused("the run is cancelled", runIsCancelled, workflow.CodeRequestResolved),
			refused("the document is edited", materialIsEdited, "修订的材料")},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			checkRevision(t, shown, state, shown.developer, shown.design)
		},
	}, {
		name: "a reworded revision while issuance is frozen",
		show: func(t *testing.T) displayedDecision {
			shown := developingRun(t)
			openRevision(t, shown)
			return showRevision(t, shown, workflow.RequirementClassificationPreserved)
		},
		channels:    map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: []occurrence{writing, finishing},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
			checkRevision(t, shown, state)
			checkDeveloperResult(t, shown, state, finished(during))
		},
	}, {
		name: "a complete revision",
		show: func(t *testing.T) displayedDecision {
			return showRevision(t, developingRun(t), workflow.RequirementClassificationChanged)
		},
		channels:    map[string]decisionChannel{"form": inUserWindow},
		occurrences: []occurrence{writing, finishing, settling, configured, revised},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			checkRevision(t, shown, state, shown.developer, shown.design)
		},
	}, {
		name: "a complete revision",
		show: func(t *testing.T) displayedDecision {
			return showRevision(t, developingRun(t), workflow.RequirementClassificationChanged)
		},
		channels: map[string]decisionChannel{"conversation": inConversation},
		occurrences: []occurrence{writing, configured, revised,
			refused("the work to redo is settled", developmentIsSettled, "USER_WINDOW_REQUIRED")},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			checkRevision(t, shown, state, shown.developer, shown.design)
		},
	}, {
		name: "a revision before the plan is confirmed",
		show: func(t *testing.T) displayedDecision {
			d := startValidationDriver(t, nil)
			route := routeDecisionForGates([]string{"quality"})
			d.configureRoute(&route)
			return showRevision(t, displayedDecision{validationDriver: d}, workflow.RequirementClassificationChanged)
		},
		channels: map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: []occurrence{question,
			refused("development starts", func(t *testing.T, shown displayedDecision) {
				writeDocument(t, shown.validationDriver, validationDocument)
				passPreDevelopmentReviews(t, shown.validationDriver, commandPlan())
				shown.confirmRoute(routeDecisionForGates([]string{"quality"}))
				shown.drive()
				writeDocument(t, shown.validationDriver, shown.document)
			}, workflow.CodeStaleFreshness)},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			checkRevision(t, shown, state)
		},
	}})
}

// A batch that was still queued in the display may be dispatched meanwhile. The
// user chose which responsibility to redo, not one dispatch of it.
func TestRequirementRevisionRedoesDispatchedBatch(t *testing.T) {
	d := plannedThreeBatchDriver(t, "blackbox")
	first, input := planBatchAction(d, "independent")
	shown := showRevision(t, displayedDecision{validationDriver: d}, workflow.RequirementClassificationChanged)
	err := inUserWindow(shown, func() {
		writeDocument(t, d, validationDocument)
		d.business(first, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
		d.drive()
		planBatchAction(d, "parser")
		writeDocument(t, d, shown.document)
	})
	if err != nil {
		t.Fatal("the dispatched batch sent the same redo back to the user", err)
	}
	state := driverState(t, d)
	redone := map[string]bool{}
	for _, choice := range state.RequirementRevisions[len(state.RequirementRevisions)-1].WorkDecisions {
		if choice.Disposition == workflow.RequirementWorkRedo {
			redone[choice.Work.Task.Scope] = true
		}
	}
	// Three batches and the case design cover the changed point.
	if len(redone) != 4 || state.Results[first].Digest != "" {
		t.Fatal("the revision did not redo every displayed work", redone)
	}
}

func reviewed(t *testing.T, findings ...review.Finding) displayedDecision {
	t.Helper()
	d := startValidationDriver(t, nil)
	var action string
	for id, pending := range d.run.PendingActions {
		if pending.ReviewSeries == review.ProductReview {
			action = id
		}
	}
	d.receipt(action)
	event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), action, d.host(), "review-evidence", workflow.ReviewResultEvidence{
		Action: review.ProductReview, DispatchID: action, RequirementRevision: d.revision, Status: "PASS", Findings: findings,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
	return displayedDecision{validationDriver: d, design: action, elsewhere: func() { verifyReviewFixture(t, d, event) }}
}

func finding(id, title string) review.Finding {
	return review.Finding{Severity: "P2", Title: title, Message: title, Requirement: "REQ-001", NormalPath: "run the command", ActualError: title, Locations: []string{id}}
}

func answer(t *testing.T, shown displayedDecision, input ControlInput) {
	t.Helper()
	candidate, err := shown.f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := shown.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

// questioned opens the questions about two findings of one review.
func questioned(t *testing.T) displayedDecision {
	t.Helper()
	shown := reviewed(t, finding("app.go:1", "The exit status is undocumented"), finding("app.go:2", "The usage text is missing"))
	shown.elsewhere()
	var err error
	if shown.run, err = shown.f.Show(); err != nil {
		t.Fatal(err)
	}
	return shown
}

// dismissBoth answers the two questions, which lets the run go on.
func dismissBoth(t *testing.T, shown displayedDecision) displayedDecision {
	t.Helper()
	for range 2 {
		answer(t, shown, ControlInput{Ask: askPosition(t, shown.run, workflow.ControlReviewFindingDecision), Choice: "DISMISS"})
		var err error
		if shown.run, err = shown.f.Show(); err != nil {
			t.Fatal(err)
		}
	}
	return shown
}

func corrected(finding int) ControlInput {
	return ControlInput{Request: workflow.ControlReviewFindingDecision, Review: 1, Candidate: 1, Finding: finding, Choice: "CONFIRM", Reason: "改为采纳"}
}

func TestReviewDecisionsFollowTheirDisplayedContent(t *testing.T) {
	// decided answers the displayed question, or the one next to it.
	decided := func(displayed bool) func(*testing.T, displayedDecision) {
		return func(t *testing.T, shown displayedDecision) {
			t.Helper()
			run, err := shown.f.Show()
			if err != nil {
				t.Fatal(err)
			}
			position := slices.IndexFunc(run.PendingAsks, func(ask PendingAskFace) bool {
				return ask.Control == workflow.ControlReviewFindingDecision && (ask.RequestID == string(shown.candidate.Event.Decide.Request)) == displayed
			})
			answer(t, shown, ControlInput{Ask: position + 1, Choice: "DISMISS", Reason: "在另一处说明"})
		}
	}
	runDecisionRows(t, []decisionRow{{
		name: "deciding one finding",
		show: func(t *testing.T) displayedDecision {
			shown := questioned(t)
			return showDecision(t, shown, ControlInput{Ask: askPosition(t, shown.run, workflow.ControlReviewFindingDecision), Choice: "CONFIRM"})
		},
		channels: map[string]decisionChannel{"form": inUserWindow},
		occurrences: []occurrence{{name: "the other finding is decided", happen: decided(false)},
			refused("the same finding is decided elsewhere", decided(true), workflow.CodeRequestResolved)},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			if decisions := state.ReviewSeries.ProductReview.Adjudications; len(decisions) != 2 {
				t.Fatal("a decision about one finding replaced the other", decisions)
			}
		},
	}, {
		name: "correcting a decided finding",
		show: func(t *testing.T) displayedDecision {
			return showDecision(t, dismissBoth(t, questioned(t)), corrected(1))
		},
		channels: map[string]decisionChannel{"form": inUserWindow},
		occurrences: []occurrence{
			{name: "the other finding is corrected", happen: func(t *testing.T, shown displayedDecision) { answer(t, shown, corrected(2)) }},
			refused("the same finding is corrected elsewhere", func(t *testing.T, shown displayedDecision) {
				other := corrected(1)
				other.Reason = "在另一处说明"
				answer(t, shown, other)
			}, "supersede")},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			if corrections := state.ReviewSeries.ProductReview.Corrections; len(corrections) != 2 {
				t.Fatal("a correction of one finding replaced the other", corrections)
			}
		},
	}, {
		name: "invalidating a review result",
		show: func(t *testing.T) displayedDecision {
			shown := reviewed(t)
			return showDecision(t, shown, ControlInput{ReviewVerification: &ReviewVerificationInput{Digest: shown.run.ReviewVerifications[0].Digest, InvalidReason: "The report omits its required materials."}})
		},
		channels: map[string]decisionChannel{"form": inUserWindow},
		occurrences: []occurrence{untouched, question,
			refused("the result is verified", decidedElsewhere, "already disposed")},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			if rejected := state.RejectedResults[shown.design]; rejected.Reason != shown.candidate.Input.ReviewVerification.InvalidReason || len(state.PendingReviewVerifications()) != 0 {
				t.Fatal("the invalidated result still awaits verification", rejected.Reason)
			}
			if !slices.ContainsFunc(slices.Collect(maps.Values(state.PendingActions())), func(pending workflow.PendingAction) bool {
				return pending.ReviewSeries == review.ProductReview && pending.ActionID != shown.design
			}) {
				t.Fatal("the invalidated review was not issued again", state.PendingActions())
			}
		},
	}, {
		name: "deciding the findings of one review",
		show: func(t *testing.T) displayedDecision {
			shown := reviewed(t, finding("app.go:1", "The exit status is undocumented"), finding("app.go:2", "The usage text is missing"))
			shown.elsewhere()
			run, err := shown.f.Show()
			if err != nil {
				t.Fatal(err)
			}
			var inputs []ControlInput
			for index, ask := range run.PendingAsks {
				if ask.Control == workflow.ControlReviewFindingDecision {
					inputs = append(inputs, ControlInput{Ask: index + 1, Choice: []string{"CONFIRM", "DISMISS"}[len(inputs)]})
				}
			}
			if shown.candidate, err = shown.f.PrepareControlDecisions(run, inputs); err != nil {
				t.Fatal(err)
			}
			shown.elsewhere = func() {
				single, err := shown.f.PrepareControlDecisions(run, inputs[:1])
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := shown.f.SubmitUserControl(host.Call{}, single, func(any) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			return shown
		},
		channels: map[string]decisionChannel{"form": inUserWindow},
		occurrences: []occurrence{question,
			refused("one finding is decided elsewhere", decidedElsewhere, workflow.CodeRequestResolved)},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			var dispositions []string
			for _, adjudication := range state.ReviewSeries.ProductReview.Adjudications {
				dispositions = append(dispositions, adjudication.Decision)
			}
			slices.Sort(dispositions)
			if !slices.Equal(dispositions, []string{"CONFIRM", "DISMISS"}) {
				t.Fatal("the group was not adopted as one decision", dispositions)
			}
		},
	}, {
		name: "granting a review round",
		show: func(t *testing.T) displayedDecision {
			d := newValidationDriver(t, "quality")
			for range 2 {
				continueBusinessNode(d, "product-review")
				d.drive()
				passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
			}
			continueBusinessNode(d, "product-review")
			d.drive()
			shown := showDecision(t, displayedDecision{validationDriver: d}, ControlInput{Ask: askPosition(t, d.run, workflow.ControlReviewRoundGrant), Choice: "grant", Reason: "one more round"})
			shown.elsewhere = func() {
				other, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReviewRoundGrant), Choice: "grant", Reason: "granted in the conversation"})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := d.f.SubmitConversationControl(host.Call{}, other); err != nil {
					t.Fatal(err)
				}
			}
			return shown
		},
		channels: map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: []occurrence{question,
			refused("the round is granted elsewhere", decidedElsewhere, workflow.CodeRequestResolved)},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			issued := 0
			for _, pending := range state.PendingActions() {
				if pending.ReviewSeries == review.ProductReview {
					issued++
				}
			}
			if len(state.ReviewSeries.ProductReview.Authorizations) != 1 || issued != 1 {
				t.Fatal("the grant did not issue exactly one review", state.ReviewSeries.ProductReview.Authorizations, issued)
			}
		},
	}})
}

func TestWorkerRecoveryFollowsItsDisplayedContent(t *testing.T) {
	runDecisionRows(t, []decisionRow{{
		name: "restarting a stopped worker",
		show: func(t *testing.T) displayedDecision {
			shown := developingRun(t)
			operation, err := fixtureExecution(t, shown.f, shown.design)
			if err != nil {
				t.Fatal(err)
			}
			shown.submit(fixtureExecutionFact(t, shown.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(shown.eventID())))
			shown.elsewhere = func() { continueBusinessNode(shown.validationDriver, "qa-design:BLACKBOX") }
			return showDecision(t, shown, ControlInput{Ask: askPosition(t, shown.run, workflow.ControlRecovery), Choice: "fresh"})
		},
		channels: map[string]decisionChannel{"conversation": inConversation, "host": throughHost},
		occurrences: []occurrence{writing, finishing, configured, revised,
			refused("the worker's duty is replaced", decidedElsewhere, workflow.CodeEventNotCurrent)},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
			before := shown.candidate.Run.Attempts
			key := state.DispatchBindings[shown.design].Task
			attempt, current := state.CurrentAttempt(key)
			stopped, _ := attempt.CurrentExecution()
			if !current || attempt.ActionID != shown.design || len(attempt.Executions) != len(before[key].Executions) || !strings.Contains(stopped.RetiredReason, string(shown.candidate.Event.Decide.Request)) {
				t.Fatal("the stopped worker was not replaced by this decision", stopped.RetiredReason)
			}
			if restarted, err := fixtureExecution(t, shown.f, shown.design); err != nil || restarted.Ref.AttemptID != attempt.ID || restarted.Ref.ExecutionID == stopped.ID {
				t.Fatal("the stopped worker did not restart its own duty", restarted.Ref, err)
			}
			checkDeveloperResult(t, shown, state, finished(during))
			if len(state.ObsoleteActions) != 0 {
				t.Fatal("restarting one worker retired other work", state.ObsoleteActions)
			}
		},
	}, {
		name: "handing over development",
		show: func(t *testing.T) displayedDecision {
			shown := developingRun(t)
			shown.issuedMaterial(shown.developer)
			run, err := shown.f.RequestWorkerHandoff(host.Call{}, workerNumberForAction(shown.run, shown.developer), "Transfer the unfinished work")
			if err != nil {
				t.Fatal(err)
			}
			shown.run = run
			return showDecision(t, shown, ControlInput{Ask: askPosition(t, run, workflow.ControlRecovery), Choice: "fresh", Reason: "Transfer the unfinished work"})
		},
		channels: map[string]decisionChannel{"conversation": inConversation, "host": throughHost},
		occurrences: []occurrence{writing,
			refused("the developer finishes and the work is settled", developmentIsSettled, workflow.CodeEventNotCurrent)},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			attempt, _ := state.CurrentAttempt(state.DispatchBindings[shown.developer].Task)
			execution, _ := attempt.CurrentExecution()
			if execution.StopRequestID == "" {
				t.Fatal("the handover did not stop the original developer", execution)
			}
			if _, retired := state.ObsoleteActions[shown.design]; retired {
				t.Fatal("handing over development retired QA design")
			}
		},
	}})
}

func TestRunControlsFollowTheirDisplayedContent(t *testing.T) {
	stored := func(t *testing.T, shown displayedDecision, request ControlInput, choice string) displayedDecision {
		t.Helper()
		candidate, err := shown.f.PrepareControl(request)
		if err != nil {
			t.Fatal(err)
		}
		if candidate.Event.Request.Adoption != nil {
			withdrawn := *candidate.Event.Request
			withdrawn.Adoption = nil
			candidate.Event.Request = &withdrawn
		}
		if _, shown.run, err = submitControlWithHost(t, shown.f, candidate); err != nil {
			t.Fatal(err)
		}
		return showDecision(t, shown, ControlInput{Ask: askPosition(t, shown.run, request.Request), Choice: choice, Reason: "用户决定"})
	}
	cancelled := func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
		t.Helper()
		if decision, ok := state.AbortDecision(); !ok || decision.EventID != string(shown.candidate.Event.ID) {
			t.Fatal("the run was not cancelled by this decision", decision)
		}
		checkDeveloperResult(t, shown, state, finished(during))
	}
	// Continuing from QA design redoes the designer and leaves development alone.
	redesigned := func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
		t.Helper()
		if _, retired := state.ObsoleteActions[shown.design]; !retired {
			t.Fatal("the selected node kept its superseded worker")
		}
		if _, retired := state.ObsoleteActions[shown.developer]; retired {
			t.Fatal("continuing from QA design retired development")
		}
		checkDeveloperResult(t, shown, state, finished(during))
	}
	reset := func(t *testing.T) displayedDecision {
		return stored(t, developingRun(t), ControlInput{Request: workflow.ControlReset}, "proceed")
	}
	continuation := func(t *testing.T, shown displayedDecision, node string) displayedDecision {
		return showDecision(t, shown, ControlInput{Node: businessNodeNumber(t, shown.run, node), Reason: "用户决定"})
	}
	progress := []occurrence{writing, finishing, configured, revised}
	runDecisionRows(t, []decisionRow{{
		name: "cancelling the run",
		show: func(t *testing.T) displayedDecision {
			return showDecision(t, developingRun(t), ControlInput{Request: workflow.ControlAbort})
		},
		channels:    map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: progress,
		check:       cancelled,
	}, {
		name: "answering an open cancellation",
		show: func(t *testing.T) displayedDecision {
			return stored(t, developingRun(t), ControlInput{Request: workflow.ControlAbort}, "abort")
		},
		channels:    map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: progress,
		check:       cancelled,
	}, {
		name: "continuing from a node",
		show: func(t *testing.T) displayedDecision {
			return continuation(t, developingRun(t), "qa-design:BLACKBOX")
		},
		channels:    map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: progress,
		check:       redesigned,
	}, {
		name: "answering an open continuation",
		show: func(t *testing.T) displayedDecision {
			shown := developingRun(t)
			return stored(t, shown, ControlInput{Request: workflow.ControlContinueNode, Node: businessNodeNumber(t, shown.run, "qa-design:BLACKBOX")}, "approve")
		},
		channels:    map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: progress,
		check:       redesigned,
	}, {
		name: "continuing from a batch",
		show: func(t *testing.T) displayedDecision {
			d := plannedThreeBatchDriver(t, "blackbox")
			first, input := planBatchAction(d, "independent")
			return continuation(t, displayedDecision{validationDriver: d, finishDeveloper: func() {
				d.business(first, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
				d.drive()
			}}, "development:parser")
		},
		channels: map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: []occurrence{
			refused("the selected batch is dispatched", developerFinishes, workflow.CodeStaleFreshness)},
	}, {
		name:        "resetting the run",
		show:        reset,
		channels:    map[string]decisionChannel{"form": inUserWindow},
		occurrences: progress,
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, during occurrence) {
			if !state.ResetPending() {
				t.Fatal("the reset was not accepted")
			}
			d := shown.validationDriver
			var err error
			if d.run, err = d.f.Show(); err != nil {
				t.Fatal(err)
			}
			d.completeWorkerTerminations()
			for id, intent := range driverState(t, d).PendingHostActions {
				var candidate workflow.CandidateParameters
				if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" && decodeNativeParams(intent, &candidate) == nil {
					d.fixtureCandidate(id, intent, candidate)
				}
			}
			completeFixtureCleanup(t, d)
			d.drive()
			face := d.run.PendingRequirementAsk
			if face == nil || face.Package == nil {
				t.Fatal("the reset did not ask to confirm the requirement again")
			}
			development := map[string]string{}
			for _, choice := range face.Package.WorkDecisions {
				development[choice.Work.ActionID] = choice.Disposition
			}
			want := workflow.RequirementWorkRedo
			if finished(during) {
				want = workflow.RequirementWorkCarry
			}
			if len(development) != 1 || development[shown.developer] != want {
				t.Fatal("the reset lost the development done before it was accepted", development, want)
			}
			checkDeveloperResult(t, shown, driverState(t, d), finished(during))
		},
	}})
}

func TestChildDecisionsFollowTheirDisplayedContent(t *testing.T) {
	requireEndToEnd(t)
	runDecisionRows(t, []decisionRow{{
		name: "selecting a slice route",
		show: func(t *testing.T) displayedDecision {
			master, child := controlChildren(t)
			reviseSliceDeliverables(t, master)
			child.reopen()
			var err error
			if child.run, err = child.f.Drive(); err != nil {
				t.Fatal(err)
			}
			return showDecision(t, displayedDecision{validationDriver: child}, ControlInput{Ask: askPosition(t, child.run, workflow.ControlSelectRoute), Choice: "approve"})
		},
		channels:    map[string]decisionChannel{"conversation": inConversation, "form": inUserWindow},
		occurrences: []occurrence{untouched, question, configured},
		check: func(t *testing.T, shown displayedDecision, state *workflow.State, _ occurrence) {
			if !state.RouteConfirmed || plan.ContractDigest(state.ReadinessProposal()) != shown.candidate.Event.RouteDecision().DevelopmentPlan.Digest {
				t.Fatal("the displayed slice plan was not confirmed")
			}
		},
	}})
}

// A master decision covers its children: a child's progress leaves the displayed
// effect alone, so the master's revision and reset stay acceptable.
func TestMasterDecisionsCarryChildProgress(t *testing.T) {
	requireEndToEnd(t)
	for _, decision := range []string{"revision", "reset"} {
		for _, completed := range []bool{false, true} {
			name := decision + "/the child keeps writing"
			if completed {
				name = decision + "/the child finishes"
			}
			t.Run(name, func(t *testing.T) {
				master, child := controlChildren(t)
				child.confirmRoute(routeDecisionForGates([]string{"quality"}))
				child.drive()
				developer, input := child.action("engine.development.batch.v6")
				event := child.businessEvent(developer, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
				event.ID = child.eventID()
				operation, err := fixtureExecution(t, child.f, developer)
				if err != nil {
					t.Fatal(err)
				}
				event.Result.Execution = operation.Ref
				ended := fixtureExecutionFact(t, child.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(child.eventID()))
				master.drive()
				shown := displayedDecision{validationDriver: master, finishDeveloper: func() {
					if _, _, _, err := child.f.submit(event, "", false, *ended.Execution); err != nil {
						t.Fatal(err)
					}
				}}
				if decision == "reset" {
					request, err := master.f.PrepareControl(ControlInput{Request: workflow.ControlReset})
					if err != nil {
						t.Fatal(err)
					}
					if _, master.run, err = master.f.SubmitConversationControl(host.Call{}, request); err != nil {
						t.Fatal(err)
					}
					shown = showDecision(t, shown, ControlInput{Ask: askPosition(t, master.run, workflow.ControlReset), Choice: "proceed", Reason: "用户决定"})
				} else {
					intake, err := intakeFiles{}.capture(master.f.root, driverState(t, master).CurrentIntakeConfirmation())
					if err != nil {
						t.Fatal(err)
					}
					if err := saveIntake(master.f.stateDir, intake); err != nil {
						t.Fatal(err)
					}
					openRevision(t, shown)
					shown = showRevision(t, shown, workflow.RequirementClassificationChanged)
				}
				err = inUserWindow(shown, func() {
					if completed {
						shown.finishDeveloper()
						return
					}
					child.submit(fixtureExecutionFact(t, child.f, operation, workflow.ExecutionRunning, "", string(child.eventID())))
				})
				if err != nil {
					t.Fatal("the child's progress sent the master decision back to the user", err)
				}
				state := driverState(t, master)
				if decision == "reset" {
					var observed []workflow.RequirementWork
					for _, preview := range state.PendingAsks[string(shown.candidate.Event.Decide.Request)].Reset.ChildPreviews {
						if preview.RunID == child.f.runID {
							observed = preview.Work
						}
					}
					index := slices.IndexFunc(observed, func(work workflow.RequirementWork) bool { return work.ActionID == developer })
					if !state.ResetPending() || index < 0 || (observed[index].ResultDigest != "") != completed {
						t.Fatal("the accepted reset does not hold the child's actual work", observed)
					}
					return
				}
				confirmed := state.RequirementRevisions[len(state.RequirementRevisions)-1]
				index := slices.IndexFunc(confirmed.Children, func(decided workflow.ChildRequirementDecision) bool { return decided.ChildRunID == child.f.runID })
				if state.RequirementRevision() != shown.candidate.Intake.Revision || index < 0 || !workflow.RedoesWork(confirmed.Children[index].WorkDecisions) {
					t.Fatal("the revision did not redo the child's development", confirmed.Children)
				}
			})
		}
	}
}

// Two processes submit the same displayed revision while the developer writes.
func TestRequirementRevisionIsAdoptedOnceByTwoProcesses(t *testing.T) {
	shown := developingRun(t)
	openRevision(t, shown)
	shown = showRevision(t, shown, workflow.RequirementClassificationChanged)
	developerWrites(t, shown)
	before, err := shown.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		acceptance workflow.Acceptance
		err        error
	}
	outcomes := make(chan outcome)
	for range 2 {
		f, err := testDependencies().Open(shown.f.root, shown.f.runID)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			accepted, _, _, err := f.admitControl(shown.candidate, controlConversation, nil)
			outcomes <- outcome{accepted, err}
		}()
	}
	first, second := <-outcomes, <-outcomes
	if first.err != nil || second.err != nil || !reflect.DeepEqual(first.acceptance, second.acceptance) {
		t.Fatal("two processes adopted the revision differently", first, second)
	}
	after, err := shown.f.engine.Load()
	if err != nil || after.Revision != before.Revision+1 || len(after.State.RequirementRevisions) != len(before.State.RequirementRevisions)+1 {
		t.Fatal("the revision was adopted more than once", err)
	}
}

// One answer confirms a revision and restarts a stopped worker. Progress after
// the answer keeps the whole group, and the saved original replays its receipt.
func TestRevisionWithRecoveryDecisionSurvivesProgress(t *testing.T) {
	shown := developingRun(t)
	operation, err := fixtureExecution(t, shown.f, shown.design)
	if err != nil {
		t.Fatal(err)
	}
	shown.submit(fixtureExecutionFact(t, shown.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(shown.eventID())))
	shown = showRevision(t, shown, workflow.RequirementClassificationPreserved)
	recovery := ControlInput{Ask: askPosition(t, shown.candidate.Run, workflow.ControlRecovery), Choice: "fresh"}
	displayed := shown.candidate
	reply := &workflow.ControlUserInput{Session: "original-session", Action: "accept", Choice: "workflow-decisions"}
	recovery.UserInput = reply
	if shown.candidate, err = shown.f.PrepareRequestedDecisions(displayed, []ControlInput{recovery}, reply); err != nil {
		t.Fatal(err)
	}
	if err := inUserWindow(shown, func() { developerWrites(t, shown) }); err != nil {
		t.Fatal("progress after the answer refused the group", err)
	}
	state := driverState(t, shown.validationDriver)
	key := state.DispatchBindings[shown.design].Task
	attempt, _ := state.CurrentAttempt(key)
	stopped, _ := attempt.CurrentExecution()
	if state.RequirementRevision() != displayed.Intake.Revision || state.RequirementBarrierActive() || stopped.RetiredReason == "" {
		t.Fatal("the group did not adopt both decisions", state.RequirementRevision(), stopped.RetiredReason)
	}
	replay, recorded, err := shown.f.RecordedControl(displayed)
	if err != nil || !recorded || replay.EventID != string(displayed.Event.ID) {
		t.Fatal("the displayed revision lost its receipt", replay, recorded, err)
	}
}

// A stated deviation belongs to the work the user saw at that position. It stays
// with that work when other work appears before it.
func TestRevisionKeepsStatedWorkChoiceOnItsTask(t *testing.T) {
	shown := developingRun(t)
	writeDocument(t, shown.validationDriver, validationDocument+"\n")
	input := revisionInput(workflow.RequirementClassificationPreserved)
	position := slices.IndexFunc(shown.run.RequirementWork, func(work workflow.RequirementWork) bool { return work.ActionID == shown.design })
	input.Requirement.Work = make([]WorkChoice, position+1)
	input.Requirement.Work[position] = WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "用户要求重做测试设计"}
	shown = showDecision(t, shown, input)
	task := shown.run.RequirementWork[position].Task
	snapshot, err := shown.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	original := shown.candidate
	reordered := *original.Event.Request.Package
	reordered.WorkDecisions = slices.Clone(reordered.WorkDecisions)
	slices.Reverse(reordered.WorkDecisions)
	request := *original.Event.Request
	request.Package = &reordered
	original.Event.Request = &request
	requirement := *original.Input.Requirement
	requirement.Work = make([]WorkChoice, len(reordered.WorkDecisions))
	at := slices.IndexFunc(reordered.WorkDecisions, func(choice workflow.RequirementWorkDecision) bool { return choice.Work.Task == task })
	requirement.Work[at] = input.Requirement.Work[position]
	original.Input.Requirement = &requirement
	event, err := shown.f.rebindControl(snapshot, original)
	if err != nil {
		t.Fatal("the same choice on another position was refused", err)
	}
	for _, choice := range event.Request.Package.WorkDecisions {
		if (choice.Disposition == workflow.RequirementWorkRedo) != (choice.Work.Task == task) {
			t.Fatal("the stated choice moved to another work", choice)
		}
	}
}

// The note written in the window is the recorded reason. The prepared decision
// keeps its identity, so the same candidate replays without another window.
func TestNativeReplyRecordsTheUsersReasonAcrossProgress(t *testing.T) {
	shown := showRevision(t, developingRun(t), workflow.RequirementClassificationChanged)
	request := *shown.candidate.Event.Request
	request.Adoption = nil
	shown.candidate.Event.Request = &request
	var err error
	if _, shown.run, err = submitControlWithHost(t, shown.f, shown.candidate); err != nil {
		t.Fatal(err)
	}
	shown = showDecision(t, shown, ControlInput{Ask: askPosition(t, shown.run, workflow.ControlRequestRequirementChange), Choice: "proceed", Reason: "展示前的说明"})
	developerWrites(t, shown)
	reply := workflow.ControlUserInput{Session: "original-session", Choice: "accept", Action: "accept", Text: "用户在窗口中填写的说明"}
	accepted, _, err := shown.f.SubmitNativeControlReply(host.Call{}, shown.candidate, &reply, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	state := driverState(t, shown.validationDriver)
	confirmed := state.RequirementRevisions[len(state.RequirementRevisions)-1]
	decision := state.Decisions[string(shown.candidate.Event.Decide.Request)]
	if confirmed.Reason != reply.Text || confirmed.Revision != shown.candidate.Intake.Revision || decision.UserInput == nil || *decision.UserInput != reply {
		t.Fatal("the user's own answer was not recorded", confirmed.Reason, decision.UserInput)
	}
	if replayed, recorded, err := shown.f.RecordedControl(shown.candidate); err != nil || !recorded || !reflect.DeepEqual(replayed, accepted) {
		t.Fatal("the displayed candidate lost its receipt", replayed, recorded, err)
	}
}
