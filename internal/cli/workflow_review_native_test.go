package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
)

func startNativeReviewRun(t *testing.T, root string) *facade.Facade {
	t.Helper()
	return startAdmittedEngineRunWithProviders(t, root, []string{"codex"})
}

func nativeReviewHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".config", "formal-gates"), 0700); err != nil {
		t.Fatal(err)
	}
}

// The real workflow MCP server and original facade own protocol and state;
// this host peer supplies only the original elicitation response.
func nativeReviewCall(t *testing.T, root, name string, arguments map[string]any, capability bool, reply func(map[string]any) map[string]any, callers ...IO) (map[string]any, int) {
	return nativeReviewCallWithForm(t, root, name, arguments, capability, false, reply, callers...)
}

func nativeReviewCallWithForm(t *testing.T, root, name string, arguments map[string]any, capability, modern bool, reply func(map[string]any) map[string]any, callers ...IO) (map[string]any, int) {
	t.Helper()
	runID := ""
	f, selected, err := selectWorkflowRun(root, &runID, 0, io.Discard)
	if err != nil || !selected || f == nil {
		t.Fatal("original review run is unavailable", err)
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if name == "confirm_control" {
		paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, current.RunID, "control"))
		if err != nil {
			t.Fatal(err)
		}
		position := arguments["candidate"].(int)
		var candidate facade.ControlCandidate
		if err := readJSONFileInto(paths[position-1], &candidate); err != nil {
			t.Fatal(err)
		}
		if candidate.Event.Observation == nil || candidate.Event.Observation.Review == nil {
			t.Fatal("fixture may only admit original reviewer facts before output")
		}
		_, current, err = f.SubmitControl(candidate)
		if err != nil {
			t.Fatal(err)
		}
	}
	var caller IO
	if len(callers) != 0 {
		caller = callers[0]
	} else {
		caller = reviewPresentedCaller(t, current, workflowReviewConversationText(current))
	}
	input, hostWriter := io.Pipe()
	hostReader, output := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	defer input.Close()
	defer hostWriter.Close()
	defer hostReader.Close()
	defer output.Close()
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		code := Run("formal-gates", []string{"workflow", "serve", "--root", root}, IO{Context: ctx, Stdin: input, Stdout: output, Stderr: &stderr})
		output.Close()
		done <- code
	}()
	encoder, decoder := json.NewEncoder(hostWriter), json.NewDecoder(hostReader)
	capabilities := map[string]any{}
	if capability {
		capabilities["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	if modern {
		capabilities["extensions"] = map[string]any{"openai/elicitation": map[string]any{"form": map[string]any{}}}
	}
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": capabilities}}); err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	call := func(name string, arguments map[string]any) {
		t.Helper()
		if name == "drive" {
			arguments["source"] = map[string]string{"transport": "codex-code-mode"}
		}
		arguments["presentation"] = caller.presentation
		if err := encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": caller.nativeMetadata}}); err != nil {
			t.Fatal(err)
		}
	}
	call(name, arguments)
	forms := 0
	var result map[string]any
	for {
		frame = nil
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == nil {
			if frame["id"] != float64(2) {
				t.Fatal("wrong original tool response", frame)
			}
			result = frame["result"].(map[string]any)
			break
		}
		method := "elicitation/create"
		if modern {
			method = "openai/elicitation/create"
		}
		if frame["method"] != method || !capability {
			t.Fatal("unexpected host request", frame)
		}
		forms++
		params := frame["params"].(map[string]any)
		message := params["message"].(string)
		schema := params["requestedSchema"].(map[string]any)
		properties := schema["properties"].(map[string]any)
		expectedFields := 2
		if modern {
			expectedFields = 1
		}
		_, finding, findingErr := pendingReviewFinding(current)
		if findingErr != nil || params["mode"] != "form" || utf8.RuneCountInString(message) > 800 || strings.Contains(message, "\n") || message != workflowReviewFindingPrompt(current, finding) || !reflect.DeepEqual(schema["required"], []any{"choice"}) || len(properties) != expectedFields {
			t.Fatal("not a bounded semantic native form", params)
		}
		encodedForm, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		for _, action := range current.Review.Actions {
			for _, candidate := range action.Candidates {
				if candidate.Message != "" && strings.Contains(string(encodedForm), candidate.Message) {
					t.Fatal("native decision form repeated the report body", params)
				}
				for _, finding := range candidate.Findings {
					if finding.Evidence.Message != "" && strings.Contains(string(encodedForm), finding.Evidence.Message) {
						t.Fatal("native decision form repeated the finding body", params)
					}
				}
			}
		}
		choice := properties["choice"].(map[string]any)
		if modern {
			items := choice["items"].(map[string]any)
			if choice["type"] != "array" || choice["minItems"] != float64(1) || choice["maxItems"] != float64(2) || len(items["x-openai-suggestions"].([]any)) != 3 || items["enum"] != nil {
				t.Fatal("modern original options/text schema", schema)
			}
		} else {
			reason := properties["reason"].(map[string]any)
			if choice["type"] != "string" || !reflect.DeepEqual(choice["enum"], []any{"CONFIRM", "DISMISS", "DEFER"}) || reason["type"] != "string" || reason["description"] != "采纳时可留空；驳回或暂缓处理必须说明理由。" {
				t.Fatal("native decision form changed the original choices or comment", schema)
			}
		}
		for _, property := range properties {
			if _, exists := property.(map[string]any)["default"]; exists {
				t.Fatal("native review preselected an answer")
			}
		}
		response := reply(params)
		if err := encoder.Encode(map[string]any{"id": frame["id"], "result": response}); err != nil {
			t.Fatal(err)
		}
	}
	hostWriter.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 {
		t.Fatal("native server failed", code, stderr.String())
	}
	return result, forms
}

func TestNativeReviewFactAcceptanceUsesActualDisposition(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, choice := range []string{"CONFIRM", "DISMISS", "DEFER"} {
		t.Run(choice, func(t *testing.T) {
			root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
			position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
			if err != nil {
				t.Fatal(err)
			}
			var bound facade.ReviewCandidateFace
			result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(map[string]any) map[string]any {
				current, err := f.Show()
				if err != nil || len(current.ReviewVerifications) != 0 || len(current.PendingAsks) != 1 || current.PendingAsks[0].Control != protocol.ControlReviewFindingDecision || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
					t.Fatal("operator facts preselected user disposition", err)
				}
				bound = current.Review.Actions[0].Candidates[0]
				return map[string]any{"action": "accept", "content": map[string]any{"choice": choice, "reason": "Actual native host response"}}
			})
			if result["isError"] != false || forms != 1 {
				t.Fatal("native disposition not accepted", result, forms)
			}
			reopened, err := facade.Open(root, original.RunID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := reopened.Show()
			if err != nil {
				t.Fatal(err)
			}
			before, after := bound, current.Review.Actions[0].Candidates[0]
			finding := after.Findings[0]
			if after.ResultDigest != before.ResultDigest || after.DispatchID != before.DispatchID || after.RequirementRevision != before.RequirementRevision || finding.Digest != before.Findings[0].Digest || !reflect.DeepEqual(before.Findings[0].Evidence, finding.Evidence) || finding.EffectiveDecision != choice || finding.DecisionReason != "Actual native host response" || finding.Revised || len(current.PendingAsks) != 0 {
				t.Fatal("actual content or original binding changed", finding)
			}
			text := fmt.Sprint(result["content"])
			structured := result["structuredContent"].(map[string]any)
			if structured["boundary"] == "REVIEW_FEEDBACK" || strings.Contains(text, "Original terminal review conclusion") || after.Message != before.Message || after.Message != "Original terminal review conclusion" {
				t.Fatal("settled report was repeated or original source changed", text)
			}
		})
	}
}

func TestNativeReviewSingleStepRetainsOriginalReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"accept", "cancel"} {
		for _, delivery := range []string{"completed without reply", "no output", "exec"} {
			t.Run(action+"/"+delivery, func(t *testing.T) {
				nativeReviewHome(t)
				root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
				position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
				if err != nil {
					t.Fatal(err)
				}
				content := map[string]any{"choice": "CONFIRM", "reason": "  precise original comment\nwith whitespace  "}
				result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(map[string]any) map[string]any {
					return map[string]any{"action": action, "content": content}
				})
				reply := nativeReplyResult(t, result)["userReply"].(map[string]any)
				if forms != 1 || result["isError"] != (action == "cancel") || reply["accepted"] != (action == "accept") || reply["action"] != action || reply["callId"] != "nested-mcp-call" || reply["content"] != string(mustJSON(t, content)) {
					t.Fatal("single-step form lost its actual response", result, forms)
				}
				paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, original.RunID, "native-replies"))
				if err != nil || len(paths) != 1 {
					t.Fatal("single-step form did not retain exactly one response", paths, err)
				}
				var evidence workflowNativeReplyEvidence
				if err := readJSONFileInto(paths[0], &evidence); err != nil || evidence.RunID != original.RunID || evidence.RequestID != reply["requestId"] || evidence.Session != feedbackParent || evidence.CallID != reply["callId"] || evidence.Action != action || evidence.Content != reply["content"] || evidence.Text != content["reason"] {
					t.Fatal("original response evidence lost form content or identity", evidence, err)
				}
				decisions, err := f.RecordedUserDecisions(evidence.RequestID)
				if err != nil {
					t.Fatal(err)
				}
				if action == "accept" {
					if len(decisions) != 1 || decisions[0].EventID != reply["eventId"] || decisions[0].UserInput == nil || decisions[0].UserInput.CallID != evidence.CallID || decisions[0].UserInput.Action != action || decisions[0].UserInput.ContentDigest != workflowReplyContentDigest(evidence.Content) {
						t.Fatal("accepted decision was not bound to the original form", decisions)
					}
				} else if len(decisions) != 0 {
					t.Fatal("cancelled form created a decision", decisions)
				}
				current, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				caller := replyRetryCaller(t, current, result, delivery)
				caller.userReply = &workflowUserReply{}
				before := snapshotEngineRunTree(t, root, original.RunID)
				found, err := recoverWorkflowUserReply(caller, f, root, evidence.RequestID)
				if err != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
					t.Fatal("recovery changed the original facts", err)
				}
				if delivery == "exec" {
					if found {
						t.Fatal("a delivered native reply was repeated", caller.userReply)
					}
				} else {
					var expected workflowUserReply
					if err := json.Unmarshal(mustJSON(t, reply), &expected); err != nil {
						t.Fatal(err)
					}
					if delivery == "no output" {
						expected.Delivery = "unknown"
					}
					if !found || *caller.userReply != expected {
						t.Fatal("recovery did not return the exact original reply", found, caller.userReply, expected)
					}
				}
			})
		}
	}
}

func TestNativeReviewDriveCancelsOnceAndResumesOriginalAsk(t *testing.T) {
	nativeReviewCancellationAndResume(t, false)
}
func TestNativeReviewChoiceTextCancelsOnceAndResumesOriginalAsk(t *testing.T) {
	nativeReviewCancellationAndResume(t, true)
}

func nativeReviewCancellationAndResume(t *testing.T, modern bool) {
	t.Helper()
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
	_, run, err := f.SubmitControl(verification)
	if err != nil {
		t.Fatal(err)
	}
	result, forms := nativeReviewCallWithForm(t, root, "drive", map[string]any{}, true, modern, func(map[string]any) map[string]any { return map[string]any{"action": "cancel"} })
	current, err := f.Show()
	if err != nil || result["isError"] != true || forms != 1 || current.Revision != run.Revision || !reflect.DeepEqual(current.PendingAsks, run.PendingAsks) {
		t.Fatal("cancellation repeated or changed original Ask", result, forms, err)
	}
	caller := replyRetryCaller(t, current, result, "exec")
	for _, source := range workflowReviewFeedbackSources(current) {
		caller.presentation = append(caller.presentation, workflowPresentation{Source: source})
	}
	result, forms = nativeReviewCallWithForm(t, root, "drive", map[string]any{}, true, modern, func(params map[string]any) map[string]any {
		content := map[string]any{"choice": "DEFER", "reason": "Continue from the same original Ask"}
		if modern {
			content = map[string]any{"choice": []string{nativeChoiceSuggestion(t, params, 2), "Continue from the same original Ask"}}
		}
		return map[string]any{"action": "accept", "content": content}
	}, caller)
	current, err = f.Show()
	if err != nil || result["isError"] != false || forms != 1 || current.Revision != run.Revision+1 {
		t.Fatal("original disposition did not produce exactly one revision before the updated feedback boundary", forms, current.Revision, run.Revision, err)
	}
	finding := current.Review.Actions[0].Candidates[0].Findings[0]
	originalFinding := run.Review.Actions[0].Candidates[0].Findings[0]
	if finding.EffectiveDecision != "DEFER" || finding.DecisionReason != "Continue from the same original Ask" || finding.Digest != originalFinding.Digest || !reflect.DeepEqual(finding.Evidence, originalFinding.Evidence) || finding.Revised {
		t.Fatal("original native disposition changed reviewer evidence or invented a revision", finding)
	}
	structured, ok := result["structuredContent"].(map[string]any)
	if !ok || structured["boundary"] == "REVIEW_FEEDBACK" || strings.Contains(fmt.Sprint(result["content"]), "Original terminal review conclusion") || current.RunID != original.RunID {
		t.Fatal("settled report repeated or original run changed", result)
	}
	for _, ask := range current.PendingAsks {
		if ask.Control == protocol.ControlReviewFindingDecision || ask.RequestID == run.PendingAsks[0].RequestID {
			t.Fatal("disposed original finding remained pending", ask)
		}
	}
}

func TestNativeReviewAcceptsWithoutAnAdditionalComment(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
	if err != nil {
		t.Fatal(err)
	}
	result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM"}}
	})
	current, err := f.Show()
	if err != nil || result["isError"] != false || forms != 1 {
		t.Fatal("acceptance incorrectly required a written comment", result, forms, err)
	}
	finding := current.Review.Actions[0].Candidates[0].Findings[0]
	if finding.EffectiveDecision != "CONFIRM" || finding.DecisionReason != "Accepted without an additional comment." || finding.Revised || len(current.PendingAsks) != 0 {
		t.Fatal("program did not retain the actual acceptance without inventing a user comment", finding)
	}
}

func TestNativeReviewRejectsInvalidHostContentAndUnavailableCapability(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, test := range []struct {
		name       string
		capability bool
		response   map[string]any
	}{
		{"empty permission acceptance", true, map[string]any{"action": "accept"}},
		{"empty form content", true, map[string]any{"action": "accept", "content": map[string]any{}}},
		{"missing rejection reason", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "DISMISS"}}},
		{"blank reason", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "DEFER", "reason": " \n "}}},
		{"unoffered choice", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "approve", "reason": "Host permission is not disposition"}}},
		{"extra field", true, map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM", "reason": "Answer", "approved": true}}},
		{"decline", true, map[string]any{"action": "decline"}},
		{"no native form capability", false, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, f, _, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
			_, before, err := f.SubmitControl(verification)
			if err != nil {
				t.Fatal(err)
			}
			result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, test.capability, func(map[string]any) map[string]any { return test.response })
			after, err := f.Show()
			expectedForms := 1
			if !test.capability {
				expectedForms = 0
			}
			if err != nil || result["isError"] != true || forms != expectedForms || after.Revision != before.Revision || !reflect.DeepEqual(after.PendingAsks, before.PendingAsks) || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
				t.Fatal("invalid host response bypassed original decision", result, forms, err)
			}
		})
	}
}

func TestNativeReviewRejectsStaleResponseAndEmptyPassDoesNotAsk(t *testing.T) {
	nativeReviewStaleResponseAndEmptyPass(t, false)
}
func TestNativeReviewChoiceTextRejectsStaleResponseAndEmptyPassDoesNotAsk(t *testing.T) {
	nativeReviewStaleResponseAndEmptyPass(t, true)
}

func nativeReviewStaleResponseAndEmptyPass(t *testing.T, modern bool) {
	t.Helper()
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	t.Run("concurrent disposition", func(t *testing.T) {
		root, f, _, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
		if _, _, err := f.SubmitControl(verification); err != nil {
			t.Fatal(err)
		}
		var concurrent facade.Run
		result, forms := nativeReviewCallWithForm(t, root, "drive", map[string]any{}, true, modern, func(params map[string]any) map[string]any {
			candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "DISMISS", Reason: "Another real user disposed this original finding"})
			if err != nil {
				t.Fatal(err)
			}
			_, concurrent, err = f.SubmitUserControl(candidate, func(any) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			content := map[string]any{"choice": "CONFIRM", "reason": "This response is stale"}
			if modern {
				content = map[string]any{"choice": []string{nativeChoiceSuggestion(t, params, 0), "This response is stale"}}
			}
			return map[string]any{"action": "accept", "content": content}
		})
		after, err := f.Show()
		if err != nil || result["isError"] != true || forms != 1 || after.Revision != concurrent.Revision || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DISMISS" {
			t.Fatal("stale native response overwrote concurrent decision", result, err)
		}
	})
	t.Run("no findings", func(t *testing.T) {
		root, f, original, verification := terminalReviewSourceFixture(t, true, true, startNativeReviewRun)
		position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
		if err != nil {
			t.Fatal(err)
		}
		result, forms := nativeReviewCallWithForm(t, root, "confirm_control", map[string]any{"candidate": position}, true, modern, func(map[string]any) map[string]any { t.Fatal("empty PASS asked for confirmation"); return nil })
		current, err := f.Show()
		if err != nil || result["isError"] != false || forms != 0 || len(current.PendingAsks) != 0 || strings.Contains(fmt.Sprint(result["content"]), "Original terminal review conclusion") || !strings.Contains(fmt.Sprint(result["structuredContent"].(map[string]any)["run"].(map[string]any)["reviewFeedback"]), "没有待处理意见") {
			t.Fatal("empty PASS did not continue with full feedback", result, err)
		}
	})
}

func TestNativeReviewChoiceTextKeepsOriginalDecisionAndReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, tc := range []struct {
		name, action string
		entries      []string
		accepted     bool
	}{
		{"accept without comment", "accept", []string{"CONFIRM"}, true},
		{"dismiss with original comment", "accept", []string{"DISMISS", "  原话\n保留空白  "}, true},
		{"defer with original comment", "accept", []string{"DEFER", "  原话\n保留空白  "}, true},
		{"dismiss requires comment", "accept", []string{"DISMISS"}, false},
		{"free instruction", "accept", []string{"Please revise the proposal first"}, false},
		{"two decisions", "accept", []string{"CONFIRM", "DEFER"}, false},
		{"cancel with comment", "cancel", []string{"DEFER", "  原话\n保留空白  "}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
			position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
			if err != nil {
				t.Fatal(err)
			}
			var content map[string]any
			result, forms := nativeReviewCallWithForm(t, root, "confirm_control", map[string]any{"candidate": position}, true, true, func(params map[string]any) map[string]any {
				entries := append([]string(nil), tc.entries...)
				for i, entry := range entries {
					for index, choice := range []string{"CONFIRM", "DISMISS", "DEFER"} {
						if entry == choice {
							entries[i] = nativeChoiceSuggestion(t, params, index)
						}
					}
				}
				content = map[string]any{"choice": entries}
				return map[string]any{"action": tc.action, "content": content}
			})
			view := nativeReplyResult(t, result)
			reply := view["userReply"].(map[string]any)
			if forms != 1 || reply["accepted"] != tc.accepted || reply["content"] != string(mustJSON(t, content)) || reply["action"] != tc.action || reply["callId"] != "nested-mcp-call" {
				t.Fatal("raw reply or binding lost", result)
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			finding := current.Review.Actions[0].Candidates[0].Findings[0]
			if tc.accepted {
				if finding.EffectiveDecision != tc.entries[0] || len(current.PendingAsks) != 0 {
					t.Fatal(finding, current.PendingAsks)
				}
			} else if finding.EffectiveDecision != "" || len(current.PendingAsks) != 1 {
				t.Fatal("unaccepted input changed pending", finding, current.PendingAsks)
			}
			if !tc.accepted && tc.action == "accept" && view["boundary"] != "USER_REPLY" {
				t.Fatal("unaccepted input did not return USER_REPLY", result)
			}
			if len(tc.entries) == 2 && tc.entries[0] == "DEFER" || len(tc.entries) == 2 && tc.entries[0] == "DISMISS" {
				if reply["reason"] != tc.entries[1] {
					t.Fatal("original note changed", reply)
				}
			}
			paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, original.RunID, "native-replies"))
			if err != nil || len(paths) != 1 {
				t.Fatal(paths, err)
			}
			var evidence workflowNativeReplyEvidence
			if err := readJSONFileInto(paths[0], &evidence); err != nil || evidence.Content != reply["content"] {
				t.Fatal(evidence, err)
			}
			before := snapshotEngineRunTree(t, root, original.RunID)
			caller := replyRetryCaller(t, current, result, "no output")
			caller.userReply = &workflowUserReply{}
			found, err := recoverWorkflowUserReply(caller, f, root, evidence.RequestID)
			if err != nil || !found || caller.userReply.Content != evidence.Content || caller.userReply.Accepted != tc.accepted || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
				t.Fatal("original reply recovery changed", found, err, caller.userReply)
			}
		})
	}
}

func nativeChoiceSuggestion(t *testing.T, params map[string]any, index int) string {
	t.Helper()
	field := params["requestedSchema"].(map[string]any)["properties"].(map[string]any)["choice"].(map[string]any)
	return field["items"].(map[string]any)["x-openai-suggestions"].([]any)[index].(map[string]any)["const"].(string)
}
