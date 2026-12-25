package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"formal-gates/internal/host"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func mixedDecisionFixture(t *testing.T) (string, *app.Application, app.Run, IO) {
	t.Helper()
	root, f, _ := reviewGroupFixture(t)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewPresentedCaller(t, run)
	streams.replyRoot, streams.userReply = root, &workflowUserReply{}
	return root, f, run, streams
}

func selectWorkflowGroupAsk(t *testing.T, f *app.Application, run app.Run, control workflow.ControlKind) app.ControlCandidate {
	t.Helper()
	index := askIndex(t, run, control)
	selected, err := f.PrepareControl(app.ControlInput{Ask: index, Choice: string(run.PendingAsks[index-1].Options[0].ID)})
	if err != nil {
		t.Fatal(err)
	}
	return selected
}

func submitSelectedWorkflowGroup(t *testing.T, streams IO, f *app.Application, run app.Run, control workflow.ControlKind) (bool, error) {
	t.Helper()
	selected := selectWorkflowGroupAsk(t, f, run, control)
	displaySavedGroupFixture(t, &streams, f, selected)
	accepted, _, err := submitSavedControl(streams, f, selected, "", false)
	return accepted.EventID != "", err
}

func TestWorkflowAutomaticReviewLeavesCancellationInConversation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, run, streams := mixedDecisionFixture(t)
	abort := run.PendingAsks[askIndex(t, run, workflow.ControlAbort)-1]
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		fields := form.RequestedSchema["properties"].(map[string]any)
		required := form.RequestedSchema["required"].([]string)
		if len(fields) != 3 || len(required) != 0 {
			t.Fatal("automatic review window included an independent cancellation", fields, required)
		}
		form.Action = "accept"
		form.Content = mustJSON(t, map[string]any{workflowReviewField(0): false, workflowReviewField(1): false, "note": "保留两个原意见"})
		return nil
	}
	displayReviewFixture(t, &streams, f, run)
	changed, err := workflowSession(streams, f).Interact(context.Background(), f, run, nil)
	after, showErr := f.Show()
	if !changed || err != nil || showErr != nil || forms != 1 || len(after.PendingAsks) != 1 || after.PendingAsks[0].RequestID != abort.RequestID {
		t.Fatal("review decisions did not leave the original cancellation available", changed, err, showErr, forms, after.PendingAsks)
	}
	for _, ask := range run.PendingAsks {
		decision, err := recordedUserDecision(f, ask.RequestID)
		if err != nil || (decision == nil) != (ask.RequestID == abort.RequestID) {
			t.Fatal("review accepted a decision outside its own group", ask, decision, err)
		}
	}
	decline, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, decline); err != nil {
		t.Fatal("original cancellation could no longer be answered in conversation", err)
	}
}

func TestWorkflowAutomaticReviewResumesRequestedResetWindow(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, _, _ := mixedDecisionFixture(t)
	reset, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := f.SubmitConversationControl(host.Call{}, reset)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	show, err := reopened.Show()
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewPresentedCaller(t, show)
	streams.replyRoot, streams.userReply = root, &workflowUserReply{}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		fields := form.RequestedSchema["properties"].(map[string]any)
		required := form.RequestedSchema["required"].([]string)
		const resetChoice = "decision-000003-choice"
		if len(fields) != 4 || !slices.Equal(required, []string{resetChoice}) ||
			!slices.Equal(fields[resetChoice].(map[string]any)["enum"].([]string), []string{"proceed", "decline"}) {
			t.Fatal("the resumed window did not distinguish the protected reset from cancellation", fields, required)
		}
		form.Action = "accept"
		form.Content = mustJSON(t, map[string]any{workflowReviewField(0): false, workflowReviewField(1): false, resetChoice: "decline"})
		return nil
	}
	displayReviewFixture(t, &streams, reopened, show)
	changed, err := workflowSession(streams, reopened).Interact(context.Background(), reopened, show, nil)
	after, showErr := reopened.Show()
	resetAsk := show.PendingAsks[askIndex(t, show, workflow.ControlReset)-1]
	decision, recordedErr := recordedUserDecision(reopened, resetAsk.RequestID)
	if !changed || err != nil || showErr != nil || forms != 1 || len(after.PendingAsks) != 1 ||
		after.PendingAsks[0].Control != workflow.ControlAbort || recordedErr != nil || decision == nil || decision.UserInput == nil || decision.Choice != "decline" {
		t.Fatal("reopen failed to resume the original protected reset", changed, err, showErr, forms, after.PendingAsks, decision, recordedErr)
	}
}

func TestWorkflowMixedDecisionsUseOneAtomicResponse(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, response := range []string{"accept", "cancel", "decline", "incomplete", "invalid", "interrupted", "parallel"} {
		t.Run(response, func(t *testing.T) {
			root, f, run, streams := mixedDecisionFixture(t)
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				properties := form.RequestedSchema["properties"].(map[string]any)
				const abortChoice = "decision-000003-choice"
				if len(properties) != 4 || len(form.Questions) != 1 || form.Questions[0].Choice != abortChoice ||
					form.Questions[0].Text != "note" || !strings.Contains(form.Message, "勾选的会采纳，不勾选的不采纳；其他事项逐项选择。") {
					t.Fatal("mixed request lost its questions or shared note", form)
				}
				for field, want := range map[string]string{
					workflowReviewField(0): "boolean",
					workflowReviewField(1): "boolean",
					abortChoice:            "string",
					"note":                 "string",
				} {
					if property, ok := properties[field].(map[string]any); !ok || property["type"] != want {
						t.Fatal("mixed request lost an original field", field, properties)
					}
				}
				if !reflect.DeepEqual(form.RequestedSchema["required"], []string{abortChoice}) ||
					!reflect.DeepEqual(properties[abortChoice].(map[string]any)["enum"], []string{"abort", "decline"}) {
					t.Fatal("mixed request changed the original options or required an optional field", form)
				}
				answer := map[string]any{workflowReviewField(0): false, workflowReviewField(1): false, abortChoice: "decline", "note": "  "}
				if response == "incomplete" {
					delete(answer, abortChoice)
				}
				if response == "invalid" {
					answer[abortChoice] = "unoffered"
				}
				if response == "parallel" {
					observeReviewExecution(t, f)
				}
				form.Action = "accept"
				if response == "cancel" || response == "decline" {
					form.Action = response
				}
				form.Content, _ = json.Marshal(answer)
				if response == "interrupted" {
					return context.Canceled
				}
				return nil
			}
			changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlAbort)
			after, showErr := f.Show()
			if showErr != nil || forms != 1 {
				t.Fatal("not one original request", forms, showErr)
			}
			if response == "accept" || response == "parallel" {
				wantRevision := run.Revision + 1
				if response == "parallel" {
					wantRevision++
				}
				if err != nil || !changed || after.Revision != wantRevision || len(after.PendingAsks) != 0 {
					t.Fatal("mixed response was not one commit", changed, err, after.PendingAsks)
				}
				var event string
				for _, ask := range run.PendingAsks {
					decision, err := recordedUserDecision(f, ask.RequestID)
					if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.ContentDigest == "" || decision.UserInput.Text != "  " || event != "" && event != decision.EventID {
						t.Fatal("group lost the exact original response or atomic event", decision, err)
					}
					event = decision.EventID
				}
				reopened, err := testDependencies().Open(root, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				replies, err := pendingWorkflowUserReplies(reopened, root, run.RunID)
				if err != nil || len(replies) != 1 || !replies[0].Accepted || !strings.Contains(replies[0].Content, "decision-000003-choice") {
					t.Fatal("reopen did not recover the one accepted original response", replies, err)
				}
			} else if changed || err == nil || after.Revision != run.Revision || !reflect.DeepEqual(run.PendingAsks, after.PendingAsks) {
				t.Fatal("unaccepted response partially committed", changed, err)
			}
		})
	}
}

func TestWorkflowMixedDecisionUsesSelectedConfigurationEffects(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, scenario := range []struct {
		name, limit, choice string
		apply, accept       bool
	}{
		{name: "saved unrelated", limit: "qa-blackbox", choice: "decline", accept: true},
		{name: "applied unrelated", limit: "qa-blackbox", choice: "decline", apply: true, accept: true},
		{name: "saved review series", limit: "product-review", choice: "decline"},
		{name: "applied review series", limit: "product-review", choice: "decline", apply: true},
		{name: "abort", limit: "qa-blackbox", choice: "abort"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root, f, run, streams := mixedDecisionFixture(t)
			before := run
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				setDecisionRoundLimit(t, root, run, streams, scenario.limit)
				if scenario.apply {
					var err error
					before, err = f.Drive()
					if err != nil || before.Revision <= run.Revision || before.Configuration.Configuration.RoundLimit(scenario.limit) != 11 {
						t.Fatal("the changed configuration was not applied", before.Revision, err)
					}
				}
				form := value.(*harness.Form)
				form.Action, form.Content = "accept", mustJSON(t, map[string]any{workflowReviewField(0): false, workflowReviewField(1): false, "decision-000003-choice": scenario.choice})
				return nil
			}
			changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlAbort)
			after, showErr := f.Show()
			if forms != 1 || showErr != nil {
				t.Fatal("expected one displayed original group", forms, showErr)
			}
			if !scenario.accept {
				if err == nil || after.Revision != before.Revision || !reflect.DeepEqual(after.PendingAsks, before.PendingAsks) {
					t.Fatal("changed decision effect partially committed", err, after.PendingAsks)
				}
				for _, ask := range run.PendingAsks {
					if decision, err := recordedUserDecision(f, ask.RequestID); err != nil || decision != nil {
						t.Fatal("a rejected group recorded a constituent decision", decision, err)
					}
				}
				return
			}
			if err != nil || !changed || after.Revision != before.Revision+1 || len(after.PendingAsks) != 0 {
				t.Fatal("same effects did not commit atomically", changed, err, after.PendingAsks)
			}
			var event string
			for _, ask := range run.PendingAsks {
				decision, err := recordedUserDecision(f, ask.RequestID)
				if err != nil || decision == nil || decision.UserInput == nil || decision.Revision != after.Revision || event != "" && event != decision.EventID || ask.Control == workflow.ControlAbort && decision.Choice != workflow.AskOptionID(scenario.choice) {
					t.Fatal("original decision and native response were not retained", decision, err)
				}
				event = decision.EventID
			}
		})
	}
}

func setDecisionRoundLimit(t *testing.T, root string, run app.Run, streams IO, node string) {
	t.Helper()
	args := []string{"set", "--root", root, "--configuration", run.Configuration.Name, "--round-limit", node, "--value", "11"}
	if _, err := runSettings(args, streams); err != nil {
		t.Fatal(err)
	}
	saved, err := app.StartConfiguration(root, run.Configuration.Name)
	if err != nil || saved.Configuration.RoundLimit(node) != 11 || run.Configuration.Configuration.RoundLimit(node) == 11 {
		t.Fatal("the changed configuration was not saved", saved.Configuration, err)
	}
}

func TestPreparedMixedDecisionReplaysOriginalAfterConfigurationProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run, streams := mixedDecisionFixture(t)
	body := []byte(`{"adopt-000001":false,"adopt-000002":false,"decision-000003-choice":"decline","note":"保留当前流程"}`)
	response := &workflow.ControlUserInput{Session: feedbackParent, Choice: "review-findings", Action: "accept", Text: "保留当前流程", ContentDigest: definition.Digest(body)}
	var reviews, inputs []app.ControlInput
	for index, ask := range run.PendingAsks {
		input := app.ControlInput{Ask: index + 1, Choice: "DISMISS", UserInput: response}
		if ask.Control == workflow.ControlAbort {
			input.Choice = "decline"
		} else {
			reviews = append(reviews, input)
		}
		inputs = append(inputs, input)
	}
	original, err := f.PrepareControlDecisions(run, reviews)
	if err != nil {
		t.Fatal(err)
	}
	group, err := f.PrepareControlDecisions(run, inputs)
	if err != nil {
		t.Fatal(err)
	}
	group.Event.ID = original.Event.ID
	group.Event, err = group.Event.WithOriginalRequest(original.Event)
	if err != nil {
		t.Fatal(err)
	}
	interactions := 0
	accepted, after, err := f.SubmitUserControl(host.Call{}, group, func(any) error {
		interactions++
		setDecisionRoundLimit(t, root, run, streams, "qa-blackbox")
		progress, err := f.Drive()
		if err != nil || progress.Revision != run.Revision+1 || progress.Configuration.Configuration.RoundLimit("qa-blackbox") != 11 {
			t.Fatal("expected unrelated progress after preparation", progress.Revision, err)
		}
		return nil
	})
	if err != nil || interactions != 1 || after.Revision != run.Revision+2 || len(after.PendingAsks) != 0 {
		t.Fatal("late configuration progress invalidated the group", interactions, accepted, err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	replay, current, err := reopened.SubmitUserControl(host.Call{}, original, func(any) error {
		t.Fatal("replay requested another response")
		return nil
	})
	if err != nil || !reflect.DeepEqual(replay, accepted) || current.Revision != after.Revision {
		t.Fatal("refresh lost exact replay of the original constituent", replay, current.Revision, err)
	}
}

func TestWorkflowMixedDecisionFeedbackIncludesEveryKind(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, run, _ := mixedDecisionFixture(t)
	streams := reviewConversationCaller(t, run)
	streams.nativeForm = func(any) error { t.Fatal("form opened before the combined explanation"); return nil }
	selected := selectWorkflowGroupAsk(t, f, run, workflow.ControlAbort)
	_, _, err := submitSavedControl(streams, f, selected, "", false)
	var feedback *workflowControlFeedbackRequired
	if !errors.As(err, &feedback) || len(feedback.sources) != 3 || !strings.Contains(feedback.feedback, "取消后") || !strings.Contains(feedback.feedback, "终止") {
		t.Fatal("program did not collect every current explanation", err)
	}
}

func TestWorkflowRecoveryAndRequestedContinuationShareResponse(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f, _ := workflowHandoffFixture(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	node := slices.IndexFunc(run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "development" }) + 1
	request, err := f.PrepareControl(app.ControlInput{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err = f.SubmitUserControl(host.Call{}, request, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	forms := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, nativeForm: func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			options := raw.(map[string]any)["enum"].([]string)
			if slices.Contains(options, "fresh") {
				answer[field] = "fresh"
			} else {
				answer[field] = "decline"
			}
		}
		form.Action = "accept"
		form.Content, _ = json.Marshal(answer)
		return nil
	}}
	changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlContinueNode)
	after, showErr := f.Show()
	if err != nil || showErr != nil || !changed || forms != 1 || after.Revision != run.Revision+1 || len(after.PendingAsks) != 0 {
		t.Fatal("recovery and continuation were not decided together", changed, forms, err, showErr, after.PendingAsks)
	}
}

func TestWorkflowRequirementCandidateIncludesOtherPendingDecisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, original := reviewRequirementCandidate(t)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, _, err := f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
	original, err = f.PrepareControl(original.Input)
	if err != nil {
		t.Fatal(err)
	}
	run := original.Run
	forms := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, replyRoot: root, userReply: &workflowUserReply{}, owner: &app.OwnerBinding{Session: "requirement-decisions"}}
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{"note": "本次一次决定"}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			options := raw.(map[string]any)["enum"].([]string)
			if slices.Contains(options, "proceed") {
				answer[field] = "proceed"
			} else {
				answer[field] = "decline"
			}
		}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, original)
	accepted, after, err := submitWorkflowUserControl(streams, f, original, func(any) error { t.Fatal("opened a second confirmation"); return nil })
	if err != nil || forms != 1 || after.Revision != run.Revision+1 || after.PendingRequirementAsk != nil || askIndex(t, after, workflow.ControlAbort) != 0 || after.Review.RequirementRevision != original.Event.Request.Package.CandidateRevision {
		t.Fatal("revision and other Ask were not one transaction", forms, err, after.PendingAsks)
	}
	if replay, recorded, err := f.RecordedControl(original); err != nil || !recorded || !reflect.DeepEqual(replay, accepted) {
		t.Fatal("the original constituent request cannot be replayed", replay, recorded, err)
	}
	if _, _, err := submitWorkflowUserControl(streams, f, original, func(any) error { t.Fatal("replay opened another confirmation"); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowProposedContinuationIncludesRecoveryAndReplaysOriginal(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f, _ := workflowHandoffFixture(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	node := slices.IndexFunc(run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "development" }) + 1
	original, err := f.PrepareControl(app.ControlInput{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, run, workflow.ControlRecovery), Choice: "fresh"})
	if err != nil {
		t.Fatal(err)
	}

	forms := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, replyRoot: root, userReply: &workflowUserReply{}, owner: &app.OwnerBinding{Session: "continuation-decisions"}}
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{"note": "一次决定继续与恢复"}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			options := raw.(map[string]any)["enum"].([]string)
			if slices.Contains(options, "proceed") {
				answer[field] = "proceed"
			} else if slices.Contains(options, "fresh") {
				answer[field] = "fresh"
			} else {
				t.Fatal(options)
			}
		}
		observeReviewExecution(t, f)
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, original)
	accepted, after, err := submitWorkflowUserControl(streams, f, original, func(any) error { t.Fatal("second confirmation"); return nil })
	if err != nil || forms != 1 || after.Revision != run.Revision+2 || askIndex(t, after, workflow.ControlRecovery) != 0 || askIndex(t, after, workflow.ControlContinueNode) != 0 {
		t.Fatal("continuation and recovery were not accepted together", forms, err, after.PendingAsks)
	}
	for _, request := range []string{string(original.Event.ID), string(recovery.Event.Decide.Request)} {
		decision, err := recordedUserDecision(f, request)
		if err != nil || decision == nil || decision.UserInput == nil || decision.UserInput.ContentDigest == "" || decision.EventID != accepted.EventID {
			t.Fatal("lost original response", decision, err)
		}
	}
	if replay, recorded, err := f.RecordedControl(original); err != nil || !recorded || !reflect.DeepEqual(replay, accepted) {
		t.Fatal("original continuation cannot replay", replay, recorded, err)
	}
}

func TestWorkflowSelectedControlIncludesOtherPendingKinds(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run, streams := mixedDecisionFixture(t)
	selected, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, run, workflow.ControlAbort), Choice: "abort"})
	if err != nil {
		t.Fatal(err)
	}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			options, choice := raw.(map[string]any)["enum"].([]string)
			if !choice {
				if raw.(map[string]any)["type"] != "boolean" {
					t.Fatal("unexpected field in the selected decision group", field, raw)
				}
				continue
			}
			if slices.Contains(options, "DISMISS") {
				answer[field] = "DISMISS"
			} else {
				answer[field] = "decline"
			}
		}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, selected)
	accepted, _, err := submitSavedControl(streams, f, selected, "", false)
	after, showErr := f.Show()
	if err != nil || showErr != nil || forms != 1 || !settledAt(after, run.Revision+1) || accepted.EventID == "" {
		t.Fatal("selected control split the decision", root, forms, err, showErr, after.PendingAsks)
	}
	// The consumed original Ask cannot open a second window on a repeated call.
	if _, _, err := submitSavedControl(streams, f, selected, "", false); err == nil || forms != 1 {
		t.Fatal("consumed Ask was shown again", forms, err)
	}
}

func TestWorkflowMixedDecisionRejectsChangedOriginalOption(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, run, streams := mixedDecisionFixture(t)
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		selected, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, run, workflow.ControlAbort), Choice: "decline"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.SubmitConversationControl(host.Call{}, selected); err != nil {
			t.Fatal(err)
		}
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", mustJSON(t, map[string]any{workflowReviewField(0): false, workflowReviewField(1): false, "decision-000003-choice": "decline"})
		return nil
	}
	changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlAbort)
	after, showErr := f.Show()
	if err == nil || showErr != nil || changed || forms != 1 || after.Revision != run.Revision+1 || len(after.PendingAsks) != 2 {
		t.Fatal("stale response partially committed", changed, forms, err, showErr, after.PendingAsks)
	}
	for _, ask := range after.PendingAsks {
		if d, err := recordedUserDecision(f, ask.RequestID); err != nil || d != nil {
			t.Fatal("review disposition leaked", d, err)
		}
	}
}

func TestWorkflowMixedDecisionKeepsExplanationAcrossIndependentCommit(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, run, _ := mixedDecisionFixture(t)
	original, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, run, workflow.ControlAbort), Choice: "abort"})
	if err != nil {
		t.Fatal(err)
	}
	observeReviewExecution(t, f)
	current, err := f.PrepareControl(original.Input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(workflowControlFeedbackSource(original, false), workflowControlFeedbackSource(current, false)) {
		t.Fatal("independent progress invalidated displayed question")
	}
}

func TestWorkflowPlanDecisionIncludesIndependentControl(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startReviewCodeModeRun(t, root)
	workflowReviewFixture(t, f, root, workflowSerialPlan())
	abort, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	abort.Event.Request.Adoption = nil
	if _, _, err := f.SubmitConversationControl(host.Call{}, abort); err != nil {
		t.Fatal(err)
	}
	if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("plan disposition requested a separate plan confirmation", requested, err)
	}
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) < 2 || askIndex(t, run, workflow.ControlReviewFindingDecision) == 0 || askIndex(t, run, workflow.ControlAbort) == 0 {
		t.Fatal("program did not collect original plan and control", err, run.PendingAsks)
	}
	streams := reviewCodeModeCaller(t, run)
	streams.userReply, streams.replyRoot = &workflowUserReply{}, root
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			spec := raw.(map[string]any)
			title := strings.TrimSpace(spec["title"].(string))
			if title == "" {
				t.Fatal("decision title is empty", raw)
			}
			if spec["type"] == "boolean" {
				if spec["default"] != true || !strings.HasPrefix(title, "第") {
					t.Fatal("a review item must be numbered and adopted by default", raw)
				}
				continue
			}
			options := spec["enum"].([]string)
			if slices.Contains(options, "abort") {
				answer[field] = "decline"
			} else if slices.Contains(options, "CONFIRM") {
				answer[field] = "CONFIRM"
			} else {
				answer[field] = "approve"
			}
		}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlAbort)
	after, showErr := f.Show()
	if err != nil || showErr != nil || !changed || forms != 1 || after.Review.Topology == nil || !after.Review.RouteConfirmed {
		t.Fatal("plan and control were not accepted together", changed, forms, err, showErr, after.PendingAsks, "revisions", run.Revision, after.Revision, "topology", after.Review.Topology, "route", after.Review.RouteConfirmed)
	}
	body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct{ Content workflow.State }
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatal(err)
	}
	var event string
	for _, ask := range run.PendingAsks {
		recorded, exists := state.Content.Decisions[ask.RequestID]
		if !exists || recorded.Revision != run.Revision+1 || recorded.EventID == "" || event != "" && recorded.EventID != event {
			t.Fatal("plan and control lost their original atomic response", recorded)
		}
		event = recorded.EventID
	}

}

func TestWorkflowDecisionTerminalFieldsRetainChoicesAndOneNote(t *testing.T) {
	if !userTerminal(os.Stdout) {
		t.Skip("keyboard editor requires a console")
	}
	pending := []workflowPendingDecision{
		{title: "处置原工作", options: []workflow.AskOption{{ID: "abort", Label: "取消"}, {ID: "fresh", Label: "重新执行", Default: true}}},
		{title: "继续所选节点", options: []workflow.AskOption{{ID: "approve", Label: "继续"}, {ID: "decline", Label: "保留"}}},
	}
	form, fields, err := workflowDecisionForm(pending)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	keyboard := interactionKeyboard("\n1\n共同说明\n")
	if err := readWorkflowTerminalFields(IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: &output}, keyboard, &form, fields); err != nil {
		t.Fatal(err)
	}
	var answer map[string]string
	if err := json.Unmarshal(form.Content, &answer); err != nil || len(answer) != 3 || answer[fields[0]] != "fresh" || answer[fields[1]] != "approve" || answer["note"] != "共同说明" {
		t.Fatal("terminal lost offered choices or shared note", answer, err)
	}
}

// revisionBesideAbort prepares the answer to the pending revision while an
// independent cancellation also awaits the user.
func revisionBesideAbort(t *testing.T, f *app.Application, input app.ControlInput) (app.ControlCandidate, app.Run) {
	t.Helper()
	abort, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	abort.Event.Request.Adoption = nil
	_, run, err := f.SubmitConversationControl(host.Call{}, abort)
	if err != nil {
		t.Fatal(err)
	}
	input.Ask = askIndex(t, run, workflow.ControlRequestRequirementChange)
	original, err := f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	return original, run
}

func TestWorkflowDeclinedBoundRevisionSettlesWithOtherDecisions(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, answered := userRequirementCandidate(t)
	original, run := revisionBesideAbort(t, f, answered.Input)
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, replyRoot: root, userReply: &workflowUserReply{}, owner: &app.OwnerBinding{Session: "declined-revision"}}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{"note": "本次保留当前需求"}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			options := raw.(map[string]any)["enum"].([]string)
			if slices.Contains(options, "proceed") {
				answer[field] = "abort"
			} else {
				answer[field] = "decline"
			}
		}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, original)
	_, after, err := submitWorkflowUserControl(streams, f, original, func(any) error { t.Fatal("second window"); return nil })
	if err != nil || forms != 1 || len(after.PendingAsks) != 0 || after.Revision != run.Revision+1 || after.Review.RequirementRevision != run.Review.RequirementRevision {
		t.Fatal("declined revision left a barrier or split response", forms, err, after.PendingAsks)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	replies, err := pendingWorkflowUserReplies(reopened, root, run.RunID)
	if err != nil || len(replies) != 1 || !replies[0].Accepted {
		t.Fatal("declined proposal lost the accepted original reply", replies, err)
	}
}

// A revision owed to adopted findings has no option to keep the requirement;
// declining the shared form leaves every decision pending.
func TestWorkflowAdoptedFindingRevisionOffersOnlyItsAdoption(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, answered := reviewRequirementCandidate(t)
	original, run := revisionBesideAbort(t, f, answered.Input)
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, replyRoot: root, userReply: &workflowUserReply{}, owner: &app.OwnerBinding{Session: "adopted-revision"}}
	var offered [][]string
	streams.nativeForm = func(value any) error {
		form := value.(*harness.Form)
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field != "note" {
				offered = append(offered, raw.(map[string]any)["enumNames"].([]string))
			}
		}
		form.Action = "decline"
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, original)
	_, _, err := submitWorkflowUserControl(streams, f, original, func(any) error { t.Fatal("second window"); return nil })
	after := showRun(t, f)
	if !errors.Is(err, errUserControlCancelled) || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) {
		t.Fatal("declining the form changed a pending decision", err, after.PendingAsks)
	}
	if len(offered) != 2 || !slices.ContainsFunc(offered, func(labels []string) bool { return slices.Equal(labels, []string{"确认修订后的需求"}) }) {
		t.Fatal("the owed revision offered to keep the requirement", offered)
	}
}

// A request asked for beside other decisions keeps the labels of its own options.
func TestWorkflowSharedFormNamesTheRequestedAction(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, _, verification := terminalReviewSource(t, false, true, startOwnedNativeReviewRun, nil)
	if _, _, err := f.SubmitControl(host.Call{}, verification, nil); err != nil {
		t.Fatal(err)
	}
	abort, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	group, err := f.PrepareControlDecisionGroup(abort.Run, &abort, app.DecisionNativeForm)
	if err != nil || len(group) != 2 || !slices.Equal(group[0].Options, []workflow.AskOption{{ID: "proceed", Label: "终止流程"}, {ID: "abort", Label: "保留当前流程"}}) {
		t.Fatal("the cancellation was offered as another decision", group, err)
	}
}

func TestWorkflowRevisionAndPendingContinuationUseOriginalFacts(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, original := reviewRequirementCandidate(t)
	node := slices.IndexFunc(original.Run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "product-review" }) + 1
	request, err := f.PrepareControl(app.ControlInput{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, _, err := f.SubmitUserControl(host.Call{}, request, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	original, err = f.PrepareControl(original.Input)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.PrepareControl(app.ControlInput{Ask: askIndex(t, original.Run, workflow.ControlContinueNode), Choice: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, replyRoot: root, userReply: &workflowUserReply{}, owner: &app.OwnerBinding{Session: "revision-and-continuation"}}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{"note": "采用修订并继续产品审"}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			options := raw.(map[string]any)["enum"].([]string)
			if slices.Contains(options, "proceed") {
				answer[field] = "proceed"
			} else {
				answer[field] = "approve"
			}
		}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, original)
	accepted, after, err := submitWorkflowUserControl(streams, f, original, func(any) error { t.Fatal("second window"); return nil })
	if err != nil || forms != 1 || after.Revision != original.Run.Revision+1 || len(after.PendingAsks) != 0 || after.Review.RequirementRevision != original.Event.Request.Package.CandidateRevision {
		t.Fatal("revision expired its companion continuation", forms, err, after.PendingAsks)
	}
	for _, id := range []string{string(original.Event.Request.Request), string(other.Event.Decide.Request)} {
		d, err := recordedUserDecision(f, id)
		if err != nil || d == nil || d.EventID != accepted.EventID {
			t.Fatal("constituent lost original identity", d, err)
		}
	}
}

func TestWorkflowProposedContinuationIncludesBoundRequirementMaterials(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, bound := pendingReviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(host.Call{}, bound, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	node := slices.IndexFunc(run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "product-review" }) + 1
	original, err := f.PrepareControl(app.ControlInput{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stderr: io.Discard, replyRoot: root, userReply: &workflowUserReply{}, owner: &app.OwnerBinding{Session: "continuation-with-materials"}}
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]string{"note": "使用已展示材料并继续产品审"}
		for field, raw := range form.RequestedSchema["properties"].(map[string]any) {
			if field == "note" {
				continue
			}
			options := raw.(map[string]any)["enum"].([]string)
			if !slices.Contains(options, "proceed") {
				t.Fatal("original choice missing", options)
			}
			answer[field] = "proceed"
		}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}
	displaySavedGroupFixture(t, &streams, f, original)
	accepted, after, err := submitWorkflowUserControl(streams, f, original, func(any) error { t.Fatal("second window"); return nil })
	if err != nil || forms != 1 || after.Revision != run.Revision+1 || len(after.PendingAsks) != 0 || after.Review.RequirementRevision != bound.Event.Request.Package.CandidateRevision {
		t.Fatal("companion material was not admitted", forms, err, after.PendingAsks)
	}
	if replay, recorded, err := f.RecordedControl(original); err != nil || !recorded || !reflect.DeepEqual(replay, accepted) {
		t.Fatal("original continuation replay lost", replay, recorded, err)
	}
}
