package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

func TestValidationTerminalUsesTheOfferedChoiceAndOptionalNote(t *testing.T) {
	if !userTerminal(os.Stdout) {
		t.Skip("keyboard editor requires a console")
	}
	ask := app.PendingAskFace{RequestID: "pending", Control: workflow.ControlValidation,
		Validation: &workflow.ValidationRequest{Kind: "RETRY"},
		Options: []workflow.AskOption{
			{ID: "requirement", Label: "修订需求"}, {ID: "abort", Label: "终止流程"}, {ID: "decline", Label: "保留当前阻塞"},
		}}
	preview := app.ControlCandidate{Run: app.Run{PendingAsks: []app.PendingAskFace{ask}},
		Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "pending"}}}
	form, fields, err := workflowDecisionForm([]workflowPendingDecision{{preview: preview, options: ask.Options}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	keyboard := interactionKeyboard("3\n  暂停处理  \n")
	if err := readWorkflowTerminalFields(IO{Stderr: &out}, keyboard, &form, fields); err != nil {
		t.Fatal(err)
	}
	var reply map[string]string
	if err := json.Unmarshal(form.Content, &reply); err != nil || reply["choice"] != "decline" || reply["reason"] != "  暂停处理  " ||
		!strings.Contains(out.String(), "3. 保留当前阻塞") || strings.Contains(out.String(), "接受 / 2 拒绝") {
		t.Fatal("the terminal lost the selected option or the original note", reply, out.String(), err)
	}
}

// launchFailure is why the checks of blockedOperationRun do not start.
const launchFailure = "exec: no command"

// blockedOperationRun has the user asked about an operation of the program that
// fails: its installation names no launcher for the checks.
func blockedOperationRun(t *testing.T, root string) (*app.Application, app.Run) {
	t.Helper()
	plan := developmentplan.GranularityReview{Reason: "One entry contract", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{{
		ID: "entry", RequirementPoints: []string{"AC-001"}, Subtasks: []developmentplan.DevelopmentSubtask{{ID: "entry", Description: "Implement the entry"}},
		Deliverable: "Engine entry", PublicEntry: "workflow", Artifacts: []string{"app.go"}, Interfaces: "Workflow commands", StateBoundary: "Run state", Risk: "Wrong run",
		DoD:      []developmentplan.DevelopmentCriterion{{ID: "entry", Description: "The entry keeps its run"}},
		Checks:   []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "go test ./..."}},
		Rollback: "Revert the entry", Recovery: "Run the entry again", Handoff: "Describe the entry", ContextCost: "One worker",
	}}}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(configuration *settings.Configuration) error {
		configuration.FlowSelection = &settings.FlowSelection{Disabled: []string{"product-review", "start-readiness", "qa", "gate", "repair"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	writeWriterRequirement(t, root)
	commitWorkflowInputs(t, root)
	f := startReviewRunFrom(t, root, host.Codex, root, strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD")))
	drive := func() app.Run {
		t.Helper()
		run, err := f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	submit := func(event workflow.Event) {
		t.Helper()
		if _, _, err := f.Submit(event); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(result workflow.ValidationResult) {
		t.Helper()
		run := drive()
		if len(run.WorkerMaterials) != 1 {
			t.Fatal("missing issued work", run.Next.Kind)
		}
		for action := range run.WorkerMaterials {
			operation := workflowExecutionFixture(t, f, action)
			result.Binding = nativeConsumerState(t, f).DispatchBindings[action]
			result.Status = workflow.OutcomePass
			submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, ""))
			submit(workflow.Event{ID: workflow.EventID("result:" + action), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{
				Execution: operation.Ref, ActionID: action, Provider: host.Codex, Outcome: workflow.OutcomePass, PayloadDigest: definition.Digest([]byte(action)), Validation: &result,
			}})
			submit(workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted))
		}
	}
	finish(workflow.ValidationResult{GranularityReview: &plan})
	drive()
	adopted, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "CONFIRM"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, adopted); err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(root, "app.go"), "package app\n")
	finish(workflow.ValidationResult{Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "Implemented the entry", Completion: &developmentplan.DevelopmentCompletion{
		DoD: map[string]string{"entry": "The entry keeps its run"}, Handoff: "The entry is described",
		RequirementResults: []requirement.PointResult{{PointID: "AC-001", Status: "PASS", Evidence: "The entry keeps its run"}},
	}}})
	run := drive()
	if len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlValidation ||
		run.PendingAsks[0].Validation.Kind != "RETRY" || len(run.PendingAsks[0].Options) <= 2 {
		t.Fatal("missing retry question", run.PendingAsks, run.Next.Kind)
	}
	return f, run
}

// Continuing from development replaces the content the failed check belongs to,
// whether its question is open or the user kept the block.
func TestContinuingDevelopmentEndsTheFailedOperation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, kept := range []bool{false, true} {
		t.Run(map[bool]string{false: "open question", true: "kept block"}[kept], func(t *testing.T) {
			f, run := blockedOperationRun(t, t.TempDir())
			failed := run.PendingAsks[0].Validation.Target
			if kept {
				decline, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline"})
				if err != nil {
					t.Fatal(err)
				}
				if _, run, err = f.SubmitConversationControl(host.Call{}, decline); err != nil {
					t.Fatal(err)
				}
			}
			development := slices.IndexFunc(run.BusinessNodes, func(node workflow.BusinessNode) bool { return node.Kind == "development" })
			restart, err := f.PrepareCurrentControl(app.ControlInput{Request: workflow.ControlContinueNode, Node: development + 1})
			if err != nil {
				t.Fatal(err)
			}
			_, run, err = submitCLIControlWithHost(t, f, restart)
			if err != nil {
				t.Fatal(err)
			}
			if _, pending := nativeConsumerState(t, f).PendingHostActions[failed]; pending || len(run.PendingAsks) != 0 || len(run.Stops()) != 0 {
				t.Fatal("the replaced check still holds the run", pending, run.PendingAsks, run.Stops())
			}
			if len(run.PendingActions) != 1 {
				t.Fatal("development did not start again", run.PendingActions, run.Next.Kind)
			}
		})
	}
}

// What the user writes with 修订需求 is the request the main agent carries out;
// written with any other choice it stays a note.
func TestTextWrittenWithTheRevisionChoiceIsItsRequest(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	const written = "补充命令调用方式，折扣上限从 100 改成 50"
	for _, test := range []struct{ name, choice, text string }{
		{"revision", "requirement", written}, {"revision without text", "requirement", ""}, {"another attempt", "approve", written},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			mustWriteCLI(t, filepath.Join(root, "src", "cli.ts"), "export {}\n")
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("命令按说明输出金额。")+"\n## 方案\n\n沿用 `src/cli.ts`。\n")
			f, run := blockedOperationRun(t, root)
			if artifacts := run.IntakeConfirmationReceipt.Artifacts; len(artifacts) != 2 {
				t.Fatal("the fixture did not freeze the referenced source", artifacts)
			}
			streams := reviewCodeModeCaller(t, run)
			streams.replyRoot, streams.userReply = f.Root(), &workflowUserReply{}
			streams.nativeForm = func(value any) error {
				form := value.(*harness.Form)
				hint := form.RequestedSchema["properties"].(map[string]any)["reason"].(map[string]any)["description"].(string)
				if !strings.Contains(hint, "选修订需求时，在这里写要改什么") || !strings.HasPrefix(hint, "可留空。") {
					t.Error("the note does not say where to write the change", hint)
				}
				form.Action, form.Content = "accept", mustJSON(t, map[string]string{"choice": test.choice, "reason": test.text})
				return nil
			}
			displayReviewFixture(t, &streams, f, run)
			if changed, err := confirmPendingWorkflowDecisions(streams, f, run); !changed || err != nil {
				t.Fatal("the choice was not accepted", changed, err)
			}
			streams.userReply = &workflowUserReply{}
			delivered, err := consumeWorkflow(streams, f, f.Root(), "")
			if err != nil {
				t.Fatal(err)
			}
			position := slices.IndexFunc(delivered.Work, func(item workflowWorkItem) bool { return item.Kind == app.WorkRevise })
			if test.choice != "requirement" {
				after, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				decision := after.ValidationDecisions[run.PendingAsks[0].RequestID]
				if position >= 0 || decision.UserInput == nil || decision.UserInput.Text != written {
					t.Fatal("the text did not stay a note", delivered.Work, decision)
				}
				return
			}
			if position < 0 {
				t.Fatal("the revision was not handed over", delivered.Work)
			}
			work := delivered.Work[position]
			if !strings.Contains(work.Text, "需求与方案文件：requirements.md\n") || strings.Contains(work.Text, "src/cli.ts") {
				t.Error("the files to edit are not only the requirement and solution", work.Text)
			}
			_, request, _ := strings.Cut(work.Text, "用户的要求（request）：")
			if strings.Contains(work.Text, "仅供参考") || !strings.Contains(request, "「运行检查」受宿主环境的问题阻塞") {
				t.Fatal("the request lost its question or is marked as a reference", work.Text)
			}
			if test.text == "" {
				if !strings.Contains(request, "用户没有写要改什么") || !strings.Contains(work.Message, "先问用户") || strings.Contains(work.Message, "不必先问用户") {
					t.Fatal("the main agent is not told to ask what to change", work.Message, request)
				}
			} else if !strings.HasPrefix(request, written) || !strings.Contains(work.Message, "不必先问用户") {
				t.Fatal("the user's text is not the request", work.Message, request)
			}
		})
	}
}

func TestValidationQuestionUsesTheOriginalNativeChoices(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, response := range []string{"accepted", "retry without note", "keep blocked", "cancel", "decline", "invalid", "disconnected", "answered in chat", "parallel progress"} {
		t.Run(response, func(t *testing.T) {
			f, run := blockedOperationRun(t, t.TempDir())
			ask := run.PendingAsks[0]
			selected, note := "requirement", "  保留原说明  "
			switch response {
			case "invalid":
				selected = "unavailable"
			case "retry without note":
				selected, note = "approve", ""
			case "keep blocked":
				selected = "decline"
			}
			streams := reviewCodeModeCaller(t, run)
			streams.replyRoot, streams.userReply = f.Root(), &workflowUserReply{}
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				properties := form.RequestedSchema["properties"].(map[string]any)
				field := properties["choice"].(map[string]any)
				var choices, labels []string
				for _, option := range ask.Options {
					choices = append(choices, string(option.ID))
					labels = append(labels, option.Label)
				}
				if len(properties) != 2 || !slices.Equal(form.RequestedSchema["required"].([]string), []string{"choice"}) ||
					!slices.Equal(field["enum"].([]string), choices) || !slices.Equal(field["enumNames"].([]string), labels) ||
					field["default"] != nil || !reflect.DeepEqual(form.Questions, []harness.FormChoiceText{{Choice: "choice", Text: "reason"}}) {
					t.Fatal("the form changed the original choices or note", form.RequestedSchema)
				}
				reply := map[string]string{"choice": selected}
				if note != "" {
					reply["reason"] = note
				}
				form.Action, form.Content = "accept", mustJSON(t, reply)
				if response == "decline" || response == "cancel" {
					form.Action, form.UnacceptedContent, form.Content = response, form.Content, nil
				}
				if response == "disconnected" {
					return context.Canceled
				}
				if response == "answered in chat" {
					candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline"})
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err = f.SubmitConversationControl(host.Call{}, candidate); err != nil {
						t.Fatal(err)
					}
				}
				if response == "parallel progress" {
					request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
					if err != nil {
						t.Fatal(err)
					}
					request.Event.Request.Adoption = nil
					if _, _, err = f.SubmitConversationControl(host.Call{}, request); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			if response == "accepted" {
				noCaller, noForm := streams, streams
				noCaller.nativeCall, noCaller.nativeSource, noCaller.nativeMetadata = nil, nil, nil
				noForm.nativeForm = nil
				for _, unavailable := range []IO{noCaller, noForm} {
					if changed, err := confirmPendingWorkflowDecisions(unavailable, f, run); changed || err != nil || forms != 0 {
						t.Fatal("an unavailable interaction displaced the original question", changed, err, forms)
					}
				}
				undisplayed := IO{nativeCall: &host.Call{Provider: host.DeepSeek, Session: feedbackParent}, nativeForm: streams.nativeForm}
				var feedback *workflowControlFeedbackRequired
				if changed, err := confirmPendingWorkflowDecisions(undisplayed, f, run); changed || !errors.As(err, &feedback) || !strings.Contains(feedback.feedback, "「运行检查」受宿主环境的问题阻塞，需要先排除问题。") || forms != 0 {
					t.Fatal("the question did not wait for its text to reach the chat", changed, err, forms)
				}
			}
			body := displayReviewFixture(t, &streams, f, run)
			if !strings.HasPrefix(body, "「运行检查」受宿主环境的问题阻塞，需要先排除问题。\n宿主原文："+launchFailure+"\n") || strings.Contains(body, "本次操作：") {
				t.Fatal("the original question made a decision", body)
			}
			changed, err := confirmPendingWorkflowDecisions(streams, f, run)
			after, showErr := f.Show()
			if forms != 1 || showErr != nil {
				t.Fatal("original form lost", forms, err, showErr)
			}
			if response == "answered in chat" {
				decision := after.ValidationDecisions[ask.RequestID]
				if changed || err == nil || decision.Choice != "decline" || decision.UserInput != nil ||
					streams.userReply.hasPendingControl() || after.Revision != run.Revision+1 {
					t.Fatal("late response displaced a conversation decision", changed, err, decision)
				}
				return
			}
			if response == "parallel progress" && !slices.ContainsFunc(after.PendingAsks, func(item app.PendingAskFace) bool {
				return item.Control == workflow.ControlAbort
			}) {
				t.Fatal("an unrelated pending decision was consumed")
			}
			switch response {
			case "cancel", "decline", "invalid", "disconnected":
				if changed || err == nil || run.Revision != after.Revision || !reflect.DeepEqual(run.PendingAsks, after.PendingAsks) {
					t.Fatal("unsubmitted input changed the question", changed, err)
				}
				if response != "disconnected" {
					if streams.userReply.hasPendingControl() {
						t.Fatal("unexpected recoverable decision")
					}
					return
				}
				if !errors.Is(err, context.Canceled) || !streams.userReply.hasPendingControl() {
					t.Fatal("lost a complete original reply", err)
				}
				reopened, openErr := testDependencies().Open(f.Root(), run.RunID)
				if openErr != nil {
					t.Fatal(openErr)
				}
				streams.nativeForm = func(any) error { t.Fatal("reopened the answered question"); return nil }
				changed, err = workflowSession(streams, reopened).Interact(context.Background(), reopened, after, nil)
			}
			decision, readErr := recordedUserDecision(f, ask.RequestID)
			if err != nil || readErr != nil || !changed || decision == nil || string(decision.Choice) != selected || decision.UserInput == nil ||
				decision.UserInput.Text != note || decision.UserInput.Choice != selected || decision.UserInput.ContentDigest == "" {
				t.Fatal("native choice lost its original binding or note", changed, err, readErr, decision)
			}
			if selected == "decline" {
				if decision.Validation != nil {
					t.Fatal("retaining the block submitted a typed remedy")
				}
				delivered, err := consumeWorkflow(streams, f, f.Root(), "")
				if err != nil || len(delivered.Work) != 1 || delivered.Work[0].Text != note {
					t.Fatal("the note was not returned for display", err, delivered.Work)
				}
				acknowledgeShown(t, f, streams, workflowConsumptionText(delivered))
				streams.userReply = &workflowUserReply{}
				stopped, err := consumeWorkflow(streams, f, f.Root(), "")
				if err != nil {
					t.Fatal(err)
				}
				blocked := stopped.stops()
				if stopped.Boundary != workflowBlocked || len(stopped.Work) != 0 || forms != 1 || len(blocked) != 1 ||
					!strings.HasPrefix(blocked[0], "「运行检查」受宿主环境的问题阻塞") || strings.Count(blocked[0], launchFailure) != 1 || !strings.Contains(blocked[0], "用户已选择保留这个问题，流程停在这里。") ||
					strings.Contains(blocked[0], ask.Validation.Target) {
					t.Fatal("drive did not name the retained block", stopped.Work, blocked, stopped.Boundary)
				}
			} else if decision.Validation == nil || decision.Validation.Digest != ask.Validation.Digest || decision.Validation.Reason != note {
				t.Fatal("typed decision lost its exact validation scope or original explanation", decision.Validation)
			}
		})
	}
}
