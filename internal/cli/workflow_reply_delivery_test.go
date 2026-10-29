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
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func assertOnlyNativeReplyEvidenceAdded(t *testing.T, before, after map[string]string, reply map[string]any) {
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
		if !strings.HasPrefix(path, filepath.Join("payloads", "native-replies")+string(os.PathSeparator)) {
			t.Fatal("native reply created an unrelated run artifact", path)
		}
		var evidence workflowNativeReplyEvidence
		if err := json.Unmarshal([]byte(body), &evidence); err != nil || evidence.RunID != reply["runId"] || evidence.RequestID != reply["requestId"] || evidence.CallID != reply["callId"] || evidence.Choice != reply["choice"] || evidence.Text != reply["reason"] || evidence.Content != reply["content"] && !(evidence.Content == "" && reply["content"] == nil) || evidence.Action != reply["action"] && !(evidence.Action == "" && reply["action"] == nil) {
			t.Fatal("native evidence does not preserve the actual original reply", path, err)
		}
		added++
	}
	if added != 1 {
		t.Fatal("expected one original native response payload", added)
	}
}

// The fixture records an exact delivered response, a completed call without
// that response, or an unobserved original call before the next native turn.
func replyRetryCaller(t *testing.T, run facade.Run, response map[string]any, delivery string, messages ...string) IO {
	t.Helper()
	home := run.Settings.Values.Native["codexConfigRoot"]
	thread, err := host.FindCodexThread(home, feedbackParent)
	if err != nil {
		t.Fatal(err)
	}
	turn := thread.Turns[len(thread.Turns)-1]
	call := turn.Tools[len(turn.Tools)-1]
	body, err := os.ReadFile(thread.Path)
	if err != nil {
		t.Fatal(err)
	}
	record := func(kind string, payload any) {
		body = append(body, mustJSON(t, map[string]any{"type": kind, "payload": payload})...)
		body = append(body, '\n')
	}
	output := []any{map[string]any{"type": "input_text", "text": "Script completed\nWall time 0.0 seconds\nOutput:\n"}, map[string]any{"type": "input_text", "text": string(mustJSON(t, response))}}
	if delivery == "exec" {
		record("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": call.CallID, "output": output, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn.ID}})
	} else if delivery == "completed without reply" {
		record("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": call.CallID, "output": []any{map[string]string{"type": "input_text", "text": "Script completed\nWall time 0.0 seconds\nOutput:\n"}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn.ID}})
	} else if delivery == "wait" || delivery == "unlinked wait" {
		record("response_item", map[string]any{"type": "custom_tool_call_output", "call_id": call.CallID, "output": []any{map[string]any{"type": "input_text", "text": "Script running with cell ID 99\nWall time 1.0 seconds\nOutput:\n"}}, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn.ID}})
		cell := "99"
		if delivery == "unlinked wait" {
			cell = "another-cell"
		}
		record("response_item", map[string]any{"type": "function_call", "name": "functions.wait", "call_id": "reply-wait", "arguments": string(mustJSON(t, map[string]string{"cell_id": cell})), "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn.ID}})
		record("response_item", map[string]any{"type": "function_call_output", "call_id": "reply-wait", "output": output, "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": turn.ID}})
	}
	for index, message := range messages {
		record("event_msg", map[string]any{"type": "item_completed", "thread_id": feedbackParent, "turn_id": turn.ID, "item": map[string]any{"type": "AgentMessage", "id": fmt.Sprintf("reply-message-%d-%d", len(body), index), "phase": "commentary", "content": []any{map[string]string{"type": "Text", "text": message}}}})
	}
	record("event_msg", map[string]any{"type": "task_complete", "turn_id": turn.ID})
	newTurn := fmt.Sprintf("reply-turn-%d", len(body))
	item, callID := "item-"+newTurn, "call-"+newTurn
	record("event_msg", map[string]any{"type": "task_started", "turn_id": newTurn})
	record("turn_context", map[string]any{"turn_id": newTurn, "model": "controller-model", "effort": "high"})
	record("response_item", map[string]any{"type": "custom_tool_call", "id": item, "call_id": callID, "name": "exec", "input": "continue the original workflow", "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": newTurn}})
	mustWriteCLI(t, thread.Path, string(body))
	return IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, owner: &facade.OwnerBinding{Session: feedbackParent, Provider: host.Codex}, nativeSource: &workflowNativeSource{Session: feedbackParent, Transport: "codex-code-mode"}, nativeTurn: newTurn, nativeMetadata: mustJSON(t, map[string]any{"itemId": item, "callId": "nested-" + callID, "x-codex-turn-metadata": map[string]string{"thread_id": feedbackParent, "turn_id": newTurn}})}
}

func TestNativeReplyRecoveryObservesCurrentCellOutput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"accept", "cancel"} {
		t.Run(action, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			caller := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
			result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
				return map[string]any{"action": action, "content": map[string]any{"choice": "CONFIRM", "reason": "  Keep this exact reply.  "}}
			})
			if forms != 1 || result["isError"] != (action == "cancel") {
				t.Fatal("the native form did not return the requested action", forms)
			}
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			decisions, err := f.RecordedUserDecisions(string(request.Event.ID))
			if err != nil || action == "accept" && len(decisions) != 1 || action == "cancel" && len(decisions) != 0 {
				t.Fatal("the native action changed the decision count", decisions, err)
			}
			before := snapshotEngineRunTree(t, root, run.RunID)
			thread, err := host.FindCodexThread(run.Settings.Values.Native["codexConfigRoot"], feedbackParent)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := os.OpenFile(thread.Path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			write := func(payload map[string]any) {
				t.Helper()
				if _, err := stream.Write(append(mustJSON(t, map[string]any{"type": "response_item", "payload": payload}), '\n')); err != nil {
					t.Fatal(err)
				}
			}
			second := caller
			var metadata map[string]any
			if err := json.Unmarshal(second.nativeMetadata, &metadata); err != nil {
				t.Fatal(err)
			}
			metadata["callId"] = "another-nested-call"
			second.nativeMetadata = mustJSON(t, metadata)
			second.userReply = &workflowUserReply{}
			// An unfinished tool's input is not a delivered result, even if it contains the reply.
			write(map[string]any{"type": "custom_tool_call", "id": "other-item", "call_id": "other-call", "name": "exec", "input": string(mustJSON(t, result)), "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "review-turn"}})
			found, err := recoverWorkflowUserReply(second, f, root, string(request.Event.ID))
			if err != nil || !found || second.userReply.Delivery != "unknown" || second.userReply.Content != nativeReplyResult(t, result)["userReply"].(map[string]any)["content"] || second.userReply.Accepted != (action == "accept") || second.userReply.Action != action || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("unfinished output was treated as delivered or lost the original reply", second.userReply, err)
			}
			third := second
			metadata["itemId"] = "other-item"
			third.nativeMetadata = mustJSON(t, metadata)
			third.userReply = &workflowUserReply{}
			if found, err := recoverWorkflowUserReply(third, f, root, string(request.Event.ID)); err != nil || !found || third.userReply.Delivery != "unknown" || third.userReply.Content != second.userReply.Content || third.userReply.Accepted != second.userReply.Accepted || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("another item guessed delivery while the original call was running", third.userReply, err)
			}
			write(map[string]any{"type": "custom_tool_call_output", "name": "exec", "call_id": "review-call", "output": string(mustJSON(t, result)), "internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "review-turn"}})
			second.userReply = &workflowUserReply{}
			found, err = recoverWorkflowUserReply(second, f, root, string(request.Event.ID))
			if err != nil || found || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("a reply already delivered within the current cell was repeated", second.userReply, err)
			}
		})
	}
}

func TestNativeReplyRecoveryUsesOriginalCellTermination(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, test := range []struct {
		name, action, want string
	}{
		{"direct complete", "accept", "missing"},
		{"direct failed", "cancel", "missing"},
		{"direct terminated", "cancel", "missing"},
		{"linked wait complete", "cancel", "missing"},
		{"linked wait delivered", "accept", "delivered"},
		{"linked wait pending", "cancel", "unknown"},
		{"later turn wait delivered", "accept", "delivered"},
		{"later turn wait complete", "cancel", "unknown"},
		{"different cell complete", "cancel", "unknown"},
		{"finished turn pending cell", "cancel", "unknown"},
		{"finished turn without output", "accept", "unknown"},
		{"interrupted turn without output", "accept", "unknown"},
		{"interrupted turn without output", "cancel", "unknown"},
		{"named notification", "accept", "unknown"},
		{"invalid status", "cancel", "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			caller := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
			result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
				return map[string]any{"action": test.action, "content": map[string]any{"choice": "CONFIRM", "reason": "  Original cell reply.  "}}
			})
			if forms != 1 {
				t.Fatal("the original native form did not run once", forms)
			}
			var original workflowUserReply
			if err := json.Unmarshal(mustJSON(t, nativeReplyResult(t, result)["userReply"]), &original); err != nil || original.Accepted != (test.action == "accept") {
				t.Fatal("the original reply was not retained", original, err)
			}
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			thread, err := host.FindCodexThread(run.Settings.Values.Native["codexConfigRoot"], feedbackParent)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := os.OpenFile(thread.Path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			write := func(payload map[string]any) {
				t.Helper()
				if _, err := stream.Write(append(mustJSON(t, map[string]any{"type": "response_item", "payload": payload}), '\n')); err != nil {
					t.Fatal(err)
				}
			}
			meta := map[string]string{"turn_id": "review-turn"}
			status := func(line string, text ...string) []any {
				blocks := []any{map[string]string{"type": "input_text", "text": line + "\nWall time 0.0 seconds\nOutput:\n"}}
				for _, item := range text {
					blocks = append(blocks, map[string]string{"type": "input_text", "text": item})
				}
				return blocks
			}
			switch test.name {
			case "direct complete", "direct failed", "direct terminated":
				line := map[string]string{"direct complete": "Script completed", "direct failed": "Script failed", "direct terminated": "Script terminated"}[test.name]
				write(map[string]any{"type": "custom_tool_call_output", "call_id": "review-call", "output": status(line, "Original output without a reply"), "internal_chat_message_metadata_passthrough": meta})
			case "linked wait complete", "linked wait delivered", "linked wait pending", "different cell complete", "later turn wait delivered", "later turn wait complete":
				write(map[string]any{"type": "custom_tool_call_output", "call_id": "review-call", "output": status("Script running with cell ID 99"), "internal_chat_message_metadata_passthrough": meta})
				if strings.HasPrefix(test.name, "later turn") {
					for _, payload := range []map[string]string{
						{"type": "task_complete", "turn_id": "review-turn"},
						{"type": "task_started", "turn_id": "reply-continuation-turn"},
					} {
						if _, err := stream.Write(append(mustJSON(t, map[string]any{"type": "event_msg", "payload": payload}), '\n')); err != nil {
							t.Fatal(err)
						}
					}
					meta = map[string]string{"turn_id": "reply-continuation-turn"}
				}
				cell := "99"
				if test.name == "different cell complete" {
					cell = "another-cell"
				}
				write(map[string]any{"type": "function_call", "name": "functions.wait", "call_id": "actual-wait", "arguments": string(mustJSON(t, map[string]string{"cell_id": cell})), "internal_chat_message_metadata_passthrough": meta})
				line, body := "Script completed", "Original output without a reply"
				if test.name == "linked wait delivered" || test.name == "later turn wait delivered" {
					body = string(mustJSON(t, result))
				} else if test.name == "linked wait pending" {
					line = "Script running with cell ID 99"
				}
				write(map[string]any{"type": "function_call_output", "call_id": "actual-wait", "output": status(line, body), "internal_chat_message_metadata_passthrough": meta})
			case "named notification":
				write(map[string]any{"type": "custom_tool_call_output", "call_id": "review-call", "output": "Script running with cell ID 99\nWall time 1.0 seconds\nOutput:\n", "internal_chat_message_metadata_passthrough": meta})
				write(map[string]any{"type": "custom_tool_call_output", "name": "exec", "call_id": "review-call", "output": "Script completed\nWall time 0.0 seconds\nOutput:\n", "internal_chat_message_metadata_passthrough": meta})
			case "finished turn pending cell":
				write(map[string]any{"type": "custom_tool_call_output", "call_id": "review-call", "output": status("Script running with cell ID 99"), "internal_chat_message_metadata_passthrough": meta})
				if _, err := stream.Write(append(mustJSON(t, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": "review-turn"}}), '\n')); err != nil {
					t.Fatal(err)
				}
			case "finished turn without output", "interrupted turn without output":
				payload := map[string]string{"type": "task_complete", "turn_id": "review-turn"}
				if test.name == "interrupted turn without output" {
					payload = map[string]string{"type": "turn_aborted", "turn_id": "review-turn", "reason": "interrupted"}
				}
				if _, err := stream.Write(append(mustJSON(t, map[string]any{"type": "event_msg", "payload": payload}), '\n')); err != nil {
					t.Fatal(err)
				}
			case "invalid status":
				write(map[string]any{"type": "custom_tool_call_output", "call_id": "review-call", "output": []any{map[string]string{"type": "input_text", "text": "Script completed\nThis is ordinary output."}}, "internal_chat_message_metadata_passthrough": meta})
			}
			other := IO{Context: context.Background(), owner: &facade.OwnerBinding{Session: "another-host-session", Provider: host.Claude}, nativeSource: &workflowNativeSource{Session: "another-host-session"}, nativeMetadata: mustJSON(t, map[string]string{"claudecode/toolUseId": "another-call"}), userReply: &workflowUserReply{}}
			before := snapshotEngineRunTree(t, root, run.RunID)
			found, err := recoverWorkflowUserReply(other, f, root, string(request.Event.ID))
			if err != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("cell observation changed original control facts", err)
			}
			if test.want == "delivered" {
				if found {
					t.Fatal("linked wait delivered the original reply but recovery repeated it", other.userReply)
				}
				return
			}
			if test.want == "unknown" {
				original.Delivery = "unknown"
			}
			if !found || *other.userReply != original {
				t.Fatal("cell result did not preserve the original reply and its delivery status", other.userReply, original)
			}
		})
	}
}

func TestNativeReplySettlementRequiresOriginalItem(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, _, request := reviewRequirementCandidate(t)
	_ = reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
	thread, err := host.FindCodexThread(request.Run.Settings.Values.Native["codexConfigRoot"], feedbackParent)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := os.OpenFile(thread.Path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for _, row := range []map[string]any{
		{"type": "event_msg", "payload": map[string]any{"type": "item_completed", "thread_id": feedbackParent, "turn_id": "review-turn", "item": map[string]any{"type": "McpToolCall", "id": "different-call", "server": "formal-gates", "tool": "drive", "arguments": map[string]any{}, "result": map[string]any{}}}},
		{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": "review-turn"}},
	} {
		if _, err := stream.Write(append(mustJSON(t, row), '\n')); err != nil {
			t.Fatal(err)
		}
	}
	evidence := workflowNativeReplyEvidence{Provider: host.Codex, Session: feedbackParent, Metadata: mustJSON(t, map[string]any{"callId": "original-call", "x-codex-turn-metadata": map[string]string{"thread_id": feedbackParent, "turn_id": "review-turn"}})}
	thread, err = host.FindCodexThread(request.Run.Settings.Values.Native["codexConfigRoot"], feedbackParent)
	if err != nil {
		t.Fatal(err)
	}
	observation := observeWorkflowCodeModeThread(thread, 0, [2]string{})
	settled, err := observation.originalSettled(evidence)
	if err == nil || settled {
		t.Fatal("another MCP item was mistaken for an original item without identity", settled, err)
	}
}

func TestNativeMaterialReplyRecoversOnlyUndeliveredAcceptedInput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, delivery := range []string{"completed without reply", "no output", "exec", "wait", "unlinked wait"} {
		t.Run(delivery, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			const text = "  Include this original supplementary instruction.\nKeep both surrounding spaces.  "
			result, forms := reviewRequirementNativeCall(t, root, request, []string{"The command lacks cancellation guidance."}, true, func(map[string]any) map[string]any {
				return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": text}}
			})
			if result["isError"] != false || forms != 1 {
				t.Fatal("original native decision was not accepted", result, forms)
			}
			original := nativeReplyResult(t, result)["userReply"].(map[string]any)
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			decisions, err := f.RecordedUserDecisions(string(request.Event.ID))
			if err != nil || len(decisions) != 1 || decisions[0].UserInput == nil || decisions[0].UserInput.Text != text || decisions[0].UserInput.Session != feedbackParent {
				t.Fatal("accepted Decide did not retain exact input and session", decisions, err)
			}
			caller := replyRetryCaller(t, run, result, delivery)
			caller.replyRecoveryOnly = delivery == "completed without reply" || delivery == "no output" || delivery == "unlinked wait"
			before := snapshotEngineRunTree(t, root, run.RunID)
			result, forms = reviewRequirementNativeCallAs(t, root, request, caller, false, func(map[string]any) map[string]any {
				t.Fatal("accepted decision requested another native reply")
				return nil
			})
			view := nativeReplyResult(t, result)
			if result["isError"] != false || forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("recovery changed accepted facts or requested approval", result, forms)
			}
			if delivery == "exec" || delivery == "wait" {
				if view["userReply"] != nil {
					t.Fatal("already delivered comment was repeated", result)
				}
			} else {
				if delivery == "no output" || delivery == "unlinked wait" {
					original["delivery"] = "unknown"
					if !strings.Contains(fmt.Sprint(result["content"]), "原会话是否已收到这条回复尚不明确") {
						t.Fatal("unobservable output did not preserve the unresolved delivery status", result)
					}
				}
				if !reflect.DeepEqual(view["userReply"], original) {
					t.Fatal("original input was not recovered exactly", result, original)
				}
			}
		})
	}
}

func TestNativeCommunicationRetryCannotRepeatUnacceptedForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, cancellation := range []string{"host cancel", "host cancel with text", "cancel with text"} {
		t.Run(cancellation, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			if _, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, request.Run.RunID)
			result, forms := reviewRequirementNativeCall(t, root, request, []string{"Add the missing cancellation example."}, true, func(map[string]any) map[string]any {
				if cancellation == "host cancel" {
					return map[string]any{"action": "cancel"}
				}
				if cancellation == "host cancel with text" {
					return map[string]any{"action": "cancel", "content": map[string]string{"reason": "  Keep this original cancellation text.  "}}
				}
				return map[string]any{"action": "accept", "content": map[string]string{"choice": "CANCEL", "reason": "  Revise this proposal before adoption.  "}}
			})
			if result["isError"] != true || forms != 1 {
				t.Fatal("cancelled form was accepted", result, forms)
			}
			original := nativeReplyResult(t, result)["userReply"].(map[string]any)
			if original["accepted"] != false || cancellation == "host cancel" && original["action"] != "cancel" || cancellation == "host cancel with text" && (original["action"] != "cancel" || original["reason"] != "  Keep this original cancellation text.  ") || cancellation == "cancel with text" && (original["choice"] != "CANCEL" || original["reason"] != "  Revise this proposal before adoption.  ") {
				t.Fatal("original cancellation was not preserved as unaccepted", original)
			}
			assertOnlyNativeReplyEvidenceAdded(t, before, snapshotEngineRunTree(t, root, request.Run.RunID), original)
			before = snapshotEngineRunTree(t, root, request.Run.RunID)
			caller := replyRetryCaller(t, request.Run, result, "completed without reply")
			caller.replyRecoveryOnly = true
			result, forms = reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
				t.Fatal("transport retry repeated a native question")
				return nil
			})
			if result["isError"] != false || forms != 0 || !reflect.DeepEqual(nativeReplyResult(t, result)["userReply"], original) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
				t.Fatal("retry lost original unaccepted input or changed pending work", result, forms)
			}
			caller = replyRetryCaller(t, request.Run, result, "exec")
			caller.presentation = []workflowPresentation{{Source: workflowControlFeedbackSource(request, false)}}
			result, forms = reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
				return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": "A new explicit decision"}}
			})
			if result["isError"] != false || forms != 1 || nativeReplyResult(t, result)["userReply"].(map[string]any)["reason"] != "A new explicit decision" {
				t.Fatal("communication restriction leaked into a new explicit operation", result, forms)
			}
			decisions, err := f.RecordedUserDecisions("")
			if err != nil || len(decisions) != 1 || decisions[0].UserInput.Text != "A new explicit decision" {
				t.Fatal("unaccepted previous input became a durable decision", decisions, err)
			}
		})
	}
}

func TestConcurrentNativeControlRepliesRemainRecoverable(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, session := range []string{"same", "different"} {
		for _, response := range []string{"different choice", "cancel with matching content"} {
			t.Run(session+"/"+response, func(t *testing.T) {
				nativeReviewHome(t)
				root, f, request := reviewRequirementCandidate(t)
				first := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
				second := first
				if session == "different" {
					second = replySessionCaller(t, request.Run)
					second.presentation = first.presentation
				} else {
					var meta map[string]any
					if err := json.Unmarshal(second.nativeMetadata, &meta); err != nil {
						t.Fatal(err)
					}
					meta["callId"] = "second-native-call"
					second.nativeMetadata = mustJSON(t, meta)
				}
				firstText, secondChoice, secondText, secondAction := "first accepted user response", "CANCEL", "second distinct original user response", "accept"
				if response == "cancel with matching content" {
					firstText, secondChoice, secondText, secondAction = "same exact user text", "CONFIRM", "same exact user text", "cancel"
				}
				entered, release := make(chan struct{}), make(chan struct{})
				type outcome struct {
					result map[string]any
					forms  int
				}
				secondDone := make(chan outcome, 1)
				go func() {
					result, forms := reviewRequirementNativeCallAs(t, root, request, second, true, func(map[string]any) map[string]any {
						close(entered)
						<-release
						return map[string]any{"action": secondAction, "content": map[string]string{"choice": secondChoice, "reason": secondText}}
					})
					secondDone <- outcome{result, forms}
				}()
				<-entered
				accepted, forms := reviewRequirementNativeCallAs(t, root, request, first, true, func(map[string]any) map[string]any {
					return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": firstText}}
				})
				close(release)
				other := <-secondDone
				if accepted["isError"] != false || forms != 1 || other.result["isError"] != true || other.forms != 1 {
					t.Fatal("original concurrent host outcomes differ", accepted, other.result, forms, other.forms)
				}
				original := nativeReplyResult(t, other.result)["userReply"].(map[string]any)
				if original["accepted"] != false || original["choice"] != secondChoice || original["reason"] != secondText || response == "cancel with matching content" && original["action"] != "cancel" {
					t.Fatal("the other native response was fabricated or accepted", original)
				}
				current, err := f.Show()
				decisions, decisionErr := f.RecordedUserDecisions(string(request.Event.ID))
				if err != nil || decisionErr != nil || len(decisions) != 1 || decisions[0].UserInput == nil || decisions[0].UserInput.Text != firstText || decisions[0].UserInput.CallID == "" || decisions[0].UserInput.CallID == original["callId"] || decisions[0].UserInput.Action != "accept" || decisions[0].UserInput.ContentDigest == "" {
					t.Fatal("accepted decision lost its original native call", decisions, err, decisionErr)
				}
				if session == "different" {
					thread, err := host.FindCodexThread(current.Settings.Values.Native["codexConfigRoot"], second.owner.Session)
					if err != nil {
						t.Fatal(err)
					}
					body, err := os.ReadFile(thread.Path)
					if err != nil {
						t.Fatal(err)
					}
					body = append(body, mustJSON(t, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": second.nativeTurn}})...)
					body = append(body, '\n')
					mustWriteCLI(t, thread.Path, string(body))
					original["delivery"] = "unknown"
				}
				retry := replyRetryCaller(t, current, accepted, "exec")
				retry.replyRecoveryOnly = true
				before := snapshotEngineRunTree(t, root, current.RunID)
				recovered, forms := reviewRequirementNativeCallAs(t, root, request, retry, false, func(map[string]any) map[string]any {
					t.Fatal("recovery repeated the other native form")
					return nil
				})
				if recovered["isError"] != false || forms != 0 || !reflect.DeepEqual(nativeReplyResult(t, recovered)["userReply"], original) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
					t.Fatal("the other original reply was lost or changed the accepted decision", recovered, forms)
				}
				retry = replyRetryCaller(t, current, recovered, "exec")
				retry.replyRecoveryOnly = true
				repeated, forms := reviewRequirementNativeCallAs(t, root, request, retry, false, func(map[string]any) map[string]any {
					t.Fatal("a delivered reply reopened a form")
					return nil
				})
				if repeated["isError"] != true || forms != 0 || !strings.Contains(fmt.Sprint(repeated["content"]), "USER_INPUT_UNAVAILABLE") || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
					t.Fatal("a delivered reply was returned or applied twice", repeated, forms)
				}
			})
		}
	}
}

func TestNativeReviewReplyRetainsExactBlankAndNonblankInput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, text := range []string{"", " \r\n ", "  Keep the exact original comment.\nDo not trim it.  "} {
		t.Run(text, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, _, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
			if _, _, err := f.SubmitControl(verification); err != nil {
				t.Fatal(err)
			}
			result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
				return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": text}}
			})
			if result["isError"] != false || forms != 1 {
				t.Fatal("native review input was not accepted", result, forms)
			}
			original := nativeReplyResult(t, result)["userReply"]
			decisions, err := f.RecordedUserDecisions("")
			if err != nil || len(decisions) != 1 || decisions[0].UserInput.Text != text {
				t.Fatal("original Decide bytes were not durable", decisions, err)
			}
			beforeRun, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			caller := replyRetryCaller(t, beforeRun, result, "completed without reply")
			before := snapshotEngineRunTree(t, root, beforeRun.RunID)
			result, forms = nativeReviewCall(t, root, "drive", map[string]any{"replyRecoveryOnly": true}, false, func(map[string]any) map[string]any { t.Fatal("recovery asked another opinion"); return nil }, caller)
			if result["isError"] != false || forms != 0 || !reflect.DeepEqual(nativeReplyResult(t, result)["userReply"], original) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, beforeRun.RunID)) {
				t.Fatal("review replay lost or rewrote its accepted native input", result, forms)
			}
		})
	}
}

func TestNativeReplyRecoveryRefusesUnknownOrDifferentConversation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, unknown := range []string{"session", "current item", "missing log"} {
		t.Run(unknown, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, request := reviewRequirementCandidate(t)
			result, _ := reviewRequirementNativeCall(t, root, request, []string{"Document cancellation."}, true, func(map[string]any) map[string]any {
				return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": "Actual original text"}}
			})
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			caller := replyRetryCaller(t, run, result, "completed without reply")
			if unknown == "session" {
				caller.nativeMetadata = mustJSON(t, map[string]any{"itemId": "foreign", "callId": "foreign", "x-codex-turn-metadata": map[string]string{"thread_id": "01900000-0000-7000-8000-000000000099", "turn_id": "foreign"}})
			} else if unknown == "current item" {
				var meta map[string]any
				_ = json.Unmarshal(caller.nativeMetadata, &meta)
				meta["itemId"] = "unrecorded-item"
				caller.nativeMetadata = mustJSON(t, meta)
			} else {
				thread, err := host.FindCodexThread(run.Settings.Values.Native["codexConfigRoot"], feedbackParent)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(thread.Path); err != nil {
					t.Fatal(err)
				}
			}
			caller.userReply = &workflowUserReply{}
			before := snapshotEngineRunTree(t, root, run.RunID)
			recovered, err := recoverWorkflowUserReply(caller, f, root, "")
			if recovered || err == nil || !strings.Contains(err.Error(), "HOST_CONTEXT_UNAVAILABLE") || caller.userReply.Accepted || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("unknown delivery state was guessed", recovered, err, caller.userReply)
			}
		})
	}
}

func TestNativeCommunicationRetryRetainsUnacceptedReviewPending(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
	if _, _, err := f.SubmitControl(verification); err != nil {
		t.Fatal(err)
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"choice": "DISMISS"}}
	})
	if result["isError"] != true || forms != 1 || nativeReplyResult(t, result)["userReply"].(map[string]any)["accepted"] != false {
		t.Fatal("missing required rejection reason became approval", result, forms)
	}
	current, err = f.Show()
	decisions, decisionErr := f.RecordedUserDecisions("")
	if err != nil || decisionErr != nil || len(current.PendingAsks) == 0 || len(decisions) != 0 {
		t.Fatal("unaccepted review did not retain its original Ask", current, decisions, err, decisionErr)
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	original := nativeReplyResult(t, result)["userReply"].(map[string]any)
	caller := replyRetryCaller(t, current, result, "completed without reply")
	for _, source := range workflowReviewFeedbackSources(current) {
		caller.presentation = append(caller.presentation, workflowPresentation{Source: source})
	}
	result, forms = nativeReviewCall(t, root, "drive", map[string]any{"replyRecoveryOnly": true}, true, func(map[string]any) map[string]any { t.Fatal("retry reopened the original review form"); return nil }, caller)
	if result["isError"] != false || forms != 0 || !reflect.DeepEqual(nativeReplyResult(t, result)["userReply"], original) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("retry lost the original unaccepted review response or changed pending facts", result, forms)
	}
	text := fmt.Sprint(result["content"])
	if !strings.Contains(text, "决定尚未接纳") || strings.Contains(text, "已接纳本次用户决定") {
		t.Fatal("unaccepted native input was presented as an approved decision", text)
	}
	caller = replyRetryCaller(t, current, result, "exec")
	for _, source := range workflowReviewFeedbackSources(current) {
		caller.presentation = append(caller.presentation, workflowPresentation{Source: source})
	}
	result, forms = nativeReviewCall(t, root, "drive", map[string]any{}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": "A fresh explicit review choice"}}
	}, caller)
	if result["isError"] != false || forms != 1 || nativeReplyResult(t, result)["userReply"].(map[string]any)["reason"] != "A fresh explicit review choice" {
		t.Fatal("new explicit review operation inherited the transient restriction", result, forms)
	}
}

func TestNativeInputCannotBeInjectedByOrdinaryOrSavedControlInput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	if _, _, err := f.SubmitUserControl(request, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	input := facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "Original material adoption"}
	var ordinary facade.ControlInput
	if err := json.Unmarshal([]byte(`{"userInput":{"session":"forged","choice":"CONFIRM","text":"not native"}}`), &ordinary); err != nil {
		t.Fatal(err)
	}
	if ordinary.UserInput != nil {
		t.Fatal("ordinary JSON supplied native origin")
	}
	input.UserInput = &protocol.ControlUserInput{Session: feedbackParent, Choice: "CONFIRM", Text: "Original raw text"}
	prepared, err := f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	var saved facade.ControlCandidate
	if err := json.Unmarshal(mustJSON(t, prepared), &saved); err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, request.Run.RunID)
	confirmed := 0
	if _, _, err := f.SubmitUserControl(saved, func(any) error { confirmed++; return nil }); err == nil || confirmed != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
		t.Fatal("saved ordinary input fabricated a host reply", err, confirmed)
	}
}

func TestLegacyDecisionAndRequestOnlyRemainHonestOnRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(request, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	caller := reviewRequirementConversationCaller(t, request)
	caller.userReply = &workflowUserReply{}
	before := snapshotEngineRunTree(t, root, run.RunID)
	if recovered, err := recoverWorkflowUserReply(caller, f, root, string(request.Event.ID)); err != nil || recovered || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("Request was inferred to be an accepted Decide", recovered, err)
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "Legacy accepted reason"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitUserControl(decision, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if recovered, err := recoverWorkflowUserReply(caller, f, root, ""); err != nil || recovered {
		t.Fatal("legacy history blocked an ordinary continuation", recovered, err)
	}
	if recovered, err := recoverWorkflowUserReply(caller, f, root, string(request.Event.ID)); recovered || err == nil || !strings.Contains(err.Error(), "USER_INPUT_UNAVAILABLE") {
		t.Fatal("legacy reason was guessed to be original native input", recovered, err)
	}
}
