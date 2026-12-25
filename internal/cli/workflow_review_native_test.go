package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func startNativeReviewRun(t *testing.T, root string) *app.Application {
	t.Helper()
	return startAdmittedEngineRunWithProviders(t, root, []string{"codex"})
}

func startNativeReviewRepository(t *testing.T, root string) *app.Application {
	t.Helper()
	writeWriterRequirement(t, root)
	cliStartRepo(t, root)
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	return startAdmittedEngineRunWithProviders(t, root, []string{"codex"}, base)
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

// The original owner ledger records an unmetered controlling conversation;
// protocol snapshots derive Ask tokens from that new persisted revision.
func assertNativeReviewAccountingOnly(t *testing.T, f *app.Application, before, after app.Run, state *workflow.State) {
	t.Helper()
	if before.Cost == nil || before.Cost.Owner != nil {
		t.Fatal("fixture must begin before the controlling conversation is recorded", before.Cost)
	}
	owner := workflow.OwnerCost{Source: workflow.CostUnavailable, Reason: "additional controlling conversation has no bound usage interval", UnmeteredSession: feedbackParent}
	expectedCost := *before.Cost
	expectedCost.Owner = &owner
	expected := before
	expected.Cost, expected.Revision = &expectedCost, before.Revision+1
	expected.PendingAsks = append([]app.PendingAskFace(nil), before.PendingAsks...)
	for i, ask := range before.PendingAsks {
		token, err := (workflow.Snapshot{Revision: expected.Revision, State: state}).Freshness(workflow.RequestID(ask.RequestID))
		if err != nil {
			t.Fatal("original pending request lost its current token", err)
		}
		expected.PendingAsks[i].Token = token
		if decision, err := recordedUserDecision(f, ask.RequestID); err != nil || decision != nil {
			t.Fatal("unsubmitted native answer became an original decision", decision, err)
		}
	}
	expectedState := *state
	expectedState.Cost = &expectedCost
	if !bytes.Equal(mustJSON(t, expected), mustJSON(t, after)) || !bytes.Equal(mustJSON(t, expectedState), mustJSON(t, nativeConsumerState(t, f))) {
		t.Fatalf("native refusal changed facts beyond the original owner cost and revision/token: expected=%s actual=%s", mustJSON(t, expected), mustJSON(t, after))
	}
}

func assertNativeReviewConfiguredRoute(t *testing.T, run app.Run) {
	t.Helper()
	if !run.Review.RouteConfirmed || run.Review.Topology == nil || run.Review.Topology.Decision != "no-split" ||
		len(run.PendingAsks) != 0 || run.Next.Kind == workflow.KindAsk {
		t.Fatalf("review did not continue on the configured single workspace: status=%s revision=%d topology=%+v next=%+v asks=%+v", run.Status, run.Revision, run.Review.Topology, run.Next, run.PendingAsks)
	}
}

// The real workflow MCP server and original app own protocol and state;
// this host peer supplies only the original elicitation response.
func nativeReviewCall(t *testing.T, root, name string, arguments map[string]any, capability bool, reply func(map[string]any) map[string]any, callers ...IO) (map[string]any, int) {
	if len(callers) != 0 {
		return nativeReviewCallWithForm(t, root, name, arguments, capability, false, reply, &callers[0])
	}
	return nativeReviewCallWithForm(t, root, name, arguments, capability, false, reply)
}

func nativeReviewCallWithForm(t *testing.T, root, name string, arguments map[string]any, capability, modern bool, reply func(map[string]any) map[string]any, callers ...*IO) (map[string]any, int) {
	t.Helper()
	runID := ""
	f, selected, err := testIO().selectWorkflowRun(root, &runID, 0, io.Discard)
	if err != nil || !selected || f == nil {
		t.Fatal("original review run is unavailable", err)
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if name == "confirm_control" {
		paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, current.RunID, "control"))
		if err != nil {
			t.Fatal(err)
		}
		position := arguments["candidate"].(int)
		var candidate app.ControlCandidate
		if err := readJSONFileInto(paths[position-1], &candidate); err != nil {
			t.Fatal(err)
		}
		if candidate.Event.Observation == nil || candidate.Event.Observation.Review == nil {
			t.Fatal("fixture may only admit original reviewer facts before output")
		}
		_, current, err = f.SubmitControl(host.Call{}, candidate, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	var originalCaller IO
	caller := &originalCaller
	if len(callers) != 0 {
		caller = callers[0]
	} else {
		originalCaller = reviewPresentedCaller(t, current)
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
		code := Run("formal-gates", []string{"workflow", "serve", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdin: input, Stdout: output, Stderr: &stderr})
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
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-11-25", "capabilities": capabilities, "clientInfo": map[string]any{"name": "codex-mcp-client"},
	}}); err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	pending, findingErr := reviewFindingsInReportOrder(current)
	requestID := 1
	call := func(name string, arguments map[string]any) {
		t.Helper()
		requestID++
		if name == "drive" {
			arguments["source"] = map[string]string{"transport": "codex-code-mode"}
		} else {
			arguments["presentation"] = caller.presentation
		}
		if err := encoder.Encode(map[string]any{"id": requestID, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": caller.nativeMetadata}}); err != nil {
			t.Fatal(err)
		}
	}
	call(name, arguments)
	forms := 0
	displayed := name == "drive" && arguments["reply"] != nil
	var formID any
	formCancelled := false
	var result map[string]any
	for {
		frame = nil
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == nil {
			if frame["id"] != float64(requestID) {
				t.Fatal("wrong original tool response", frame)
			}
			result = frame["result"].(map[string]any)
			prepared := replyText(t, result)
			work := replyWork(prepared)
			if name == "drive" && forms == 0 && !displayed && len(work) != 0 && work[0].kind == app.WorkShow {
				task := work[0]
				reply := map[string]any{"item": task.item}
				if strings.Contains(task.message, "reply.fix") {
					if arguments["reply"] != nil {
						t.Fatal("重复询问改法", task)
					}
					reply["fix"] = "Add the missing command example and cancellation description."
				} else {
					body := task.text
					if findingErr != nil || len(pending) != 1 || !strings.Contains(body, pending[0].finding.Evidence.ActualError) || !strings.Contains(body, pending[0].finding.Evidence.DeferralImpact) {
						t.Fatal("展示的意见缺少原始问题和影响", body, findingErr)
					}
					displayed = true
				}
				arguments["reply"] = reply
				call(name, arguments)
				continue
			}
			if forms == 0 && !displayed && strings.HasPrefix(prepared, "confirmation:") {
				body := quotedText(prepared)
				if findingErr != nil || len(pending) != 1 {
					t.Fatal("MCP preparation lost its original finding", pending, findingErr)
				}
				finding := pending[0].finding.Evidence
				for _, detail := range []string{finding.Title, finding.ActualError, finding.DeferralImpact} {
					if detail != "" && !strings.Contains(body, detail) {
						t.Fatal("MCP preparation omitted original finding context", body)
					}
				}
				owner, err := workflowCaller(*caller)
				if err != nil {
					t.Fatal(err)
				}
				recordConfirmationProof(t, current, owner, name, prepared)
				displayed = true
				call(name, arguments)
				continue
			}
			break
		}
		if frame["method"] == "notifications/cancelled" {
			params, ok := frame["params"].(map[string]any)
			if !ok || frame["id"] != nil || formID == nil || params["requestId"] != formID || formCancelled {
				t.Fatal("cancellation lost its original form identity", frame)
			}
			formCancelled = true
			continue
		}
		method := "elicitation/create"
		if !capability {
			method = "openai/elicitation/create"
		}
		if frame["method"] != method || !capability && !modern {
			t.Fatal("unexpected host request", frame)
		}
		if frame["id"] == nil || frame["id"] == formID {
			t.Fatal("native form has no distinct request identity", frame)
		}
		formID, formCancelled = frame["id"], false
		forms++
		params := frame["params"].(map[string]any)
		message := params["message"].(string)
		title, summary, full := strings.Cut(message, "\n\n")
		schema := params["requestedSchema"].(map[string]any)
		properties := schema["properties"].(map[string]any)
		if findingErr != nil || len(pending) != 1 || !displayed {
			t.Fatal("native form opened without the original displayed finding", findingErr)
		}
		if params["mode"] != "form" || !full || title == "" || strings.ContainsAny(title+summary, "\r\n") || utf8.RuneCountInString(title) > 12 || utf8.RuneCountInString(summary) > 48 {
			t.Fatal("not a bounded semantic native form", params)
		}
		if summary != "勾选的会采纳，不勾选的不采纳。" {
			t.Fatal("native form did not say what checking an item does", params)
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
					for _, detail := range []string{finding.Evidence.ActualError, finding.Evidence.DeferralImpact} {
						if detail != "" && strings.Contains(message, detail) {
							t.Fatal("native decision form repeated the original body", params)
						}
					}
				}
			}
		}
		item, _ := properties[workflowReviewField(0)].(map[string]any)
		note, _ := properties["note"].(map[string]any)
		if len(properties) != 2 || len(schema["required"].([]any)) != 0 || item["type"] != "boolean" || item["default"] != true || item["title"] != pending[0].title() || note["type"] != "string" {
			t.Fatal("single review form must contain its preselected item and one optional note", schema)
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

func nativeReviewAnswer(_ map[string]any, action, choice, note string) map[string]any {
	content := map[string]any{workflowReviewField(0): choice == "CONFIRM"}
	if note != "" {
		content["note"] = note
	}
	return map[string]any{"action": action, "content": content}
}

func TestNativeReviewFactAcceptanceUsesActualDisposition(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, choice := range []string{"CONFIRM", "DISMISS"} {
		t.Run(choice, func(t *testing.T) {
			root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
			_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
			if err != nil {
				t.Fatal(err)
			}
			const action = "accept"
			const note = "  Actual native host response\n保留原话  "
			var content any
			var bound app.ReviewCandidateFace
			var request string
			result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(params map[string]any) map[string]any {
				current, err := f.Show()
				if err != nil || len(current.ReviewVerifications) != 0 || len(current.PendingAsks) != 1 || current.PendingAsks[0].Control != workflow.ControlReviewFindingDecision || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
					t.Fatal("operator facts preselected user disposition", err)
				}
				bound = current.Review.Actions[0].Candidates[0]
				request = current.PendingAsks[0].RequestID
				answer := nativeReviewAnswer(params, action, choice, note)
				content = answer["content"]
				return answer
			})
			if result["isError"] != false || forms != 1 {
				t.Fatal("native disposition not accepted", result, forms)
			}
			reopened, err := testDependencies().Open(root, original.RunID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := reopened.Show()
			if err != nil {
				t.Fatal(err)
			}
			before, after := bound, current.Review.Actions[0].Candidates[0]
			finding := after.Findings[0]
			if after.ResultDigest != before.ResultDigest || after.DispatchID != before.DispatchID || after.RequirementRevision != before.RequirementRevision || finding.Digest != before.Findings[0].Digest || !reflect.DeepEqual(before.Findings[0].Evidence, finding.Evidence) || finding.EffectiveDecision != choice || finding.Revised {
				t.Fatal("actual content or original binding changed", finding)
			}
			decision, err := recordedUserDecision(reopened, request)
			if err != nil || decision == nil || decision.Review == nil || decision.Review.Correction == nil || decision.Review.Correction.Decision != choice || decision.Review.Correction.Reason == note {
				t.Fatal("original review request was not accepted as chosen", decision, err)
			}
			wantInput := workflow.ControlUserInput{Session: feedbackParent, Choice: "review-findings", Text: note, Action: action, ContentDigest: definition.Digest(mustJSON(t, content))}
			if decision.UserInput == nil || *decision.UserInput != wantInput {
				t.Fatalf("decision lost the original native input: got %+v, want %+v", decision.UserInput, wantInput)
			}
			replies := recordedUserReplies(t, reopened)
			if len(replies) != 1 || replies[0].RequestID != request || replies[0].EventID != decision.EventID || !replies[0].Accepted ||
				replies[0].Action != action || replies[0].Choice != "review-findings" || replies[0].Reason != note || replies[0].Content != string(mustJSON(t, content)) {
				t.Fatal("original native reply lost its content or accepted decision", replies)
			}
			if choice == "DISMISS" {
				assertNativeReviewConfiguredRoute(t, current)
			} else if len(userDecisions(current)) != 0 {
				t.Fatal("adopted finding invented another pending decision", current.PendingAsks)
			}
			text := replyText(t, result)
			if showTask(t, text).text != note {
				t.Fatal("the reply lost what the user wrote", text)
			}
			if strings.Contains(text, "Original terminal review conclusion") || after.Message != before.Message || after.Message != "Original terminal review conclusion" {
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
		for _, delivery := range []string{"undelivered", "delivered"} {
			t.Run(action+"/"+delivery, func(t *testing.T) {
				nativeReviewHome(t)
				root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
				_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
				if err != nil {
					t.Fatal(err)
				}
				const note = "  precise original comment\nwith whitespace  "
				var content any
				result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(params map[string]any) map[string]any {
					choice := ""
					if action == "accept" {
						choice = "CONFIRM"
					}
					answer := nativeReviewAnswer(params, action, choice, note)
					content = answer["content"]
					return answer
				})
				replies := recordedUserReplies(t, f)
				if len(replies) != 1 || forms != 1 || result["isError"] != (action == "cancel") || !strings.Contains(replyText(t, result), note) {
					t.Fatal("single-step form lost its actual response", result, forms)
				}
				reply := replies[0]
				if reply.Accepted != (action == "accept") || reply.Action != action || reply.Content != string(mustJSON(t, content)) {
					t.Fatal("the saved response changed", reply)
				}
				paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, original.RunID, workflowRepliesPayload))
				if err != nil || len(paths) != 1 {
					t.Fatal("single-step form did not retain exactly one response", paths, err)
				}
				var saved workflowUserReply
				if err := readJSONFileInto(paths[0], &saved); err != nil || saved.RunID != original.RunID || saved.RequestID != reply.RequestID || saved.Action != action || saved.Content != reply.Content || saved.Reason != note {
					t.Fatal("saved response lost form content", saved, err)
				}
				decision, err := recordedUserDecision(f, saved.RequestID)
				if err != nil {
					t.Fatal(err)
				}
				if action == "accept" {
					if decision == nil || decision.EventID != reply.EventID || decision.UserInput.Action != action || decision.UserInput.Text != saved.Reason {
						t.Fatal("accepted decision was not bound to the original form", decision)
					}
				} else if decision != nil {
					t.Fatal("cancelled form created a decision", decision)
				}
				current, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				caller := replyRetryCaller(t, current)
				caller.userReply = &workflowUserReply{}
				before := snapshotEngineRunTree(t, root, original.RunID)
				if delivery == "delivered" {
					if err := acknowledgeWorkflowReply(caller, f, workflowReplySource(saved)["replyDigest"]); err != nil {
						t.Fatal(err)
					}
				}
				found, err := resumeWorkflowUserReply(caller, f, root, original.RunID)
				if err != nil {
					t.Fatal("recovery failed", err)
				}
				for path, body := range before {
					if snapshotEngineRunTree(t, root, original.RunID)[path] != body {
						t.Fatal("recovery changed the original facts", path)
					}
				}
				if delivery == "delivered" {
					if found {
						t.Fatal("a presented native reply was repeated", caller.userReply)
					}
				} else {
					expected := reply
					recovered, recoverErr := pendingWorkflowUserReply(f, root, original.RunID)
					if !found || recoverErr != nil || recovered == nil || !bytes.Equal(mustJSON(t, recovered), mustJSON(t, expected)) ||
						(caller.userReply.RunID != "") != expected.hasPendingControl() {
						t.Fatal("recovery did not return the exact original reply", found, caller.userReply, expected)
					}
				}
			})
		}
	}
}

func TestNativeReviewDriveCancelsOnceAndResumesOriginalAsk(t *testing.T) {
	nativeReviewCancellationAndResume(t, false, "cancel")
}
func TestNativeReviewChoiceTextCancelsOnceAndResumesOriginalAsk(t *testing.T) {
	nativeReviewCancellationAndResume(t, true, "cancel")
}

func TestNativeReviewEmptyDeclinePreservesOriginalAsk(t *testing.T) {
	nativeReviewCancellationAndResume(t, false, "decline")
}

// A form without the user's answer is told once, with the call that asks again.
const unansweredDriveText = "宿主没有返回用户的选择，决定未提交，原待办保留。再次调用 drive，程序会重新打开表单。"

func nativeReviewCancellationAndResume(t *testing.T, modern bool, action string) {
	t.Helper()
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRepository)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	beforeState := nativeConsumerState(t, f)
	originalCaller := reviewPresentedCaller(t, run)
	result, forms := nativeReviewCallWithForm(t, root, "drive", map[string]any{}, !modern, modern, func(map[string]any) map[string]any {
		return map[string]any{"action": action, "content": nil}
	}, &originalCaller)
	current, err := f.Show()
	if err != nil || result["isError"] != false || forms != 1 {
		t.Fatal("cancellation repeated or changed original Ask", result, forms, err)
	}
	assertNativeReviewAccountingOnly(t, f, run, current, beforeState)
	if action == "decline" {
		if replyText(t, result) != unansweredDriveText || len(recordedUserReplies(t, f)) != 0 {
			t.Fatal("empty decline was recorded as the user's answer or did not say why the decision waits", result)
		}
	}
	beforeDecision := current
	caller := reviewReplyRetryCaller(t, current, replyText(t, result))
	caller.presentation = originalCaller.presentation
	args := map[string]any{}
	if action == "cancel" {
		reopen := reopenDecisionReply(t, replyText(t, result), "")
		ordinary, count := nativeReviewCallWithForm(t, root, "drive", map[string]any{}, !modern, modern, func(map[string]any) map[string]any {
			t.Fatal("drive reopened a closed decision")
			return nil
		}, &caller)
		if count != 0 || ordinary["isError"] != false || !reflect.DeepEqual(reopenDecisionReply(t, replyText(t, ordinary), ""), reopen) {
			t.Fatal("closed question did not survive delivery", ordinary)
		}
		args["reply"] = reopen
	}
	result, forms = nativeReviewCallWithForm(t, root, "drive", args, !modern, modern, func(params map[string]any) map[string]any {
		return nativeReviewAnswer(params, "accept", "DISMISS", "Continue from the same original Ask")
	}, &caller)
	current, err = f.Show()
	if err != nil || result["isError"] != false || forms != 1 {
		t.Fatal("original disposition did not continue to the updated feedback boundary", forms, current.Revision, run.Revision, result, err)
	}
	decision, err := recordedUserDecision(f, run.PendingAsks[0].RequestID)
	if err != nil || decision == nil || decision.Revision != beforeDecision.Revision+1 || decision.Review == nil || decision.Review.Correction == nil || decision.Review.Correction.Decision != "DISMISS" {
		t.Fatal("original request was not dismissed once at its current revision", decision, err)
	}
	assertNativeReviewConfiguredRoute(t, current)
	finding := current.Review.Actions[0].Candidates[0].Findings[0]
	originalFinding := run.Review.Actions[0].Candidates[0].Findings[0]
	if finding.EffectiveDecision != "DISMISS" || decision.UserInput == nil || decision.UserInput.Text != "Continue from the same original Ask" || finding.Digest != originalFinding.Digest || !reflect.DeepEqual(finding.Evidence, originalFinding.Evidence) || finding.Revised {
		t.Fatal("original native disposition changed reviewer evidence or invented a revision", finding)
	}
	if strings.Contains(replyText(t, result), "Original terminal review conclusion") || current.RunID != original.RunID {
		t.Fatal("settled report repeated or original run changed", result)
	}
	for _, ask := range current.PendingAsks {
		if ask.Control == workflow.ControlReviewFindingDecision || ask.RequestID == run.PendingAsks[0].RequestID {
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
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
	if err != nil {
		t.Fatal(err)
	}
	result, forms := nativeReviewCall(t, root, "confirm_control", map[string]any{"candidate": position}, true, func(params map[string]any) map[string]any {
		return nativeReviewAnswer(params, "accept", "CONFIRM", "")
	})
	current, err := f.Show()
	if err != nil || result["isError"] != false || forms != 1 {
		t.Fatal("acceptance incorrectly required a written comment", result, forms, err)
	}
	finding := current.Review.Actions[0].Candidates[0].Findings[0]
	if finding.EffectiveDecision != "CONFIRM" || finding.DecisionReason != "" || finding.Revised || len(userDecisions(current)) != 0 {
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
		userReply  bool
	}{
		{"empty permission acceptance", true, map[string]any{"action": "accept"}, false},
		{"unoffered choice", true, map[string]any{"action": "accept", "content": map[string]any{workflowReviewField(0): "approve"}}, true},
		{"unoffered item", true, map[string]any{"action": "accept", "content": map[string]any{workflowReviewField(1): true}}, true},
		{"no native form capability", false, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, f, _, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
			_, before, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil {
				t.Fatal(err)
			}
			beforeState := nativeConsumerState(t, f)
			result, forms := nativeReviewCall(t, root, "drive", map[string]any{}, test.capability, func(map[string]any) map[string]any {
				return test.response
			})
			after, err := f.Show()
			if err != nil || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
				t.Fatal("invalid host response bypassed original decision", result["isError"], forms, err)
			}
			assertNativeReviewAccountingOnly(t, f, before, after, beforeState)
			if !test.capability {
				text := replyText(t, result)
				problem, _, _ := strings.Cut(text, "----- 正文开始 -----")
				body := quotedText(text)
				original := before.Review.Actions[0].Candidates[0].Findings[0].Evidence
				if result["isError"] != false || forms != 0 ||
					!strings.Contains(body, original.Title) || !strings.Contains(body, original.DeferralImpact) ||
					len(replyWork(text)) != 0 || len(recordedUserReplies(t, f)) != 0 || !strings.Contains(problem, "用户") || !strings.Contains(problem, "专用窗口") {
					t.Fatal("未保留仅由用户在专用窗口处置的原审查意见", result, forms)
				}
				return
			}
			text, replies := replyText(t, result), recordedUserReplies(t, f)
			if result["isError"] != false || forms != 1 {
				t.Fatal("invalid host response bypassed original decision", result["isError"], forms, err)
			}
			if !test.userReply {
				if text != unansweredDriveText || len(replies) != 0 {
					t.Fatal("an acceptance without the form's fields was recorded as the user's answer", replies, text)
				}
				return
			}
			if len(replies) != 1 || replies[0].Accepted || replies[0].RequestID != before.PendingAsks[0].RequestID || replies[0].Content != string(mustJSON(t, test.response["content"])) ||
				!strings.Contains(text, "整组未提交") || !strings.HasSuffix(text, "原待办保留。再次调用 drive，程序会重新打开表单。") {
				t.Fatal("unaccepted reply lost its original response or how to answer again", replies, text)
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
		if _, _, err := f.SubmitControl(host.Call{}, verification, nil); err != nil {
			t.Fatal(err)
		}
		var concurrent app.Run
		var concurrentState *workflow.State
		var original app.ControlCandidate
		var accepted workflow.Acceptance
		result, forms := nativeReviewCallWithForm(t, root, "drive", map[string]any{}, true, modern, func(params map[string]any) map[string]any {
			candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "DISMISS", Reason: "Another real user disposed this original finding"})
			if err != nil {
				t.Fatal(err)
			}
			original = candidate
			accepted, concurrent, err = f.SubmitUserControl(host.Call{}, candidate, func(any) error {
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			concurrentState = nativeConsumerState(t, f)
			concurrent, err = f.Show()
			if err != nil {
				t.Fatal(err)
			}
			assertNativeReviewConfiguredRoute(t, concurrent)
			return nativeReviewAnswer(params, "accept", "CONFIRM", "This response is stale")
		})
		after, err := f.Show()
		if err != nil || forms != 1 || !reflect.DeepEqual(after.Review, concurrent.Review) || !reflect.DeepEqual(after.Cost, concurrent.Cost) || after.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DISMISS" {
			t.Fatal("stale native response overwrote concurrent decision", result, err)
		}
		recorded, exists, err := f.RecordedControl(original)
		if err != nil || !exists || !reflect.DeepEqual(recorded, accepted) {
			t.Fatal("stale response replaced the other user's original acceptance", recorded, accepted, err)
		}
		assertNativeReviewConfiguredRoute(t, after)
		state := nativeConsumerState(t, f)
		if !bytes.Equal(mustJSON(t, state), mustJSON(t, concurrentState)) {
			t.Fatalf("stale response changed the other user's complete accepted state: before=%s after=%s", mustJSON(t, concurrentState), mustJSON(t, state))
		}
	})
	t.Run("no findings", func(t *testing.T) {
		root, f, original, verification := terminalReviewSourceFixture(t, true, true, startNativeReviewRun)
		_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
		if err != nil {
			t.Fatal(err)
		}
		result, forms := nativeReviewCallWithForm(t, root, "confirm_control", map[string]any{"candidate": position}, true, modern, func(map[string]any) map[string]any {
			t.Fatal("empty PASS asked for confirmation")
			return nil
		})
		current, err := f.Show()
		if err != nil || result["isError"] != false || forms != 0 || strings.Contains(replyText(t, result), "Original terminal review conclusion") {
			t.Fatal("empty PASS did not continue on its own", result, err)
		}
		assertNativeReviewConfiguredRoute(t, current)
	})
}

func TestNativeReviewChoiceTextKeepsOriginalDecisionAndReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, tc := range []struct {
		name, action string
		note         string
		decision     string
		accepted     bool
	}{
		{"accept without comment", "accept", "", "CONFIRM", true},
		{"dismiss with original comment", "accept", "  原话\n保留空白  ", "DISMISS", true},
		{"dismiss without comment", "accept", "", "DISMISS", true},
		{"cancel with comment", "cancel", "  原话\n保留空白  ", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, f, original, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
			_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, original.RunID, "control"), verification)
			if err != nil {
				t.Fatal(err)
			}
			var content any
			result, forms := nativeReviewCallWithForm(t, root, "confirm_control", map[string]any{"candidate": position}, true, true, func(params map[string]any) map[string]any {
				answer := nativeReviewAnswer(params, tc.action, tc.decision, tc.note)
				content = answer["content"]
				return answer
			})
			originals, err := readPendingWorkflowUserReplies(root, original.RunID, false)
			if err != nil || len(originals) != 1 || forms != 1 {
				t.Fatal("missing original native answer", forms, originals, err)
			}
			saved := originals[0]
			if saved.Content != string(mustJSON(t, content)) || saved.Action != tc.action || saved.Reason != tc.note {
				t.Fatal("raw reply or binding lost", saved)
			}
			replies := recordedUserReplies(t, f)
			if len(replies) != 1 || replies[0].Accepted != tc.accepted || tc.note != "" && !strings.Contains(replyText(t, result), tc.note) {
				t.Fatal("the reply lost the original answer or its acceptance", replies, replyText(t, result))
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			finding := current.Review.Actions[0].Candidates[0].Findings[0]
			if tc.accepted {
				if finding.EffectiveDecision != tc.decision {
					t.Fatal(finding, current.PendingAsks)
				}
				decision, err := recordedUserDecision(f, saved.RequestID)
				if err != nil || decision == nil || decision.Review == nil || decision.Review.Correction == nil || decision.Review.Correction.Decision != tc.decision {
					t.Fatal("original review decision was not accepted", decision, err)
				}
				if decision.Review.Correction.Reason != "" || finding.DecisionReason != "" {
					t.Fatal("the program wrote a reason the user did not give", decision.Review.Correction, finding.DecisionReason)
				}
				wantInput := workflow.ControlUserInput{Session: feedbackParent, Choice: "review-findings", Text: tc.note, Action: tc.action, ContentDigest: definition.Digest(mustJSON(t, content))}
				if decision.UserInput == nil || *decision.UserInput != wantInput {
					t.Fatalf("decision lost the optional native input: got %+v, want %+v", decision.UserInput, wantInput)
				}
				if tc.decision == "DISMISS" {
					assertNativeReviewConfiguredRoute(t, current)
				} else if len(userDecisions(current)) != 0 {
					t.Fatal("adopted finding invented another pending decision", current.PendingAsks)
				}
			} else if finding.EffectiveDecision != "" || len(current.PendingAsks) != 1 {
				t.Fatal("unaccepted input changed pending", finding, current.PendingAsks)
			}
			before := snapshotEngineRunTree(t, root, original.RunID)
			caller := replyRetryCaller(t, current)
			caller.userReply = &workflowUserReply{}
			found, err := resumeWorkflowUserReply(caller, f, root, original.RunID)
			recovered, recoverErr := pendingWorkflowUserReply(f, root, original.RunID)
			if err != nil || recoverErr != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
				t.Fatal("recovery changed the original response", err, recoverErr)
			}
			if tc.note == "" {
				if found || recovered != nil {
					t.Fatal("a settled choice without a comment was replayed", recovered)
				}
				return
			}
			if !found || recovered == nil || recovered.Content != saved.Content || recovered.Accepted != tc.accepted || caller.userReply.RunID != "" {
				t.Fatal("original reply recovery changed", found, err, caller.userReply)
			}
		})
	}
}
