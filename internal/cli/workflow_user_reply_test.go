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
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestNativeControlReturnsUnacceptedReplyWithoutReopeningForm(t *testing.T) {
	run := facade.Run{RunID: "original-run", Revision: 3}
	ask := facade.PendingAskFace{RequestID: "original-recovery", Control: protocol.ControlRecovery, Options: []protocol.AskOption{{ID: "resume", Label: "resume"}}}
	var reply workflowUserReply
	calls := 0
	streams := IO{userReply: &reply, nativeForm: func(value any) error {
		calls++
		form := value.(*harness.Form)
		form.Content = json.RawMessage(`{"choice":"unavailable","reason":"保留这段原话"}`)
		return nil
	}}
	if _, err := readWorkflowControlChoice(streams, run, ask); err == nil || calls != 1 || reply.Accepted || reply.Choice != "unavailable" || reply.Reason != "保留这段原话" || reply.RequestID != ask.RequestID {
		t.Fatal("invalid original response was lost, accepted, or requested twice", calls, reply, err)
	}
}

func TestNativeReplyEvidenceRetainsOriginalProviderIdentity(t *testing.T) {
	metadata := mustJSON(t, map[string]any{"itemId": "original-item", "callId": "original-call", "x-codex-turn-metadata": map[string]string{"thread_id": feedbackParent, "turn_id": "original-turn"}})
	original := workflowNativeReplyEvidence{Session: feedbackParent, Metadata: metadata}
	if !workflowCodexReplyEvidence(&original) {
		t.Fatal("provider-less evidence lost its complete original Codex metadata")
	}
	original.Provider = host.Claude
	if workflowCodexReplyEvidence(&original) {
		t.Fatal("a different recorded provider was inferred from a matching session")
	}
	original.Provider = ""
	original.Session = "another-session"
	if workflowCodexReplyEvidence(&original) || workflowCodexReplyEvidence(nil) {
		t.Fatal("incomplete or mismatched original identity was guessed")
	}
}

func TestNativeReplyAttributionKeepsCancelledAndDifferentCallsSeparate(t *testing.T) {
	legacy := protocol.RecordedDecision{RequestID: "original-request", UserInput: &protocol.ControlUserInput{Session: "original-session", Choice: "CONFIRM", Text: "original text"}}
	original := workflowNativeReplyEvidence{Session: "original-session", RequestID: "original-request", CallID: "first-call", Action: "accept", Choice: "CONFIRM", Text: "original text", Content: `{"choice":"CONFIRM","reason":"original text"}`}
	cancelled := original
	cancelled.CallID, cancelled.Action = "second-call", "cancel"
	if !workflowEvidenceMatchesDecision(original, legacy) || workflowEvidenceMatchesDecision(cancelled, legacy) {
		t.Fatal("legacy input attributed a cancelled response to its accepted decision")
	}
	input := *legacy.UserInput
	input.CallID, input.Action, input.ContentDigest = original.CallID, original.Action, workflowReplyContentDigest(original.Content)
	legacy.UserInput = &input
	other := original
	other.CallID = "other-call"
	changed := original
	changed.Content = `{"choice":"CONFIRM","reason":"original text","parallel":"other"}`
	if !workflowEvidenceMatchesDecision(original, legacy) || workflowEvidenceMatchesDecision(other, legacy) || workflowEvidenceMatchesDecision(changed, legacy) || workflowEvidenceMatchesDecision(cancelled, legacy) {
		t.Fatal("accepted input matched a different native call, action, or complete form")
	}
}

func TestNativeReplyObservationReadsMachineChildResults(t *testing.T) {
	reply := workflowUserReply{RunID: "original-child", RequestID: "original-request", CallID: "original-call", Action: "cancel", Reason: "Original child response"}
	view := map[string]any{"children": map[string]any{"original-child": map[string]any{"userReply": reply}}}
	var observed []workflowUserReply
	observeWorkflowOutputReplies(mustJSON(t, map[string]any{"isError": true, "structuredContent": view}), func(actual workflowUserReply) { observed = append(observed, actual) })
	if !reflect.DeepEqual(observed, []workflowUserReply{reply}) || !workflowResultUserReply(view) {
		t.Fatal("machine child reply was lost from original tool output", observed)
	}
}

func TestNativeControlReplyRetainsCompleteFormContent(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(request, func(any) error { return nil })
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != protocol.ControlRequestRequirementChange {
		t.Fatal("the original requirement question is not pending", err)
	}
	ask := run.PendingAsks[0]
	streams := reviewCodeModeCaller(t, run)
	streams.replyRoot = root
	streams.userReply = &workflowUserReply{}
	const content = `{ "choice": "proceed", "reason": "  retain this explanation  " }`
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
	reply := map[string]any{}
	if err := json.Unmarshal(mustJSON(t, streams.userReply), &reply); err != nil {
		t.Fatal(err)
	}
	assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, run.RunID), reply)
	reopened, err := facade.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	retry := replyRetryCaller(t, run, nil, "completed without reply")
	retry.userReply = &workflowUserReply{}
	recovered, err := recoverWorkflowUserReply(retry, reopened, root, ask.RequestID)
	if err != nil || !recovered || *retry.userReply != *streams.userReply || retry.userReply.Content != content || retry.userReply.Accepted {
		t.Fatal("recovery changed, accepted, or discarded the original requirement response", recovered, retry.userReply, err)
	}
}

func TestNativeMaterialEvidenceReplyRetainsOriginalFile(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(request, func(any) error { return nil })
	if err != nil || run.PendingRequirementAsk == nil {
		t.Fatal("the original material request was not accepted", err)
	}
	paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, run.RunID, "control"))
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, path := range paths {
		var candidate facade.ControlCandidate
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
	var missing *facade.RequirementEvidenceUnavailable
	if !errors.As(err, &missing) {
		t.Fatal("fixture still has the original material evidence", err)
	}
	var ask facade.PendingAskFace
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
	source := workflowControlFeedbackSource(facade.ControlCandidate{Root: root, Run: missing.Run, Intake: &missing.Confirmed}, true)
	caller.presentation = []workflowPresentation{{Source: source}}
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
	before := snapshotEngineRunTree(t, root, run.RunID)
	_, decided, err := readWorkflowRequirementEvidence(caller, f, root, run, ask)
	if err == nil || decided || forms != 1 || caller.userReply.Accepted || caller.userReply.Choice != "restore" || caller.userReply.Content != content {
		t.Fatal("a missing file response was lost or applied as a decision", caller.userReply, decided, forms, err)
	}
	reply := map[string]any{}
	if err := json.Unmarshal(mustJSON(t, caller.userReply), &reply); err != nil {
		t.Fatal(err)
	}
	assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, run.RunID), reply)
	retry := replyRetryCaller(t, run, nil, "completed without reply")
	retry.userReply = &workflowUserReply{}
	recovered, err := recoverWorkflowUserReply(retry, f, root, ask.RequestID)
	if err != nil || !recovered || *retry.userReply != *caller.userReply || retry.userReply.Content != content || retry.userReply.Accepted {
		t.Fatal("material restoration reply was not recovered without executing it", recovered, retry.userReply, err)
	}
}

type requirementAskCancellation struct {
	context.Context
	f      *facade.Facade
	cancel context.CancelFunc
}

func (waiting requirementAskCancellation) Err() error {
	if run, err := waiting.f.Show(); err == nil && run.PendingRequirementAsk != nil {
		waiting.cancel()
	}
	return waiting.Context.Err()
}

func nativeReplyResult(t *testing.T, result map[string]any) map[string]any {
	t.Helper()
	if view, ok := result["structuredContent"].(map[string]any); ok {
		return view
	}
	content := result["content"].([]any)
	var view map[string]any
	if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &view); err != nil {
		t.Fatal("reply lost its original program result", result, err)
	}
	return view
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
				return map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM", "reason": text}}
			})
			view := nativeReplyResult(t, result)
			reply, ok := view["userReply"].(map[string]any)
			if result["isError"] != false || forms != 1 || view["boundary"] != "USER_REPLY" || !ok || reply["reason"] != text || reply["choice"] != "CONFIRM" || reply["accepted"] != true || reply["requestId"] != string(request.Event.ID) || reply["eventId"] == "" {
				t.Fatal("native choice or exact current text did not return after acceptance", result, forms)
			}
			run, err := f.Show()
			if err != nil || run.Revision != request.Run.Revision+2 || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != request.Intake.Revision || !run.Review.Actions[0].Candidates[0].Findings[0].Revised {
				t.Fatal("one form did not accept the original request and exact material decision", run, err)
			}
			var state struct{ Content protocol.State }
			data, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, run.RunID, "state.json"))
			if err != nil || json.Unmarshal(data, &state) != nil {
				t.Fatal("original decision state unavailable", err)
			}
			decision := state.Content.RequirementRevisions[len(state.Content.RequirementRevisions)-1]
			wantReason := text
			if strings.TrimSpace(wantReason) == "" {
				wantReason = facade.AcceptedReviewWithoutComment
			}
			if decision.Reason != wantReason || state.Content.Events[reply["eventId"].(string)].Acceptance.RequestID != string(request.Event.ID) {
				t.Fatal("reply does not identify its original accepted decision", decision, reply)
			}
			before := snapshotEngineRunTree(t, root, run.RunID)
			caller := replyRetryCaller(t, run, result, "exec")
			result, forms = reviewRequirementNativeCallAs(t, root, request, caller, false, func(map[string]any) map[string]any { t.Fatal("request replay reopened a form"); return nil })
			if result["isError"] != false || forms != 0 || nativeReplyResult(t, result)["userReply"] != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("replay repeated an old user comment or changed the accepted events", result, forms)
			}
		})
	}
}

func TestNativeMaterialReturnsUnacceptedReplyAndRetainsOriginalState(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, change := range []string{"cancel choice", "material", "configuration", "parallel request"} {
		t.Run(change, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			if _, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, request.Run.RunID)
			const text = "  这条补充必须随失败返回。\n请继续保留原流程。  "
			choice := "CONFIRM"
			result, forms := reviewRequirementNativeCall(t, root, request, []string{"本次补齐命令说明，继续当前流程。"}, true, func(map[string]any) map[string]any {
				switch change {
				case "cancel choice":
					choice = "CANCEL"
				case "material":
					path := filepath.Join(root, "requirements.md")
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					mustWriteCLI(t, path, string(data)+"\nChanged material.\n")
				case "configuration":
					home, err := os.UserHomeDir()
					if err != nil {
						t.Fatal(err)
					}
					if _, err := settings.EditConfiguration(root, home, "project", request.Run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
						configuration.SetQAMode("blackbox", !configuration.QAModeEnabled("blackbox"))
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				case "parallel request":
					other, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := f.SubmitUserControl(other, func(any) error { return nil }); err != nil {
						t.Fatal(err)
					}
					before = snapshotEngineRunTree(t, root, request.Run.RunID)
				}
				return map[string]any{"action": "accept", "content": map[string]any{"choice": choice, "reason": text}}
			})
			view := nativeReplyResult(t, result)
			reply := view["userReply"].(map[string]any)
			if result["isError"] != true || forms != 1 || view["boundary"] != "BLOCKED" || view["error"] == "" || reply["reason"] != text || reply["choice"] != choice || reply["accepted"] != false || reply["eventId"] != nil {
				t.Fatal("unaccepted input disappeared or was reported as approval", result, forms)
			}
			assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, request.Run.RunID), reply)
		})
	}
}

func TestWorkflowFeedbackAllowsOwnExplanationWithOriginalSource(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, f, _, verification := terminalReviewSourceFixture(t, false, false, startReviewCodeModeRun)
	_, run, err := f.SubmitControl(verification)
	if err != nil {
		t.Fatal(err)
	}
	sources := workflowReviewFeedbackSources(run)
	streams := reviewSourceConversationCaller(t, run, sources, "文档漏了命令示例。\n本次补齐示例和取消操作说明。")
	streams.presentation = []workflowPresentation{{Source: sources[0], Problem: "文档漏了命令示例。", Fix: "本次补齐示例和取消操作说明。"}}
	if err := requireWorkflowReviewFeedback(streams, run); err != nil {
		t.Fatal("own explanation was required to copy the generated report", err)
	}
	streams = reviewSourceConversationCaller(t, run, []map[string]string{{"runId": run.RunID, "finding": "another"}}, "文档漏了命令示例；本次补齐示例。")
	if err := requireWorkflowReviewFeedback(streams, run); err == nil {
		t.Fatal("another original source was accepted")
	}
	streams = reviewConversationCaller(t, run, " \n ")
	if err := requireWorkflowReviewFeedback(streams, run); err == nil || !strings.Contains(err.Error(), "REVIEW_FEEDBACK_REQUIRED") {
		t.Fatal("empty completed message was accepted", err)
	}
}

func TestNativeMaterialInterruptionRetainsAcceptedRequestAndOriginalReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streams := reviewPresentedRequirementCaller(t, request, "本次补齐命令说明并继续当前流程。")
	streams.Context = requirementAskCancellation{Context: ctx, f: f, cancel: cancel}
	streams.userReply = &workflowUserReply{}
	const text = "  这条补充在请求接纳后中断时也要保留。  "
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		value.(*harness.Form).Content = mustJSON(t, map[string]string{"choice": "CONFIRM", "reason": text})
		return nil
	}
	confirm, err := workflowUserControlConfirmation(streams, f, request)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = submitWorkflowUserControl(streams, f, request, confirm)
	current, showErr := f.Show()
	if err == nil || showErr != nil || forms != 1 || current.Revision != request.Run.Revision+1 || current.PendingRequirementAsk == nil || current.Review.RequirementRevision != request.Run.Review.RequirementRevision || streams.userReply.Accepted || streams.userReply.Reason != text || streams.userReply.EventID != "" {
		t.Fatal("interrupted two-event acceptance lost the original request or invented approval", current, streams.userReply, forms, err, showErr)
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	reopened, err := facade.Open(root, current.RunID)
	if err != nil {
		t.Fatal(err)
	}
	replayStreams := reviewRequirementConversationCaller(t, request)
	replayStreams.userReply = &workflowUserReply{}
	if _, _, err := submitWorkflowUserControl(replayStreams, reopened, request, func(any) error { t.Fatal("accepted Request was asked again"); return nil }); err != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) || replayStreams.userReply.RunID != "" {
		t.Fatal("Request existence was treated as a user Decide authorization", err)
	}
	otherWhileRunning := replySessionCaller(t, current)
	otherWhileRunning.userReply = &workflowUserReply{}
	if found, err := recoverWorkflowUserReply(otherWhileRunning, reopened, root, string(request.Event.ID)); !found || err != nil || otherWhileRunning.userReply.Delivery != "unknown" || otherWhileRunning.userReply.Accepted {
		t.Fatal("an active original call was not returned as an unaccepted reply with unknown delivery", found, otherWhileRunning.userReply, err)
	}
	activeReply := *otherWhileRunning.userReply
	activeReply.Delivery = ""
	if activeReply != *streams.userReply {
		t.Fatal("the current conversation did not receive the exact original reply", activeReply, streams.userReply)
	}
	unknown, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
		t.Fatal("an unresolved original response was asked again")
		return nil
	}, otherWhileRunning)
	var returned workflowUserReply
	if unknown["isError"] != false || forms != 0 || json.Unmarshal(mustJSON(t, nativeReplyResult(t, unknown)["userReply"]), &returned) != nil || returned != *otherWhileRunning.userReply {
		t.Fatal("the current conversation did not receive the actual response and unknown delivery status", unknown, forms)
	}
	otherWhileRunning = continueReplySession(t, current, otherWhileRunning, unknown)
	beforeContinuation := snapshotEngineRunTree(t, root, current.RunID)
	continued, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
		t.Fatal("continuation opened a form before presenting the current question")
		return nil
	}, otherWhileRunning)
	if continued["isError"] != false || forms != 0 || nativeReplyResult(t, continued)["boundary"] == "USER_REPLY" || nativeReplyResult(t, continued)["userReply"] != nil || !reflect.DeepEqual(beforeContinuation, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("delivered unknown reply blocked or changed the current question", continued, forms)
	}
	retry := replyRetryCaller(t, current, nil, "completed without reply")
	retry.userReply = &workflowUserReply{}
	found, err := recoverWorkflowUserReply(retry, reopened, root, string(request.Event.ID))
	if err != nil || !found || *retry.userReply != *streams.userReply || retry.userReply.Accepted || retry.userReply.CallID == "" {
		t.Fatal("interrupted response was not recovered as its original unaccepted input", found, retry.userReply, err)
	}
	another := replySessionCaller(t, current)
	another.userReply = &workflowUserReply{}
	if found, err := recoverWorkflowUserReply(another, reopened, root, string(request.Event.ID)); err != nil || !found || *another.userReply != *streams.userReply || another.userReply.Accepted {
		t.Fatal("another conversation could not recover the completed original unaccepted reply", found, another.userReply, err)
	}
	retry.replyRecoveryOnly = true
	retry.nativeForm = func(any) error { t.Fatal("reply recovery opened another form"); return nil }
	result, err := consumeWorkflow(retry, reopened, root, current.RunID)
	after := snapshotEngineRunTree(t, root, current.RunID)
	if _, existed := before["executor.lock"]; !existed && after["executor.lock"] == "" {
		delete(after, "executor.lock")
	}
	if err != nil || result.Boundary != "USER_REPLY" || result.UserReply == nil || *result.UserReply != *streams.userReply || !reflect.DeepEqual(before, after) {
		t.Fatal("communication recovery submitted or changed the original request", result.Boundary, result.UserReply, err)
	}
	wrong := retry
	wrong.userReply = &workflowUserReply{}
	if found, err := recoverWorkflowUserReply(wrong, reopened, root, "different-request"); err != nil || found || wrong.userReply.Choice != "" {
		t.Fatal("reply crossed into another request", found, wrong.userReply, err)
	}
	output := map[string]any{"isError": true, "structuredContent": map[string]any{"boundary": "BLOCKED", "userReply": streams.userReply}}
	delivered := replyRetryCaller(t, current, output, "exec")
	delivered.userReply = &workflowUserReply{}
	if found, err := recoverWorkflowUserReply(delivered, reopened, root, string(request.Event.ID)); err != nil || found || delivered.userReply.Choice != "" {
		t.Fatal("already delivered unaccepted reply was repeated", found, delivered.userReply, err)
	}
}

func TestNativeSavedMaterialDecisionUsesActualTextAndReplaysExactEvent(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	if _, _, err := f.SubmitUserControl(request, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	original, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "Prepared operation description"})
	if err != nil {
		t.Fatal(err)
	}
	const text = "  这是用户真正填写的采用说明。\n请直接传回。  "
	content := string(mustJSON(t, map[string]string{"choice": "CONFIRM", "reason": text}))
	input := original.Input
	input.Reason = text
	input.UserInput = &protocol.ControlUserInput{Session: feedbackParent, Choice: "CONFIRM", Text: text, CallID: "nested-mcp-call", Action: "accept", ContentDigest: workflowReplyContentDigest(content)}
	expected, err := f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	result, forms := reviewRequirementNativeCall(t, root, original, []string{"这版命令说明已补齐，采用后继续当前流程。"}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": text}}
	})
	reply := nativeReplyResult(t, result)["userReply"].(map[string]any)
	if result["isError"] != false || forms != 1 || reply["choice"] != "CONFIRM" || reply["decision"] != "proceed" || reply["reason"] != text || reply["callId"] != "nested-mcp-call" || reply["action"] != "accept" || reply["content"] != content || reply["eventId"] != string(expected.Event.ID) {
		t.Fatal("wrapper confirmation replaced the actual material choice or user text", result, forms)
	}
	if _, recorded, err := f.RecordedControl(expected); err != nil || !recorded {
		t.Fatal("native text did not bind the accepted exact original event", err)
	}
	if _, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), expected); err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, request.Run.RunID)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	caller := replyRetryCaller(t, run, result, "exec")
	result, forms = reviewRequirementNativeCallAs(t, root, expected, caller, false, func(map[string]any) map[string]any { t.Fatal("accepted exact event asked again"); return nil })
	if result["isError"] != false || forms != 0 || nativeReplyResult(t, result)["userReply"] != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
		t.Fatal("exact event replay repeated input or wrote state", result, forms)
	}
}

func TestWorkflowMessageProjectionKeepsHistoryCompactAndRawRecordComplete(t *testing.T) {
	text := "原补充第一行。\n" + strings.Repeat("完整批准材料中的长段落。", 500)
	run := facade.Run{TaskMessages: map[string]protocol.TaskMessage{"original-message": {ID: "original-message", ActionID: "original-worker", Text: text, Reason: "原始详细原因", Status: "PENDING", Revision: 3}}, WorkerMaterials: map[string]facade.WorkerMaterial{"original-worker": {ActionID: "original-worker"}}}
	view := workflowRunView(run)
	messages := view["messages"].([]map[string]any)
	if len(messages) != 1 || !reflect.DeepEqual(messages[0], map[string]any{"message": 1, "worker": 1, "status": "PENDING"}) {
		t.Fatal("default history repeated message payloads", messages)
	}
	encoded, err := json.Marshal(view)
	if err != nil || strings.Contains(string(encoded), text) || strings.Contains(string(encoded), "原始详细原因") {
		t.Fatal("default projection repeated original full materials", err)
	}
	encoded, err = json.Marshal(run)
	var raw facade.Run
	if err != nil || json.Unmarshal(encoded, &raw) != nil || raw.TaskMessages["original-message"].Text != text || raw.TaskMessages["original-message"].Reason != "原始详细原因" {
		t.Fatal("compact business output changed the original machine record", err)
	}
}

func TestWorkflowReplyTextStaysInStructuredContent(t *testing.T) {
	const original = "  用户本次的原补充文字。\n保留原换行。  "
	reply := &workflowUserReply{RunID: "original-run", RequestID: "original-request", EventID: "original-event", Accepted: true, Choice: "CONFIRM", Reason: original}
	view := map[string]any{"boundary": "USER_REPLY", "userReply": reply}
	if strings.Contains(workflowConsumptionText(view), original) {
		t.Fatal("user-readable reply repeated the original user text")
	}
	encoded, err := json.Marshal(workflowToolPresentation(view))
	var stored struct {
		UserReply workflowUserReply `json:"userReply"`
	}
	if err != nil || json.Unmarshal(encoded, &stored) != nil || stored.UserReply.Reason != original || !stored.UserReply.Accepted {
		t.Fatal("compact readable output lost the actual structured reply", err)
	}
}

// The protocol peer supplies a native response to the original caller; it does
// not supply a business decision through a second submission path.
func nativeChoiceTextCaller(t *testing.T, streams *IO, raw *string, selectIndex int, call func() error) error {
	t.Helper()
	in, writer := io.Pipe()
	reader, out := io.Pipe()
	t.Cleanup(func() { in.Close(); writer.Close(); reader.Close(); out.Close() })
	var stderr bytes.Buffer
	var callErr error
	done := make(chan int, 1)
	go func() {
		done <- harness.ServeTools(in, out, &stderr, nil, func(name string, args json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name != "original" || string(args) != `{"identity":"original-caller"}` {
				t.Error(name, string(args))
			}
			streams.nativeForm = confirm
			callErr = call()
			return nil, callErr
		}, nil)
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
		if selectIndex >= 0 {
			token := nativeChoiceSuggestion(t, frame["params"].(map[string]any), selectIndex)
			encoded, _ := json.Marshal(token)
			*raw = strings.ReplaceAll(*raw, `"@selected"`, string(encoded))
		}
		id, _ := json.Marshal(frame["id"])
		if _, err := fmt.Fprintf(writer, "{\"id\":%s,\"result\":{\"action\":\"accept\",\"content\":%s}}\n", id, *raw); err != nil {
			t.Fatal(err)
		}
	}
	writer.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 || count != 1 {
		t.Fatal(code, stderr.String(), count)
	}
	return callErr
}

func TestNativeChoiceTextControlRetainsOriginalEvidence(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(request, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewCodeModeCaller(t, run)
	streams.replyRoot = root
	streams.userReply = &workflowUserReply{}
	raw := `{ "choice":["@selected","  explanation  "] }`
	var input facade.ControlInput
	err = nativeChoiceTextCaller(t, &streams, &raw, 0, func() error {
		var err error
		input, err = readWorkflowControlChoice(streams, run, run.PendingAsks[0])
		return err
	})
	if err != nil || input.Choice != "proceed" || input.Reason != "  explanation  " || streams.userReply.Content != raw || streams.userReply.Reason != "  explanation  " {
		t.Fatal(input, streams.userReply, err)
	}
	paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, run.RunID, "native-replies"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	var original workflowNativeReplyEvidence
	if err := readJSONFileInto(paths[0], &original); err != nil || original.Content != raw || original.Text != input.Reason {
		t.Fatal(original, err)
	}
}

func TestNativeChoiceTextMaterialKeepsFreeInputUnaccepted(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, candidate := reviewRequirementCandidate(t)
	streams := reviewPresentedRequirementCaller(t, candidate, reviewRequirementText(t, candidate))
	streams.replyRoot = root
	streams.userReply = &workflowUserReply{}
	raw := `{"choice":["  revise this document first\nkeep this line  "]}`
	before := snapshotEngineRunTree(t, root, candidate.Run.RunID)
	err := nativeChoiceTextCaller(t, &streams, &raw, -1, func() error {
		confirm, err := workflowUserControlConfirmation(streams, f, candidate)
		if err != nil {
			return err
		}
		return confirm(candidate)
	})
	var replyRequired *harness.FormReplyRequired
	if !errors.As(err, &replyRequired) || streams.userReply.Accepted || streams.userReply.Choice != "" || streams.userReply.Reason != "  revise this document first\nkeep this line  " || streams.userReply.Content != raw {
		t.Fatal("free reply became approval or lost text", streams.userReply, err)
	}
	reply := map[string]any{}
	if err := json.Unmarshal(mustJSON(t, streams.userReply), &reply); err != nil {
		t.Fatal(err)
	}
	assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, candidate.Run.RunID), reply)
}
