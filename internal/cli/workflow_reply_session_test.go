package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func replySessionCaller(t *testing.T, run facade.Run) IO {
	t.Helper()
	const session = "01900000-0000-7000-8000-000000000099"
	const turn, item = "another-controller-turn", "another-controller-item"
	records := []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high"}},
		{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "id": item, "call_id": "another-controller-call", "name": "exec", "input": "continue the original pending control", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}}},
	}
	var body strings.Builder
	for _, record := range records {
		body.Write(mustJSON(t, record))
		body.WriteByte('\n')
	}
	mustWriteCLI(t, filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-controller-"+session+".jsonl"), body.String())
	return IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, owner: &facade.OwnerBinding{Session: session, Provider: host.Codex}, nativeSource: &workflowNativeSource{Session: session, Transport: "codex-code-mode"}, nativeTurn: turn, nativeMetadata: mustJSON(t, map[string]any{"itemId": item, "callId": "nested-another-controller-call", "x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": turn}})}
}

func continueReplySession(t *testing.T, run facade.Run, caller IO, response map[string]any) IO {
	t.Helper()
	session, err := host.ConversationSession(caller.nativeMetadata)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := host.ConversationTurn(caller.nativeMetadata)
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct{ ItemID string }
	if err := json.Unmarshal(caller.nativeMetadata, &metadata); err != nil {
		t.Fatal(err)
	}
	thread, err := host.FindCodexThread(run.Settings.Values.Native["codexConfigRoot"], session)
	if err != nil {
		t.Fatal(err)
	}
	callID := ""
	for _, original := range thread.Turns {
		if original.ID == turn {
			for _, call := range original.Tools {
				if call.ItemID == metadata.ItemID {
					callID = call.CallID
				}
			}
		}
	}
	if callID == "" {
		t.Fatal("current conversation is missing its original native call")
	}
	body, err := os.ReadFile(thread.Path)
	if err != nil {
		t.Fatal(err)
	}
	record := func(kind string, payload any) {
		body = append(body, mustJSON(t, map[string]any{"type": kind, "payload": payload})...)
		body = append(body, '\n')
	}
	output := []any{map[string]any{"type": "input_text", "text": string(mustJSON(t, response))}}
	record("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": callID, "output": output, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn}})
	record("event_msg", map[string]any{"type": "task_complete", "turn_id": turn})
	newTurn := fmt.Sprintf("continued-controller-turn-%d", len(body))
	item, call := "item-"+newTurn, "call-"+newTurn
	record("event_msg", map[string]any{"type": "task_started", "turn_id": newTurn})
	record("turn_context", map[string]any{"turn_id": newTurn, "model": "controller-model", "effort": "high"})
	record("response_item", map[string]any{"type": "custom_tool_call", "id": item, "call_id": call, "name": "exec", "input": "continue the original workflow", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": newTurn}})
	mustWriteCLI(t, thread.Path, string(body))
	caller.nativeTurn = newTurn
	caller.nativeMetadata = mustJSON(t, map[string]any{"itemId": item, "callId": "nested-" + call, "x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": newTurn}})
	return caller
}

func TestNativeDeliveredReplyAllowsAnotherSessionPendingControl(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, delivery := range []string{"exec", "wait", "completed without reply", "no output", "unlinked wait", "unreadable", "wrong event", "wrong text"} {
		t.Run(delivery, func(t *testing.T) {
			nativeReviewHome(t)
			findings := []review.Finding{
				{Severity: "P3", Message: "Document the first command", NormalPath: "command invocation", ActualError: "first missing example", DeferralImpact: "first example remains absent", Locations: []string{"requirements.md"}},
				{Severity: "P3", Message: "Document the second command", NormalPath: "command invocation", ActualError: "second missing example", DeferralImpact: "second example remains absent", Locations: []string{"requirements.md"}},
			}
			root, f, _, verification := terminalReviewSource(t, false, true, startNativeReviewRun, findings)
			if _, _, err := f.SubmitControl(verification); err != nil {
				t.Fatal(err)
			}
			result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
				return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": "  Keep this original input in its original session.  "}}
			})
			if result["isError"] != false || forms != 1 {
				t.Fatal("first actual native choice was not accepted", result, forms)
			}
			var originalReply map[string]any
			if err := json.Unmarshal(mustJSON(t, nativeReplyResult(t, result)["userReply"]), &originalReply); err != nil {
				t.Fatal(err)
			}
			current, err := f.Show()
			if err != nil || len(current.PendingAsks) != 1 {
				t.Fatal("fixture did not retain its next original pending control", current, err)
			}
			outputDelivery := delivery
			if delivery == "wrong event" || delivery == "wrong text" {
				reply := nativeReplyResult(t, result)["userReply"].(map[string]any)
				if delivery == "wrong event" {
					reply["eventId"] = "another-event"
				} else {
					reply["reason"] = "A different original comment"
				}
				outputDelivery = "exec"
			}
			_ = replyRetryCaller(t, current, result, outputDelivery)
			if delivery == "unreadable" {
				original, err := host.FindCodexThread(current.Settings.Values.Native["codexConfigRoot"], feedbackParent)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(original.Path); err != nil {
					t.Fatal(err)
				}
			}
			caller := replySessionCaller(t, current)
			before := snapshotEngineRunTree(t, root, current.RunID)
			result, forms = nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
				t.Fatal("new session opened a form without its own presentation")
				return nil
			}, caller)
			if forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
				t.Fatal("old reply observation changed control facts or dispatched work", result, forms)
			}
			if delivery == "exec" || delivery == "wait" {
				view := nativeReplyResult(t, result)
				if result["isError"] != false || view["boundary"] != "REVIEW_FEEDBACK" || view["userReply"] != nil {
					t.Fatal("already delivered original reply blocked a new legal pending control", result)
				}
			} else if delivery == "unreadable" || delivery == "no output" || delivery == "unlinked wait" {
				view := nativeReplyResult(t, result)
				originalReply["delivery"] = "unknown"
				if result["isError"] != false || view["boundary"] != "USER_REPLY" || !reflect.DeepEqual(view["userReply"], originalReply) || !strings.Contains(fmt.Sprint(result["content"]), "原会话是否已收到这条回复尚不明确") {
					t.Fatal("unobservable original delivery was not returned as unknown", result)
				}
				caller = continueReplySession(t, current, caller, result)
				result, forms = nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
					t.Fatal("recovered reply opened a form without current presentation")
					return nil
				}, caller)
				view = nativeReplyResult(t, result)
				if result["isError"] != false || forms != 0 || view["boundary"] != "REVIEW_FEEDBACK" || view["userReply"] != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
					t.Fatal("reply delivered to the current conversation blocked its next pending control", result, forms)
				}
			} else {
				view := nativeReplyResult(t, result)
				if result["isError"] != false || view["boundary"] != "USER_REPLY" || !reflect.DeepEqual(view["userReply"], originalReply) {
					t.Fatal("another conversation lost the completed original undelivered reply", result)
				}
			}
		})
	}
}

func TestCodexReplyDeliveryRemainsObservableFromAnotherHost(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, test := range []struct {
		action, delivery, currentHost string
		sameSession                   bool
	}{
		{"accept", "exec", "claude", false},
		{"cancel", "exec", "claude", false},
		{"accept", "exec", "claude", true},
		{"cancel", "exec", "claude", true},
		{"accept", "exec", "dsh", true},
		{"cancel", "exec", "dsh", true},
		{"cancel", "completed without reply", "claude", false},
		{"cancel", "no output", "claude", false},
		{"accept", "unreadable", "claude", false},
		{"cancel", "active", "claude", false},
		{"cancel", "wrong call", "claude", false},
	} {
		t.Run(fmt.Sprintf("%s/%s/%s/same=%t", test.action, test.delivery, test.currentHost, test.sameSession), func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			originalCaller := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
			original, forms := reviewRequirementNativeCallAs(t, root, request, originalCaller, true, func(map[string]any) map[string]any {
				return map[string]any{"action": test.action, "content": map[string]string{"choice": "CONFIRM", "reason": "  Exact original cross-host reply.  "}}
			})
			originalReply := nativeReplyResult(t, original)["userReply"].(map[string]any)
			if forms != 1 || originalReply["action"] != test.action || originalReply["accepted"] != (test.action == "accept") || originalReply["callId"] != "nested-mcp-call" {
				t.Fatal("original Codex response was not retained", forms, originalReply)
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			if test.delivery != "active" {
				output, delivery := original, test.delivery
				if test.delivery == "unreadable" {
					delivery = "no output"
				}
				if test.delivery == "wrong call" {
					if err := json.Unmarshal(mustJSON(t, original), &output); err != nil {
						t.Fatal(err)
					}
					nativeReplyResult(t, output)["userReply"].(map[string]any)["callId"] = "different-call"
					delivery = "exec"
				}
				_ = replyRetryCaller(t, current, output, delivery)
			}
			if test.delivery == "unreadable" {
				thread, err := host.FindCodexThread(current.Settings.Values.Native["codexConfigRoot"], feedbackParent)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(thread.Path); err != nil {
					t.Fatal(err)
				}
			}
			session := "01900000-0000-7000-8000-000000000033"
			if test.sameSession {
				session = feedbackParent
			}
			caller := IO{replyRecoveryOnly: true}
			if test.currentHost == "claude" {
				claudeHome := t.TempDir()
				t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
				row := map[string]any{"type": "user", "uuid": "original-input", "sessionId": session, "cwd": root, "message": map[string]any{"content": "Original controlling user request"}}
				mustWriteCLI(t, filepath.Join(claudeHome, "projects", "original-project", session+".jsonl"), string(mustJSON(t, row))+"\n")
				caller.nativeSource = &workflowNativeSource{Session: session}
				caller.nativeMetadata = mustJSON(t, map[string]string{"claudecode/toolUseId": "claude-current-call"})
			} else {
				caller.nativeMetadata = mustJSON(t, map[string]any{"formal-gates/owner": facade.OwnerBinding{Session: session, Provider: host.DeepSeek}, "formal-gates/provider": host.DeepSeek, "formal-gates/call-id": "dsh-current-call", "formal-gates/reply-observation": map[string]any{"session": session, "callId": "dsh-current-call", "results": []any{}}})
			}
			before := snapshotEngineRunTree(t, root, current.RunID)
			result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
				t.Fatal("cross-host communication recovery opened another form")
				return nil
			})
			if forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
				t.Fatal("cross-host recovery changed original control facts", forms)
			}
			if test.delivery == "exec" {
				view, _ := result["structuredContent"].(map[string]any)
				if result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "USER_INPUT_UNAVAILABLE") || view["userReply"] != nil {
					t.Fatal("already delivered original reply was returned again", view)
				}
				return
			}
			if test.delivery == "active" || test.delivery == "unreadable" || test.delivery == "no output" {
				originalReply["delivery"] = "unknown"
			}
			view := nativeReplyResult(t, result)
			if result["isError"] != false || view["boundary"] != "USER_REPLY" || !reflect.DeepEqual(view["userReply"], originalReply) {
				t.Fatal("the original reply or its delivery boundary changed", view["userReply"], originalReply)
			}
		})
	}
}

func TestReplyDeliveryDoesNotMixHostsWithTheSameSessionID(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	_ = reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
	caller := IO{
		presentation: []workflowPresentation{{Source: workflowControlFeedbackSource(request, false)}},
		nativeMetadata: mustJSON(t, map[string]any{
			"formal-gates/owner":    facade.OwnerBinding{Session: feedbackParent, Provider: host.DeepSeek},
			"formal-gates/call-id":  "dsh-original-call",
			"formal-gates/provider": host.DeepSeek,
		}),
	}
	original, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "cancel", "content": map[string]string{"reason": "  Exact DSH cancellation.  "}}
	})
	reply := nativeReplyResult(t, original)["userReply"].(map[string]any)
	if forms != 1 || reply["action"] != "cancel" || reply["accepted"] != false || reply["callId"] != "dsh-original-call" {
		t.Fatal("the original DSH cancellation was not retained", forms, reply)
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	// The same string identifies another provider's session, not the DSH session.
	_ = replyRetryCaller(t, current, original, "exec")
	claudeHome := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	row := map[string]any{"type": "user", "uuid": "original-input", "sessionId": feedbackParent, "cwd": root, "message": map[string]any{"content": "Original controlling user request"}}
	mustWriteCLI(t, filepath.Join(claudeHome, "projects", "original-project", feedbackParent+".jsonl"), string(mustJSON(t, row))+"\n")
	caller = IO{nativeSource: &workflowNativeSource{Session: feedbackParent}, nativeMetadata: mustJSON(t, map[string]string{"claudecode/toolUseId": "claude-current-call"}), replyRecoveryOnly: true}
	before := snapshotEngineRunTree(t, root, current.RunID)
	result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		t.Fatal("unknown delivery opened another native form")
		return nil
	})
	reply["delivery"] = "unknown"
	view := nativeReplyResult(t, result)
	if result["isError"] != false || forms != 0 || view["boundary"] != "USER_REPLY" || !reflect.DeepEqual(view["userReply"], reply) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("a different host's same-named session was treated as original delivery", view["userReply"], reply, forms)
	}
}

func TestNativeReplyFromAnotherHostReturnsWithUnknownDelivery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"cancel", "accept"} {
		t.Run(action, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			caller := IO{
				presentation: []workflowPresentation{{Source: workflowControlFeedbackSource(request, false)}},
				nativeMetadata: mustJSON(t, map[string]any{
					"formal-gates/owner":    facade.OwnerBinding{Session: "original-dsh-session", Provider: "dsh"},
					"formal-gates/call-id":  "original-dsh-call",
					"formal-gates/provider": "dsh",
				}),
			}
			original, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
				return map[string]any{"action": action, "content": map[string]string{"choice": "CONFIRM", "reason": "  原宿主的回复原文。  "}}
			})
			originalReply, ok := nativeReplyResult(t, original)["userReply"].(map[string]any)
			if forms != 1 || !ok || originalReply["reason"] != "  原宿主的回复原文。  " || originalReply["accepted"] != (action == "accept") {
				t.Fatal("the original DSH protocol response was not retained", original, forms)
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			if action == "accept" {
				decisions, err := f.RecordedUserDecisions(string(request.Event.ID))
				if err != nil || len(decisions) != 1 || string(decisions[0].EventID) != originalReply["eventId"] {
					t.Fatal("the accepted reply lost its original Decide", decisions, err)
				}
			}
			currentCaller := replySessionCaller(t, current)
			before := snapshotEngineRunTree(t, root, current.RunID)
			result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
				t.Fatal("cross-host reply recovery opened another native form")
				return nil
			}, currentCaller)
			originalReply["delivery"] = "unknown"
			view := nativeReplyResult(t, result)
			after := snapshotEngineRunTree(t, root, current.RunID)
			if _, existed := before["executor.lock"]; !existed && after["executor.lock"] == "" {
				delete(after, "executor.lock")
			}
			if result["isError"] != false || forms != 0 || view["boundary"] != "USER_REPLY" || !reflect.DeepEqual(view["userReply"], originalReply) || !reflect.DeepEqual(before, after) {
				t.Fatal("cross-host recovery guessed delivery, lost the original response, or changed state", "actual", view["userReply"], "expected", originalReply, "state unchanged", reflect.DeepEqual(before, after), "forms", forms)
			}
			currentCaller = continueReplySession(t, current, currentCaller, result)
			currentCaller.userReply = &workflowUserReply{}
			recovered, err := recoverWorkflowUserReply(currentCaller, f, root, string(request.Event.ID))
			if err != nil || recovered || currentCaller.userReply.RunID != "" {
				t.Fatal("a reply already delivered to the current conversation was returned again", recovered, currentCaller.userReply, err)
			}
		})
	}
}

func TestNativeDSHReplyRecoveryUsesOriginalToolOutput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	metadata := func(call string, observation any) json.RawMessage {
		value := map[string]any{"formal-gates/owner": facade.OwnerBinding{Session: "original-dsh-session", Provider: host.DeepSeek}, "formal-gates/call-id": call, "formal-gates/provider": host.DeepSeek}
		if observation != nil {
			value["formal-gates/reply-observation"] = observation
		}
		return mustJSON(t, value)
	}
	caller := IO{nativeMetadata: metadata("original-call", nil), presentation: []workflowPresentation{{Source: workflowControlFeedbackSource(request, false)}}}
	original, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"choice": "CANCEL", "reason": "  原始取消意见。\n保留空白。  "}}
	})
	originalReply, ok := nativeReplyResult(t, original)["userReply"].(map[string]any)
	if original["isError"] != true || forms != 1 || !ok || originalReply["accepted"] != false || originalReply["callId"] != "original-call" {
		t.Fatal("actual native cancellation was not retained", original, forms)
	}
	before, err := f.Show()
	if err != nil || before.Revision != request.Run.Revision {
		t.Fatal("cancellation changed the original request", err)
	}
	originalReply["delivery"] = "unknown"
	for _, recoveryOnly := range []bool{true, false} {
		caller.replyRecoveryOnly = recoveryOnly
		caller.nativeMetadata = metadata("retry-call", map[string]any{"session": "original-dsh-session", "callId": "another-call", "results": []any{}})
		unverified, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
			t.Fatal("unverified DSH observation opened a form")
			return nil
		})
		view := nativeReplyResult(t, unverified)
		if unverified["isError"] != false || forms != 0 || view["boundary"] != "USER_REPLY" || !reflect.DeepEqual(view["userReply"], originalReply) {
			t.Fatal("a different native call was treated as delivered or lost its unknown reply", unverified, forms)
		}
	}
	caller.replyRecoveryOnly = true
	caller.nativeMetadata = metadata("retry-call", map[string]any{"session": "original-dsh-session", "callId": "retry-call", "results": []any{}})
	recovered, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		t.Fatal("communication recovery repeated a native form")
		return nil
	})
	currentReply := nativeReplyResult(t, recovered)["userReply"].(map[string]any)
	if recovered["isError"] != false || forms != 0 || !reflect.DeepEqual(currentReply, originalReply) || currentReply["accepted"] != false {
		t.Fatal("DSH recovery lost the original unaccepted reply or guessed delivery", recovered, forms)
	}
	content := []any{map[string]any{"type": "text", "text": string(mustJSON(t, map[string]any{"structuredContent": map[string]any{"userReply": currentReply}}))}}
	caller.replyRecoveryOnly = false
	caller.nativeMetadata = metadata("new-call", map[string]any{"session": "original-dsh-session", "callId": "new-call", "results": []any{content}})
	result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": "The new explicit decision"}}
	})
	after, err := f.Show()
	decisions, decisionErr := f.RecordedUserDecisions(string(request.Event.ID))
	if err != nil || decisionErr != nil || result["isError"] != false || forms != 1 || len(decisions) != 1 || decisions[0].UserInput.Text != "The new explicit decision" || after.Revision != before.Revision+2 {
		t.Fatal("a delivered original reply was repeated or used as the later decision", result, forms, decisions, err, decisionErr)
	}
}

func TestClaudeNativeUnknownReplyCanContinueOriginalControl(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	claudeHome := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	root, f, request := reviewRequirementCandidate(t)
	const session = "01900000-0000-7000-8000-000000000033"
	row := map[string]any{"type": "user", "uuid": "original-input", "sessionId": session, "cwd": root, "message": map[string]any{"content": "Original controlling user request"}}
	mustWriteCLI(t, filepath.Join(claudeHome, "projects", "original-project", session+".jsonl"), string(mustJSON(t, row))+"\n")
	caller := IO{nativeSource: &workflowNativeSource{Session: session}, presentation: []workflowPresentation{{Source: workflowControlFeedbackSource(request, false)}}}
	setCall := func(id string) { caller.nativeMetadata = mustJSON(t, map[string]string{"claudecode/toolUseId": id}) }
	setCall("original-call")
	original, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "cancel", "content": map[string]string{"reason": "  保留这段取消说明。\n原样继续。  "}}
	})
	originalReply, ok := nativeReplyResult(t, original)["userReply"].(map[string]any)
	if original["isError"] != true || forms != 1 || !ok || originalReply["accepted"] != false || originalReply["action"] != "cancel" {
		t.Fatal("the real native cancellation was not retained", original, forms)
	}
	before, err := f.Show()
	if err != nil || before.Revision != request.Run.Revision {
		t.Fatal("cancellation changed the original request", err)
	}
	setCall("recovery-call")
	caller.presentation = nil
	recovered, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		t.Fatal("unknown delivery repeated a native form")
		return nil
	})
	view := nativeReplyResult(t, recovered)
	originalReply["delivery"] = "unknown"
	var sources []map[string]string
	if recovered["isError"] != false || forms != 0 || view["boundary"] != "USER_REPLY" || !reflect.DeepEqual(view["userReply"], originalReply) || json.Unmarshal(mustJSON(t, view["feedbackSources"]), &sources) != nil || len(sources) != 1 || sources[0]["kind"] != "native-reply" || sources[0]["requestId"] != string(request.Event.ID) {
		t.Fatal("the original reply or its explicit continuation source was lost", view, forms)
	}
	wrong := map[string]string{}
	for key, value := range sources[0] {
		wrong[key] = value
	}
	wrong["replyDigest"] = "another-original-reply"
	setCall("wrong-source-call")
	caller.presentation = []workflowPresentation{{Source: wrong}}
	wrongResult, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		t.Fatal("another reply source opened a form")
		return nil
	})
	if wrongResult["isError"] != false || forms != 0 || !reflect.DeepEqual(nativeReplyResult(t, wrongResult)["userReply"], originalReply) {
		t.Fatal("another source continued the original response", wrongResult, forms)
	}
	setCall("recovery-only-call")
	caller.presentation = []workflowPresentation{{Source: sources[0]}}
	caller.replyRecoveryOnly = true
	retry, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		t.Fatal("a communication retry advanced the pending operation")
		return nil
	})
	if retry["isError"] != false || forms != 0 || !reflect.DeepEqual(nativeReplyResult(t, retry)["userReply"], originalReply) {
		t.Fatal("retry-only treated a routing source as a decision", retry, forms)
	}
	setCall("continue-call")
	caller.replyRecoveryOnly = false
	continued, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		t.Fatal("continuation skipped the original material explanation")
		return nil
	})
	view = nativeReplyResult(t, continued)
	var nextSources []map[string]string
	if continued["isError"] != false || forms != 0 || view["boundary"] != "HOST_FEEDBACK" || json.Unmarshal(mustJSON(t, view["feedbackSources"]), &nextSources) != nil || len(nextSources) != 2 || workflowFeedbackSourceKey(nextSources[1]) != workflowFeedbackSourceKey(sources[0]) {
		t.Fatal("explicit continuation lost the original material or reply source", view, forms)
	}
	current, err := f.Show()
	if err != nil || current.Revision != before.Revision {
		t.Fatal("reply continuation authorized an original decision", err)
	}
	caller.presentation = nil
	for _, source := range nextSources {
		caller.presentation = append(caller.presentation, workflowPresentation{Source: source})
	}
	setCall("new-decision-call")
	accepted, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": "The new actual user choice"}}
	})
	after, err := f.Show()
	decisions, decisionErr := f.RecordedUserDecisions(string(request.Event.ID))
	if err != nil || decisionErr != nil || accepted["isError"] != false || forms != 1 || after.Revision != before.Revision+2 || len(decisions) != 1 || decisions[0].UserInput == nil || decisions[0].UserInput.Text != "The new actual user choice" {
		t.Fatal("only the later actual native choice may decide the original request", accepted, forms, decisions, err, decisionErr)
	}
}

func TestNativeAnotherSessionSkipsLegacyHistoryWithoutGuessingOriginalInput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	if _, _, err := f.SubmitUserControl(request, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "An accepted domain reason without retained native input"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitUserControl(decision, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	caller := replySessionCaller(t, current)
	caller.userReply = &workflowUserReply{}
	before := snapshotEngineRunTree(t, root, current.RunID)
	if recovered, err := recoverWorkflowUserReply(caller, f, root, ""); err != nil || recovered || caller.userReply.RunID != "" {
		t.Fatal("legacy history blocked continuation or fabricated original input", recovered, err, caller.userReply)
	}
	if recovered, err := recoverWorkflowUserReply(caller, f, root, string(request.Event.ID)); recovered || err == nil || !strings.Contains(err.Error(), "USER_INPUT_UNAVAILABLE") || caller.userReply.RunID != "" {
		t.Fatal("an explicit legacy recovery guessed original native text", recovered, err, caller.userReply)
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("legacy inspection rewrote control facts")
	}
}
