package cli

import (
	"context"
	"encoding/json"
	"errors"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

func reviewGroupFixture(t *testing.T) (string, *app.Application, app.Run) {
	t.Helper()
	return reviewGroupWithRun(t, startReviewCodeModeRun)
}

func reviewGroupWithRun(t *testing.T, start func(*testing.T, string) *app.Application) (string, *app.Application, app.Run) {
	t.Helper()
	root, f, _, verification := terminalReviewSource(t, false, false, start, []review.Finding{
		{Title: "取消后丢失意见", Severity: "P2", Message: "The cancellation example is missing.", ActualError: "取消后意见未保留。", DeferralImpact: "用户不能继续原处置。", SuggestedChange: "保留原待办。"},
		{Title: "重开未显示当前意见", Severity: "P3", Message: "The reopen example is missing.", ActualError: "重开时仍显示旧意见。", DeferralImpact: "用户无法判断当前问题。", SuggestedChange: "读取原报告的当前意见。"},
	})
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	return root, f, run
}

func TestReviewGroupAcceptsOriginalRepliesAcrossIndependentProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := reviewGroupFixture(t)
	streams := reviewPresentedCaller(t, run)
	streams.replyRoot, streams.userReply = root, &workflowUserReply{}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		observeReviewExecution(t, f)
		form := value.(*harness.Form)
		answer := map[string]any{workflowReviewField(0): false, workflowReviewField(1): false}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	displayReviewFixture(t, &streams, f, run)
	changed, err := workflowSession(streams, f).Interact(context.Background(), f, run, nil)
	after, showErr := f.Show()
	if err != nil || showErr != nil || !changed || forms != 1 || after.Revision != run.Revision+2 || len(after.PendingAsks) != 0 {
		t.Fatal("independent progress invalidated the original group", changed, forms, err, showErr, after.PendingAsks)
	}
	for _, finding := range after.Review.Actions[0].Candidates[0].Findings {
		if finding.EffectiveDecision != "DISMISS" || finding.DecisionReason != "" {
			t.Fatal("original response changed", finding)
		}
	}
}

func TestPreparedReviewGroupKeepsItsRequestsAcrossIndependentProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, run := reviewGroupFixture(t)
	body := []byte(`{"adopt-000001":false,"adopt-000002":false}`)
	response := &workflow.ControlUserInput{
		Session: feedbackParent, Choice: "review-findings", Action: "accept", ContentDigest: definition.Digest(body),
	}
	var inputs []app.ControlInput
	for i := range run.PendingAsks {
		inputs = append(inputs, app.ControlInput{Ask: i + 1, Choice: "DISMISS", UserInput: response})
	}
	candidate, err := f.PrepareControlDecisions(run, inputs)
	if err != nil {
		t.Fatal(err)
	}
	interactions := 0
	accepted, after, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error {
		interactions++
		observeReviewExecution(t, f)
		return nil
	})
	if err != nil || interactions != 1 || after.Revision != run.Revision+2 || len(after.PendingAsks) != 0 || accepted.EventID != string(candidate.Event.ID) {
		t.Fatal("independent progress invalidated the prepared disposition", interactions, accepted, err)
	}
	for _, ask := range run.PendingAsks {
		decision, err := recordedUserDecision(f, ask.RequestID)
		if err != nil || decision == nil || decision.EventID != accepted.EventID || decision.Review.Correction.Decision != "DISMISS" || *decision.UserInput != *response {
			t.Fatal("the current event lost an original request or disposition", ask.RequestID, decision, err)
		}
	}
	replayed, afterReplay, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error {
		t.Fatal("replay asked for another user decision")
		return nil
	})
	if err != nil || replayed.EventID != accepted.EventID || afterReplay.Revision != after.Revision {
		t.Fatal("replay failed to recover the original accepted event", replayed, err)
	}
}

func TestReviewGroupChecksOnlyItsConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, name := range []string{"saved", "applied", "review-series"} {
		t.Run(name, func(t *testing.T) {
			root, f, run := reviewGroupFixture(t)
			streams := reviewPresentedCaller(t, run)
			streams.replyRoot, streams.userReply = root, &workflowUserReply{}
			forms := 0
			const answer = `{"adopt-000001":false,"adopt-000002":false}`
			streams.nativeForm = func(value any) error {
				forms++
				node := "qa-blackbox"
				if name == "review-series" {
					node = "product-review"
				}
				if _, err := runSettings([]string{"set", "--root", root, "--configuration", run.Configuration.Name, "--round-limit", node, "--value", "11"}, streams); err != nil {
					t.Fatal("configuration save failed", err)
				}
				saved, err := app.StartConfiguration(root, run.Configuration.Name)
				if err != nil || saved.Configuration.RoundLimit(node) != 11 || run.Configuration.Configuration.RoundLimit(node) == 11 {
					t.Fatal("configuration edit was not saved", saved.Configuration, err)
				}
				if name == "applied" {
					current, err := f.Drive()
					if err != nil || current.Configuration.Configuration.RoundLimit(node) != 11 || current.Revision <= run.Revision {
						t.Fatal("the run did not see the saved change", current.Configuration, current.Revision, err)
					}
				}
				form := value.(*harness.Form)
				form.Action, form.Content = "accept", json.RawMessage(answer)
				return nil
			}
			displayReviewFixture(t, &streams, f, run)
			changed, submitErr := confirmPendingWorkflowDecisions(streams, f, run)
			after, err := f.Show()
			if err != nil || forms != 1 {
				t.Fatal("expected exactly one original window", forms, err)
			}
			if name == "review-series" {
				if submitErr == nil || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) || after.Revision != run.Revision {
					t.Fatal("a change to the reviewed series did not preserve the original pending questions", submitErr, after.PendingAsks)
				}
				return
			}
			if submitErr != nil || !changed || len(after.PendingAsks) != 0 {
				t.Fatal("an unrelated configuration edit invalidated the original reply", changed, submitErr, after.PendingAsks)
			}
			reopened, err := testDependencies().Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			var eventID string
			for _, ask := range run.PendingAsks {
				decision, err := recordedUserDecision(reopened, ask.RequestID)
				if err != nil || decision == nil || decision.RequestID != ask.RequestID || decision.Review.Correction.Decision != "DISMISS" ||
					decision.UserInput.Session != feedbackParent || decision.UserInput.ContentDigest != definition.Digest([]byte(answer)) ||
					eventID != "" && eventID != decision.EventID {
					t.Fatal("reopen lost the original form or one of its questions", ask.RequestID, decision, err)
				}
				eventID = decision.EventID
			}
		})
	}
}

func TestReviewDispositionTracksRouteForThePlan(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, scenario := range []struct {
		name            string
		apply, proposed bool
	}{
		{name: "findings after save"},
		{name: "findings after apply", apply: true},
		{name: "plan after save", proposed: true},
		{name: "plan after apply", proposed: true, apply: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var root string
			var f *app.Application
			var run app.Run
			if scenario.proposed {
				root = t.TempDir()
				f = startReviewCodeModeRun(t, root)
				workflowTopologyFixture(t, f, root, &plan.TopologyDecision{Decision: "no-split"})
				var err error
				run, err = f.Show()
				if err != nil || run.Review.PlanProposal == nil {
					t.Fatal("expected a real proposed plan", err)
				}
			} else {
				root, f, run = reviewGroupFixture(t)
				if len(run.PendingAsks) != 2 || run.Review.PlanProposal != nil {
					t.Fatal("expected original review findings", run.PendingAsks)
				}
			}
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			streams := reviewPresentedCaller(t, run)
			streams.replyRoot, streams.userReply = root, &workflowUserReply{}
			backend := panel.Backend{Application: streams.Application, Root: root, Home: home}
			before := run
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				configuration := settings.CloneConfiguration(run.Configuration.Configuration)
				enabled := !configuration.QAModeEnabled("blackbox")
				configuration.SetQAMode("blackbox", enabled)
				if _, err := backend.Save("project", run.Configuration.Name, configuration, true, nil); err != nil {
					t.Fatal("valid panel save failed", err)
				}
				saved, err := app.StartConfiguration(root, run.Configuration.Name)
				if err != nil || saved.Configuration.QAModeEnabled("blackbox") != enabled {
					t.Fatal("the route change did not save", saved.Configuration, err)
				}
				if scenario.apply {
					before, err = f.Drive()
					if err != nil || before.Revision <= run.Revision || before.Configuration.Configuration.QAModeEnabled("blackbox") != enabled {
						t.Fatal("the route change did not apply", before.Revision, err)
					}
				}
				answer := map[string]bool{}
				if !scenario.proposed {
					answer[workflowReviewField(0)], answer[workflowReviewField(1)] = false, false
				}
				form := value.(*harness.Form)
				form.Action, form.Content = "accept", mustJSON(t, answer)
				return nil
			}
			displayReviewFixture(t, &streams, f, run)
			changed, submitErr := confirmPendingWorkflowDecisions(streams, f, run)
			after, err := f.Show()
			if err != nil || forms != 1 {
				t.Fatal("expected one original window", forms, err)
			}
			if scenario.proposed {
				if submitErr == nil || after.Revision != before.Revision || !reflect.DeepEqual(after.PendingAsks, before.PendingAsks) {
					t.Fatal("a stale route partially committed the original plan", submitErr)
				}
			} else if submitErr != nil || !changed || after.Revision != before.Revision+1 {
				t.Fatal("an unrelated route edit invalidated the review group", changed, submitErr, before.Revision, after.Revision)
			}
			var eventID string
			for _, ask := range run.PendingAsks {
				decision, err := recordedUserDecision(f, ask.RequestID)
				if scenario.proposed {
					if err != nil || decision != nil {
						t.Fatal("a stale route recorded a plan decision", decision, err)
					}
					continue
				}
				if err != nil || decision == nil || decision.RequestID != ask.RequestID || decision.UserInput == nil ||
					decision.UserInput.Session != feedbackParent || decision.Review.Correction.Decision != "DISMISS" ||
					decision.Revision != after.Revision || eventID != "" && eventID != decision.EventID {
					t.Fatal("the original form did not settle all findings together", decision, err)
				}
				eventID = decision.EventID
			}
		})
	}
}

func TestReviewGroupUsesOneFormAndOneSubmission(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"accept", "dismiss", "cancel", "decline", "incomplete"} {
		t.Run(action, func(t *testing.T) {
			root, f, run := reviewGroupFixture(t)
			streams := reviewPresentedCaller(t, run)
			streams.replyRoot, streams.userReply = root, &workflowUserReply{}
			forms := 0
			var displayed string
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				fields := form.RequestedSchema["properties"].(map[string]any)
				if len(form.Questions) != 0 || len(fields) != 3 || fields[workflowReviewGroupNote] == nil {
					t.Fatal("not one grouped request with one shared note", form)
				}
				if !strings.Contains(displayed, "取消后意见未保留") || !strings.Contains(displayed, "用户无法判断当前问题") || !strings.Contains(form.Message, "勾选的会采纳，不勾选的不采纳") {
					t.Fatal("group did not keep full material in the chat and concise scope on the form", displayed, form.Message)
				}
				for index, title := range []string{"第1项：取消后丢失意见", "第2项：重开未显示当前意见"} {
					entry := fields[workflowReviewField(index)].(map[string]any)
					if entry["type"] != "boolean" || entry["default"] != true || entry["title"] != title || !strings.Contains(displayed, strings.SplitAfter(title, "：")[0]) {
						t.Fatal("each finding must be preselected under its number in the conversation", entry, displayed)
					}
				}
				form.Action = action
				form.Content = json.RawMessage(`{"note":"  "}`)
				if action == "dismiss" {
					form.Action = "accept"
					form.Content = json.RawMessage(`{"adopt-000001":false,"adopt-000002":false}`)
				}
				if action == "incomplete" {
					form.Action = "accept"
					form.Content = json.RawMessage(`{"adopt-000001":"true"}`)
				}
				return nil
			}
			displayed = displayReviewFixture(t, &streams, f, run)
			changed, err := confirmPendingWorkflowDecisions(streams, f, run)
			after, showErr := f.Show()
			if showErr != nil || forms != 1 {
				t.Fatal("not exactly one form", forms, showErr)
			}
			if action == "accept" || action == "dismiss" {
				if !changed || err != nil || !settledAt(after, run.Revision+1) {
					t.Fatal("group was not accepted in one commit", changed, err, after.Revision, after.PendingAsks)
				}
				findings := after.Review.Actions[0].Candidates[0].Findings
				wantChoice := "CONFIRM"
				if action == "dismiss" {
					wantChoice = "DISMISS"
				}
				if findings[0].EffectiveDecision != wantChoice || findings[1].EffectiveDecision != wantChoice || findings[0].DecisionReason != "" || findings[1].DecisionReason != "" {
					t.Fatal("group disposition was not applied to every finding", findings)
				}
				var event string
				for _, ask := range run.PendingAsks {
					decision, err := recordedUserDecision(f, ask.RequestID)
					if err != nil || decision == nil || decision.RequestID != ask.RequestID || decision.UserInput.ContentDigest == "" || decision.UserInput.Session != feedbackParent || decision.UserInput.Choice != "review-findings" {
						t.Fatal("group lost an original request or native response identity", ask.RequestID, decision, err)
					}
					if event != "" && event != decision.EventID {
						t.Fatal("one native response produced separate event submissions", event, decision.EventID)
					}
					event = decision.EventID
				}
				paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, run.RunID, workflowRepliesPayload))
				if err != nil || len(paths) != 1 {
					t.Fatal("original grouped response was not saved once", paths, err)
				}
				body, err := os.ReadFile(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				var original workflowUserReply
				wantContent := `{"note":"  "}`
				if action == "dismiss" {
					wantContent = `{"adopt-000001":false,"adopt-000002":false}`
				}
				if json.Unmarshal(body, &original) != nil || original.Content != wantContent {
					t.Fatal("group lost original choice or untrimmed native note", original)
				}
			} else if changed || err == nil || action != "incomplete" && !errors.Is(err, errUserControlCancelled) || after.Revision != run.Revision || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) || !reflect.DeepEqual(after.Review, run.Review) {
				t.Fatal("cancelled or incomplete group partially committed", changed, err)
			}
		})
	}
}

func TestReviewGroupRejectsOneInvalidDecisionWithoutPartialCommit(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := reviewGroupFixture(t)
	pending, err := reviewFindingsInReportOrder(run)
	if err != nil {
		t.Fatal(err)
	}
	inputs := []app.ControlInput{{Ask: pending[0].ask + 1, Choice: "CONFIRM"}, {Ask: pending[1].ask + 1, Choice: "DISMISS", Reason: "本轮保留原行为"}}
	candidate, err := f.PrepareControlDecisions(run, inputs)
	if err != nil {
		t.Fatal(err)
	}
	original, _ := json.Marshal(candidate)
	before := snapshotEngineRunTree(t, root, run.RunID)
	candidate.Event.Decide.Additional[0].Review.Correction.FindingID = "different-finding"
	if _, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err == nil {
		t.Fatal("invalid final finding was accepted")
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("the first finding committed before the final rejection")
	}
	if err := json.Unmarshal(original, &candidate); err != nil {
		t.Fatal(err)
	}
	accepted, after, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
	if err != nil || !settledAt(after, run.Revision+1) {
		t.Fatal("valid original group failed", accepted, err)
	}
	_, replay, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { t.Fatal("replay repeated the form"); return nil })
	if err != nil || replay.Revision != after.Revision || !reflect.DeepEqual(replay.Review, after.Review) {
		t.Fatal("group replay repeated a decision", err)
	}
}

func TestReviewWindowsFollowVerifiedConversationOrder(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := reviewGroupFixture(t)
	_, reports := workflowReviewDecisionText(run)
	text := reports[1].text() + "\n\n" + reports[0].text()
	streams := reviewSourceConversationCaller(t, run, workflowReviewFeedbackSources(run), text)
	streams.replyRoot = root
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		fields := form.RequestedSchema["properties"].(map[string]any)
		if len(fields) != 3 || !strings.HasPrefix(fields[workflowReviewField(1)].(map[string]any)["title"].(string), "第2项：") {
			t.Fatal("window did not group the declared findings", fields)
		}
		form.Action = "cancel"
		return nil
	}
	if _, err := confirmPendingWorkflowDecisions(streams, f, run); err == nil || forms != 0 {
		t.Fatal("arbitrarily reordered review text opened the original form", forms, err)
	}
	shown := displayReviewFixture(t, &streams, f, run)
	if !strings.Contains(shown, reports[0].problem) || !strings.Contains(shown, reports[1].problem) || strings.Index(shown, reports[0].problem) > strings.Index(shown, reports[1].problem) {
		t.Fatal("the program did not publish the original report order", shown)
	}
	before := mustJSON(t, streams.presentation)
	_, _ = confirmPendingWorkflowDecisions(streams, f, run)
	if forms != 1 {
		t.Fatal("verified order did not reach original grouped window", forms)
	}
	if string(mustJSON(t, streams.presentation)) != string(before) {
		t.Fatal("window ordering mutated shared input")
	}

}

const workflowReviewGroupNote = "note"

func workflowReviewGroupForm(pending []workflowPendingFinding) harness.Form {
	decisions := make([]workflowPendingDecision, len(pending))
	for index := range pending {
		decisions[index] = workflowPendingDecision{review: &pending[index], title: pending[index].title(), options: []workflow.AskOption{{ID: "CONFIRM", Label: "采纳"}, {ID: "DISMISS", Label: "不采纳"}}}
	}
	form, _, _ := workflowDecisionForm(decisions)
	return form
}

// A delayed original native observation advances the store independently of
// pending user questions without changing the reviewed semantic result.
func observeReviewExecution(t *testing.T, f *app.Application) {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var saved struct{ Content workflow.State }
	body, err := os.ReadFile(filepath.Join(f.Root(), app.EngineNamespace, run.RunID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &saved); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range saved.Content.Attempts {
		for _, execution := range attempt.Executions {
			if execution.ClaimRevision == 0 || execution.Reference.Provider == "" {
				continue
			}
			ref := workflow.ExecutionRef{RunID: run.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
			operation, err := f.ExecutionOperation(ref)
			if err != nil {
				t.Fatal(err)
			}
			event := workflowExecutionEvent(t, operation, workflow.ExecutionRunning, "")
			if _, _, err := f.Submit(event); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("fixture has no registered original execution")
}
