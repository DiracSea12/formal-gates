package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestDriveDeliversOnlyWrittenRecoveryNotes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, response := range []string{"choice", "note", "reopen", "conversation"} {
		t.Run(response, func(t *testing.T) {
			root, f, run, _, _ := workflowRecoveryDecisionFixture(t)
			caller := reviewCodeModeCaller(t, run)
			const note = "  请沿用原命令。\n保留空白  "
			forms := 0
			confirm := func(value any) error {
				forms++
				form := value.(*harness.Form)
				if forms == 1 && (response == "reopen" || response == "conversation") {
					form.Action = "cancel"
					return nil
				}
				answer := map[string]string{"choice": "fresh"}
				if response == "note" {
					answer["reason"] = note
				}
				form.Action, form.Content = "accept", mustJSON(t, answer)
				return nil
			}
			drive := func(reply any) string {
				t.Helper()
				args := map[string]any{"root": root}
				if reply != nil {
					args["reply"] = reply
				}
				return showDriveView(t, root, caller, args, confirm)
			}
			acknowledge := func(view string) string {
				t.Helper()
				return drive(map[string]any{"item": showTask(t, view).item})
			}
			checkEmpty := func(view string) {
				t.Helper()
				if slices.ContainsFunc(replyWork(view), func(item workReply) bool { return item.kind == app.WorkShow }) {
					t.Error("没有待交付的原话", view)
				}
			}
			view := acknowledge(drive(nil))
			wantForms := 1
			switch response {
			case "conversation":
				checkEmpty(view)
				reopenDecisionReply(t, view, run.RunID)
				args := map[string]any{"root": root, "source": map[string]string{"transport": "codex-code-mode"}}
				chat := func() string {
					return replyText(t, serveToolCall(t, []string{"--root", root}, "drive", args, false, nil, caller.nativeMetadata))
				}
				work := replyWork(chat())
				if len(work) != 1 || work[0].kind != app.WorkDecision {
					t.Fatal("对话未给出原恢复决定", work)
				}
				args["reply"] = map[string]any{"item": work[0].item, "choice": "fresh"}
				view = chat()
			case "reopen":
				checkEmpty(view)
				view = drive(reopenDecisionReply(t, view, run.RunID))
				wantForms = 2
			case "note":
				if replies := recordedUserReplies(t, f); showTask(t, view).text != note || len(replies) != 1 || !replies[0].Accepted {
					t.Fatal("没有交付原说明或接纳原选择", view, replies)
				}
				view = acknowledge(view)
			}
			state := nativeConsumerState(t, f)
			request := run.PendingAsks[0].RequestID
			if forms != wantForms || !state.PendingAsks[request].Resolved || state.Decisions[request].Choice != "fresh" {
				t.Fatal("没有按原选项了结恢复决定", forms, state.Decisions[request])
			}
			checkEmpty(view)
			checkEmpty(drive(nil))
		})
	}
}

func TestRecoveryQuestionUsesOriginalNativeChoices(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, response := range []string{"fresh", "abort", "cancel", "decline", "missing choice", "answered in chat", "disconnected", "parallel progress"} {
		t.Run(response, func(t *testing.T) {
			f := startReviewRunForHost(t, t.TempDir(), host.DeepSeek)
			run, _, fresh := workflowRecoveryChoices(t, f)
			ask := run.PendingAsks[0]
			caller := host.Call{Provider: host.DeepSeek, Session: feedbackParent}
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: t.Context(),
				nativeCall: &caller, inlineConfirmation: &workflowInlineConfirmation{}}
			interact := func(streams IO, run app.Run) (bool, error) {
				return workflowSession(streams, f).Interact(t.Context(), f, run, nil)
			}
			note := "  保留原说明  "
			selected := "abort"
			if response == "fresh" || response == "disconnected" || response == "parallel progress" {
				selected = "fresh"
			}
			content := mustJSON(t, map[string]string{"choice": selected, "reason": note})
			if response == "abort" {
				note = ""
				content = mustJSON(t, map[string]string{"choice": selected})
			}
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				fields := form.RequestedSchema["properties"].(map[string]any)
				choice := fields["choice"].(map[string]any)
				if len(fields) != 2 || fields["reason"] == nil || !slices.Equal(form.RequestedSchema["required"].([]string), []string{"choice"}) ||
					!slices.Equal(choice["enum"].([]string), []string{"fresh", "abort"}) || choice["default"] != "fresh" ||
					!slices.Equal(choice["enumNames"].([]string), []string{ask.Options[0].Label, ask.Options[1].Label}) ||
					!reflect.DeepEqual(form.Questions, []harness.FormChoiceText{{Choice: "choice", Text: "reason"}}) ||
					!strings.HasPrefix(form.Message, "恢复未完成工作\n\n「产品审」") || strings.Contains(form.Message, run.RecoveryRecords[0].InterruptionReason) {
					t.Fatal("recovery must offer its continuing choice as the default beside an optional note", form)
				}
				form.Action, form.Content = "accept", content
				switch response {
				case "cancel", "decline":
					form.Action, form.UnacceptedContent, form.Content = response, content, nil
				case "missing choice":
					form.Content = mustJSON(t, map[string]string{"reason": note})
				case "answered in chat":
					if _, _, err := f.SubmitConversationControl(host.Call{}, fresh); err != nil {
						t.Fatal(err)
					}
				case "disconnected":
					return context.Canceled
				case "parallel progress":
					request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
					if err != nil {
						t.Fatal(err)
					}
					request.Event.Request.Adoption = nil
					if _, _, err := f.SubmitConversationControl(host.Call{}, request); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			if response == "fresh" {
				for _, channel := range []app.DecisionChannel{app.DecisionConversation, app.DecisionTerminal} {
					if group, err := f.PrepareControlDecisionGroup(run, nil, channel); err != nil || len(group) != 0 {
						t.Fatal("recovery requires an explicit choice outside a native form", channel, err)
					}
				}
				noForm, noDisplay := streams, streams
				noForm.nativeForm, noDisplay.inlineConfirmation = nil, nil
				if changed, err := interact(noForm, run); err != nil || changed || forms != 0 {
					t.Fatal("unavailable interaction displaced recovery", changed, err)
				}
				var feedback *workflowControlFeedbackRequired
				if changed, err := interact(noDisplay, run); !errors.As(err, &feedback) || !strings.Contains(feedback.feedback, ask.Options[0].Label) || changed || forms != 0 {
					t.Fatal("recovery did not wait for its text to reach the chat", changed, err)
				}
			}
			changed, err := interact(streams, run)
			display := workflowDisplayFrom(err)
			if changed || forms != 0 || display == nil || display.run != (workflowInlineRun{f.Root(), run.RunID}) ||
				!strings.Contains(display.body, run.RecoveryRecords[0].InterruptionReason) ||
				!strings.Contains(display.body, ask.Options[0].Label) || !strings.Contains(display.body, ask.Options[1].Label) ||
				strings.Contains(display.body, "本次操作：") {
				t.Fatal("the original recovery question must be displayed before choosing", display, err)
			}
			receipts := workflowInlineReceipts{}
			reserved, _ := receipts.reserve(display, "drive", mustJSON(t, map[string]any{"root": f.Root(), "run": 1}), nil, caller, false, true)
			receipt, err := receipts.claim(reserved.token, caller.Session, false, streams.Application)
			if err != nil || receipt == nil {
				t.Fatal("original display receipt unavailable", err)
			}
			streams.inlineConfirmation = &workflowInlineConfirmation{receipt: receipt, callback: receipt}
			changed, err = interact(streams, run)
			if repeated, repeatErr := receipts.claim(reserved.token, caller.Session, false, streams.Application); repeatErr != nil || repeated != nil || forms != 1 {
				t.Fatal("display receipt did not open exactly one form", repeated, forms, repeatErr)
			}
			switch response {
			case "cancel", "decline", "missing choice", "disconnected":
				after, showErr := f.Show()
				if changed || err == nil || showErr != nil || after.Revision != run.Revision || !reflect.DeepEqual(after.PendingAsks, run.PendingAsks) {
					t.Fatal("unsubmitted form changed the original Ask", changed, err, showErr)
				}
				if response != "disconnected" {
					return
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				f, err = streams.Application.Open(f.Root(), run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				streams.inlineConfirmation = &workflowInlineConfirmation{}
				changed, err = interact(streams, after)
			}
			state := nativeConsumerState(t, f)
			decision := state.Decisions[ask.RequestID]
			_, aborted := state.AbortDecision()
			if response == "answered in chat" {
				if changed || err == nil || aborted || decision.Choice != "fresh" || decision.UserInput != nil {
					t.Fatal("late form replaced the original chat decision", err, decision)
				}
				return
			}
			revision := run.Revision + 1
			if response == "parallel progress" {
				revision++
				after, showErr := f.Show()
				if showErr != nil || len(after.PendingAsks) != 1 || after.PendingAsks[0].Control != workflow.ControlAbort {
					t.Fatal("independent pending question was displaced", showErr, after.PendingAsks)
				}
			}
			if err != nil || !changed || forms != 1 || aborted != (selected == "abort") || string(decision.Choice) != selected ||
				decision.Revision != revision || decision.RequestID != ask.RequestID || decision.UserInput == nil ||
				decision.UserInput.Text != note || decision.UserInput.Choice != selected || decision.UserInput.Session != caller.Session ||
				decision.UserInput.ContentDigest != definition.Digest(content) {
				t.Fatal("recovery lost its original choice or binding", changed, err, decision)
			}
		})
	}
}

func TestInterruptedWorksRestartFromOneUnchangedForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "黑盒", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "黑盒", nil, func(configuration *settings.Configuration) error {
		configuration.SetQAMode("blackbox", true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "黑盒", nil); err != nil {
		t.Fatal(err)
	}
	f, run := workflowAdoptedPlanFixture(t, root)
	issued := claimIssuedOperations(t, f, nativeConsumerState(t, f), host.Claude).Operations
	if len(issued) != 2 {
		t.Fatal("development and case design were not issued together", run.WorkerMaterials, issued)
	}
	interrupted := map[string]string{}
	for _, operation := range issued {
		interrupted[operation.Material.ActionID] = operation.Ref.ExecutionID
		if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
			t.Fatal(err)
		}
		if _, run, err = f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionFailed)); err != nil {
			t.Fatal(err)
		}
	}
	if len(run.PendingAsks) != 2 {
		t.Fatal("both interruptions must await the user", run.PendingAsks)
	}
	forms := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: t.Context(), Stderr: io.Discard, nativeForm: func(value any) error {
		forms++
		form := value.(*harness.Form)
		answer := map[string]any{}
		var titles []string
		for _, field := range form.RequestedSchema["required"].([]string) {
			choice := form.RequestedSchema["properties"].(map[string]any)[field].(map[string]any)
			titles = append(titles, choice["title"].(string))
			answer[field] = choice["default"]
		}
		slices.Sort(titles)
		if len(titles) != 2 || !harness.FormLabelFits(titles[0]) || !strings.HasPrefix(titles[0], "第 1/2 项：恢复「开发：core") || titles[1] != "第 2/2 项：恢复「黑盒用例设计」" {
			t.Error("each decision must name its own work", titles)
		}
		form.Action, form.Content = "accept", mustJSON(t, answer)
		return nil
	}}
	changed, err := submitSelectedWorkflowGroup(t, streams, f, run, workflow.ControlRecovery)
	if err != nil || !changed || forms != 1 {
		t.Fatal("the unchanged form was not accepted once", changed, forms, err)
	}
	after, err := f.Show()
	if err != nil || len(after.PendingAsks) != 0 {
		t.Fatal("a recovery is still undecided", after.PendingAsks, err)
	}
	restarted := claimIssuedOperations(t, f, nativeConsumerState(t, f), host.Claude).Operations
	if len(restarted) != 2 {
		t.Fatal("the interrupted works were not both executed again", restarted)
	}
	for _, operation := range restarted {
		if original := interrupted[operation.Material.ActionID]; original == "" || operation.Kind != workflow.ExecutionStart || operation.Ref.ExecutionID == original {
			t.Error("the interrupted work was not executed again", operation.Ref)
		}
	}
}
