package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

// The native conversation contains the unchanged original MCP response, then
// one completed assistant message with the exact declared problem and fix.
func workflowControlResponseCaller(t *testing.T, run facade.Run, response map[string]any, problem, fix string) IO {
	t.Helper()
	view := nativeReplyResult(t, response)
	var sources []map[string]string
	if response["isError"] != false || view["boundary"] != "HOST_FEEDBACK" || json.Unmarshal(mustJSON(t, view["feedbackSources"]), &sources) != nil || len(sources) == 0 {
		t.Fatal("fixture requires the original successful feedback envelope", response)
	}
	caller := reviewSourceConversationCaller(t, run, sources, problem+"\n\n"+fix)
	for _, source := range sources {
		caller.presentation = append(caller.presentation, workflowPresentation{Source: source, Problem: problem, Fix: fix})
	}
	thread, err := host.FindCodexThread(run.Settings.Values.Native["codexConfigRoot"], feedbackParent)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(thread.Path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	replaced := 0
	for index, line := range lines {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil || record["type"] != "response_item" {
			continue
		}
		payload := record["payload"].(map[string]any)
		if payload["type"] == "custom_tool_call_output" && payload["call_id"] == "feedback-source-call" {
			payload["output"] = []any{map[string]string{"type": "input_text", "text": string(mustJSON(t, response))}}
			lines[index] = string(mustJSON(t, record))
			replaced++
		}
	}
	if replaced != 1 {
		t.Fatal("fixture did not retain one original response output", replaced)
	}
	mustWriteCLI(t, thread.Path, strings.Join(lines, "\n")+"\n")
	return caller
}

func TestWorkflowControlExplainsCurrentPlanAndDependencies(t *testing.T) {
	plan := &protocol.GranularityReview{Reason: "解析和输出通过命令接口衔接", Batches: []protocol.DevelopmentBatch{
		{ID: "parse", Deliverable: "解析输入", Interfaces: "提供解析后的请求", Handoff: "交付请求接口"},
		{ID: "output", Deliverable: "生成输出", DependsOn: []string{"parse"}, Owner: "输出职责", Handoff: "接纳解析后的请求"},
	}}
	run := facade.Run{RunID: "opaque-run", Revision: 19, Review: facade.ReviewFace{ReadinessProposal: plan}, PendingAsks: []facade.PendingAskFace{{RequestID: "current", Control: protocol.ControlSelectRoute}}}
	candidate := facade.ControlCandidate{Run: run, Event: protocol.Event{Decide: &protocol.DecidePayload{Request: "current"}}}
	text := workflowControlDecisionText(candidate)
	for _, part := range []string{"开发批次 1：解析输入", "开发批次 2：生成输出", "先完成开发批次 1"} {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in %s", part, text)
		}
	}
	for _, part := range []string{"opaque-run", `"revision"`, `"batches"`, `"request"`, "交付请求接口", "接纳解析后的请求", "输出职责", "接口衔接", "交接："} {
		if strings.Contains(text, part) {
			t.Errorf("internal payload leaked: %q", part)
		}
	}
	form := workflowControlConfirmationForm(candidate)
	if form.Message != "开发计划及路线确认" || len(form.RequestedSchema["properties"].(map[string]any)) != 0 {
		t.Fatal("permission gained an extra business choice", form)
	}
	newRequest := candidate
	newRequest.Event = protocol.Event{Request: &protocol.RequestPayload{Control: protocol.ControlRecovery}}
	if _, ok := workflowControlDecisionAsk(newRequest); ok {
		t.Fatal("new request borrowed an existing pending decision")
	}
	run.PendingAsks[0].Control = protocol.ControlConfirmTopology
	run.Review.ReadinessProposal = &protocol.GranularityReview{Reason: "同一命令内紧密耦合，统一实现", Batches: plan.Batches[:1]}
	text = workflowControlDecisionText(facade.ControlCandidate{Run: run})
	if !strings.Contains(text, "保持一个流程") || !strings.Contains(text, "同一命令内紧密耦合，统一实现") {
		t.Fatal("missing actual no-split rationale", text)
	}
}

func TestWorkflowFullTestFeedbackPrecedesUserDecision(t *testing.T) {
	candidate := facade.ControlCandidate{Root: "original-root", Run: facade.Run{RunID: "original-run", Revision: 4}, Event: protocol.Event{ID: "original-test-request"}, FullTestInvocation: &facade.CheckInvocationFace{Tool: "shell", Arguments: []string{"-c", "echo suite"}, Command: "echo suite", WorkingDirectory: "original-workspace", Environment: map[string]any{"MODE": "suite"}, SourceIdentity: "original-version", SourceDigest: "original-digest"}}
	message, err := workflowFullTestMessage(*candidate.FullTestInvocation)
	if err != nil {
		t.Fatal(err)
	}
	forms := 0
	streams := IO{nativeForm: func(any) error { forms++; return nil }}
	var feedback *workflowControlFeedbackRequired
	if err := requireWorkflowControlFeedback(streams, candidate, false); !errors.As(err, &feedback) || feedback.feedback != message || forms != 0 {
		t.Fatal("full-test call did not return its complete original feedback first", err, forms)
	}
	if strings.Contains(message, candidate.FullTestInvocation.SourceIdentity) || strings.Contains(message, candidate.FullTestInvocation.SourceDigest) {
		t.Fatal("internal source identity appeared in chat", message)
	}
	streams.presentation = []workflowPresentation{{Source: workflowControlFeedbackSource(candidate, false)}}
	if err := requireWorkflowControlFeedback(streams, candidate, false); err != nil || forms != 0 {
		t.Fatal("continuation substituted for an actual user decision", err, forms)
	}
}

func TestWorkflowControlExplainsOnlyCurrentInterruption(t *testing.T) {
	ask := facade.PendingAskFace{RequestID: "current", Control: protocol.ControlRecovery, Options: []protocol.AskOption{{ID: "fresh", Label: "fresh"}}}
	run := facade.Run{PendingAsks: []facade.PendingAskFace{ask}, RecoveryRecords: []protocol.RecoveryRecord{
		{Action: protocol.RecoveryAsk, RequestID: "unrelated", InterruptionReason: "不属于当前中断"},
		{Action: protocol.RecoveryAsk, RequestID: "current", InterruptionReason: "执行连接中断", Detail: "原执行尚无可靠终态"},
	}}
	text := workflowControlDecisionText(facade.ControlCandidate{Run: run})
	if !strings.Contains(text, "执行连接中断") || !strings.Contains(text, "原执行尚无可靠终态") || !strings.Contains(text, "怎么处理：fresh") || strings.Contains(text, "不属于当前中断") {
		t.Fatal(text)
	}
}

func TestWorkflowRecoveryNamesTheAlreadySelectedExecution(t *testing.T) {
	const originalLabel = "Continue the already selected original execution"
	ask := facade.PendingAskFace{RequestID: "current", Control: protocol.ControlRecovery, Options: []protocol.AskOption{{ID: "resume", Label: originalLabel}}}
	run := facade.Run{PendingAsks: []facade.PendingAskFace{ask}}
	text := workflowControlDecisionText(facade.ControlCandidate{Run: run})
	if !strings.Contains(text, "待决定：恢复未完成工作") || !strings.Contains(text, "怎么处理："+originalLabel) {
		t.Fatal("chat did not identify the original selected execution", text)
	}
}

func TestWorkflowHandoffShowsItsActualReasonAndOriginalInterruption(t *testing.T) {
	ask := facade.PendingAskFace{RequestID: "handoff", Control: protocol.ControlRecovery, Options: []protocol.AskOption{{ID: "fresh", Label: "Transfer unfinished work to a new developer on the same host"}}}
	current := protocol.RecoveryRecord{Action: protocol.RecoveryAsk, RequestID: "handoff", ActionID: "original-action", AttemptID: "original-attempt", Handoff: true, Detail: "用户请求交接未完成工作"}
	run := facade.Run{PendingAsks: []facade.PendingAskFace{ask}, RecoveryRecords: []protocol.RecoveryRecord{
		{ActionID: "original-action", AttemptID: "original-attempt", InterruptionReason: "真实原执行中断原因"},
		{ActionID: "other-action", AttemptID: "original-attempt", InterruptionReason: "不相关的中断原因"},
		current,
	}}
	text := workflowControlDecisionText(facade.ControlCandidate{Run: run})
	if !strings.Contains(text, "真实原执行中断原因") || !strings.Contains(text, current.Detail) || strings.Contains(text, "不相关的中断原因") || strings.Contains(text, "未记录明确的中断原因") {
		t.Fatal("handoff lost its actual user request or original interruption", text)
	}
	run.RecoveryRecords = []protocol.RecoveryRecord{current}
	text = workflowControlDecisionText(facade.ControlCandidate{Run: run})
	if !strings.Contains(text, current.Detail) || !strings.Contains(text, "未完成工作等待决定是否交接") || strings.Contains(text, "未记录明确的中断原因") {
		t.Fatal("direct handoff invented an interruption", text)
	}
}

func TestWorkflowControlExplainsBoundValidationWithoutHistory(t *testing.T) {
	request := &protocol.ValidationRequest{Kind: "RETRY", Remedies: []string{"RETRY", "WAIVE", "REQUEST_REQUIREMENT_CHANGE", "ABORT"}, Obligations: []string{"opaque-problem"}, Summary: json.RawMessage(`{"Detail":{"Rejection":{"reason":"当前返回缺少完成证据"},"History":[{"Message":"过往评论"}],"Digest":"opaque-digest"}}`)}
	ask := facade.PendingAskFace{RequestID: "current", Control: protocol.ControlValidation, Validation: request, Options: []protocol.AskOption{{ID: "approve", Label: "One additional execution attempt"}, {ID: "decline", Label: "Keep the obligation blocked"}}}
	run := facade.Run{PendingAsks: []facade.PendingAskFace{ask}, Validation: &protocol.Validation{Problems: map[string]*protocol.ValidationProblem{"opaque-problem": {FindingIDs: []string{"opaque-finding"}}}, Findings: map[string]*protocol.ValidationFinding{"opaque-finding": {Raw: &review.Finding{Message: "验证输出未覆盖取消操作"}}}}}
	text := workflowControlDecisionText(facade.ControlCandidate{Run: run})
	for _, part := range []string{"当前返回缺少完成证据", "验证输出未覆盖取消操作", "检查项 1"} {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in %s", part, text)
		}
	}
	for _, part := range []string{"opaque-problem", "opaque-finding", "opaque-digest", "过往评论", `"Detail"`} {
		if strings.Contains(text, part) {
			t.Errorf("unexpected %q in %s", part, text)
		}
	}
	for _, part := range []string{"当前执行重试额度已用完；可只追加一次当前执行。", "豁免本次明确选中的检查义务，不将它们记为验证通过。", "提出需求修订，另行确认这次修订。", "终止当前流程。", "怎么处理：One additional execution attempt", "怎么处理：Keep the obligation blocked"} {
		if strings.Count(text, part) != 1 {
			t.Errorf("original choice or Chinese consequence missing or repeated: %q in %s", part, text)
		}
	}
}

// A real interrupted invocation supplies the original recovery Ask and both
// candidates; display tests do not replace their protocol identities.
func workflowRecoveryDecisionFixture(t *testing.T) (string, *facade.Facade, facade.Run, facade.ControlCandidate, facade.ControlCandidate) {
	t.Helper()
	root := t.TempDir()
	nativeReviewHome(t)
	f := startNativeReviewRun(t, root)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var action, provider string
	for id, reference := range run.WorkerMaterials {
		action = id
		var material worker.Material
		if err := readJSONFileInto(reference.Path, &material); err != nil {
			t.Fatal(err)
		}
		provider = material.Input.Provider
	}
	spawn, err := protocol.NewSpawnReceiptEvent("interrupted-native-review", action, provider, "interrupted-original-session", protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.Submit(spawn); err != nil {
		t.Fatal(err)
	}
	failure, err := protocol.NewWorkerResultEvent("interrupted-original-result", action, provider, protocol.OutcomeRuntimeError, "original-interruption-evidence", "USER_ACTION_REQUIRED")
	if err != nil {
		t.Fatal(err)
	}
	failure.Result.InterruptionReason = "Original native interaction needs a recovery choice."
	if _, run, err = f.Submit(failure); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.ObserveNativeCompletion(root, run.RunID, action, provider, "interrupted-original-session"); err != nil {
		t.Fatal(err)
	}
	for _, edge := range []string{protocol.LifecycleStart, protocol.LifecycleStop} {
		event, err := protocol.NewLifecycleEventEvent(protocol.EventID("interrupted:"+edge), provider, "interrupted-original-session", edge)
		if err != nil {
			t.Fatal(err)
		}
		if _, run, err = f.Submit(event); err != nil {
			t.Fatal(err)
		}
	}
	resume, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "resume", Reason: "Continue original execution"})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	if resume.Event.ID == fresh.Event.ID || resume.Event.Decide.Request != fresh.Event.Decide.Request {
		t.Fatal("fixture lacks distinct choices on the same original Ask")
	}
	return root, f, run, resume, fresh
}

func TestWorkflowRecoveryCandidatePresentationBindsSelectedOperation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run, resume, fresh := workflowRecoveryDecisionFixture(t)
	originalAsk := run.PendingAsks[0]
	label := func(choice protocol.AskOptionID) string {
		for _, option := range originalAsk.Options {
			if option.ID == choice {
				return option.Label
			}
		}
		t.Fatal("original recovery option missing", choice)
		return ""
	}
	resumeLabel, freshLabel := label(resume.Event.Decide.Choice), label(fresh.Event.Decide.Choice)
	resumeText, freshText := workflowControlDecisionText(resume), workflowControlDecisionText(fresh)
	if resumeText == freshText || reflect.DeepEqual(workflowControlFeedbackSource(resume, false), workflowControlFeedbackSource(fresh, false)) {
		t.Fatal("different original decisions share presentation source or wording")
	}
	for _, check := range []struct {
		candidate             facade.ControlCandidate
		text, selected, other string
	}{{resume, resumeText, resumeLabel, freshLabel}, {fresh, freshText, freshLabel, resumeLabel}} {
		form := workflowControlConfirmationForm(check.candidate)
		if form.Message != check.selected || !strings.Contains(check.text, "本次操作："+check.selected) || strings.Contains(check.text, check.other) || strings.Contains(check.text, string(check.candidate.Event.ID)) {
			t.Fatal("permission lacks its actual selected operation or repeats all choices", form.Message)
		}
	}
	caller := reviewPresentedSourceCaller(t, run, []map[string]string{workflowControlFeedbackSource(resume, false)}, resumeText)
	var required *workflowControlFeedbackRequired
	if err := requireWorkflowControlFeedback(caller, fresh, false); !errors.As(err, &required) {
		t.Fatal("display of resume authorized fresh", err)
	}
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, run.RunID, "control"), fresh)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, facade.EngineNamespace, run.RunID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := facade.StartConfiguration(root, run.Configuration.Name)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	denied := errors.New("Actual host declined this selected operation")
	confirm := func(value any) error {
		calls++
		form, ok := value.(*harness.Form)
		if !ok || form.Message != freshLabel || strings.Contains(form.Message, resumeLabel) {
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
	if feedback["isError"] != false || nativeReplyResult(t, feedback)["boundary"] != "HOST_FEEDBACK" || forms != 0 || calls != 0 {
		t.Fatal("confirm_control accepted another choice's display", feedback, forms, calls)
	}
	caller = workflowControlResponseCaller(t, run, feedback, "原执行因原生交互中断，需要选择恢复方式。", "将未完成工作交接给新的执行，保留已完成事实。")
	caller.Stdout, caller.Stderr, caller.nativeForm, caller.confirmation = io.Discard, io.Discard, confirm, confirm
	code, err = runWorkflowSubmit(args, caller)
	if code == 0 || !errors.Is(err, denied) || calls != 1 {
		t.Fatal("own displayed original candidate did not reach one cancellable permission", code, calls, err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("refused or unshown selected operation changed original state", err)
	}
	current, err := facade.StartConfiguration(root, run.Configuration.Name)
	if err != nil || !reflect.DeepEqual(configuration, current) {
		t.Fatal("presentation or refusal changed saved configuration", err)
	}
	result, err := callConfirmationTool("confirm_control", mustJSON(t, map[string]any{"root": root, "candidate": position, "presentation": caller.presentation}), caller, confirm, root, "")
	if err != nil || calls != 1 {
		t.Fatalf("host-permitted confirm_control did not accept its own displayed original candidate without an extra permission: calls=%d err=%v", calls, err)
	}
	var admitted map[string]any
	if json.Unmarshal(mustJSON(t, result), &admitted) != nil || admitted["acceptance"] == nil || admitted["acceptance"].(map[string]any)["status"] != "ACCEPTED" || admitted["acceptance"].(map[string]any)["revision"] != float64(run.Revision+1) {
		t.Fatal("feedback or a different revision was mistaken for acceptance", result)
	}
	currentRun, err := f.Show()
	if err != nil || currentRun.Revision != run.Revision+1 {
		t.Fatal("selected recovery did not accept exactly its original revision", currentRun, err)
	}
	acceptedState := snapshotEngineRunTree(t, root, run.RunID)
	caller.confirmation = func(any) error { t.Fatal("exact accepted candidate replay requested permission again"); return nil }
	code, err = runWorkflowSubmit(args, caller)
	if code != 0 || err != nil || calls != 1 {
		t.Fatal("accepted selected candidate did not replay exactly", code, calls, err)
	}
	if !reflect.DeepEqual(acceptedState, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("exact selected recovery retry changed persisted facts")
	}
	accepted, recorded, err := f.RecordedControl(fresh)
	if err != nil || !recorded || accepted.Status != "ACCEPTED" {
		t.Fatal("accepted permission lost original selected Event", accepted, recorded, err)
	}
	if _, recorded, err := f.RecordedControl(resume); err != nil || recorded {
		t.Fatal("accepting fresh recorded the alternate resume decision", recorded, err)
	}
	reopened, err := facade.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, recorded, err := reopened.RecordedControl(fresh); err != nil || !recorded {
		t.Fatal("selected operation did not survive reopen", recorded, err)
	}
	replayed, forms := reviewRequirementNativeCallAs(t, root, fresh, caller, false, func(map[string]any) map[string]any { t.Fatal("ordinary MCP replay asked for a user form"); return nil })
	if replayed["isError"] != false || forms != 0 || nativeReplyResult(t, replayed)["userReply"] != nil || !reflect.DeepEqual(acceptedState, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("ordinary MCP replay required nonexistent native input or changed accepted facts", replayed, forms)
	}
	var saved struct{ Content protocol.State }
	body, err := os.ReadFile(statePath)
	if err != nil || json.Unmarshal(body, &saved) != nil {
		t.Fatal("original recovery decision state unavailable", err)
	}
	decision := saved.Content.Decisions[string(fresh.Event.Decide.Request)]
	if decision.EventID != string(fresh.Event.ID) || decision.Choice != fresh.Event.Decide.Choice || decision.Revision != run.Revision+1 {
		t.Fatal("persisted recovery decision lost its selected candidate or revision", decision)
	}
	t.Logf("Same Ask, distinct original events; stale display blocked CLI and confirm_control before permission; own fresh display reached a cancelled CLI permission then original host-permitted confirm_control; exact CLI replay added no approval. calls=%d", calls)
}

func TestWorkflowValidationCandidateNamesOnlySelectedOriginalOption(t *testing.T) {
	ask := facade.PendingAskFace{RequestID: "validation-request", Control: protocol.ControlValidation, Options: []protocol.AskOption{{ID: "approve", Label: "Approve the displayed action"}, {ID: "decline", Label: "Keep the current obligations"}}, Validation: &protocol.ValidationRequest{Kind: "RETRY"}}
	run := facade.Run{RunID: "original-run", Revision: 17, PendingAsks: []facade.PendingAskFace{ask}}
	selected := facade.ControlCandidate{Root: "original-root", Run: run, Event: protocol.Event{ID: "exact-approve", Decide: &protocol.DecidePayload{Request: "validation-request", Choice: "approve"}}}
	other := selected
	other.Event = protocol.Event{ID: "exact-decline", Decide: &protocol.DecidePayload{Request: "validation-request", Choice: "decline"}}
	for _, candidate := range []facade.ControlCandidate{selected, other} {
		text := workflowControlDecisionText(candidate)
		choice := int(0)
		if candidate.Event.Decide.Choice == "decline" {
			choice = 1
		}
		if !strings.Contains(text, "本次操作："+ask.Options[choice].Label) || strings.Contains(text, ask.Options[1-choice].Label) {
			t.Fatal("validation permission lists both original operations", text)
		}
	}
	preview := facade.ControlCandidate{Root: selected.Root, Run: run}
	if reflect.DeepEqual(workflowControlFeedbackSource(preview, false), workflowControlFeedbackSource(selected, false)) || reflect.DeepEqual(workflowControlFeedbackSource(selected, false), workflowControlFeedbackSource(other, false)) {
		t.Fatal("Ask explanation or alternate selected operation reused candidate source")
	}
}

func TestWorkflowReviewedNoSplitUsesOriginalPlanThroughPendingAsk(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split"}, true)
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != protocol.ControlConfirmTopology {
		t.Fatal("original topology decision is not pending", err)
	}
	caller := IO{Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard}
	forms := 0
	caller.nativeForm = func(any) error { forms++; return errors.New("unexpected native form") }
	caller.confirmation = caller.nativeForm
	for _, expected := range []protocol.ControlKind{protocol.ControlConfirmTopology, protocol.ControlSelectRoute} {
		before, err := f.Show()
		if err != nil || len(before.PendingAsks) != 1 || before.PendingAsks[0].Control != expected {
			t.Fatalf("original %s Ask missing: %+v %v", expected, before.PendingAsks, err)
		}
		waiting, err := consumeWorkflow(caller, f, root, before.RunID)
		if err != nil || waiting.Boundary != "ASK" || forms != 0 || waiting.Run.Revision != before.Revision || !reflect.DeepEqual(waiting.Run.PendingAsks, before.PendingAsks) {
			t.Fatalf("original %s Ask was not returned unchanged to conversation: %+v forms=%d err=%v", expected, waiting, forms, err)
		}
		choice, reason := "no-split", before.Review.ReadinessProposal.Reason
		if expected == protocol.ControlSelectRoute {
			choice, reason = "approve", "The user confirms this exact development plan"
		}
		candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: choice, Reason: reason})
		if err != nil || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != before.PendingAsks[0].RequestID {
			t.Fatalf("conversation lost the original %s choice: %v", expected, err)
		}
		position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, before.RunID, "control"), candidate)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"root": root, "candidate": position})
		if _, err := callConfirmationTool("confirm_conversation", body, caller, caller.confirmation, root, ""); err != nil {
			t.Fatalf("explicit conversation decision was not accepted: %v", err)
		}
		accepted, recorded, err := f.RecordedControl(candidate)
		if err != nil || !recorded || accepted.Status != "ACCEPTED" || accepted.Confirmation != "conversation" || forms != 0 {
			t.Fatalf("conversation changed original candidate or used a form: %+v %t forms=%d err=%v", accepted, recorded, forms, err)
		}
		if expected == protocol.ControlConfirmTopology {
			if requested, err := f.RequestWorkflowChoice(); err != nil || !requested {
				t.Fatalf("original development plan Ask missing: %t %v", requested, err)
			}
		}
	}
}

func TestWorkflowCandidateFeedbackUsesOriginalMCPEnvelope(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, candidate := reviewRequirementCandidate(t)
	result, forms := reviewRequirementNativeCall(t, root, candidate, nil, true, func(map[string]any) map[string]any {
		t.Fatal("original candidate form preceded its explanation")
		return nil
	})
	if result["isError"] != false || forms != 0 {
		t.Fatal("unshown candidate did not return original MCP feedback", forms)
	}
	view, ok := result["structuredContent"].(map[string]any)
	if !ok || view["boundary"] != "HOST_FEEDBACK" {
		t.Fatal("actual MCP feedback lacks its original structured source")
	}
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if text != workflowControlFeedbackText(candidate, false) || json.Valid([]byte(text)) || view["feedback"] != text {
		t.Fatal("actual MCP conversation content was internal JSON or unrelated text")
	}
	var sources []map[string]string
	if err := json.Unmarshal(mustJSON(t, view["feedbackSources"]), &sources); err != nil || len(sources) != 1 || !reflect.DeepEqual(sources[0], workflowControlFeedbackSource(candidate, false)) {
		t.Fatal("actual MCP source differs from the original candidate", err)
	}
	unchanged, err := f.Show()
	if err != nil || unchanged.Revision != candidate.Run.Revision || unchanged.PendingRequirementAsk != nil {
		t.Fatal("feedback boundary changed the original run", err)
	}
	caller := workflowControlResponseCaller(t, candidate.Run, result, candidate.Run.Review.Actions[0].Candidates[0].Findings[0].Evidence.Message, "补齐文档中的命令说明，并采用本次已保存的需求修订。")
	const comment = "  请采用这版修订并保留原义。\n保留本次原换行。  "
	result, forms = reviewRequirementNativeCallAs(t, root, candidate, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]string{"choice": "CONFIRM", "reason": comment}}
	})
	if result["isError"] != false || forms != 1 {
		t.Fatal("actual MCP sources plus completed explanation did not reach one original Form", forms)
	}
	view = nativeReplyResult(t, result)
	reply, ok := view["userReply"].(map[string]any)
	if view["boundary"] != "USER_REPLY" || !ok || reply["accepted"] != true || reply["choice"] != "CONFIRM" || reply["decision"] != "proceed" || reply["reason"] != comment || reply["requestId"] != string(candidate.Event.ID) || reply["eventId"] == "" {
		t.Fatal("one actual form did not return its accepted original material decision", result)
	}
	current, err := f.Show()
	if err != nil || current.Revision != candidate.Run.Revision+2 || current.PendingRequirementAsk != nil || current.Review.RequirementRevision != candidate.Intake.Revision || !current.Review.Actions[0].Candidates[0].Findings[0].Revised {
		t.Fatal("one native form did not adopt the exact original material revision", current, err)
	}
	accepted, recorded, err := f.RecordedControl(candidate)
	if err != nil || !recorded || accepted.Status != "ACCEPTED" || accepted.EventID != string(candidate.Event.ID) || accepted.Revision != candidate.Run.Revision+1 {
		t.Fatal("MCP response did not record the original event", recorded, err)
	}
	var state struct{ Content protocol.State }
	body, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, current.RunID, "state.json"))
	if err != nil || json.Unmarshal(body, &state) != nil {
		t.Fatal("original accepted state unavailable", err)
	}
	decision := state.Content.Decisions[string(candidate.Event.ID)]
	revision := state.Content.RequirementRevisions[len(state.Content.RequirementRevisions)-1]
	if decision.EventID != reply["eventId"] || decision.Choice != "proceed" || decision.Revision != current.Revision || decision.UserInput == nil || decision.UserInput.Text != comment || revision.RequestID != string(candidate.Event.ID) || revision.Revision != candidate.Intake.Revision || revision.StateRevision != current.Revision || revision.Intake == nil || !bytes.Equal(mustJSON(t, revision.Intake), mustJSON(t, candidate.Intake.IntakeCandidate)) {
		t.Fatal("adopted decision and requirement receipt lost the original package or exact native text", decision, revision)
	}
	paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, current.RunID, "intake"))
	if err != nil {
		t.Fatal(err)
	}
	materialFound := false
	for _, path := range paths {
		var saved facade.IntakePreview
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
	originalReply := view["userReply"]
	before := snapshotEngineRunTree(t, root, current.RunID)
	caller = replyRetryCaller(t, current, result, "missing")
	result, forms = reviewRequirementNativeCallAs(t, root, candidate, caller, false, func(map[string]any) map[string]any {
		t.Fatal("lost-output recovery reopened the accepted form")
		return nil
	})
	recovered, _ := nativeReplyResult(t, result)["userReply"].(map[string]any)
	delivery := recovered["delivery"]
	delete(recovered, "delivery")
	if result["isError"] != false || forms != 0 || delivery != "unknown" || !reflect.DeepEqual(recovered, originalReply) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("reopening the accepted original candidate lost its reply, claimed its delivery or changed state", result, forms)
	}
	caller = replyRetryCaller(t, current, result, "wait")
	result, forms = reviewRequirementNativeCallAs(t, root, candidate, caller, false, func(map[string]any) map[string]any {
		t.Fatal("delivered original candidate replay asked again")
		return nil
	})
	if result["isError"] != false || forms != 0 || nativeReplyResult(t, result)["userReply"] != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
		t.Fatal("normal retry repeated a delivered reply or changed accepted state", result, forms)
	}
	reopened, err := facade.Open(root, current.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, recorded, err := reopened.RecordedControl(candidate); err != nil || !recorded {
		t.Fatal("original request identity did not survive reopen", recorded, err)
	}
	t.Log("The actual original MCP envelope precedes the completed explanation; one native reply accepts the exact Request and Decide, adopts the saved material content, and survives lost-output recovery and delivered retry without another form.")
}
