package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
)

// The fixture records the actual formal tool result and its complete original assistant message.
func workflowControlResponseCaller(t *testing.T, run app.Run, response map[string]any) IO {
	t.Helper()
	reply := replyText(t, response)
	marker, _, _ := strings.Cut(reply, "\n")
	if response["isError"] != false || !strings.HasPrefix(marker, "confirmation:") || quotedText(reply) == "" {
		t.Fatal("fixture requires the original successful feedback envelope", response)
	}
	caller := reviewCodeModeCaller(t, run)
	caller.presentation.Shown = marker
	recordConfirmationProof(t, run, *caller.nativeCall, "confirm_control", reply)
	return caller
}

func TestWorkflowControlExplainsOnlyCurrentInterruption(t *testing.T) {
	task, other := workflow.TaskKey{Node: "qa", Step: "qa.design"}, workflow.TaskKey{Node: "development", Step: "development.worker"}
	ask := app.PendingAskFace{RequestID: "current", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: task, AttemptID: "attempt"},
		Options: []workflow.AskOption{{ID: "fresh", Label: "开始新执行"}, {ID: "abort", Label: "终止流程"}}}
	run := app.Run{PendingAsks: []app.PendingAskFace{ask}, DutyNames: map[workflow.TaskKey]string{task: "黑盒用例设计", other: "开发"}, RecoveryRecords: []workflow.RecoveryRecord{
		{Action: workflow.RecoveryAsk, RequestID: "unrelated", Task: other, Class: definition.FailureUserActionRequired, InterruptionReason: "不属于当前中断"},
		{Action: workflow.RecoveryAsk, RequestID: "current", Task: task, Class: definition.FailureUserActionRequired, InterruptionReason: "HOST_CONNECTION_LOST: 执行连接中断", Detail: "failure class USER_ACTION_REQUIRED routes to ASK"},
	}}
	item := workflowControlPresentation(app.ControlCandidate{Run: run}, false)
	text := item.text()
	if !strings.HasPrefix(text, "「黑盒用例设计」执行中断，这是第 1 次，") || strings.Count(text, "\n宿主原文：执行连接中断\n") != 1 || !strings.Contains(text, "\n- 开始新执行：") || !strings.Contains(text, "\n- 终止流程：") {
		t.Error("the question lost its work, original cause or choices", text)
	}
	for _, internal := range []string{"不属于当前中断", "USER_ACTION_REQUIRED", "HOST_CONNECTION_LOST"} {
		if strings.Contains(text, internal) {
			t.Errorf("the question exposed %q: %s", internal, text)
		}
	}
	if card, err := item.card(); err != nil || !strings.HasPrefix(card, "恢复未完成工作\n") || strings.Contains(card, "执行连接中断") {
		t.Error("the form quoted the original error", card, err)
	}
}

func TestWorkflowHandoffShowsItsActualReasonAndOriginalInterruption(t *testing.T) {
	task := workflow.TaskKey{Node: "development", Step: "development.worker"}
	ask := app.PendingAskFace{RequestID: "handoff", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: task, AttemptID: "original-attempt"},
		Handoff: &workflow.DevelopmentHandoffRequest{ActionID: "original-action", Reason: "用户请求交接未完成工作"},
		Options: []workflow.AskOption{{ID: "fresh", Label: "由同一宿主的新开发者接手未完成工作"}}}
	run := app.Run{PendingAsks: []app.PendingAskFace{ask}, DutyNames: map[workflow.TaskKey]string{task: "开发"}, RecoveryRecords: []workflow.RecoveryRecord{
		{Task: task, ActionID: "original-action", AttemptID: "original-attempt", InterruptionReason: "真实原执行中断原因"},
		{Task: task, ActionID: "other-action", AttemptID: "other-attempt", InterruptionReason: "不相关的中断原因"},
	}}
	text := workflowControlPresentation(app.ControlCandidate{Run: run}, false).text()
	if !strings.HasPrefix(text, "「开发」等待换新开发者接手。\n交接原因：用户请求交接未完成工作\n宿主原文：真实原执行中断原因\n") || strings.Contains(text, "不相关的中断原因") {
		t.Fatal("handoff lost its actual user request or original interruption", text)
	}
	run.RecoveryRecords = nil
	text = workflowControlPresentation(app.ControlCandidate{Run: run}, false).text()
	if !strings.Contains(text, "交接原因：用户请求交接未完成工作") || strings.Contains(text, "中断") {
		t.Fatal("direct handoff invented an interruption", text)
	}
}

func TestWorkflowControlExplainsBoundValidationWithoutHistory(t *testing.T) {
	request := &workflow.ValidationRequest{Kind: "REPAIR", Target: "opaque-wave", Remedies: []string{"REPAIR", "WAIVE", "REQUEST_REQUIREMENT_CHANGE", "ABORT"}, Obligations: []string{"opaque-problem"}, Summary: json.RawMessage(`{"Detail":{"WavesUsed":3,"History":[{"Message":"过往评论"}],"Digest":"opaque-digest"}}`)}
	ask := app.PendingAskFace{RequestID: "current", Control: workflow.ControlValidation, Validation: request, Options: []workflow.AskOption{
		{ID: "approve", Label: "One additional repair"}, {ID: "waive", Label: "豁免所选检查"},
		{ID: "requirement", Label: "修订需求"}, {ID: "abort", Label: "终止流程"}, {ID: "decline", Label: "Keep the obligation blocked"},
	}}
	run := app.Run{PendingAsks: []app.PendingAskFace{ask}, Validation: &workflow.Validation{Problems: map[string]*workflow.ValidationProblem{"opaque-problem": {FindingIDs: []string{"opaque-finding"}}}, Findings: map[string]*workflow.ValidationFinding{"opaque-finding": {Raw: &review.Finding{Message: "验证输出未覆盖取消操作"}}}}}
	run.Validation.Waves = []workflow.ValidationWave{{}}
	run.ValidationRequests = map[string]workflow.PendingAsk{"resolved": {Validation: request}}
	candidate := app.ControlCandidate{Run: run}
	directory := t.TempDir()
	if _, err := app.SaveOriginalControlCandidate(directory, candidate); err != nil {
		t.Fatal(err)
	}
	paths, err := app.OriginalPayloadPaths(directory)
	if err != nil || len(paths) != 1 {
		t.Fatal("missing original validation candidate", paths, err)
	}
	var archived app.ControlCandidate
	if err := readJSONFileInto(paths[0], &archived); err != nil {
		t.Fatal(err)
	}
	text := workflowControlPresentation(archived, false).text()
	if text != workflowControlPresentation(candidate, false).text() || !bytes.Equal(mustJSON(t, archived.Run.PendingAsks), mustJSON(t, candidate.Run.PendingAsks)) ||
		len(archived.Run.ValidationRequests) != 0 || archived.Run.Validation == nil || len(archived.Run.Validation.Waves) != 0 {
		t.Fatal("saved control changed the bound validation or retained unrelated history")
	}
	for _, part := range []string{"验证输出未覆盖取消操作", "检查项 1"} {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in %s", part, text)
		}
	}
	for _, part := range []string{"opaque-", "过往评论", `"Detail"`} {
		if strings.Contains(text, part) {
			t.Errorf("unexpected %q in %s", part, text)
		}
	}
	for _, part := range []string{"验证 3 轮后仍有检查没有通过，自动返修次数已用完。", "\n- 豁免所选检查：豁免所选检查并继续，不记为通过。", "\n- 修订需求：按你写明的要求修改需求，改好后再由你确认。", "\n- 终止流程：" + workflowAbortEffect, "\n- One additional repair：", "\n- Keep the obligation blocked："} {
		if strings.Count(text, part) != 1 {
			t.Errorf("original choice or Chinese consequence missing or repeated: %q in %s", part, text)
		}
	}
}

func TestSavedValidationRetryWindowIdentifiesTheDecision(t *testing.T) {
	request := &workflow.ValidationRequest{
		Kind: "RETRY", Target: "candidate-action",
		Summary: mustJSON(t, map[string]any{"Detail": map[string]any{
			"Intent":   workflow.HostActionIntent{ActionID: "candidate-action", Adapter: &workflow.AdapterHostAction{Operation: "op.candidate"}},
			"Failures": []workflow.HostActionReceipt{{ActionID: "candidate-action", Status: workflow.HostActionStatusFailed, FailureClass: definition.FailureUserActionRequired, Reason: "HOST_CANDIDATE_FAILED: North dock 的提交被拒绝"}},
		}}),
		Remedies: []string{"RETRY", "ABORT"},
	}
	candidate := app.ControlCandidate{
		Run: app.Run{PendingAsks: []app.PendingAskFace{{
			RequestID: "retry-original", Control: workflow.ControlValidation, Validation: request,
			Options: []workflow.AskOption{{ID: "approve", Label: "追加一次执行尝试"}},
		}}},
		Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "retry-original", Choice: "approve"}},
	}
	var form *mcp.Form
	native := func(value any) error {
		form = value.(*mcp.Form)
		return nil
	}
	streams := IO{Stderr: io.Discard, nativeForm: native, confirmation: native}
	shown := publishFixtureConfirmation(t, &streams, candidate.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, candidate, false)
	})
	if err := hostControlConfirmation(streams)(candidate); err != nil || form == nil {
		t.Fatal("original retry did not reach the confirmation window", err)
	}
	for _, text := range []string{"「整理候选」受宿主环境的问题阻塞，需要先排除问题。", "North dock 的提交被拒绝"} {
		if !strings.Contains(shown, text) {
			t.Errorf("confirmation body is missing %q: %s", text, shown)
		}
	}
	if !strings.Contains(form.Message, "追加一次执行尝试") || strings.Contains(form.Message, workflowAbortEffect) || strings.Contains(form.Message, "North dock") {
		t.Fatal("confirmation quotes the original or offers actions that are not part of the selected decision", form.Message)
	}
	properties := form.RequestedSchema["properties"].(map[string]any)
	if !form.IsConfirmation() || len(properties) != 1 || properties["reason"] == nil || len(form.RequestedSchema["required"].([]string)) != 0 {
		t.Fatal("confirmation must use host actions and a single optional note", form.RequestedSchema)
	}
}

func TestValidationRepairWindowShowsTheCurrentExplanation(t *testing.T) {
	request := &workflow.ValidationRequest{Kind: "QA_ARTIFACT_REPAIR", Mode: qa.ReviewBlackbox, AffectedCases: []string{"first", "second", "third", "fourth"}}
	candidate := app.ControlCandidate{
		Root: t.TempDir(),
		Run: app.Run{RunID: "original-run", Revision: 17, Review: app.ReviewFace{RequirementRevision: "current-requirement"}, PendingAsks: []app.PendingAskFace{{
			RequestID: "repair-original", Control: workflow.ControlValidation, Validation: request,
			Options: []workflow.AskOption{{ID: "approve", Label: "修订测试材料"}},
		}}},
		Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "repair-original", Choice: "approve"}},
	}
	const fix = "共享脚本写入测试工作区，清单登记实际生成的相对路径。"
	other := candidate
	other.Run.Review.RequirementRevision = "older-requirement"
	stale := host.ConfirmationMarker([]map[string]string{workflowControlFeedbackSource(other, false)}, workflowControlPresentation(other, false).text())
	for _, name := range []string{"host permission", "exclusive control"} {
		t.Run(name, func(t *testing.T) {
			var messages []string
			read := func(value any) error {
				form := value.(*mcp.Form)
				messages = append(messages, form.Message)
				properties := form.RequestedSchema["properties"].(map[string]any)
				if !form.IsConfirmation() || len(properties) != 1 || properties["reason"] == nil {
					t.Fatal("repair confirmation gained another decision or note", form.RequestedSchema)
				}
				form.Action = "cancel"
				return errUserControlCancelled
			}
			streams := IO{Stderr: io.Discard, nativeForm: read, confirmation: read, presentation: workflowPresentation{Shown: stale}}
			confirm := func() error {
				if name == "host permission" {
					return hostControlConfirmation(streams)(candidate)
				}
				callback, err := workflowUserControlConfirmation(streams, candidate)
				if err != nil {
					return err
				}
				return callback(candidate)
			}
			before := mustJSON(t, candidate)
			var feedback *workflowControlFeedbackRequired
			if err := confirm(); !errors.As(err, &feedback) || len(messages) != 0 {
				t.Fatal("unrelated explanation opened the repair form", err, messages)
			}
			streams.presentation.Fixes = []string{fix}
			shown := publishFixtureConfirmation(t, &streams, candidate.Run, "confirm_control", func(preview IO) error {
				return requireWorkflowControlFeedback(preview, candidate, false)
			})
			err := confirm()
			cancelled := errors.Is(err, errUserControlCancelled) || err != nil && strings.Contains(err.Error(), workflowCancelledText)
			if !cancelled || len(messages) != 1 || !bytes.Equal(before, mustJSON(t, candidate)) {
				t.Fatal("presentation changed the candidate or native cancel", err, messages)
			}
			if !strings.Contains(shown, fix) {
				t.Errorf("confirmation body is missing %q: %s", fix, shown)
			}
			if !strings.HasPrefix(messages[0], "修订测试材料\n") || !strings.Contains(messages[0], "4 条") {
				t.Fatal("confirmation lost its concise scope", messages[0], shown)
			}
		})
	}
}

func TestWorkflowControlExplainsNativeRetryCause(t *testing.T) {
	for _, item := range []struct {
		name, problem string
		failures      []definition.FailureClass
		limit         int
		canRetry      bool
	}{
		{
			name:     "external interruption",
			problem:  "「整理候选」受宿主环境的问题阻塞，需要先排除问题。",
			failures: []definition.FailureClass{definition.FailureUserActionRequired},
			limit:    2,
			canRetry: true,
		},
		{
			name:     "exhausted native retry",
			problem:  "「整理候选」执行 2 次后仍未成功，已达到自动重试上限。",
			failures: []definition.FailureClass{definition.FailureTransientEngine, definition.FailureTransientEngine},
			limit:    2,
			canRetry: true,
		},
		{
			name:     "granted retry already used",
			problem:  "「整理候选」执行 3 次后仍未成功，已达到自动重试上限。",
			failures: []definition.FailureClass{definition.FailureTransientEngine, definition.FailureTransientEngine, definition.FailureTransientEngine},
			limit:    3,
		},
	} {
		t.Run(item.name, func(t *testing.T) {
			var failures []workflow.HostActionReceipt
			for index, class := range item.failures {
				failures = append(failures, workflow.HostActionReceipt{ActionID: "candidate-action-" + strconv.Itoa(index+1), Status: workflow.HostActionStatusFailed, FailureClass: class, Reason: "HOST_CANDIDATE_FAILED: 候选提交被拒绝"})
			}
			target := failures[len(failures)-1].ActionID
			summary := mustJSON(t, map[string]any{"Detail": map[string]any{
				"Intent": workflow.HostActionIntent{ActionID: target, Adapter: &workflow.AdapterHostAction{Operation: "op.candidate"}}, "Failures": failures, "MaxAttempts": item.limit,
			}})
			request := &workflow.ValidationRequest{Kind: "RETRY", Target: target, Remedies: []string{"RETRY", "REQUEST_REQUIREMENT_CHANGE", "ABORT"}, Summary: summary}
			ask := app.PendingAskFace{RequestID: "current", Control: workflow.ControlValidation, Validation: request, Options: []workflow.AskOption{
				{ID: "requirement", Label: "修订需求"}, {ID: "abort", Label: "终止流程"}, {ID: "decline", Label: "保留当前阻塞"},
			}}
			const retryLabel = "追加一次执行尝试"
			if item.canRetry {
				ask.Options = append([]workflow.AskOption{{ID: "approve", Label: retryLabel}}, ask.Options...)
			}
			candidate := app.ControlCandidate{Run: app.Run{PendingAsks: []app.PendingAskFace{ask}}}
			text := workflowControlPresentation(candidate, false).text()
			if !strings.HasPrefix(text, item.problem+"\n宿主原文：候选提交被拒绝\n") || strings.Contains(text, retryLabel) != item.canRetry {
				t.Fatal(text)
			}
			for _, option := range ask.Options {
				if !strings.Contains(text, "\n- "+option.Label+"：") {
					t.Fatalf("original option %q missing in %s", option.Label, text)
				}
			}
		})
	}
}

// A real failed invocation supplies the original recovery Ask and both
// candidates; display tests do not replace their protocol identities.
func workflowRecoveryDecisionFixture(t *testing.T) (string, *app.Application, app.Run, app.ControlCandidate, app.ControlCandidate) {
	t.Helper()
	root := t.TempDir()
	nativeReviewHome(t)
	f := startNativeReviewRun(t, root)
	run, abort, fresh := workflowRecoveryChoices(t, f)
	return root, f, run, abort, fresh
}

func workflowRecoveryChoices(t *testing.T, f *app.Application) (app.Run, app.ControlCandidate, app.ControlCandidate) {
	t.Helper()
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var action string
	for id := range run.WorkerMaterials {
		action = id
	}
	operation := workflowExecutionFixture(t, f, action)
	if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	failure := workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionFailed)
	failure.Execution.Reason = "Original native interaction needs a recovery choice."
	mustWriteCLI(t, failure.Execution.Source, string(mustJSON(t, failure.Execution)))
	if _, run, err = f.Submit(failure); err != nil {
		t.Fatal(err)
	}
	abort, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "Abort the failed execution"})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	if abort.Event.ID == fresh.Event.ID || abort.Event.Decide.Request != fresh.Event.Decide.Request {
		t.Fatal("fixture lacks distinct choices on the same original Ask")
	}
	return run, abort, fresh
}

func TestWorkflowRecoveryCandidatePresentationBindsSelectedOperation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run, abort, fresh := workflowRecoveryDecisionFixture(t)
	originalAsk := run.PendingAsks[0]
	label := func(choice workflow.AskOptionID) string {
		for _, option := range originalAsk.Options {
			if option.ID == choice {
				return option.Label
			}
		}
		t.Fatal("original recovery option missing", choice)
		return ""
	}
	abortLabel, freshLabel := label(abort.Event.Decide.Choice), label(fresh.Event.Decide.Choice)
	abortText, freshText := workflowControlPresentation(abort, false).text(), workflowControlPresentation(fresh, false).text()
	if abortText == freshText || reflect.DeepEqual(workflowControlFeedbackSource(abort, false), workflowControlFeedbackSource(fresh, false)) {
		t.Fatal("different original decisions share presentation source or wording")
	}
	for _, check := range []struct {
		candidate             app.ControlCandidate
		text, selected, other string
	}{{abort, abortText, abortLabel, freshLabel}, {fresh, freshText, freshLabel, abortLabel}} {
		form, err := workflowControlForm(check.candidate)
		if err != nil || !strings.HasPrefix(form.Message, check.selected+"\n") || strings.Contains(form.Message, check.other) || !strings.Contains(check.text, "本次操作："+check.selected) || strings.Contains(check.text, check.other) || strings.Contains(check.text, string(check.candidate.Event.ID)) {
			t.Fatal("permission lacks its actual selected operation or repeats all choices", form.Message)
		}
	}
	caller := reviewPresentedSourceCaller(t, run, []map[string]string{workflowControlFeedbackSource(abort, false)}, abortText)
	metadata := mustJSON(t, map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.nativeCall.Session, "turn_id": caller.nativeCall.Turn}})
	caller.nativeMetadata, caller.confirmationChannel = metadata, host.ConfirmationElicitation
	var required *workflowControlFeedbackRequired
	if err := requireWorkflowControlFeedback(caller, fresh, false); !errors.As(err, &required) {
		t.Fatal("display of abort authorized fresh", err)
	}
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, run.RunID, "control"), fresh)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, app.EngineNamespace, run.RunID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var originalState struct{ Content workflow.State }
	if err := json.Unmarshal(before, &originalState); err != nil {
		t.Fatal(err)
	}
	requestID := string(fresh.Event.Decide.Request)
	request := originalState.Content.PendingAsks[requestID]
	if request.Control != workflow.ControlRecovery || request.Resolved || request.Execution == nil {
		t.Fatal("fixture did not retain the original execution recovery request", request)
	}
	originalAttempt, originalExecution, err := originalState.Content.Execution(*request.Execution)
	if err != nil || originalExecution.Termination() == nil || originalExecution.Termination().Cause != workflow.ExecutionFailed || originalExecution.RetiredReason != "" {
		t.Fatal("fixture requires the original failed execution before retirement", originalExecution, err)
	}
	configuration, err := app.StartConfiguration(root, run.Configuration.Name)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	denied := errors.New("Actual host declined this selected operation")
	confirm := func(value any) error {
		calls++
		form, ok := value.(*mcp.Form)
		if !ok || !strings.HasPrefix(form.Message, freshLabel+"\n") || strings.Contains(form.Message, abortLabel) {
			t.Fatal("actual permission did not identify fresh", value)
		}
		return denied
	}
	caller.Stdout, caller.Stderr, caller.nativeForm, caller.confirmation = io.Discard, io.Discard, confirm, confirm
	args := []string{"--root", root, "--run", "1", "--confirmation-candidate", strconv.Itoa(position), "--single-step"}
	code, err := runWorkflowSubmit(args, caller)
	if code == 0 || !errors.As(err, &required) || calls != 0 {
		t.Fatal("saved candidate reached native permission with another choice's display", code, calls, err)
	}
	feedback, forms := reviewRequirementNativeCallAs(t, root, fresh, caller, true, func(map[string]any) map[string]any {
		t.Fatal("another choice's display reached a native form")
		return nil
	})
	if feedback["isError"] != false || forms != 0 || calls != 0 {
		t.Fatal("confirm_control accepted another choice's display", feedback, forms, calls)
	}
	caller = workflowControlResponseCaller(t, run, feedback)
	caller.nativeMetadata, caller.confirmationChannel = metadata, host.ConfirmationElicitation
	caller.Stdout, caller.Stderr, caller.nativeForm, caller.confirmation = io.Discard, io.Discard, confirm, confirm
	code, err = runWorkflowSubmit(args, caller)
	if code == 0 || !errors.Is(err, denied) || calls != 1 {
		t.Fatal("own displayed original candidate did not reach one cancellable permission", code, calls, err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("refused or unshown selected operation changed original state", err)
	}
	current, err := app.StartConfiguration(root, run.Configuration.Name)
	if err != nil || !reflect.DeepEqual(configuration, current) {
		t.Fatal("presentation or refusal changed saved configuration", err)
	}
	expected, err := workflowControlForm(fresh)
	if err != nil {
		t.Fatal(err)
	}
	reply, forms := reviewRequirementNativeCallAs(t, root, fresh, caller, true, func(params map[string]any) map[string]any {
		if params["message"] != expected.Message {
			t.Fatal("Codex requested a different recovery operation", params)
		}
		return map[string]any{"action": "accept", "content": map[string]any{}}
	})
	if reply["isError"] != false || forms != 1 || calls != 1 {
		t.Fatal("Codex did not confirm the displayed recovery once", reply, forms, calls)
	}
	approval, recorded, err := f.RecordedControl(fresh)
	if err != nil || !recorded {
		t.Fatal("the confirmed recovery was not recorded", err)
	}
	if approval.Status != "ACCEPTED" || approval.Revision != run.Revision+1 {
		t.Fatal("feedback or a different revision was mistaken for acceptance", approval)
	}
	currentRun, err := f.Show()
	if err != nil || currentRun.Revision != approval.Revision+1 || currentRun.Status != "ACTIVE" || len(currentRun.PendingAsks) != 0 {
		t.Fatalf("accepted recovery did not advance once: acceptance=%d current=%d status=%s asks=%v err=%v", approval.Revision, currentRun.Revision, currentRun.Status, currentRun.PendingAsks, err)
	}
	acceptedState := snapshotEngineRunTree(t, root, run.RunID)
	var saved struct{ Content workflow.State }
	if err := json.Unmarshal([]byte(acceptedState["state.json"]), &saved); err != nil {
		t.Fatal("original recovery decision state unavailable", err)
	}
	decision := saved.Content.Decisions[requestID]
	resolved := saved.Content.PendingAsks[requestID]
	if decision.EventID != string(fresh.Event.ID) || decision.Choice != fresh.Event.Decide.Choice || decision.Revision != approval.Revision ||
		len(saved.Content.Decisions) != len(originalState.Content.Decisions)+1 ||
		len(saved.Content.PendingAsks) != len(originalState.Content.PendingAsks) || !resolved.Resolved || !reflect.DeepEqual(resolved.Execution, request.Execution) {
		t.Fatal("persisted recovery did not resolve exactly the original candidate", decision, resolved)
	}
	attempt, execution, err := saved.Content.Execution(*request.Execution)
	currentAttempt, active := saved.Content.CurrentAttempt(request.Execution.Task)
	if err != nil || !active || currentAttempt.ID != originalAttempt.ID ||
		attempt.ActionID != originalAttempt.ActionID || attempt.BusinessFailures != originalAttempt.BusinessFailures ||
		len(attempt.Executions) != len(originalAttempt.Executions) ||
		!strings.Contains(execution.RetiredReason, requestID) || !reflect.DeepEqual(execution.Termination(), originalExecution.Termination()) {
		t.Fatal("continued recovery lost the original attempt, failure or retirement", attempt, execution, err)
	}
	caller.confirmation = func(any) error {
		t.Fatal("exact accepted candidate replay requested permission again")
		return nil
	}
	code, err = runWorkflowSubmit(args, caller)
	if code != 0 || err != nil || calls != 1 {
		t.Fatal("accepted selected candidate did not replay exactly", code, calls, err)
	}
	if !reflect.DeepEqual(acceptedState, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("exact selected recovery retry changed persisted facts")
	}
	accepted, recorded, err := f.RecordedControl(fresh)
	if err != nil || !recorded || accepted.Status != approval.Status || accepted.Revision != approval.Revision ||
		accepted.Kind != string(workflow.KindDecide) || accepted.EventID != string(fresh.Event.ID) ||
		accepted.RequestID != requestID || accepted.Confirmation != string(host.ConfirmationElicitation) {
		t.Fatal("accepted permission lost original selected Event", accepted, recorded, err)
	}
	if _, recorded, err := f.RecordedControl(abort); err != nil || recorded {
		t.Fatal("accepting fresh recorded the alternate abort decision", recorded, err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if replayed, recorded, err := reopened.RecordedControl(fresh); err != nil || !recorded || !reflect.DeepEqual(replayed, accepted) {
		t.Fatal("selected operation did not survive reopen", replayed, recorded, err)
	}
	replayed, forms := reviewRequirementNativeCallAs(t, root, fresh, caller, false, func(map[string]any) map[string]any {
		t.Fatal("ordinary MCP replay asked for a user form")
		return nil
	})
	if replayed["isError"] != false || forms != 0 || len(replyWork(replyText(t, replayed))) != 0 || !reflect.DeepEqual(acceptedState, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("ordinary MCP replay required nonexistent native input or changed accepted facts", replayed, forms)
	}
	t.Logf("Original recovery accepted at revision %d and advanced at revision %d; exact CLI and MCP replays preserved the run. Permission calls=%d", approval.Revision, currentRun.Revision, calls)
}

func TestWorkflowRecoveryUsesInstalledHostPermission(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	clearHostEnv(t)
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRunForHost(t, root, "claude", []string{host.Claude})
	run, abort, fresh := workflowRecoveryChoices(t, f)
	home, err := harness.NativeConfigRoot(host.Claude, workflowConfirmationValues(run))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	const session, toolID = "recovery-parent", "toolu_recovery"
	recordClaudeSession(t, home, root, session)
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, run.RunID, "control"), fresh)
	if err != nil {
		t.Fatal(err)
	}
	call, close := serveToolConnection(t, []string{"--root", root}, false, nil)
	defer close()
	submit := func() claudeReply {
		t.Helper()
		reply := claudeAnswer(t, call, "confirm_control", map[string]any{"root": root, "candidate": position, "source": map[string]string{"session": session}}, toolID)
		if reply.failed {
			t.Fatal("registered host control failed", reply)
		}
		return reply
	}
	before := snapshotEngineRunTree(t, root, run.RunID)
	preview := submit()
	if len(preview.facts.FeedbackDeliveries) != 1 || preview.facts.FeedbackDeliveries[0].ResumeRunID != "" {
		t.Fatal("a candidate preview must be opened by its original call", preview.facts)
	}
	marker := preview.facts.FeedbackDeliveries[0].ConfirmationMarker
	if marker == "" || preview.facts.FeedbackDeliveries[0].Feedback != workflowControlPresentation(fresh, false).text() || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("recovery changed before the original display", preview)
	}
	recordClaudeDisplay(t, session, toolID, marker)
	submit()
	accepted, ok, err := f.RecordedControl(fresh)
	if err != nil || !ok || accepted.Status != "ACCEPTED" || accepted.Revision != run.Revision+1 || accepted.EventID != string(fresh.Event.ID) ||
		accepted.RequestID != string(fresh.Event.Decide.Request) || accepted.Confirmation != string(host.ConfirmationHostPermission) {
		t.Fatal("missing original host-permission receipt", accepted, ok, err)
	}
	if _, recorded, err := f.RecordedControl(abort); err != nil || recorded {
		t.Fatal("host permission covered a different operation", recorded, err)
	}
	after := snapshotEngineRunTree(t, root, run.RunID)
	if submit(); !reflect.DeepEqual(after, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("replaying host permission changed the accepted run")
	}
	if Run("formal-gates", []string{"workflow", "submit", "--root", root, "--confirmation-candidate", strconv.Itoa(position)}, testIO()) != 0 ||
		!reflect.DeepEqual(after, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("CLI did not replay the same host permission without changing the run")
	}
}

func TestWorkflowValidationCandidateNamesOnlySelectedOriginalOption(t *testing.T) {
	ask := app.PendingAskFace{RequestID: "validation-request", Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "重试所选质量检查"}, {ID: "decline", Label: "保留当前阻塞"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY"}}
	run := app.Run{RunID: "original-run", Revision: 17, PendingAsks: []app.PendingAskFace{ask}}
	selected := app.ControlCandidate{Root: "original-root", Run: run, Event: workflow.Event{ID: "exact-approve", Decide: &workflow.DecidePayload{Request: "validation-request", Choice: "approve"}}}
	other := selected
	other.Event = workflow.Event{ID: "exact-decline", Decide: &workflow.DecidePayload{Request: "validation-request", Choice: "decline"}}
	for _, candidate := range []app.ControlCandidate{selected, other} {
		text := workflowControlPresentation(candidate, false).text()
		choice := int(0)
		if candidate.Event.Decide.Choice == "decline" {
			choice = 1
		}
		if !strings.Contains(text, "本次操作："+ask.Options[choice].Label) || strings.Contains(text, ask.Options[1-choice].Label) {
			t.Fatal("validation permission lists both original operations", text)
		}
	}
	preview := app.ControlCandidate{Root: selected.Root, Run: run}
	if reflect.DeepEqual(workflowControlFeedbackSource(preview, false), workflowControlFeedbackSource(selected, false)) || reflect.DeepEqual(workflowControlFeedbackSource(selected, false), workflowControlFeedbackSource(other, false)) {
		t.Fatal("Ask explanation or alternate selected operation reused candidate source")
	}
}

func TestWorkflowScopedQARetryPreviewUsesManifestCaseNumber(t *testing.T) {
	request := &workflow.ValidationRequest{Kind: "QA_RETRY", Mode: qa.ReviewBlackbox, AffectedCases: []string{"a"}}
	run := app.Run{Validation: &workflow.Validation{Sets: map[qa.ReviewKind]*workflow.CaseSet{qa.ReviewBlackbox: {
		Manifest: qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "z"}, {CaseID: "a"}}},
	}}}}
	candidate := app.ControlCandidate{Run: run, Event: workflow.Event{Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Validation: request, Options: []workflow.AskOption{{ID: "approve", Label: request.ApprovalLabel()}}}}}
	if text := workflowControlPresentation(candidate, false).text(); !strings.Contains(text, "受影响用例：第 2 条") || strings.Contains(text, "第 1 条") {
		t.Fatal("request preview did not use the frozen manifest case number", text)
	}
}

func TestWorkflowReviewedPlanUsesOneDisposition(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "no-split"}, true)
	run, err := f.Show()
	if err != nil || run.Review.PlanProposal == nil {
		t.Fatal("missing proposed plan", err)
	}
	pending, err := reviewFindingsInReportOrder(run)
	if err != nil || len(pending) != 1 || len(run.PendingAsks) != 1 {
		t.Fatal("the plan was not one decision", pending, err)
	}
	form := workflowReviewGroupForm(pending)
	if fields := form.RequestedSchema["properties"].(map[string]any); len(fields) != 2 || len(form.RequestedSchema["required"].([]string)) != 0 {
		t.Fatal("the plan must be one adopted-by-default item with a note", fields)
	}
	candidate := workflowPlanDecisionFixture(t, f)
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("plan was confirmed again", err)
	}
}

func TestWorkflowCandidateFeedbackUsesOriginalMCPEnvelope(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, candidate := reviewRequirementCandidateBeforeTechnicalReview(t)
	result, forms := reviewRequirementNativeCall(t, root, candidate, nil, true, func(map[string]any) map[string]any {
		t.Fatal("original candidate form preceded its explanation")
		return nil
	})
	if result["isError"] != false || forms != 0 {
		t.Fatal("unshown candidate did not return original MCP feedback", forms)
	}
	if _, internal := result["structuredContent"]; internal || quotedText(replyText(t, result)) != workflowControlPresentation(candidate, false).text() {
		t.Fatal("actual MCP conversation content was internal data or unrelated text", result)
	}
	body := workflowControlPresentation(candidate, false).text()
	if marker := host.ConfirmationMarker([]map[string]string{workflowControlFeedbackSource(candidate, false)}, body); !strings.HasPrefix(replyText(t, result), marker+"\n") {
		t.Fatal("actual MCP reply does not identify the original candidate", replyText(t, result))
	}
	unchanged, err := f.Show()
	if err != nil || unchanged.Revision != candidate.Run.Revision || unchanged.PendingRequirementAsk.Package != nil {
		t.Fatal("feedback boundary changed the original run", err)
	}
	caller := workflowControlResponseCaller(t, candidate.Run, result)
	const comment = "  请采用这版修订并保留原义。\n保留本次原换行。  "
	result, forms = reviewRequirementNativeCallAs(t, root, candidate, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"reason": comment}}
	})
	if result["isError"] != false || forms != 1 {
		t.Fatal("actual MCP sources plus completed explanation did not reach one original Form", forms)
	}
	told, reply := replyText(t, result), recordedUserReplies(t, f)[0]
	if strings.Contains(told, "决定尚未接纳") || showTask(t, told).text != comment || !reply.Accepted || reply.Choice != "accept" || reply.Decision != "proceed" || reply.Reason != comment || reply.RequestID != string(candidate.Event.Request.Request) || reply.EventID == "" {
		t.Fatal("one actual form did not return its accepted original material decision", result, reply)
	}
	current, err := f.Show()
	if err != nil || current.PendingRequirementAsk != nil || current.Review.RequirementRevision != candidate.Intake.Revision || !current.Review.Actions[0].Candidates[0].Findings[0].Revised {
		t.Fatal("one native form did not adopt the exact original material revision", current, err)
	}
	state := assertAcceptedMaterialBeforeTechnicalReview(t, f, current, candidate)
	accepted, recorded, err := f.RecordedControl(candidate)
	if err != nil || !recorded || accepted.Status != "ACCEPTED" || accepted.EventID != string(candidate.Event.ID) || accepted.Revision != candidate.Run.Revision+1 {
		t.Fatal("MCP response did not record the original event", recorded, err)
	}
	decision := state.Decisions[string(candidate.Event.Request.Request)]
	revision := state.RequirementRevisions[len(state.RequirementRevisions)-1]
	if decision.EventID != reply.EventID || decision.Choice != "proceed" || decision.Revision != candidate.Run.Revision+1 || decision.UserInput == nil || decision.UserInput.Text != comment || revision.RequestID != string(candidate.Event.Request.Request) || revision.Revision != candidate.Intake.Revision || revision.StateRevision != candidate.Run.Revision+1 || revision.Intake == nil || !bytes.Equal(mustJSON(t, revision.Intake), mustJSON(t, candidate.Intake.IntakeCandidate)) {
		t.Fatal("adopted decision and requirement receipt lost the original package or exact native text", decision, revision)
	}
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, current.RunID, "intake"))
	if err != nil {
		t.Fatal(err)
	}
	materialFound := false
	for _, path := range paths {
		var saved app.IntakePreview
		if err := readJSONFileInto(path, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.Revision == revision.Revision && saved.IntakeCandidate.Digest == revision.Intake.Digest {
			materialFound = saved.Content == candidate.Intake.Content && bytes.Equal(mustJSON(t, saved.Materials), mustJSON(t, candidate.Intake.Materials))
		}
	}
	if !materialFound {
		t.Fatal("adopted revision does not reference the exact saved original material contents")
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	caller = replyRetryCaller(t, current)
	result, forms = reviewRequirementNativeCallAs(t, root, candidate, caller, false, func(map[string]any) map[string]any {
		t.Fatal("lost-output recovery reopened the accepted form")
		return nil
	})
	if result["isError"] != false || forms != 0 || showTask(t, replyText(t, result)) != showTask(t, told) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("reopening the accepted original candidate lost its reply or changed state", result, forms)
	}
	caller = replyRetryCaller(t, current)
	acknowledgeShown(t, f, caller, told)
	before = snapshotEngineRunTree(t, root, current.RunID)
	result, forms = reviewRequirementNativeCallAs(t, root, candidate, caller, false, func(map[string]any) map[string]any {
		t.Fatal("delivered original candidate replay asked again")
		return nil
	})
	if result["isError"] != false || forms != 0 || strings.Contains(replyText(t, result), comment) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("normal retry repeated a delivered reply or changed accepted state", result, forms)
	}
	reopened, err := testDependencies().Open(root, current.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, recorded, err := reopened.RecordedControl(candidate); err != nil || !recorded {
		t.Fatal("original request identity did not survive reopen", recorded, err)
	}
	t.Log("The actual original MCP envelope precedes the completed explanation; one native reply accepts the exact Request and Decide, adopts the saved material content, and survives lost-output recovery and delivered retry without another form.")
}

func TestChildPlanPresentationShowsOnlyChanges(t *testing.T) {
	prior := &developmentplan.GranularityReview{Reason: "保留安排", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{
		{ID: "parse", Deliverable: "原解析职责"},
		{ID: "output", Deliverable: "未变化输出职责"},
		{ID: "help", Deliverable: "命令帮助"},
	}}
	changed := *prior
	changed.Batches = append([]developmentplan.DevelopmentBatch{}, prior.Batches...)
	changed.Batches = append(changed.Batches, developmentplan.DevelopmentBatch{ID: "diagnostics", Deliverable: "新增诊断"})
	changed.Batches[0].Deliverable = "新的解析职责"
	changed.Batches[2].DependsOn = []string{"parse"}
	candidate := childPlanCandidate(&changed, prior)
	candidate.Run.RunID, candidate.Run.MasterRunID = "child-run", "master-run"
	text := workflowControlPresentation(candidate, false).text()
	if !strings.Contains(text, "新的解析职责") || !strings.Contains(text, "分片已确认的计划有以下变化") || !strings.Contains(text, "- 开发单元「命令帮助」\n  - 依赖：") ||
		strings.Contains(text, "未变化输出职责") || strings.Contains(text, "安排理由") || strings.Contains(text, candidate.Run.RunID) || strings.Contains(text, `"dependsOn"`) {
		t.Fatal("changed child plan did not display only its differences", text)
	}
	form, err := workflowControlForm(candidate)
	if err != nil || !strings.HasPrefix(form.Message, "分片计划确认\n") || !strings.Contains(form.Message, "4 个开发单元") ||
		strings.Contains(form.Message, "新的解析职责") || len(form.RequestedSchema["properties"].(map[string]any)) != 1 {
		t.Fatal("child confirmation lost its scope or repeated the plan details", form, err)
	}
	candidate.Event = workflow.Event{Request: &workflow.RequestPayload{Control: workflow.ControlRecovery}}
	if _, ok := workflowControlDecisionAsk(candidate); ok {
		t.Fatal("new request borrowed an existing child decision")
	}
}

func TestRecoveryExplainsHostPermissionDenialOnlyForThatCause(t *testing.T) {
	const reason = "go build ./... failed: spawnSync go EPERM"
	task := workflow.TaskKey{Node: "development", Step: "development.worker"}
	for _, test := range []struct{ fact, quoted string }{{workflow.BlockingHostPermissionDenied, "执行者原文："}, {"", "宿主原文："}} {
		record := workflow.RecoveryRecord{RequestID: "recover", Action: workflow.RecoveryAsk, Task: task, Class: definition.FailureUserActionRequired, InterruptionReason: reason, BlockingFact: test.fact, Detail: "failure class USER_ACTION_REQUIRED routes to ASK"}
		candidate := app.ControlCandidate{Run: app.Run{RunID: "run", PendingAsks: []app.PendingAskFace{{RequestID: "recover", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: task}}}, RecoveryRecords: []workflow.RecoveryRecord{record}}}
		text := workflowControlPresentation(candidate, false).text()
		if !strings.Contains(text, "\n"+test.quoted+reason) || strings.Contains(text, record.Detail) {
			t.Fatal("recovery did not quote only its original cause", text)
		}
		if explained := strings.Contains(text, "宿主的权限或沙箱阻止了必要操作"); explained != (test.fact != "") {
			t.Fatal("host permission guidance does not match its cause", test.fact, text)
		}
	}
}

func TestTerminalControlFeedbackShowsFullMaterial(t *testing.T) {
	task := workflow.TaskKey{Node: "development", Step: "development.worker"}
	candidate := app.ControlCandidate{Run: app.Run{RunID: "run", PendingAsks: []app.PendingAskFace{{RequestID: "recover", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: task}}}, RecoveryRecords: []workflow.RecoveryRecord{{Task: task, RequestID: "recover", Action: workflow.RecoveryAsk, InterruptionReason: "原连接中断"}}}}
	if body := workflowControlPresentation(candidate, false).text(); !strings.Contains(body, "原连接中断") {
		t.Fatal("full terminal material omitted the original cause", body)
	}
	var log bytes.Buffer
	if err := requireWorkflowControlFeedback(IO{Stdin: os.Stdin, Stderr: &log}, candidate, false); err == nil || log.Len() != 0 {
		t.Fatal("redirected output was treated as the interactive terminal", err, log.String())
	}
	if userTerminal(os.Stdin) && userTerminal(os.Stderr) {
		if err := requireWorkflowControlFeedback(IO{Stdin: os.Stdin, Stderr: os.Stderr}, candidate, false); err != nil {
			t.Fatal(err)
		}
	}
}
