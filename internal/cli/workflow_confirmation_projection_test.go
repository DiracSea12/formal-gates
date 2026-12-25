package cli

import (
	"context"
	"errors"
	"formal-gates/internal/installation"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// The MCP peer is a protocol fixture; it proves original tool execution and
// receipts without claiming any stock host's permission UI behavior.
func TestWorkflowCodeModeNativePermissionProjectsOriginalMaterial(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, app.EngineNamespace, run.RunID, "jobs", "original-permission")
	const toolCall = `{"toolCallId":"original-call"}`
	const options = `[{"optionId":"original-allow","name":"Allow once","kind":"allow_once"},{"optionId":"original-deny","name":"Reject","kind":"reject_once"}]`
	writeLiveNativePendingCLI(t, "dsh", filepath.Join(job, "interaction-pending.json"), `[{"connection":1,"request_id":"41","method":"session/request_permission","status":"pending","toolCall":`+toolCall+`,"options":`+options+`}]`)
	mustWriteCLI(t, filepath.Join(job, "native-source.json"), `{"sessionId":"original-session"}`)
	mustWriteCLI(t, filepath.Join(job, "native-events.jsonl"),
		`{"method":"session/update","params":{"sessionId":"original-session","update":{"sessionUpdate":"tool_call","toolCallId":"original-call","title":"pwsh","rawInput":{"command":"node --check label.mjs"}}}}`+"\n"+
			`{"id":41,"method":"session/request_permission","params":{"sessionId":"original-session","toolCall":`+toolCall+`,"options":`+options+`}}`+"\n")
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, confirmationChannel: host.ConfirmationHostPermission, nativeSource: &workflowNativeSource{Transport: "codex-code-mode"}}
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || consumed.Boundary != workflowHostConfirmationBoundary || len(consumed.HostConfirmations) != 1 {
		t.Fatal("native permission not projected by common consumer", consumed.Boundary, err)
	}
	pending := consumed.HostConfirmations[0]
	material, ok := pending.Arguments["material"].(string)
	decision, err := harness.ReadNativeDecisionMaterial(material)
	if !ok || err != nil || pending.Tool != "confirm_native" || pending.Arguments["root"] != root || pending.Arguments["run"] != 1 || decision.Directory != job || pending.Arguments["source"] != nil {
		t.Fatal("native projection lost original material", pending, err)
	}
	summary, _ := pending.Arguments["summary"].(string)
	if !strings.Contains(summary, "请求 41") || !strings.Contains(summary, "pwsh · node --check label.mjs") {
		t.Fatal("host permission summary omitted the original operation", summary)
	}
	candidate := decision.NativeAnswerCandidate
	if _, recorded, err := harness.RecordedNativeAnswer(candidate); err != nil || recorded {
		t.Fatal("projection itself approved native permission", recorded, err)
	}
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	response := serveConfirmationCall(t, []string{"--root", root, "--package-root", admission.Target}, pending.Tool, pending.Arguments, false, "", nil, nil)
	if response["isError"] != false {
		t.Fatal("original native MCP tool failed", response)
	}
	receipt, recorded, err := harness.RecordedNativeAnswer(candidate)
	if err != nil || !recorded || receipt.Status != "queued" {
		t.Fatal("native registered tool lost original answer receipt", receipt, recorded, err)
	}
	if _, err := executeWorkflowNativeAnswer(streams, root, run, candidate); err != nil {
		t.Fatal("exact queued answer requested confirmation again", err)
	}
	if changed, err := relayWorkflowNativeInteractions(streams, root, run); err != nil || changed {
		t.Fatal("native reconsumption repeated original queued answer", changed, err)
	}
}

func TestWorkflowCodeModeSemanticQuestionRetainsNativeForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, _, caller := nativeQuestionOwner(t)
	root := f.Root()
	op := pendingExecutionQuestion(t, f)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), Stdout: io.Discard, Stderr: io.Discard, confirmationChannel: host.ConfirmationHostPermission, nativeCall: &host.Call{}, nativeSource: &workflowNativeSource{Transport: "codex-code-mode"}}
	_, err = relayWorkflowNativeInteractions(streams, root, run)
	var pending *workflowHostConfirmation
	if err == nil || errors.As(err, &pending) {
		t.Fatal("semantic question became an ordinary permission", err)
	}
	var feedback *workflowControlFeedbackRequired
	if !errors.As(err, &feedback) {
		t.Fatal("未识别的调用者没有收到主会话指引", err)
	}
	if strings.Contains(err.Error(), "Choose actual content") {
		t.Fatal("未识别的调用者收到了原问题正文", err)
	}
	meta := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	result := serveToolCall(t, []string{"--root", root}, "drive", map[string]any{"root": root}, false, nil, meta)
	text := replyText(t, result)
	problem, _, _ := strings.Cut(text, "----- 正文开始 -----")
	if result["isError"] != false || !strings.Contains(quotedText(text), "Choose actual content") ||
		!strings.Contains(problem, "主会话中继续推进流程") || !strings.Contains(problem, "表单") || len(recordedUserReplies(t, f)) != 0 {
		t.Fatal("无表单主会话未收到原问题与后续操作说明", text)
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("semantic content was supplied without its original form", err)
	}
}
