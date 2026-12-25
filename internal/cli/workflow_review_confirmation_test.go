package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestReviewConsumerMachineAndSingleStepCannotBypassUserDecision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, args := range [][]string{{}, {"--machine"}, {"--single-step"}, {"--single-step", "--machine"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			waiting := "请在专用确认窗口中处置审查意见。"
			switch {
			case slices.Contains(args, "--machine"):
				waiting = `"ASK"`
			case slices.Contains(args, "--single-step"):
				waiting = "待决定的问题 1（ask）：审查意见处理"
			}
			root, f, before := terminalReviewFixture(t)
			var output, feedback bytes.Buffer
			arguments := append([]string{"--root", root, "--run-id", before.RunID}, args...)
			code, driveErr := runWorkflowDrive(arguments, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader("1\nAgent supplied answer\n"), Stdout: &output, Stderr: &feedback})
			if code != 0 || driveErr != nil || !strings.Contains(output.String(), waiting) || strings.Contains(feedback.String(), workflowUserControlRequired) {
				t.Fatal("unavailable interaction did not keep the original decision pending at its ASK boundary", code, driveErr, output.String(), feedback.String())
			}
			current, err := f.Show()
			if err != nil || current.Revision != before.Revision || current.PendingAsks[0].RequestID != before.PendingAsks[0].RequestID {
				t.Fatal("consumer bypassed original direct user decision", err)
			}
			original := before.Review.Actions[0].Candidates[0].Findings[0].Evidence
			if original.Title != "补充命令示例" || !strings.Contains(feedback.String(), original.Title) || !strings.Contains(feedback.String(), original.DeferralImpact) {
				t.Fatal("consumer did not deliver original feedback and confirmation boundary", feedback.String())
			}
		})
	}
}

func TestWorkflowCancelledReviewResponseRetainsOriginalFinding(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, _, verification := terminalReviewSourceFixture(t, false, false, startReviewCodeModeRun)
	_, before, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streams := reviewPresentedCaller(t, before, workflowReviewConversationText(before))
	streams.Context = ctx
	streams.nativeForm = func(value any) error {
		value.(*harness.Form).Content = json.RawMessage(`{}`)
		value.(*harness.Form).Action = "accept"
		cancel()
		return nil
	}
	displayReviewFixture(t, &streams, f, before)
	if changed, err := confirmPendingWorkflowDecisions(streams, f, before); changed || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled review response was admitted", changed, err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != before.Revision || !reflect.DeepEqual(after.PendingAsks, before.PendingAsks) || !reflect.DeepEqual(after.Review, before.Review) {
		t.Fatal("late review approval changed the original finding", err)
	}
}

func reviewFindingsInReportOrder(run app.Run) ([]workflowPendingFinding, error) {
	_, reports := workflowReviewDecisionText(run)
	return pendingReviewFindings(run, reports)
}

func TestReviewPresentationKeepsTheBoundReportForRepeatedEvidence(t *testing.T) {
	finding := app.ReviewFindingFace{ID: "same", Digest: "evidence", Severity: "P1"}
	run := app.Run{
		PendingAsks: []app.PendingAskFace{{
			Control: workflow.ControlReviewFindingDecision, ReviewResultDigest: "current",
			Options: []workflow.AskOption{{ID: "confirm:same"}},
		}},
		Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Candidates: []app.ReviewCandidateFace{
			{ResultDigest: "other", Findings: []app.ReviewFindingFace{finding}},
			{ResultDigest: "current", Findings: []app.ReviewFindingFace{finding}},
		}}}},
	}
	_, reports := workflowReviewDecisionText(run)
	pending, err := pendingReviewFindings(run, reports)
	if err != nil {
		t.Fatal(err)
	}
	items := presentedReviewItems(pending)
	if len(items) != 1 || items[0].source["resultDigest"] != "current" {
		t.Fatalf("expected only the pending Ask's report, got %v", items)
	}
}

func TestReviewFindingWindowsFollowReportOrder(t *testing.T) {
	finding := func(id, message string) app.ReviewFindingFace {
		return app.ReviewFindingFace{ID: id, Digest: "digest-" + id, Severity: "P2", Evidence: review.Finding{ID: id, Title: message, Message: message}}
	}
	first, second, third := finding("f1", "first issue"), finding("f2", "second issue"), finding("f3", "third issue")
	ask := func(f app.ReviewFindingFace) app.PendingAskFace {
		return app.PendingAskFace{RequestID: "review-finding:" + f.ID, Control: workflow.ControlReviewFindingDecision, Options: []workflow.AskOption{{ID: workflow.AskOptionID("confirm:" + f.ID), Label: "confirm"}}}
	}
	// Ask order is the sorted request identity, unrelated to the report order.
	run := app.Run{RunID: "run-1", PendingAsks: []app.PendingAskFace{ask(third), ask(first), ask(second)}, Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "start-readiness", Candidates: []app.ReviewCandidateFace{{DispatchID: "d", ResultDigest: "r", Findings: []app.ReviewFindingFace{first, second, third}}}}}}}

	_, reports := workflowReviewDecisionText(run)
	pending, err := pendingReviewFindings(run, reports)
	if err != nil || len(pending) != 3 {
		t.Fatal("missing review decisions", pending, err)
	}
	for i, finding := range []app.ReviewFindingFace{first, second, third} {
		item := pending[i]
		if item.number != i+1 || item.finding.ID != finding.ID || run.PendingAsks[item.ask].RequestID != "review-finding:"+finding.ID || item.summary != finding.Evidence.Title {
			t.Fatal("the window changed the original finding order or identity", i, item)
		}
	}
}

func TestReviewWindowUsesOnlyOriginalFindingTitle(t *testing.T) {
	finding := app.ReviewFindingFace{ID: "original", Digest: "digest", Evidence: review.Finding{Title: "简短意见标题", Message: "长正文甲\n" + strings.Repeat("长正文乙", 40), ActualError: "原问题正文", DeferralImpact: "原影响正文"}}
	run := app.Run{Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "start-readiness", Candidates: []app.ReviewCandidateFace{{Findings: []app.ReviewFindingFace{finding}}}}}}}
	original := reviewItemTitle(t, run, finding)
	if !strings.Contains(original, finding.Evidence.Title) || strings.ContainsAny(original, "\r？?") || strings.Contains(original, "原问题正文") || strings.Contains(original, "原影响正文") || strings.Contains(original, "聊天") || strings.Contains(original, "长正文甲") || strings.Contains(original, "长正文乙") {
		t.Fatal("finding body leaked into protected window", original)
	}
	body, _ := workflowReviewDecisionText(run)
	if strings.Contains(body, "是否") || strings.ContainsAny(body, "？?") || !strings.Contains(body, finding.Evidence.Title) || !strings.Contains(body, "原问题正文") || !strings.Contains(body, "原影响正文") {
		t.Fatal("program feedback requests a second decision or loses facts", body)
	}
}

func TestReviewWindowWithoutTitleUsesOnlyProgramFacts(t *testing.T) {
	finding := app.ReviewFindingFace{ID: "original", Digest: "digest", Severity: "P2", Evidence: review.Finding{Message: "旧意见正文甲\n" + strings.Repeat("旧意见正文乙", 40)}}
	run := app.Run{Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "product-review", Candidates: []app.ReviewCandidateFace{{Findings: []app.ReviewFindingFace{finding}}}}}}}
	card := reviewItemTitle(t, run, finding)
	if strings.Contains(card, "旧意见正文") || !strings.Contains(card, "产品审 · 报告 1 · P2") {
		t.Fatalf("window leaks body or loses review facts: %q", card)
	}
}

// A single displayed decision remains valid across unrelated execution observations.
func TestSingleReviewDecisionAcrossIndependentProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, subject := range []string{"finding", "plan"} {
		for _, action := range []string{"accept", "decline", "cancel", "consumed", "interrupted"} {
			t.Run(subject+"/"+action, func(t *testing.T) {
				root := t.TempDir()
				var f *app.Application
				var run app.Run
				if subject == "finding" {
					var verification app.ControlCandidate
					root, f, _, verification = terminalReviewSourceFixture(t, false, false, startReviewCodeModeRun)
					var err error
					_, run, err = f.SubmitControl(host.Call{}, verification, nil)
					if err != nil {
						t.Fatal(err)
					}
				} else {
					f = startReviewCodeModeRun(t, root)
					unit := workflowComponentPlan()
					unit.Batches = unit.Batches[:1]
					workflowTopologyPlanFixture(t, f, root, &plan.TopologyDecision{Decision: "no-split"}, unit)
					var err error
					run, err = f.Show()
					if err != nil {
						t.Fatal(err)
					}
				}
				if len(run.PendingAsks) != 1 {
					t.Fatal("expected one original pending decision", run.PendingAsks)
				}
				pending, err := reviewFindingsInReportOrder(run)
				if err != nil || len(pending) != 1 {
					t.Fatal("original subject missing", pending, err)
				}
				subjectID := pending[0].finding.ID
				if pending[0].plan {
					subjectID = strings.TrimPrefix(run.Review.PlanProposal.Request, "review-finding:plan-")
				}
				streams := reviewPresentedCaller(t, run)
				streams.replyRoot, streams.userReply = root, &workflowUserReply{}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				streams.Context = ctx
				forms := 0
				streams.nativeForm = func(value any) error {
					forms++
					observeReviewExecution(t, f)
					// Reopening exercises the same persisted authority during recovery.
					reopened, err := testDependencies().Open(root, run.RunID)
					if err != nil {
						t.Fatal(err)
					}
					if action == "consumed" {
						candidate, err := reopened.PrepareControl(app.ControlInput{Ask: 1, Choice: "CONFIRM"})
						if err != nil {
							t.Fatal(err)
						}
						if _, _, err := reopened.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
							t.Fatal(err)
						}
					}
					form := value.(*harness.Form)
					properties := form.RequestedSchema["properties"].(map[string]any)
					choice := properties[workflowReviewField(0)].(map[string]any)
					if len(properties) != 2 || len(form.RequestedSchema["required"].([]string)) != 0 ||
						choice["type"] != "boolean" || choice["default"] != true || properties["note"] == nil {
						t.Fatal("single decision lost its preselected adoption or optional note", form)
					}
					assertPlanConfirmationBudget(t, form.Message)
					if choice["title"] != pending[0].title() {
						t.Fatal("single decision lost its original subject", choice)
					}
					adopted := true
					if action == "decline" || action == "interrupted" && subject == "plan" {
						adopted = false
					}
					form.HostAction, form.Action = "accept", "accept"
					content := map[string]any{workflowReviewField(0): adopted, "note": "  用户说明  "}
					if subject == "plan" && !adopted {
						delete(content, "note")
					}
					form.Content = mustJSON(t, content)
					if action == "cancel" {
						form.HostAction, form.Action, form.UnacceptedContent, form.Content = "cancel", "cancel", form.Content, nil
					}
					if action == "interrupted" {
						cancel()
					}
					return nil
				}
				displayReviewFixture(t, &streams, f, run)
				changed, err := confirmPendingWorkflowDecisions(streams, f, run)
				reopened, openErr := testDependencies().Open(root, run.RunID)
				if openErr != nil {
					t.Fatal(openErr)
				}
				after, showErr := reopened.Show()
				t.Logf("changed=%v revision=%d->%d pending=%d err=%v", changed, run.Revision, after.Revision, len(after.PendingAsks), err)
				if showErr != nil || forms != 1 {
					t.Fatal(forms, showErr)
				}
				if action == "interrupted" {
					original, readErr := pendingWorkflowUserReply(reopened, root, run.RunID)
					if changed || !errors.Is(err, context.Canceled) || readErr != nil || !original.hasPendingControl() || after.Revision != run.Revision+1 {
						t.Fatal("disconnect lost the received decision or changed the Ask", changed, err, original, readErr)
					}
					streams.Context = context.Background()
					streams.nativeForm = func(any) error { t.Fatal("reconnection reopened the received decision"); return nil }
					changed, err = workflowSession(streams, reopened).Interact(context.Background(), reopened, after, nil)
					after, showErr = reopened.Show()
					recovered, readErr := pendingWorkflowUserReply(reopened, root, run.RunID)
					if showErr != nil || readErr != nil || recovered == nil || forms != 1 || !reflect.DeepEqual(workflowReplySource(*original), workflowReplySource(*recovered)) || original.Content != recovered.Content || !reflect.DeepEqual(original.Control, recovered.Control) {
						t.Fatal("reconnection changed the original response or candidate binding", showErr, readErr, recovered)
					}
					if subject == "plan" {
						*streams.userReply = *recovered
					} else if !recovered.Accepted || recovered.SubmissionError != "" {
						t.Fatal("disconnected valid decision was not accepted on recovery", recovered)
					}
				}
				if action == "cancel" {
					if changed || err == nil || after.Revision != run.Revision+1 || !reflect.DeepEqual(after.PendingAsks[0].Options, run.PendingAsks[0].Options) {
						t.Fatal("cancel changed the original decision", changed, err)
					}
					return
				}
				if subject == "plan" && (action == "decline" || action == "interrupted") {
					if changed || err == nil || !strings.Contains(err.Error(), "需求文件里没有开发计划草案") || after.Revision != run.Revision+1 || len(after.PendingAsks) != 1 || after.PendingAsks[0].RequestID != run.PendingAsks[0].RequestID || !reflect.DeepEqual(after.PendingAsks[0].Options, run.PendingAsks[0].Options) || !reflect.DeepEqual(after.Review, run.Review) {
						t.Fatal("declining the plan without a draft must keep its decision open", changed, err)
					}
					previous := *streams.userReply
					if previous.Accepted || previous.Action != "accept" || previous.Choice != "review-findings" || previous.Control == nil || previous.hasPendingControl() || previous.SubmissionError != err.Error() {
						t.Fatal("rejected response lost its original choice, binding or rejection", previous, err)
					}
					if err := acknowledgeWorkflowReply(streams, reopened, workflowReplySource(previous)["replyDigest"]); err != nil {
						t.Fatal(err)
					}
					streams.nativeForm = func(value any) error {
						forms++
						form := value.(*harness.Form)
						form.HostAction, form.Action = "accept", "accept"
						form.Content = json.RawMessage(`{}`)
						return nil
					}
					if changed, err := workflowSession(streams, reopened).Interact(context.Background(), reopened, after, nil); !changed || err != nil || forms != 2 {
						t.Fatal("rejected plan choice blocked the next answer to the same Ask", changed, err, forms)
					}
					decision, err := recordedUserDecision(reopened, run.PendingAsks[0].RequestID)
					if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.Choice != "review-findings" || decision.UserInput.Action != "accept" {
						t.Fatal("the corrected response did not bind to the original plan decision", decision, err)
					}
					return
				}
				// The decision is accepted once, right after the independent
				// observation; the consumer then continues past it.
				if action == "consumed" {
					var acceptances []uint64
					for _, event := range nativeConsumerState(t, reopened).Events {
						if event.Acceptance.RequestID == run.PendingAsks[0].RequestID {
							acceptances = append(acceptances, event.Acceptance.Revision)
						}
					}
					if changed || err == nil || !slices.Equal(acceptances, []uint64{run.Revision + 2}) {
						t.Fatal("consumed original decision accepted again", changed, err, acceptances)
					}
					return
				}
				if err != nil || !changed || len(userDecisions(after)) != 0 {
					t.Fatal("independent progress invalidated the original decision", changed, err)
				}
				decision, err := recordedUserDecision(reopened, run.PendingAsks[0].RequestID)
				want := "CONFIRM"
				if action == "decline" {
					want = "DISMISS"
				}
				if err != nil || decision == nil || decision.Revision != run.Revision+2 || decision.UserInput == nil || decision.UserInput.Text != "  用户说明  " || decision.UserInput.Action != "accept" || decision.UserInput.Choice != "review-findings" || string(decision.Choice) != strings.ToLower(want)+":"+subjectID || decision.RequestID != run.PendingAsks[0].RequestID {
					t.Fatal("original response identity or text lost", decision, err)
				}
				if subject == "finding" {
					finding := after.Review.Actions[0].Candidates[0].Findings[0]
					if finding.EffectiveDecision != want || finding.DecisionReason == "用户说明" {
						t.Fatal("finding decision changed", finding)
					}
				}
				beforeReplay := snapshotEngineRunTree(t, root, run.RunID)
				if changed, err := confirmPendingWorkflowDecisions(streams, reopened, after); changed || err != nil || forms != 1 || !reflect.DeepEqual(beforeReplay, snapshotEngineRunTree(t, root, run.RunID)) {
					t.Fatal("settled decision repeated", changed, err)
				}
			})
		}
	}
}

func TestSingleReviewDeclineMakesNoDecision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, verification := terminalReviewSourceFixture(t, false, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	streams := IO{
		nativeCall: &host.Call{Provider: host.Claude, Session: "review-owner"}, userReply: &workflowUserReply{},
		inlineConfirmation: &workflowInlineConfirmation{}, replyRoot: root,
		presentation: reviewPresentedCaller(t, run).presentation,
	}
	streams.nativeForm = func(value any) error {
		form := value.(*harness.Form)
		properties := form.RequestedSchema["properties"].(map[string]any)
		if form.IsConfirmation() || len(properties) != 2 || properties[workflowReviewField(0)] == nil {
			t.Fatal("a single review must use the same form on every host", form)
		}
		form.HostAction, form.Action = "decline", "decline"
		form.UnacceptedContent = json.RawMessage(`{"note":"  原说明  "}`)
		return nil
	}
	if changed, err := confirmPendingWorkflowDecisions(streams, f, run); changed || workflowDisplayFrom(err) == nil {
		t.Fatal("original body must be delivered before its form", changed, err)
	} else {
		display := workflowDisplayFrom(err)
		streams.inlineConfirmation.receipt = &workflowInlineReceipt{run: display.run, marker: display.marker}
	}
	changed, err := confirmPendingWorkflowDecisions(streams, f, run)
	after, showErr := f.Show()
	if changed || !errors.Is(err, errUserControlCancelled) || showErr != nil || after.Revision != run.Revision || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) {
		t.Fatal("a declined form settled the finding", changed, err, showErr)
	}
}

func presentedReviewItems(pending []workflowPendingFinding) []workflowConfirmationItem {
	var items []workflowConfirmationItem
	for _, item := range pending {
		items = append(items, item.presentation)
	}
	return items
}

// reviewItemTitle returns the form title of the run's only finding.
func reviewItemTitle(t *testing.T, run app.Run, finding app.ReviewFindingFace) string {
	t.Helper()
	run.PendingAsks = []app.PendingAskFace{{Control: workflow.ControlReviewFindingDecision, Options: []workflow.AskOption{{ID: workflow.AskOptionID("confirm:" + finding.ID)}}}}
	_, reports := workflowReviewDecisionText(run)
	pending, err := pendingReviewFindings(run, reports)
	if err != nil || len(pending) != 1 {
		t.Fatal("the finding is not pending", err)
	}
	return pending[0].title()
}
