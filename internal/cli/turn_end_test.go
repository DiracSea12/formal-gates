package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"path/filepath"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

const zcodeTurnSession = "sess_fea53bd1-e237-4ce8-a1bf-7dacdaafff2d"

// zcodeTurnFixture is a workflow a ZCode conversation started, with one review
// result waiting for the conversation to verify it.
func zcodeTurnFixture(t *testing.T) (string, *app.Application, app.ControlCandidate, IO) {
	t.Helper()
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSourceFixture(t, false, false, func(t *testing.T, root string) *app.Application {
		return startAdmittedEngineRunForOwner(t, root, host.ZCode, app.OwnerBinding{Session: zcodeTurnSession}, []string{"codex"})
	})
	caller := IO{
		Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard,
		nativeTool: "drive", nativeCall: &host.Call{Provider: host.ZCode, Session: zcodeTurnSession}, owner: &app.OwnerBinding{Session: zcodeTurnSession, Provider: host.ZCode},
	}
	return root, f, verification, caller
}

// zcodeStopPayload is the input ZCode writes to a Stop hook. It names the
// session in both spellings and a transcript it generates for that one call.
func zcodeStopPayload(t *testing.T, root, session string, continued bool) []byte {
	t.Helper()
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	const message = "请先看下面的正文。"
	return mustJSON(t, map[string]any{
		"hook_event_name": "Stop", "hookEventName": "Stop", "cwd": root, "permission_mode": "bypassPermissions",
		"session_id": session, "sessionId": session, "turnId": "turn-1", "transcript_path": transcript,
		"last_assistant_message": message, "responseText": message, "stop_hook_active": continued, "stopHookActive": continued,
	})
}

// turnEndReply runs the installed hook command and returns what the host reads.
func turnEndReply(t *testing.T, provider string, payload []byte) string {
	t.Helper()
	var out, diagnostics bytes.Buffer
	code := Run("formal-gates", []string{"hook", "decide", "--provider", provider}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: bytes.NewReader(payload), Stdout: &out, Stderr: &diagnostics})
	if code != 0 || diagnostics.Len() != 0 {
		t.Fatal("the turn-end hook failed", code, out.String(), diagnostics.String())
	}
	return out.String()
}

func requireContinuedTurn(t *testing.T, step, reply string) {
	t.Helper()
	var decision map[string]string
	if err := json.Unmarshal([]byte(reply), &decision); err != nil || !maps.Equal(decision, map[string]string{"decision": "block", "reason": "流程还没有走完。再次调用 drive。"}) {
		t.Fatal(step, "主会话须继续并只被要求再次调用 drive", reply, err)
	}
}

func requireEndedTurn(t *testing.T, step, reply string) {
	t.Helper()
	if reply != "" {
		t.Fatal(step, "主会话须正常结束", reply)
	}
}

func TestZCodeTurnContinuesWhileTheWorkflowNeedsNoUserMessage(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, verification, caller := zcodeTurnFixture(t)
	stop := func(continued bool) string {
		t.Helper()
		before := mustJSON(t, nativeConsumerState(t, f))
		reply := turnEndReply(t, host.ZCode, zcodeStopPayload(t, root, zcodeTurnSession, continued))
		if !bytes.Equal(before, mustJSON(t, nativeConsumerState(t, f))) {
			t.Fatal("结束检查改动了流程状态")
		}
		return reply
	}
	const note = "先保留原文。"
	forms := 0
	drive := func(reply map[string]any) string {
		t.Helper()
		args := map[string]any{}
		if reply != nil {
			args["reply"] = reply
		}
		return showDriveView(t, root, caller, args, func(value any) error {
			forms++
			form := value.(*harness.Form)
			form.Action, form.Content = "cancel", mustJSON(t, map[string]string{"note": note})
			return nil
		})
	}

	requireContinuedTurn(t, "审查结果待核实：", stop(false))
	if _, _, err := f.SubmitControl(host.Call{}, verification, nil); err != nil {
		t.Fatal(err)
	}
	missing := showTask(t, drive(nil))
	body := showTask(t, drive(map[string]any{"item": missing.item, "fix": "在命令参考中加入两条可直接运行的示例。"}))
	if forms != 0 {
		t.Fatal("正文交回前打开了表单")
	}
	requireContinuedTurn(t, "正文已发出、表单待打开：", stop(false))
	requireContinuedTurn(t, "宿主标明已续过，由宿主自己的上限收口：", stop(true))
	requireEndedTurn(t, "其他会话：", turnEndReply(t, host.ZCode, zcodeStopPayload(t, root, "sess_00000000-0000-4000-8000-000000000000", false)))
	requireEndedTurn(t, "没有流程的项目：", turnEndReply(t, host.ZCode, zcodeStopPayload(t, t.TempDir(), zcodeTurnSession, false)))

	words := showTask(t, drive(map[string]any{"item": body.item}))
	if forms != 1 || words.text != note {
		t.Fatal("交回正文后须打开表单并交付用户原话", forms, words)
	}
	requireContinuedTurn(t, "用户原话待展示：", stop(false))
	reopenDecisionReply(t, drive(map[string]any{"item": words.item}), f.RunID())
	requireEndedTurn(t, "用户已关闭表单：", stop(false))

	abort, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "用户在对话中取消。"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, abort); err != nil {
		t.Fatal(err)
	}
	if run, err := f.Drive(); err != nil || run.Status != "ABORTED" {
		t.Fatal("流程没有结束", run.Status, err)
	}
	requireEndedTurn(t, "流程已结束：", turnEndReply(t, host.ZCode, zcodeStopPayload(t, root, zcodeTurnSession, false)))
}

func TestZCodeTurnContinuesWhileExecutionWaitsForDrive(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRunForOwner(t, root, host.ZCode, app.OwnerBinding{Session: zcodeTurnSession}, []string{"codex"})
	requireContinuedTurn(t, "流程尚未推进：", turnEndReply(t, host.ZCode, zcodeStopPayload(t, root, zcodeTurnSession, false)))
	run, err := f.Drive()
	if err != nil || len(run.PendingActions) == 0 {
		t.Fatal("流程没有签发任务", run.PendingActions, err)
	}
	requireContinuedTurn(t, "执行进行中：", turnEndReply(t, host.ZCode, zcodeStopPayload(t, root, zcodeTurnSession, false)))
}

// Codex marks a turn that was kept going and never limits it by itself.
func TestCodexTurnContinuesOnceForARecoveryDecision(t *testing.T) {
	f, _, operation, _ := workerRecoveryBoundaryFixture(t, host.Codex)
	stop := func(continued bool) string {
		t.Helper()
		return turnEndReply(t, host.Codex, mustJSON(t, map[string]any{
			"hook_event_name": "Stop", "session_id": operation.Parent, "turn_id": "stopping-turn", "transcript_path": nil, "cwd": f.Root(),
			"model": "controller-model", "permission_mode": "bypassPermissions", "stop_hook_active": continued, "last_assistant_message": "请先看下面的正文。",
		}))
	}
	requireContinuedTurn(t, "执行中断后的决定待用户选择：", stop(false))
	requireEndedTurn(t, "宿主没有次数上限，已续过的回合：", stop(true))
}
