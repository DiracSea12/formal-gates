package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestNativeFormReplyDistinguishesConfirmationFromNoteInput(t *testing.T) {
	for _, check := range []struct {
		name   string
		form   harness.Form
		choice string
	}{
		{name: "confirmation", form: harness.ConfirmationForm("确认当前操作"), choice: "accept"},
		{name: "note input", form: harness.Form{RequestedSchema: map[string]any{
			"type": "object", "properties": map[string]any{"reason": map[string]any{"type": "string"}},
		}}},
	} {
		t.Run(check.name, func(t *testing.T) {
			const content = `{"reason":"  keep this note  "}`
			check.form.Action = "accept"
			check.form.Content = json.RawMessage(content)
			candidate := app.ControlCandidate{Run: app.Run{RunID: "original-run", Revision: 3}}
			var reply workflowUserReply
			if err := captureWorkflowFormResponse(IO{Application: testDependencies(), Services: testExecutionServices(), userReply: &reply}, candidate, &check.form, nil); err != nil {
				t.Fatal(err)
			}
			if reply.Choice != check.choice || reply.Action != "accept" || reply.Reason != "  keep this note  " || reply.Content != content || reply.RunID != candidate.Run.RunID || reply.Revision != candidate.Run.Revision {
				t.Fatal("form reply changed its decision semantics, note, content or original identity", reply)
			}
		})
	}
}

func TestNativeControlReturnsUnacceptedReplyWithoutReopeningForm(t *testing.T) {
	ask := app.PendingAskFace{RequestID: "original-recovery", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: workflow.TaskKey{Node: "review", Step: "review.worker"}}, Options: []workflow.AskOption{{ID: "fresh", Label: "fresh"}, {ID: "abort", Label: "abort"}}}
	run := app.Run{RunID: "original-run", Revision: 3, PendingAsks: []app.PendingAskFace{ask}}
	const content = `{"choice":"unavailable","reason":"保留这段原话"}`
	var reply workflowUserReply
	calls := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), userReply: &reply, nativeForm: func(value any) error {
		calls++
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", json.RawMessage(content)
		return nil
	}}
	publishFixtureConfirmation(t, &streams, run, "drive", func(preview IO) error {
		_, err := readWorkflowControlChoice(preview, run, ask)
		return err
	})
	if _, err := readWorkflowControlChoice(streams, run, ask); err == nil || calls != 1 || reply.Accepted || reply.Choice != "unavailable" || reply.Reason != "保留这段原话" ||
		reply.RequestID != ask.RequestID || reply.Action != "accept" || reply.Content != content {
		t.Fatal("invalid original response was lost, accepted, or requested twice", calls, reply, err)
	}
}

// assertOnlyNativeReplyEvidenceAdded requires one new saved reply equal to reply.
func assertOnlyNativeReplyEvidenceAdded(t *testing.T, before, after map[string]string, reply workflowUserReply) {
	t.Helper()
	for path, original := range before {
		if value, exists := after[path]; !exists || value != original {
			t.Fatal("native reply changed an existing run artifact", path)
		}
	}
	added := 0
	for path, body := range after {
		if _, exists := before[path]; exists {
			continue
		}
		if !strings.HasPrefix(path, filepath.Join("native", workflowRepliesPayload)+string(os.PathSeparator)) {
			t.Fatal("native reply created an unrelated run artifact", path)
		}
		var saved workflowUserReply
		if err := json.Unmarshal([]byte(body), &saved); err != nil || saved.RunID != reply.RunID || saved.RequestID != reply.RequestID || saved.Choice != reply.Choice || saved.Reason != reply.Reason || saved.Content != reply.Content || saved.Action != reply.Action {
			t.Fatal("saved reply does not preserve the actual original reply", path, err)
		}
		added++
	}
	if added != 1 {
		t.Fatal("expected one saved native reply", added)
	}
}

// replyRetryCaller is the next Codex call of the same conversation.
func replyRetryCaller(t *testing.T, run app.Run) IO {
	t.Helper()
	turn := fmt.Sprintf("reply-turn-%d", run.Revision)
	return IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, owner: &app.OwnerBinding{Session: feedbackParent, Provider: host.Codex}, nativeSource: &workflowNativeSource{Session: feedbackParent, Transport: "codex-code-mode"}, nativeMetadata: mustJSON(t, map[string]any{"itemId": "item-" + turn, "callId": "call-" + turn, "x-codex-turn-metadata": map[string]string{"thread_id": feedbackParent, "turn_id": turn}})}
}

func TestNativeControlReplyRetainsCompleteFormContent(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := pendingReviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
		return nil
	})
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlRequestRequirementChange {
		t.Fatal("the original requirement question is not pending", err)
	}
	ask := run.PendingAsks[0]
	streams := reviewCodeModeCaller(t, run)
	streams.replyRoot = root
	streams.userReply = &workflowUserReply{}
	const content = `{ "reason": "  retain this explanation  " }`
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		form.Action = "accept"
		form.Content = json.RawMessage(content)
		return nil
	}
	before := snapshotEngineRunTree(t, root, run.RunID)
	input, err := readWorkflowControlChoice(streams, run, ask)
	if err != nil || forms != 1 || input.Choice != "proceed" || input.Reason != "  retain this explanation  " || streams.userReply.Accepted || streams.userReply.Content != content {
		t.Fatal("the native requirement response or its exact form content was lost", input, streams.userReply, forms, err)
	}
	assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, run.RunID), *streams.userReply)
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := pendingWorkflowUserReply(reopened, root, run.RunID)
	if err != nil || recovered == nil || *recovered != *streams.userReply || recovered.Content != content || recovered.Accepted {
		t.Fatal("recovery changed, accepted, or discarded the original requirement response", recovered, err)
	}
}

func TestNativeMaterialEvidenceReplyRetainsOriginalFile(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := pendingReviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
		return nil
	})
	if err != nil || run.PendingRequirementAsk == nil {
		t.Fatal("the original material request was not accepted", err)
	}
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, run.RunID, "control"))
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, path := range paths {
		var candidate app.ControlCandidate
		if err := readJSONFileInto(path, &candidate); err != nil {
			t.Fatal(err)
		}
		if candidate.Event.ID == request.Event.ID {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			removed++
		}
	}
	if removed != 1 {
		t.Fatal("fixture did not remove the original request payload", removed)
	}
	path := filepath.Join(root, "requirements.md")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, string(body)+"\nThe original candidate is unavailable.\n")
	_, err = f.PendingRequirementPreview()
	var missing *app.RequirementEvidenceUnavailable
	if !errors.As(err, &missing) {
		t.Fatal("fixture still has the original material evidence", err)
	}
	var ask app.PendingAskFace
	for _, pending := range run.PendingAsks {
		if pending.RequestID == run.PendingRequirementAsk.RequestID {
			ask = pending
		}
	}
	if ask.RequestID == "" {
		t.Fatal("the original material question is missing")
	}
	caller := reviewCodeModeCaller(t, run)
	caller.replyRoot = root
	caller.userReply = &workflowUserReply{}
	const content = `{ "reason": "  keep this spacing  ", "file": "  missing original file.json  ", "action": "restore" }`
	forms := 0
	caller.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		if form.RequestedSchema["properties"].(map[string]any)["file"] == nil {
			t.Fatal("the real material restoration form omitted its file field")
		}
		form.Action = "accept"
		form.Content = json.RawMessage(content)
		return nil
	}
	publishFixtureConfirmation(t, &caller, run, "drive", func(preview IO) error {
		_, _, err := readWorkflowRequirementEvidence(preview, f, root, run, ask)
		return err
	})
	before := snapshotEngineRunTree(t, root, run.RunID)
	_, decided, err := readWorkflowRequirementEvidence(caller, f, root, run, ask)
	if err == nil || decided || forms != 1 || caller.userReply.Accepted || caller.userReply.Choice != "restore" || caller.userReply.Content != content {
		t.Fatal("a missing file response was lost or applied as a decision", caller.userReply, decided, forms, err)
	}
	assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, run.RunID), *caller.userReply)
	recovered, err := pendingWorkflowUserReply(f, root, run.RunID)
	if err != nil || recovered == nil || *recovered != *caller.userReply || recovered.Content != content || recovered.Accepted {
		t.Fatal("material restoration reply was not recovered without executing it", recovered, err)
	}
}

func TestNativeMaterialReturnsOnlyCurrentUserReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, text := range []string{"", " \n ", "  请一并解释取消操作。\n保留这里的原换行与空格。  "} {
		t.Run(text, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			result, forms := reviewRequirementNativeCall(t, root, request, []string{"当前文档漏了命令说明；本次会补齐说明并沿原流程继续。"}, true, func(map[string]any) map[string]any {
				return map[string]any{"action": "accept", "content": map[string]any{"reason": text}}
			})
			told, reply := replyText(t, result), recordedUserReplies(t, f)[0]
			if result["isError"] != false || forms != 1 || strings.Contains(told, "决定尚未接纳") || strings.Count(told, "用户在表单中的回答：\n") != 1 || !strings.Contains(told, text) ||
				reply.Reason != text || reply.Choice != "accept" || !reply.Accepted || reply.RequestID != string(request.Event.Request.Request) || reply.EventID == "" {
				t.Fatal("native choice or exact current text did not return after acceptance", told, reply, forms)
			}
			run, err := f.Show()
			if err != nil || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != request.Intake.Revision || !run.Review.Actions[0].Candidates[0].Findings[0].Revised {
				t.Fatal("one form did not accept the original request and exact material decision", run, err)
			}
			var state struct{ Content workflow.State }
			data, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, "state.json"))
			if err != nil || json.Unmarshal(data, &state) != nil {
				t.Fatal("original decision state unavailable", err)
			}
			decision := state.Content.RequirementRevisions[len(state.Content.RequirementRevisions)-1]
			// An acceptance's note is optional and recorded as entered.
			if decision.Reason != text || state.Content.Events[reply.EventID].Acceptance.RequestID != string(request.Event.Request.Request) || state.Content.Events[reply.EventID].Acceptance.Revision != request.Run.Revision+1 {
				t.Fatal("reply does not identify its original accepted decision", decision, reply)
			}
			caller := replyRetryCaller(t, run)
			acknowledgeShown(t, f, caller, told)
			before := snapshotEngineRunTree(t, root, run.RunID)
			result, forms = reviewRequirementNativeCallAs(t, root, request, caller, false, func(map[string]any) map[string]any {
				t.Fatal("request replay reopened a form")
				return nil
			})
			if result["isError"] != false || forms != 0 || strings.Contains(replyText(t, result), "用户在表单中的回答") || len(replyWork(replyText(t, result))) != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("replay repeated an old user comment or changed the accepted events", result, forms)
			}
		})
	}
}

func TestNativeMaterialReturnsUnacceptedReplyAndRetainsOriginalState(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for change, cause := range map[string]string{"decline": workflowCancelledText, "material": "STALE_FRESHNESS", "parallel request": "REQUEST_ALREADY_RESOLVED"} {
		t.Run(change, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			if _, _, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, request.Run.RunID)
			const text = "  这条补充必须随失败返回。\n请继续保留原流程。  "
			choice := "accept"
			result, forms := reviewRequirementNativeCall(t, root, request, []string{"本次补齐命令说明，继续当前流程。"}, true, func(map[string]any) map[string]any {
				switch change {
				case "decline":
					choice = "decline"
				case "material":
					path := filepath.Join(root, "requirements.md")
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					mustWriteCLI(t, path, string(data)+"\nChanged material.\n")
				case "parallel request":
					other, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := f.SubmitUserControl(host.Call{}, other, func(any) error {
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					before = snapshotEngineRunTree(t, root, request.Run.RunID)
				}
				return map[string]any{"action": choice, "content": map[string]any{"reason": text}}
			})
			told, reply := replyText(t, result), recordedUserReplies(t, f)[0]
			if result["isError"] != true || forms != 1 || !strings.Contains(told, cause) || !strings.Contains(told, text) || reply.Reason != text || reply.Choice != choice || reply.Accepted || reply.EventID != "" {
				t.Fatal("unaccepted input disappeared or was reported as approval", told, reply, forms)
			}
			assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, request.Run.RunID), reply)
		})
	}
}

func TestNativeMaterialInterruptionPreservesUnacceptedReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streams := reviewPresentedRequirementCaller(t, request, "本次补齐命令说明并继续当前流程。")
	streams.Context = ctx
	streams.userReply = &workflowUserReply{}
	const text = "  这条补充在提交前中断时也要保留。  "
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		value.(*harness.Form).Action, value.(*harness.Form).Content = "accept", mustJSON(t, map[string]string{"reason": text})
		cancel()
		return nil
	}
	publishFixtureConfirmation(t, &streams, request.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, request, false)
	})
	confirm, err := workflowUserControlConfirmation(streams, request)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = submitWorkflowUserControl(streams, f, request, confirm)
	current, showErr := f.Show()
	if err == nil || showErr != nil || forms != 1 || current.Revision != request.Run.Revision || current.PendingRequirementAsk.Package != nil || current.Review.RequirementRevision != request.Run.Review.RequirementRevision || streams.userReply.Accepted || streams.userReply.Reason != text || streams.userReply.EventID != "" {
		t.Fatal("interrupted acceptance changed the workflow or lost the original user reply", current, streams.userReply, forms, err, showErr)
	}
	reopened, err := testDependencies().Open(root, current.RunID)
	if err != nil {
		t.Fatal(err)
	}
	another := replySessionCaller(t, current)
	another.userReply = &workflowUserReply{}
	if saved, err := pendingWorkflowUserReply(reopened, root, current.RunID); err != nil || saved == nil || *saved != *streams.userReply {
		t.Fatal("another conversation did not receive the exact unaccepted original reply", saved, err)
	}
	pending, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
		t.Fatal("an unpresented original response was asked again")
		return nil
	}, another)
	if pending["isError"] != false || forms != 0 || !strings.Contains(replyText(t, pending), "决定尚未接纳") {
		t.Fatal("drive did not return the unpresented original reply first", pending, forms)
	}
	shown := showTask(t, replyText(t, pending))
	if shown.text != text {
		t.Fatal("the pending note was not delivered verbatim", shown)
	}
	presented := replyRetryCaller(t, current)
	beforeContinuation := snapshotEngineRunTree(t, root, current.RunID)
	continued, forms := nativeReviewCall(t, root, "drive", map[string]any{"reply": map[string]any{"item": shown.item}}, true, func(map[string]any) map[string]any {
		t.Fatal("continuation opened a form before presenting the current question")
		return nil
	}, presented)
	if told := replyText(t, continued); continued["isError"] != false || forms != 0 || strings.Contains(told, "决定尚未接纳") || strings.Contains(told, text) {
		t.Fatal("a presented reply was returned again or changed the current question", continued, forms)
	}
	for path := range snapshotEngineRunTree(t, root, current.RunID) {
		if _, existed := beforeContinuation[path]; !existed && !strings.HasPrefix(path, filepath.Join("native", workflowPresentedRepliesPayload)) {
			t.Fatal("presenting a reply changed run state", path)
		}
	}
	again := replyRetryCaller(t, current)
	again.userReply = &workflowUserReply{}
	if found, err := resumeWorkflowUserReply(again, reopened, root, current.RunID); err != nil || found {
		t.Fatal("a presented reply was returned again", found, again.userReply, err)
	}
}

func TestNativeSavedMaterialDecisionUsesActualTextAndReplaysExactEvent(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := pendingReviewRequirementCandidate(t)
	if _, _, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "proceed", Reason: "Prepared operation description"})
	if err != nil {
		t.Fatal(err)
	}
	const text = "  这是用户真正填写的采用说明。\n请直接传回。  "
	content := string(mustJSON(t, map[string]string{"reason": text}))
	result, forms := reviewRequirementNativeCall(t, root, original, []string{"这版命令说明已补齐，采用后继续当前流程。"}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"reason": text}}
	})
	replies := recordedUserReplies(t, f)
	reply := replies[len(replies)-1]
	if result["isError"] != false || forms != 1 || !strings.Contains(replyText(t, result), text) || reply.Choice != "accept" || reply.Decision != "proceed" || reply.Reason != text || reply.Action != "accept" || reply.Content != content || reply.EventID != string(original.Event.ID) {
		t.Fatal("wrapper confirmation replaced the actual material choice or user text", result, reply, forms)
	}
	decision, err := recordedUserDecision(f, string(original.Event.Decide.Request))
	if err != nil || decision == nil || decision.EventID != string(original.Event.ID) || decision.UserInput.Text != text || decision.UserInput.Session != feedbackParent {
		t.Fatal("native text did not bind the accepted exact original event", decision, err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	caller := replyRetryCaller(t, run)
	acknowledgeShown(t, f, caller, replyText(t, result))
	before := snapshotEngineRunTree(t, root, request.Run.RunID)
	result, forms = reviewRequirementNativeCallAs(t, root, original, caller, false, func(map[string]any) map[string]any {
		t.Fatal("accepted exact event asked again")
		return nil
	})
	if result["isError"] != false || forms != 0 || strings.Contains(replyText(t, result), text) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
		t.Fatal("exact event replay repeated input or wrote state", result, forms)
	}
}

func TestWorkflowStateNumbersWorkersAndTheirMessages(t *testing.T) {
	task := workflow.TaskKey{Node: "validation", Step: "development.worker", Scope: "core"}
	run := app.Run{
		TaskMessages:    map[string]workflow.TaskMessage{"original-message": {ID: "original-message", ActionID: "original-worker", Text: "补充命令示例。", Reason: "原始详细原因", Status: "PENDING", Revision: 3}},
		WorkerMaterials: map[string]workflow.WorkerMaterial{"original-worker": {ActionID: "original-worker"}},
		PendingActions:  map[string]workflow.PendingAction{"original-worker": {Task: task}},
		DutyNames:       map[workflow.TaskKey]string{task: "开发：core"},
	}
	text := workflowStateText([]app.Run{run})
	for _, want := range []string{"\n1. 「开发：core」", "\n1. 给执行者 1：补充命令示例。（PENDING）"} {
		if strings.Count(text, want) != 1 {
			t.Errorf("state text lost %q: %s", want, text)
		}
	}
	if strings.Contains(text, "original-worker") || strings.Contains(text, "original-message") {
		t.Error("state text repeated internal identities", text)
	}
}

func TestWorkflowReplyTextKeepsTheUsersOwnWords(t *testing.T) {
	const original = "  用户本次的原补充文字。\n保留原换行。  "
	reply := &workflowUserReply{RunID: "original-run", RequestID: "original-request", EventID: "original-event", Accepted: true, Choice: "CONFIRM", Reason: original}
	if text := workflowConsumptionText(workflowConsumption{Boundary: workflowUserReplyBoundary, UserReply: reply}); strings.Count(text, original) != 1 {
		t.Fatal("user-readable reply lost the original user text", text)
	}
}

func TestAcceptedReplyDoesNotAnswerNextNativeControl(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	caller := reviewPresentedRequirementCaller(t, request, "补齐命令说明后继续。")
	caller.userReply = &workflowUserReply{}
	const previous = "先前已接纳决定的说明"
	caller.nativeForm = func(value any) error {
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", mustJSON(t, map[string]string{"reason": previous})
		return nil
	}
	publishFixtureConfirmation(t, &caller, request.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, request, false)
	})
	if _, _, err := submitSavedControl(caller, f, request, "", false); err != nil {
		t.Fatal(err)
	}
	retry := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, userReply: caller.userReply}
	if pending, err := resumeWorkflowUserReply(retry, f, root, request.Run.RunID); err != nil || !pending || retry.userReply.RunID != "" {
		t.Fatal("accepted reply became this call's native answer", pending, retry.userReply, err)
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	assertNativeReviewConfiguredRoute(t, current)
	node := slices.IndexFunc(current.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "product-review" }) + 1
	next, err := f.PrepareControl(app.ControlInput{Node: node, Reason: "Reopen the completed review."})
	if err != nil {
		t.Fatal(err)
	}
	if eligible, err := f.ConversationControlEligible(next); err != nil || eligible || next.Event.Request == nil || next.Event.Request.Control != workflow.ControlContinueNode {
		t.Fatal("fixture requires a new decision in its own native window", eligible, err)
	}
	before := snapshotEngineRunTree(t, root, request.Run.RunID)
	if _, _, err := submitWorkflowUserControl(retry, f, next, func(any) error {
		return nil
	}); err == nil || !strings.Contains(err.Error(), "缺少原生响应") || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
		t.Fatal("an old reply satisfied a new native confirmation", err)
	}
	result := workflowConsumption{}
	if err := collectWorkflowUserReplies(&result, retry, f, root, request.Run.RunID); err != nil || result.UserReply == nil || result.UserReply.Reason != previous || !result.UserReply.Accepted {
		t.Fatal("separating the current answer lost the undelivered accepted reply", result.UserReply, err)
	}
	_, freshFacade, freshRequest := reviewRequirementCandidate(t)
	freshCaller := reviewPresentedRequirementCaller(t, freshRequest, "采用本次修订。")
	freshCaller.userReply = result.UserReply
	const freshText = "  本次回答的新说明。\n必须保留原文。  "
	freshCaller.nativeForm = func(value any) error {
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", mustJSON(t, map[string]string{"reason": freshText})
		return nil
	}
	publishFixtureConfirmation(t, &freshCaller, freshRequest.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, freshRequest, false)
	})
	confirm, err := workflowUserControlConfirmation(freshCaller, freshRequest)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitWorkflowUserControl(freshCaller, freshFacade, freshRequest, confirm); err != nil || freshCaller.userReply.Reason != freshText || !freshCaller.userReply.Accepted {
		t.Fatal("fresh original form did not replace the old answer", freshCaller.userReply, err)
	}
	body, err := os.ReadFile(filepath.Join(freshRequest.Root, app.EngineNamespace, freshRequest.Run.RunID, "state.json"))
	var state struct{ Content workflow.State }
	if err != nil || json.Unmarshal(body, &state) != nil || len(state.Content.RequirementRevisions) == 0 || state.Content.RequirementRevisions[len(state.Content.RequirementRevisions)-1].Reason != freshText {
		t.Fatal("requirement decision used an old response as its reason", err)
	}
}

// The protocol peer supplies a native response to the original caller; it does
// not supply a business decision through a second submission path.
func nativeExtendedFormCaller(t *testing.T, streams *IO, raw string, call func() error) error {
	t.Helper()
	in, writer := io.Pipe()
	reader, out := io.Pipe()
	t.Cleanup(func() {
		in.Close()
		writer.Close()
		reader.Close()
		out.Close()
	})
	var stderr bytes.Buffer
	var callErr error
	done := make(chan int, 1)
	go func() {
		done <- harness.ServeToolsWithContext(context.Background(), in, out, &stderr, nil, func(_ context.Context, name string, args json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name != "original" || string(args) != `{"identity":"original-caller"}` {
				t.Error(name, string(args))
			}
			streams.nativeForm = confirm
			callErr = call()
			return nil, callErr
		}, nil, nil)
		out.Close()
	}()
	encoder := json.NewEncoder(writer)
	decoder := json.NewDecoder(reader)
	encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"capabilities": map[string]any{"extensions": map[string]any{"openai/elicitation": map[string]any{"form": map[string]any{}}}}}})
	var frame map[string]any
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "original", "arguments": map[string]any{"identity": "original-caller"}}})
	count := 0
	for {
		frame = nil
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == nil {
			break
		}
		count++
		if frame["method"] != "openai/elicitation/create" || frame["id"] != "formal-gates-confirmation-1" {
			t.Fatal(frame)
		}
		id, _ := json.Marshal(frame["id"])
		if _, err := fmt.Fprintf(writer, "{\"id\":%s,\"result\":{\"action\":\"accept\",\"content\":%s}}\n", id, raw); err != nil {
			t.Fatal(err)
		}
	}
	writer.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 || count != 1 {
		t.Fatal(code, stderr.String(), count)
	}
	return callErr
}

func TestNativeExtendedConfirmationRetainsOriginalEvidence(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := pendingReviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewCodeModeCaller(t, run)
	streams.replyRoot = root
	streams.userReply = &workflowUserReply{}
	raw := `{ "reason":"  explanation  " }`
	var input app.ControlInput
	err = nativeExtendedFormCaller(t, &streams, raw, func() error {
		var err error
		input, err = readWorkflowControlChoice(streams, run, run.PendingAsks[0])
		return err
	})
	if err != nil || input.Choice != "proceed" || input.Reason != "  explanation  " || streams.userReply.Content != raw || streams.userReply.Reason != "  explanation  " {
		t.Fatal(input, streams.userReply, err)
	}
	paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, run.RunID, workflowRepliesPayload))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	var original workflowUserReply
	if err := readJSONFileInto(paths[0], &original); err != nil || original.Content != raw || original.Reason != input.Reason {
		t.Fatal(original, err)
	}
}
func TestAcceptedNativeReplyContinuesToNextBoundary(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateInRepository(t)
	const text = "  自动继续并保留原话。\n下一边界只返回一次。  "
	result, forms := reviewRequirementNativeCall(t, root, request, []string{"当前文档漏了命令说明；本次补齐说明。"}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"reason": text}}
	})
	if result["isError"] != false || forms != 1 || strings.Count(replyText(t, result), text) != 1 {
		t.Fatal("accepted native reply did not reach the next real boundary once with its exact text", result, forms)
	}
	assertAcceptedMaterialBoundary(t, f, request, result)
}

func TestWorkflowReplyCollectionRetainsEveryOriginalOnceAcrossRecovery(t *testing.T) {
	isolateWorkflowConsumerHome(t)
	f, root, _ := startEngineRunForWriterTest(t)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var current workflowUserReply
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), userReply: &current, nativeForm: func(any) error {
		return nil
	}, owner: &app.OwnerBinding{Session: feedbackParent, Provider: host.Codex}}
	expected := []string{"  第一条原文。\n保留空白  ", "  第二条原文。\n也保留空白  "}
	for index, text := range expected {
		candidate := app.ControlCandidate{Root: root, Run: run, Event: workflow.Event{ID: workflow.EventID(fmt.Sprintf("original-%d", index))}}
		if err := captureWorkflowUserReply(streams, candidate, workflowUserReply{Choice: "accept", Reason: text, Content: string(mustJSON(t, map[string]string{"reason": text})), Action: "accept"}); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	result := workflowConsumption{Run: run, Boundary: workflowAsk}
	for range 2 {
		if err := collectWorkflowUserReplies(&result, streams, reopened, root, run.RunID); err != nil {
			t.Fatal(err)
		}
	}
	replies := append([]workflowUserReply{*result.UserReply}, result.UserReplies...)
	if len(replies) != 2 {
		t.Fatal("original replies were lost or duplicated", replies)
	}
	seen := map[string]int{}
	for _, reply := range replies {
		seen[reply.Reason]++
	}
	for _, text := range expected {
		if seen[text] != 1 {
			t.Fatal("exact original text was not delivered once", seen)
		}
	}
	acknowledgeShown(t, reopened, streams, workflowConsumptionText(result))
	pending, err := pendingWorkflowUserReplies(reopened, root, run.RunID)
	if err != nil || len(pending) != 0 {
		t.Fatal("acknowledged originals repeated", pending, err)
	}
}

func TestAcceptedNativeReplyRecoversAfterLostOutput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateBeforeTechnicalReview(t)
	streams := reviewPresentedRequirementCaller(t, request, "补齐命令说明后继续。")
	streams.userReply = &workflowUserReply{}
	const text = "  接纳后中断也保留原文。\n恢复自动继续。  "
	input := request.Input
	input.UserInput = &workflow.ControlUserInput{Session: feedbackParent, Choice: "accept", Text: text, Action: "accept"}
	expected, err := f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	acceptedForms := 0
	streams.nativeForm = func(value any) error {
		acceptedForms++
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", mustJSON(t, map[string]string{"reason": text})
		return nil
	}
	publishFixtureConfirmation(t, &streams, request.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, request, false)
	})
	if _, _, err := submitSavedControl(streams, f, request, "", false); err != nil || acceptedForms != 1 {
		t.Fatal("the original native form was not accepted once before losing output", acceptedForms, err)
	}
	accepted, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	original, recorded, err := f.RecordedControl(expected)
	if err != nil || !recorded || original.Revision != request.Run.Revision+1 {
		t.Fatal("lost-output fixture did not retain the exact acceptance", original, err)
	}
	recovered, err := pendingWorkflowUserReply(f, root, request.Run.RunID)
	if err != nil || recovered == nil || !recovered.Accepted {
		t.Fatal("accepted original response is not recoverable", recovered, err)
	}
	if _, recorded, err := f.RecordedControl(expected); err != nil || !recorded {
		t.Fatal("fixture did not retain the exact accepted candidate", recorded, err)
	}
	caller := reviewReplyRetryCaller(t, accepted, "")
	result, forms := reviewRequirementNativeCallAs(t, root, expected, caller, false, func(map[string]any) map[string]any {
		t.Fatal("accepted decision reopened a form")
		return nil
	})
	told, reply := replyText(t, result), recordedUserReplies(t, f)[0]
	if result["isError"] != false || forms != 0 || !reply.Accepted || reply.Reason != text ||
		reply.RunID != request.Run.RunID || reply.RequestID != string(request.Event.Request.Request) || reply.EventID != string(expected.Event.ID) ||
		!bytes.Equal(mustJSON(t, reply), mustJSON(t, recovered)) || strings.Count(told, text) != 1 {
		t.Fatal("accepted reply did not resume through the original consumer", told, reply, forms)
	}
	assertAcceptedMaterialBeforeTechnicalReview(t, f, accepted, request)
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	presented := reviewReplyRetryCaller(t, current, told)
	presented.userReply = &workflowUserReply{}
	acknowledgeShown(t, f, presented, told)
	if found, err := resumeWorkflowUserReply(presented, f, root, current.RunID); err != nil || found || presented.userReply.RunID != "" {
		t.Fatal("processing a confirmed display returned the original reply again", found, presented.userReply, err)
	}
	reopened, err := testDependencies().Open(root, current.RunID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := pendingWorkflowUserReply(reopened, root, current.RunID)
	if err != nil || pending != nil {
		t.Fatal("the confirmed display did not settle the retained reply", pending, err)
	}
	after, err := reopened.Show()
	if err != nil || current.Revision != after.Revision || !reflect.DeepEqual(current.Termination, after.Termination) {
		t.Fatal("a confirmed reply display changed the accepted state", err)
	}
}

func assertAcceptedMaterialBoundary(t *testing.T, f *app.Application, candidate app.ControlCandidate, result map[string]any) {
	t.Helper()
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	assertNativeReviewConfiguredRoute(t, current)
	if told := replyText(t, result); !strings.Contains(told, "流程已完成。") || current.Status != "COMPLETE" ||
		current.Next.Kind != workflow.KindComplete || current.Termination == nil || !current.Termination.ResourcesCleaned() {
		t.Fatalf("accepted material did not finish the configured review-only run: status=%s next=%s reply=%s", current.Status, current.Next.Kind, told)
	}
	assertAcceptedMaterialEvent(t, f, current.Termination, candidate)
}

func assertAcceptedMaterialBeforeTechnicalReview(t *testing.T, f *app.Application, run app.Run, candidate app.ControlCandidate) *workflow.State {
	t.Helper()
	if run.Status != "ACTIVE" || len(run.PendingAsks) != 0 || len(run.PendingActions) != 1 {
		t.Fatalf("accepted material did not reach its technical review: status=%s next=%s asks=%v actions=%v", run.Status, run.Next.Kind, run.PendingAsks, run.PendingActions)
	}
	for _, action := range run.PendingActions {
		if action.ReviewSeries != review.StartReadiness {
			t.Fatal("accepted material issued a different review", action)
		}
	}
	state := nativeConsumerState(t, f)
	assertAcceptedMaterialEvent(t, f, state, candidate)
	return state
}

func assertAcceptedMaterialEvent(t *testing.T, f *app.Application, state *workflow.State, candidate app.ControlCandidate) {
	t.Helper()
	replies := recordedUserReplies(t, f)
	if len(replies) == 0 {
		t.Fatal("accepted material lost its original native reply")
	}
	accepted := replies[len(replies)-1]
	count := 0
	revision := string(candidate.Event.Request.Request)
	for _, event := range state.Events {
		// The program's own event opened the revision.
		if event.Acceptance.RequestID == revision && event.Acceptance.EventID != revision {
			count++
			if event.Acceptance.EventID != accepted.EventID || event.Acceptance.Revision != candidate.Run.Revision+1 {
				t.Fatal("original acceptance receipt changed", event)
			}
		}
	}
	if count != 1 {
		t.Fatal("original decision was not accepted exactly once", count)
	}
}

// The decision that requests continuing from a node also approves its shown
// preview: a chat decision opens no window, and the user's window is shown once.
func TestContinueNodeRequestIsDecidedOnce(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, conversation := range []bool{true, false} {
		t.Run(map[bool]string{true: "conversation", false: "window"}[conversation], func(t *testing.T) {
			root := t.TempDir()
			f := startAdmittedEngineRun(t, root)
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			node := slices.IndexFunc(run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "product-review" }) + 1
			request, err := f.PrepareControl(app.ControlInput{Node: node, Reason: "the user asked to continue from product review"})
			if err != nil {
				t.Fatal(err)
			}
			forms := 0
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: io.Discard, Stderr: io.Discard, nativeForm: func(value any) error {
				forms++
				form := value.(*harness.Form)
				form.Action, form.Content = "accept", json.RawMessage(`{}`)
				return nil
			}}
			if conversation {
				if _, _, err := submitSavedControl(streams, f, request, "", true); err != nil {
					t.Fatal(err)
				}
			} else {
				// The request reaches the host's own window instead of a terminal.
				if _, err := workflowUserControlConfirmation(streams, request); err != nil {
					t.Fatal("a node request without a terminal had no window", err)
				}
				if _, _, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
					forms++
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			accepted, recorded, err := f.RecordedControl(request)
			if err != nil || !recorded || accepted.Revision != request.Run.Revision+1 {
				t.Fatal("the original node request did not commit at its exact revision", accepted, recorded, err)
			}
			body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, current.RunID, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			var state struct{ Content workflow.State }
			if err := json.Unmarshal(body, &state); err != nil {
				t.Fatal(err)
			}
			decision, exists := state.Content.Decisions[accepted.RequestID]
			if !exists || decision.Revision != accepted.Revision || decision.EventID != accepted.EventID || decision.Continuation == nil {
				t.Fatal("the node request and adoption did not commit atomically", accepted, decision)
			}
			if forms != map[bool]int{true: 0, false: 1}[conversation] || current.NodeContinuation == nil || slices.ContainsFunc(current.PendingAsks, func(ask app.PendingAskFace) bool { return ask.Control == workflow.ControlContinueNode }) {
				t.Fatal("continuing from a node was not decided exactly once", forms, current.PendingAsks)
			}
			beforeReplay := snapshotEngineRunTree(t, root, current.RunID)
			if _, _, err := submitSavedControl(streams, f, request, "", conversation); err != nil {
				t.Fatal("original node adoption did not replay", err)
			}
			replayed, err := f.Show()
			if err != nil || replayed.Revision != current.Revision || forms != map[bool]int{true: 0, false: 1}[conversation] || !reflect.DeepEqual(beforeReplay, snapshotEngineRunTree(t, root, current.RunID)) {
				t.Fatal("replaying a node adoption repeated its decision", forms, replayed.Revision, err)
			}
		})
	}
}

func TestContinueNodeNativeReplyResumesAfterInterruption(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, entry := range []string{"drive", "drive without forms", "confirm_control", "stale"} {
		t.Run(entry, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, _, verification := terminalReviewSourceFixture(t, true, true, startNativeReviewRun)
			_, run, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertNativeReviewConfiguredRoute(t, run)
			node := slices.IndexFunc(run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "product-review" }) + 1
			request, err := f.PrepareControl(app.ControlInput{Node: node, Reason: "Reopen the completed product review."})
			if err != nil {
				t.Fatal(err)
			}
			eligible, err := f.ConversationControlEligible(request)
			if err != nil || eligible || len(run.PendingAsks) != 0 {
				t.Fatal("fixture requires the original single user window", eligible, run.PendingAsks, err)
			}
			const note = "  用户选择重开已完成的产品审查。\n保留原文。  "
			content := mustJSON(t, map[string]string{"reason": note})
			initial := reviewCodeModeCaller(t, request.Run)
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			initial.Context = ctx
			initial.userReply = &workflowUserReply{}
			windows := 0
			initial.nativeForm = func(value any) error {
				windows++
				form := value.(*harness.Form)
				if !form.IsConfirmation() {
					t.Fatal("expected the original native confirmation", form)
				}
				form.Action, form.Content = "accept", content
				disconnect()
				return nil
			}
			publishFixtureConfirmation(t, &initial, request.Run, "confirm_control", func(preview IO) error {
				_, _, err := submitSavedControl(preview, f, request, "", false)
				return err
			})
			if _, _, err := submitSavedControl(initial, f, request, "", false); !errors.Is(err, context.Canceled) || windows != 1 {
				t.Fatal("fixture did not lose the connection after the original accept", windows, err)
			}
			if _, recorded, err := f.RecordedControl(request); err != nil || recorded {
				t.Fatal("the disconnected confirmation committed", recorded, err)
			}
			reopened, err := testDependencies().Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			reply, err := pendingWorkflowUserReply(reopened, root, run.RunID)
			if err != nil || reply == nil || reply.Accepted || reply.Content != string(content) {
				t.Fatal("the original response was not saved before commit", reply, err)
			}
			sameSession := replyRetryCaller(t, run)
			sameSession.userReply = &workflowUserReply{}
			sameSession.nativeForm = func(any) error {
				windows++
				return errors.New("the original native reply must not open another form")
			}
			sameSession.nativeConfirmation = func(_ context.Context, _ string, value any) error { return sameSession.nativeForm(value) }
			confirm := func(caller IO, candidate app.ControlCandidate) error {
				position, err := app.SaveOriginalControlCandidate(workflowPayloadDirectory(root, run.RunID, "control"), candidate)
				if err != nil {
					return err
				}
				_, err = callConfirmationTool("confirm_control", mustJSON(t, map[string]any{"root": root, "candidate": position}), caller, caller.nativeForm, root, "")
				return err
			}
			switch entry {
			case "drive", "drive without forms":
				if entry == "drive without forms" {
					sameSession.nativeTool = "drive"
					sameSession.nativeForm, sameSession.nativeConfirmation = nil, nil
				}
				pending, err := workflowConsumptionWithReplies(sameSession, reopened, app.AdvanceResult{Run: run})
				if err != nil || pending.UserReply == nil || pending.UserReply.Accepted || pending.UserReply.Content != string(content) ||
					pending.Boundary != workflowUserReplyBoundary || pending.Run.Revision != run.Revision {
					t.Fatal("observation changed the pending original answer", pending.UserReply, pending.Boundary, err)
				}
				changed, err := workflowSession(sameSession, reopened).Interact(sameSession.Context, reopened, run, nil)
				if err != nil || !changed {
					t.Fatal("reconnected drive did not consume the original accepted answer", changed, err)
				}
				var output bytes.Buffer
				sameSession.Stdout = &output
				if code, err := printWorkflowControlSnapshot(sameSession, reopened, app.AdvanceResult{}, true); err != nil || code != 0 {
					t.Fatal("reconnected control output failed", code, err, output.String())
				}
				var delivered workflowConsumption
				if err := json.Unmarshal(output.Bytes(), &delivered); err != nil || delivered.Run.Revision <= run.Revision || delivered.UserReply == nil ||
					!delivered.UserReply.Accepted || delivered.UserReply.Content != string(content) || len(delivered.UserReplies) != 0 ||
					delivered.Boundary == workflowUserReplyBoundary || !reflect.DeepEqual(workflowReplySource(*delivered.UserReply), workflowReplySource(*pending.UserReply)) {
					t.Fatal("drive did not return the one original accepted reply", delivered.UserReply, delivered.Boundary, err)
				}
			case "confirm_control":
				wrongSession := replySessionCaller(t, run)
				wrongSession.nativeForm = sameSession.nativeForm
				if err := confirm(wrongSession, request); err == nil || !strings.Contains(err.Error(), "原候选不匹配") {
					t.Fatal("another conversation reused the original response", err)
				}
				changed := request
				changedPreview := *request.Continuation
				changedPreview.Digest = definition.Digest([]byte("a different effect"))
				changed.Continuation = &changedPreview
				if err := confirm(sameSession, changed); err == nil || !strings.Contains(err.Error(), "原候选不匹配") {
					t.Fatal("a different preview reused the original response", err)
				}
				if err := confirm(sameSession, request); err != nil {
					t.Fatal("reconnected confirmation did not consume the original accepted answer", err)
				}
			case "stale":
				otherNode := slices.IndexFunc(run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "topology" }) + 1
				other, err := reopened.PrepareControl(app.ControlInput{Node: otherNode, Reason: "Return to the topology instead."})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := reopened.SubmitUserControl(host.Call{}, other, func(any) error { return nil }); err != nil {
					t.Fatal(err)
				}
				before := snapshotEngineRunTree(t, root, run.RunID)["state.json"]
				if err := confirm(sameSession, request); err == nil || !strings.Contains(err.Error(), string(workflow.CodeStaleFreshness)) {
					t.Fatal("the original native answer bypassed a changed run", err)
				}
				if windows != 1 || before == "" || before != snapshotEngineRunTree(t, root, run.RunID)["state.json"] {
					t.Fatal("stale response reopened the window or changed the workflow", windows)
				}
				rejected, err := pendingWorkflowUserReply(reopened, root, run.RunID)
				if err != nil || rejected == nil || rejected.Content != string(content) || !strings.Contains(rejected.SubmissionError, workflow.CodeStaleFreshness) || rejected.hasPendingControl() {
					t.Fatal("the refused answer still waits in front of the next question", rejected, err)
				}
				return
			}
			accepted, err := recordedUserDecision(reopened, string(request.Event.ID))
			if err != nil || accepted == nil || accepted.UserInput.Session != feedbackParent || accepted.UserInput.Text != note || accepted.UserInput.Action != "accept" || accepted.UserInput.ContentDigest != definition.Digest(content) || accepted.Revision != request.Run.Revision+1 || accepted.Continuation == nil || accepted.Continuation.PreviewDigest != request.Continuation.Digest || windows != 1 {
				t.Fatal("the accepted event changed the original effect or native response", accepted, windows, err)
			}
			current, err := reopened.Show()
			if err != nil {
				t.Fatal(err)
			}
			if err := confirm(sameSession, request); err != nil {
				t.Fatal("the exact original response did not replay", err)
			}
			replayed, err := reopened.Show()
			if err != nil || replayed.Revision != current.Revision || windows != 1 {
				t.Fatal("replay repeated the decision or opened another window", replayed.Revision, current.Revision, windows, err)
			}
		})
	}
}
