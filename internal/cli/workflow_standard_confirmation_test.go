package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestValidationReplyRestoresOnlyTheOriginalCandidateAndSession(t *testing.T) {
	root := t.TempDir()
	event, err := workflow.NewDecideEvent("decide-validation", "original-validation", "original-token", "approve")
	if err != nil {
		t.Fatal(err)
	}
	const runID = "original-run"
	candidate := app.ControlCandidate{Root: root, Event: event, Run: app.Run{RunID: runID, Revision: 7,
		PendingAsks: []app.PendingAskFace{{Control: workflow.ControlValidation, RequestID: "original-validation"}}}}
	archive := workflowPayloadDirectory(root, runID, "control")
	position, err := app.SaveOriginalControlCandidate(archive, candidate)
	if err != nil {
		t.Fatal(err)
	}
	var capture workflowUserReply
	caller := IO{userReply: &capture, owner: &app.OwnerBinding{Session: "original-session"}, nativeForm: func(any) error {
		t.Fatal("recovering the recorded reply opened another form")
		return nil
	}}
	form := harness.ConfirmationForm("回到用例设计")
	form.Action, form.Content = "accept", json.RawMessage(`{"reason":"原说明"}`)
	if err := captureWorkflowFormResponse(caller, candidate, &form, nil); err != nil || capture.Control == nil {
		t.Fatal("valid original reply was not bound", capture, err)
	}
	replies, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, runID, workflowRepliesPayload))
	var recovered workflowUserReply
	if err != nil || len(replies) != 1 || readJSONFileInto(replies[0], &recovered) != nil ||
		!reflect.DeepEqual(recovered, capture) || recovered.Control.Session != caller.owner.Session || recovered.Control.CandidateIndex != position {
		t.Fatal("saved reply did not bind the original candidate and session", recovered, err)
	}
	saved, err := recovered.Control.candidateAt(root, recovered.Control.CandidateIndex)
	paths, pathsErr := app.OriginalPayloadPaths(archive)
	if err != nil || pathsErr != nil || len(paths) != 1 || !reflect.DeepEqual(saved, candidate.ForPersistence()) {
		t.Fatal("reconnect did not reuse the original candidate artifact", saved, paths, err, pathsErr)
	}
	wrongSession := caller
	wrongSession.owner = &app.OwnerBinding{Session: "other-session"}
	if _, _, err := submitWorkflowNativeControlReply(wrongSession, nil, candidate); err == nil || !strings.Contains(err.Error(), "原候选不匹配") {
		t.Fatal("wrong caller reused the reply", err)
	}
	changed := candidate
	changedDecision := *candidate.Event.Decide
	changedDecision.Choice = "decline"
	changed.Event.Decide = &changedDecision
	if _, _, err := submitWorkflowNativeControlReply(caller, nil, changed); err == nil || !strings.Contains(err.Error(), "原候选不匹配") {
		t.Fatal("changed candidate reused the reply", err)
	}
	form.UnacceptedContent, form.Content = form.Content, nil
	if err := captureWorkflowFormResponse(caller, candidate, &form, nil); err != nil || capture.Control != nil || capture.Content == "" {
		t.Fatal("late response was promoted from retained feedback into an approval", capture, err)
	}
	if _, _, err := submitWorkflowNativeControlReply(caller, nil, candidate); err == nil || !strings.Contains(err.Error(), "缺少原会话") {
		t.Fatal("unbound reply unexpectedly authorized the decision", err)
	}
}

func TestSavedNativeReplyPreservesRecordedActionAndContent(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	f, root, _ := startEngineRunForWriterTest(t)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	original := workflowUserReply{RunID: run.RunID, RequestID: "original-response", Revision: run.Revision, Action: "accept", Choice: "decline", Reason: "  原说明🙂\n保留  ", Content: `{ "response":"decline", "reason":"  原说明🙂\n保留  " }`}
	body := mustJSON(t, original)
	path, err := saveWorkflowUserReply(root, original)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reply, err := pendingWorkflowUserReply(reopened, root, run.RunID)
		if err != nil || reply == nil || !reflect.DeepEqual(*reply, original) || !reflect.DeepEqual(workflowReplySource(*reply), workflowReplySource(original)) {
			t.Fatal("recorded action, content or source changed on recovery", reply, err)
		}
	}
	if actual, err := os.ReadFile(path); err != nil || string(actual) != string(body) {
		t.Fatal("recovery rewrote the original saved response", string(actual), err)
	}
}

func TestNativeStandardDecisionPreservesWireEvidenceAndRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, decision := range []string{"accept", "decline", "cancel"} {
		for _, note := range []string{"", "  本人原文🙂\n完整保留  "} {
			t.Run(decision+note, func(t *testing.T) {
				nativeReviewHome(t)
				root, f, request := reviewRequirementCandidate(t)
				if _, _, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
					t.Fatal(err)
				}
				before := snapshotEngineRunTree(t, root, request.Run.RunID)
				content := map[string]any{}
				if note != "" {
					content["reason"] = note
				}
				caller := reviewCodeModeCaller(t, request.Run)
				publishFixtureConfirmation(t, &caller, request.Run, "confirm_control", func(preview IO) error {
					_, _, err := submitSavedControl(preview, f, request, "", false)
					return err
				})
				result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
					return map[string]any{"action": decision, "content": content}
				})
				replies := recordedUserReplies(t, f)
				if len(replies) != 1 {
					t.Fatal("the user's one answer was not saved once", replies)
				}
				reply := replies[0]
				if note != "" && !strings.Contains(replyText(t, result), note) {
					t.Fatal("the reply lost what the user wrote", replyText(t, result))
				}
				if forms != 1 || reply.Action != decision || reply.Choice != decision || reply.Reason != note || reply.Content != string(mustJSON(t, content)) || reply.Accepted != (decision == "accept") || reply.RequestID != string(request.Event.Request.Request) {
					t.Fatal("wire action, validated decision, note or original identity changed", forms, reply, result)
				}
				if decision != "accept" {
					assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, request.Run.RunID), reply)
				}
				run, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				retry := replyRetryCaller(t, run)
				retry.userReply = &workflowUserReply{}
				retry.nativeForm = func(any) error {
					t.Fatal("recovery reopened the original response")
					return nil
				}
				found, err := resumeWorkflowUserReply(retry, f, root, run.RunID)
				if decision == "accept" && note == "" {
					originals, readErr := readPendingWorkflowUserReplies(root, run.RunID, false)
					if err != nil || found || readErr != nil || len(originals) != 1 ||
						!reflect.DeepEqual(workflowReplySource(originals[0]), workflowReplySource(reply)) {
						t.Fatal("纯选项须保留原始证据且不再交付", originals, found, err, readErr)
					}
					return
				}
				if err != nil || !found {
					t.Fatal("original response disappeared on recovery", found, err)
				}
				saved, err := pendingWorkflowUserReply(f, root, run.RunID)
				if err != nil || saved == nil || saved.Content != reply.Content || saved.Action != decision || saved.Choice != decision || !reflect.DeepEqual(workflowReplySource(*saved), workflowReplySource(reply)) {
					t.Fatal("recovery changed original response or source", saved, err)
				}
				if retry.userReply.RunID != "" {
					t.Fatal("a settled answer spoke for a later call", retry.userReply)
				}
			})
		}
	}
}

func TestNativeStandardReviewDecisionUsesOriginalAsk(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, choice := range []string{"CONFIRM", "DISMISS", "cancel"} {
		for _, note := range []string{"", "  原审查处置🙂\n保留原备注  "} {
			t.Run(choice+note, func(t *testing.T) {
				nativeReviewHome(t)
				root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
				_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
				if err != nil {
					t.Fatal(err)
				}
				request := ""
				var before map[string]string
				result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(params map[string]any) map[string]any {
					current, err := f.Show()
					if err != nil || len(current.PendingAsks) != 1 || current.PendingAsks[0].Control != workflow.ControlReviewFindingDecision {
						t.Fatal("the original review question is not pending", current, err)
					}
					request = current.PendingAsks[0].RequestID
					before = snapshotEngineRunTree(t, root, original.RunID)
					if choice == "cancel" {
						return nativeReviewAnswer(params, "cancel", "", note)
					}
					return nativeReviewAnswer(params, "accept", choice, note)
				})
				decision, err := recordedUserDecision(f, request)
				if err != nil || forms != 1 {
					t.Fatal("original review decision unavailable", decision, forms, err)
				}
				if choice == "cancel" {
					if decision != nil {
						t.Fatal("cancelled review decision was accepted", decision)
					}
					replies := recordedUserReplies(t, f)
					if len(replies) != 1 || replies[0].Action != "cancel" || replies[0].RequestID != request || replies[0].Reason != note || !strings.Contains(replyText(t, result), note) {
						t.Fatal("原干预请求未保留当次响应", replies, replyText(t, result))
					}
					assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, original.RunID), replies[0])
					return
				}
				if result["isError"] != false || decision == nil || decision.RequestID != request || decision.Review == nil || decision.Review.Correction == nil || decision.Review.Correction.Decision != choice || decision.UserInput == nil || decision.UserInput.Action != "accept" || decision.UserInput.Choice != "review-findings" || decision.UserInput.Text != note {
					t.Fatal("submitted refusal or original host evidence changed", result, decision)
				}
				current, err := f.Show()
				finding := current.Review.Actions[0].Candidates[0].Findings[0]
				if err != nil || finding.EffectiveDecision != choice || note != "" && finding.DecisionReason == strings.TrimSpace(note) {
					t.Fatal("business review disposition changed", finding, err)
				}
			})
		}
	}
}
