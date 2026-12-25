package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/settings"
)

func TestDesktopNativeFormHandsQueuedAnswerToOriginalController(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	t.Setenv("CODEX_HOME", filepath.Join(os.Getenv("USERPROFILE"), ".codex"))
	root := testkit.ShortRoot(t)
	f := startAdmittedEngineRunForOwner(t, root, host.Codex, app.OwnerBinding{Session: feedbackParent}, nil)
	run, _, _ := workflowRecoveryChoices(t, f)
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, app.EngineNamespace, run.RunID)
	question := func(session, message string) string {
		t.Helper()
		job := filepath.Join(directory, "jobs", session)
		request := workBuddyFormRequest(session, message)
		writeLiveNativePendingCLI(t, host.WorkBuddy, filepath.Join(job, "interaction-pending.json"), string(mustJSON(t, []any{request})))
		return filepath.Join(job, "interaction-answer.json")
	}
	const departure, destination = "从哪个码头出发？", "在哪个码头下船？"
	first := question("departure", departure)
	permission := filepath.Join(directory, "jobs", "permission")
	writeLiveNativePendingCLI(t, "dsh", filepath.Join(permission, "interaction-pending.json"), `[{
		"connection":1,"request_id":"inspect","status":"pending","method":"session/request_permission",
		"toolCall":{"toolCallId":"inspect-file","title":"Read","rawInput":{"path":"notes.txt"}},
		"options":[{"optionId":"allow","kind":"allow_once","name":"Allow once"}]}]`)
	caller := codexControllerCall(t, f, feedbackParent)
	codeMode := map[string]any{"itemId": caller.ItemID, "callId": caller.CallID,
		"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	desktop := map[string]any{"threadId": caller.Session}
	source := map[string]string{"transport": host.CodexCodeModeTransport}
	request, read, send, finish := desktopConfirmationWire(t, root, admission.Target)
	call := func(id int, name string, args, meta map[string]any) {
		request(id, "tools/call", map[string]any{"name": name, "arguments": args, "_meta": meta})
	}
	drive := map[string]any{"run": 1, "source": source}
	display := func(id int, message string) (string, string) {
		t.Helper()
		call(id, "drive", drive, codeMode)
		card := nativeConfirmationReply(t, read(), id, false)
		meta, _ := card["_meta"].(map[string]any)
		presentation, _ := meta[workflowConfirmationMetadata].(map[string]any)
		body, _ := presentation["body"].(string)
		if !strings.Contains(body, message) {
			t.Fatal("drive did not show the original question", body, replyText(t, card))
		}
		continuation := waitedConfirmation(t, card)
		receipt, _ := presentation["receipt"].(string)
		token := continuation.Token
		if continuation.RunID != run.RunID || token == "" || receipt == "" || token == receipt {
			t.Fatal("the controller lost the original run or received the display receipt", continuation)
		}
		return receipt, token
	}
	answer := func(id int, message, action, want string) string {
		t.Helper()
		receipt, token := display(id, message)
		call(id+1, workflowConfirmationReceiptTool, map[string]any{"receipt": receipt}, desktop)
		form := read()
		params, _ := form["params"].(map[string]any)
		if form["method"] != "elicitation/create" || params["message"] != workerInputFormTitle || params["mode"] != "form" {
			t.Fatal("the display did not open its own native form", form)
		}
		reply := map[string]any{"action": action}
		if action == "accept" {
			reply["content"] = map[string]any{"choice": "2"}
		} else if action == "decline" {
			reply["content"] = map[string]any{}
		}
		send(map[string]any{"id": form["id"], "result": reply})
		if message == departure && action == "cancel" {
			// A permission can be queued by the same relay that dismissed the form.
			prompt := read()
			params, _ := prompt["params"].(map[string]any)
			if prompt["method"] != "elicitation/create" || params["message"] != "提交权限决定「Allow once」（请求 inspect） · Read · notes.txt" {
				t.Fatal("expected the independent permission", prompt)
			}
			send(map[string]any{"id": prompt["id"], "result": map[string]any{"action": "accept", "content": map[string]any{}}})
		}
		callback := nativeConfirmationReply(t, read(), id+1, false)
		meta, _ := callback["_meta"].(map[string]any)
		if meta[workflowConfirmationMetadata] != nil || callback["structuredContent"] != nil {
			t.Fatal("the display callback claimed another display or dispatchable work")
		}
		// The answer can arrive between two controller polls.
		call(id+2, "worker", map[string]any{"operation": "record", "root": root, "runId": run.RunID, "source": source,
			"arguments": map[string]any{"confirmationContinuation": token}}, codeMode)
		result := confirmationOutcome(t, nativeConfirmationReply(t, read(), id+2, false))
		if result.Status != want {
			t.Fatalf("%s returned %v to the original controller, want %s", action, result.Status, want)
		}
		if want == "pending" && result.Text != replyText(t, callback) {
			t.Fatal("the controller lost the callback’s pending work", result.Text, replyText(t, callback))
		}
		return result.Text
	}
	closed := answer(2, departure, "cancel", "pending")
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatal("closing the form submitted a reply", err)
	}
	var allowed map[string]any
	if err := readJSONFileInto(filepath.Join(permission, "interaction-answer.json"), &allowed); err != nil ||
		allowed["request_id"] != "inspect" || allowed["option"] != "allow" || allowed["cancel"] != false {
		t.Fatal("permission was not queued independently", allowed, err)
	}
	drive = map[string]any{"root": root, "source": source, "reply": reopenDecisionReply(t, closed, run.RunID)}
	checkAnswer := func(path, requestID string) {
		t.Helper()
		var saved map[string]any
		if err := readJSONFileInto(path, &saved); err != nil || saved["request_id"] != requestID || saved["connection"] != float64(7) || saved["option"] != "accept" ||
			saved["answers"].(map[string]any)["choice"] != "西岸" {
			t.Fatal("the original answer was not queued", saved, err)
		}
	}
	second := question("destination", destination)
	answer(6, departure, "accept", "accepted")
	checkAnswer(first, "elic_transport_departure")
	drive = map[string]any{"root": root, "source": source, "continuation": run.RunID}
	answer(9, destination, "decline", "accepted")
	var declined map[string]any
	if err := readJSONFileInto(second, &declined); err != nil || declined["request_id"] != "elic_transport_destination" || declined["connection"] != float64(7) ||
		declined["option"] != "decline" || declined["answers"] != nil {
		t.Fatal("the original decline was not queued", declined, err)
	}
	const transfer, arrival = "在哪个码头转船？", "返程在哪个码头下船？"
	dismissed := question("connection", transfer)
	next := question("return", arrival)
	answer(12, transfer, "cancel", "resume")
	if _, err := os.Stat(next); !os.IsNotExist(err) {
		t.Fatal("closing a form answered the next question", err)
	}
	answer(15, arrival, "accept", "accepted")
	checkAnswer(next, "elic_transport_return")
	if _, err := os.Stat(dismissed); !os.IsNotExist(err) {
		t.Fatal("the dismissed question received an answer", err)
	}
	finish()
	request, read, _, finish = desktopConfirmationWire(t, root, admission.Target)
	defer finish()
	resumed := writeCodexControllerCell(t, f, caller.Session, "resumed-controller-cell", host.CodexWorkerCell(`"{}"`))
	codeMode["itemId"], codeMode["callId"] = resumed.ItemID, resumed.CallID
	display(18, run.RecoveryRecords[0].InterruptionReason)
}

func TestDesktopReviewCallbackHandsOffToOriginalController(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, scenario := range []struct{ name, choice, note string }{
		{"accept", "CONFIRM", "任意说明"},
		{"dismiss", "DISMISS", "任意说明"},
		{"invalid", "", "仅说明"},
		{"reconnect", "DISMISS", ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			nativeReviewHome(t)
			start := func(t *testing.T, root string) *app.Application {
				home, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
				name, err := settings.SaveConfiguration(root, home, "project", "验收路线", settings.DefaultConfigurationName, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, err = settings.EditConfiguration(root, home, "project", name, nil, func(config *settings.Configuration) error {
					config.Execution = map[string]settings.ExecutionChoice{
						"product-review":  {Provider: "zcode"},
						"start-readiness": {Provider: "codex", Model: "original-reviewer", ReasoningEffort: "high"},
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = settings.UseConfiguration(root, home, "project", name, nil); err != nil {
					t.Fatal(err)
				}
				return startAdmittedEngineRunForOwner(t, root, "codex", app.OwnerBinding{Session: feedbackParent}, []string{"zcode"})
			}
			root, f, _, verification := terminalReviewSource(t, false, false, start, []review.Finding{{
				Severity: "P2", Title: "补充例子", Message: "The original invocation omits the expected example.",
				NormalPath: "documented command", ActualError: "example omitted", DeferralImpact: "The example remains absent.",
				Locations: []string{"requirements.md"}, SuggestedChange: "Describe the original command with its missing example.",
			}})
			_, original, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil || len(original.PendingAsks) != 1 {
				t.Fatal("fixture lost the original review Ask", err, original.PendingAsks)
			}
			admission, err := installation.ResolveEngineAdmission(root, "")
			if err != nil {
				t.Fatal(err)
			}
			caller := codexControllerCall(t, f, feedbackParent)
			codeMode := map[string]any{"itemId": caller.ItemID, "callId": caller.CallID,
				"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
			desktop := map[string]any{"threadId": caller.Session}
			source := map[string]string{"transport": "codex-code-mode"}
			request, read, send, finish := desktopConfirmationWire(t, root, admission.Target)
			call := func(id int, name string, args, meta map[string]any) {
				request(id, "tools/call", map[string]any{"name": name, "arguments": args, "_meta": meta})
			}
			call(2, "drive", map[string]any{"run": 1, "source": source}, codeMode)
			card := read()["result"].(map[string]any)
			meta, _ := card["_meta"].(map[string]any)
			body, _ := meta[workflowConfirmationMetadata].(map[string]any)
			if body == nil {
				t.Fatal("the completed review did not publish the original card", card["content"])
			}
			continuation := waitedConfirmation(t, card)
			if continuation.RunID != original.RunID || continuation.Token == body["receipt"] {
				t.Fatal("the original controller lost its run or received the App's private receipt", continuation)
			}
			waiting := map[string]any{"operation": "record", "root": root, "runId": original.RunID, "source": source,
				"arguments": map[string]any{"confirmationContinuation": continuation.Token}}
			if scenario.name != "reconnect" {
				call(3, "worker", waiting, codeMode)
			}
			call(4, workflowConfirmationReceiptTool, map[string]any{"receipt": body["receipt"]}, desktop)
			form := read()
			if form["method"] != "elicitation/create" {
				t.Fatal("the App could not open the real form while the original controller waited", form)
			}
			content := map[string]any{}
			schema := form["params"].(map[string]any)["requestedSchema"].(map[string]any)
			item, _ := schema["properties"].(map[string]any)[workflowReviewField(0)].(map[string]any)
			if item["type"] != "boolean" || item["default"] != true {
				t.Fatal("native transport omitted the preselected review item", schema)
			}
			content[workflowReviewField(0)] = scenario.choice == "CONFIRM"
			if scenario.choice == "" {
				content[workflowReviewField(0)] = "unoffered"
			}
			if scenario.note != "" {
				content["note"] = scenario.note
			}
			send(map[string]any{"id": form["id"], "result": map[string]any{"action": "accept", "content": content}})
			projected := map[float64]map[string]any{}
			wantResults := 2
			if scenario.name == "reconnect" {
				wantResults = 1
			}
			for range wantResults {
				frame := read()
				id, ok := frame["id"].(float64)
				if !ok || frame["method"] != nil {
					t.Fatal("the single App callback opened a second form", frame)
				}
				projected[id] = frame["result"].(map[string]any)
			}
			if projected[4]["structuredContent"] != nil {
				t.Fatal("the display callback collected native dispatch for its iframe", projected[4])
			}
			if scenario.choice == "" {
				status := confirmationOutcome(t, projected[3]).Status
				pending, err := f.Show()
				if err != nil || status != "pending" || len(pending.PendingAsks) != 1 || pending.PendingAsks[0].RequestID != original.PendingAsks[0].RequestID {
					t.Fatal("an unoffered value changed the Ask or kept the controller waiting", err, status, pending.PendingAsks)
				}
			} else if scenario.name != "reconnect" && confirmationOutcome(t, projected[3]).Status != "accepted" {
				t.Fatal("a real explicit choice did not return control to Code Mode", projected[3], projected[4])
			}
			if scenario.name == "reconnect" {
				finish()
				request, read, _, finish = desktopConfirmationWire(t, root, admission.Target)
				resumedCaller := writeCodexControllerCell(t, f, caller.Session, "resumed-controller-cell", host.CodexWorkerCell(`"{}"`))
				codeMode["itemId"], codeMode["callId"] = resumedCaller.ItemID, resumedCaller.CallID
			}
			defer finish()
			call(5, "drive", map[string]any{"root": root, "source": source, "continuation": original.RunID}, codeMode)
			resumed := read()
			if resumed["id"] != float64(5) || resumed["method"] != nil {
				t.Fatal("resuming the original run unexpectedly re-opened its native form", resumed)
			}
			result := resumed["result"].(map[string]any)
			if scenario.choice == "" {
				meta, _ := result["_meta"].(map[string]any)
				retry, _ := meta[workflowConfirmationMetadata].(map[string]any)
				if retry == nil {
					t.Fatal("manual reentry did not present the original unanswered Ask", replyText(t, result))
				}
				if retry["receipt"] == body["receipt"] {
					t.Fatal("manual reentry re-used an already consumed display receipt")
				}
			} else if scenario.choice == "DISMISS" {
				operations := replyFacts(t, result).Operations
				if len(operations) == 0 {
					current, err := f.Show()
					t.Fatal("the live controller did not receive technical work", replyText(t, result), current.Next, err)
				}
				operation := originalOperation(t, dispatchedOperations(operations), workflow.ExecutionStart)
				if operation.Ref.RunID != original.RunID || !strings.Contains(operation.Material.ActionID, "review.readiness") ||
					operation.Provider != "codex" || operation.Choice.Model != "original-reviewer" || operation.Choice.ReasoningEffort != "high" {
					t.Fatal("the controller did not receive the original technical reviewer", operation)
				}
			}
		})
	}
}

// waitedConfirmation names the decision a controller waits for after a reply.
func waitedConfirmation(t *testing.T, result map[string]any) *workflowInlineContinuation {
	t.Helper()
	continuation := replyFacts(t, result).NativeContinuation
	if continuation == nil || continuation.Confirmation == nil {
		t.Fatal("the reply left the controller nothing to wait for", result)
	}
	return continuation.Confirmation
}

// confirmationOutcome is what a waiting controller reads about its decision.
func confirmationOutcome(t *testing.T, result map[string]any) (outcome workflowInlineOutcome) {
	t.Helper()
	if err := json.Unmarshal(mustJSON(t, result["structuredContent"]), &outcome); err != nil {
		t.Fatal(err, result)
	}
	return outcome
}

// A control candidate confirmed through the desktop App: the callback only
// admits the user's answer, and the waiting controller receives the work.
func TestControlCandidateCallbackLeavesDispatchToOriginalController(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, action := range []string{"accept", "decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			nativeReviewHome(t)
			root := testkit.ShortRoot(t)
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
			name, err := settings.SaveConfiguration(root, home, "project", "验收路线", settings.DefaultConfigurationName, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := settings.EditConfiguration(root, home, "project", name, nil, func(config *settings.Configuration) error {
				config.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "original-reviewer"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.UseConfiguration(root, home, "project", name, nil); err != nil {
				t.Fatal(err)
			}
			f := startAdmittedEngineRunForOwner(t, root, "codex", app.OwnerBinding{Session: feedbackParent}, nil)
			original, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			node := slices.IndexFunc(original.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "product-review" }) + 1
			request, err := f.PrepareControl(app.ControlInput{Node: node, Reason: "the user asked to continue from product review"})
			if err != nil || request.Event.Request == nil || request.Event.Request.Control != workflow.ControlContinueNode {
				t.Fatal("fixture requires an original node continuation", err)
			}
			position, err := app.SaveOriginalControlCandidate(workflowPayloadDirectory(root, original.RunID, "control"), request)
			if err != nil {
				t.Fatal(err)
			}
			admission, err := installation.ResolveEngineAdmission(root, "")
			if err != nil {
				t.Fatal(err)
			}
			caller := codexControllerCall(t, f, feedbackParent)
			codeMode := map[string]any{"itemId": caller.ItemID, "callId": caller.CallID,
				"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
			desktop := map[string]any{"threadId": caller.Session}
			source := map[string]string{"transport": "codex-code-mode"}
			wire, read, send, finish := desktopConfirmationWire(t, root, admission.Target)
			defer finish()
			call := func(id int, name string, args, meta map[string]any) {
				wire(id, "tools/call", map[string]any{"name": name, "arguments": args, "_meta": meta})
			}
			call(2, "confirm_control", map[string]any{"root": root, "run": 1, "candidate": position, "source": source}, codeMode)
			card := read()["result"].(map[string]any)
			meta, _ := card["_meta"].(map[string]any)
			body, _ := meta[workflowConfirmationMetadata].(map[string]any)
			if body == nil {
				t.Fatal("the candidate did not publish its original card", replyText(t, card))
			}
			continuation, confirmation := replyFacts(t, card).NativeContinuation, waitedConfirmation(t, card)
			if !continuation.ReturnToCaller || confirmation.RunID != original.RunID || confirmation.Token == body["receipt"] {
				t.Fatal("the original controller was not told to wait for this run's confirmation", continuation)
			}
			call(3, "worker", map[string]any{"operation": "record", "root": root, "runId": original.RunID, "source": source,
				"arguments": map[string]any{"confirmationContinuation": confirmation.Token}}, codeMode)
			call(4, workflowConfirmationReceiptTool, map[string]any{"receipt": body["receipt"]}, desktop)
			form := read()
			if form["method"] != "elicitation/create" {
				t.Fatal("the App could not open the original form", form)
			}
			reply := map[string]any{"action": action}
			if action == "accept" {
				reply["content"] = map[string]any{}
			}
			send(map[string]any{"id": form["id"], "result": reply})
			projected := map[float64]map[string]any{}
			for range 2 {
				frame := read()
				id, ok := frame["id"].(float64)
				if !ok || frame["method"] != nil {
					t.Fatal("the callback opened another form", frame)
				}
				projected[id] = frame["result"].(map[string]any)
			}
			if projected[4]["structuredContent"] != nil {
				t.Fatal("the display callback claimed dispatchable work", projected[4])
			}
			outcome := confirmationOutcome(t, projected[3])
			call(5, workflowConfirmationReceiptTool, map[string]any{"receipt": body["receipt"]}, desktop)
			if duplicate := read(); !inactiveDisplayReply(duplicate) {
				t.Fatal("a repeated callback reopened or resubmitted the decision", duplicate)
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			_, recorded, err := f.RecordedControl(request)
			if err != nil {
				t.Fatal(err)
			}
			if action != "accept" {
				if outcome.Status != "pending" || recorded || current.NodeContinuation != nil {
					t.Fatal("a refused form changed the run or released the controller", outcome.Status, recorded)
				}
				return
			}
			if outcome.Status != "accepted" || !recorded || current.NodeContinuation == nil {
				t.Fatal("the accepted decision did not return to the waiting controller", outcome.Status, recorded)
			}
			starts := 0
			for id := 6; id <= 7; id++ {
				call(id, "drive", map[string]any{"root": root, "source": source, "continuation": original.RunID}, codeMode)
				frame := read()
				if frame["id"] != float64(id) || frame["method"] != nil {
					t.Fatal("resuming the original run opened another form", frame)
				}
				for _, operation := range replyFacts(t, frame["result"].(map[string]any)).Operations {
					if operation.Kind == workflow.ExecutionStart {
						if operation.Ref.RunID != original.RunID || operation.Parent != feedbackParent || operation.Choice.Model != "original-reviewer" {
							t.Fatal("the controller received a different start", operation)
						}
						starts++
					}
				}
			}
			if starts != 1 {
				t.Fatal("the original controller did not receive the start exactly once", starts)
			}
		})
	}
}
