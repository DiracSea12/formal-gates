package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func TestReviewNativeFeedbackContinuesWithPublishedSource(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	const fix = "Add the missing command usage detail to the requirements document."
	root, f, _, verification := terminalReviewSource(t, false, true, func(t *testing.T, root string) *app.Application {
		return startAdmittedEngineRunWithProviders(t, root, []string{"dsh"})
	}, []review.Finding{{
		Severity: "P2", Message: "Original terminal review suggestion", NormalPath: "documented command invocation",
		ActualError: "missing documentation detail", DeferralImpact: "The consequence remains in the original report",
		Locations: []string{"requirements.md"}, SuggestedChange: fix,
	}})
	_, original, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil || len(original.PendingAsks) != 1 {
		t.Fatal("fixture did not produce the original review finding", original.PendingAsks, err)
	}
	codexRoot := filepath.Join(os.Getenv("HOME"), ".codex")
	t.Setenv("CODEX_HOME", codexRoot)
	callerRun := original
	callerRun.Settings.Values.Native = maps.Clone(original.Settings.Values.Native)
	callerRun.Settings.Values.Native["codexConfigRoot"] = codexRoot
	caller := replySessionCaller(t, callerRun)
	codex, err := workflowCaller(caller)
	if err != nil {
		t.Fatal(err)
	}
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, app.EngineNamespace, original.RunID, "state.json")
	forms := 0
	call, closeConnection := serveToolConnection(t, []string{"--root", root, "--package-root", admission.Target}, true, func(id any, params map[string]any) (any, map[string]any) {
		forms++
		if params["mode"] != "form" || params["message"] != "处置审查意见\n\n勾选的会采纳，不勾选的不采纳。" {
			t.Fatal("native form did not describe the original finding and decision", params)
		}
		fields := params["requestedSchema"].(map[string]any)["properties"].(map[string]any)
		if item := fields[workflowReviewField(0)].(map[string]any); len(fields) != 2 || item["title"] != "第1项：审查建议" || item["default"] != true || fields["note"] == nil {
			t.Fatal("native form did not offer the finding as adopted with an optional note", fields)
		}
		return id, map[string]any{"action": "cancel"}
	}, map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{
		"elicitation":  map[string]any{"form": map[string]any{}},
		"experimental": map[string]any{harness.NativeConfirmationDisplay: map[string]any{"provider": host.DeepSeek, "version": 1}},
	}})
	defer closeConnection()

	const session = "01900000-0000-7000-8000-000000000031"
	owner := map[string]string{"provider": host.DeepSeek, "session": session, "transcript": filepath.Join(root, session+".jsonl")}
	first := call("drive", map[string]any{"root": root, "run": 1},
		map[string]any{"formal-gates/owner": owner, "formal-gates/call-id": "original-review-drive"})
	meta, _ := first["_meta"].(map[string]any)
	display, _ := meta[workflowConfirmationMetadata].(map[string]any)
	receipt, _ := display["receipt"].(string)
	const problem = "第1项：产品审 · 报告 1 · 意见 1 [P2]：审查建议\n问题：missing documentation detail\n核实说明：The original suggestion concerns a missing command documentation detail"
	const body = problem + "\n建议改法：" + fix + "\n影响：The consequence remains in the original report"
	if forms != 0 || first["isError"] != false || receipt == "" || display["body"] != body || strings.Contains(replyText(t, first), problem) {
		t.Fatal("original finding body did not go to the native card alone before the form", forms, first, display)
	}
	registered, err := f.AdmitAndAdvance(caller.Context, app.Session{Caller: codex, ObserveOnly: true})
	if err != nil || registered.Run.Revision != original.Revision+1 || len(registered.Run.PendingAsks) != 1 ||
		registered.Run.PendingAsks[0].RequestID != original.PendingAsks[0].RequestID ||
		!reflect.DeepEqual(registered.Run.PendingAsks[0].Options, original.PendingAsks[0].Options) {
		t.Fatal("returning controller registration did not advance independently of the displayed finding", err, registered.Run.Revision, original.Revision)
	}
	original = registered.Run
	state, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	result := call(workflowConfirmationReceiptTool, map[string]string{"receipt": receipt}, map[string]any{"formal-gates/owner": owner})
	cancelled := replyText(t, result)
	reopenDecisionReply(t, cancelled, "")
	if forms != 1 || result["isError"] != false || result["_meta"] != nil || len(replyWork(cancelled)) != 1 {
		t.Fatal("the original display callback did not cancel exactly one native form", forms, cancelled)
	}
	current, err := f.Show()
	if err != nil || current.Revision != original.Revision || !reflect.DeepEqual(current.PendingAsks, original.PendingAsks) || !reflect.DeepEqual(current.Review, original.Review) {
		t.Error("cancelled original form changed Ask, revision or reviewer evidence", err)
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(after, state) {
		t.Error("cancelled original form changed persisted workflow state", err)
	}
	paths, err := app.OriginalPayloadPaths(workflowNativeReplyDirectory(root, original.RunID, workflowRepliesPayload))
	if err != nil || len(paths) != 1 {
		t.Fatal("original form cancellation has no response evidence", paths, err)
	}
	var saved workflowUserReply
	if err := readJSONFileInto(paths[0], &saved); err != nil || saved.RequestID != original.PendingAsks[0].RequestID || saved.Action != "cancel" || saved.Choice != "review-findings" {
		t.Fatal("native response changed the original form", saved, err)
	}

	caller.nativeForm = func(any) error {
		t.Fatal("cross-host recovery opened the original form again")
		return nil
	}
	before := snapshotEngineRunTree(t, root, current.RunID)
	consumed, err := consumeWorkflow(caller, f, root, current.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	caller.Stdout, caller.replyRoot = &output, root
	if _, err := printCurrentWorkflowConsumption(caller, f, consumed, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(output.Bytes(), &consumed); err != nil {
		t.Fatal(err)
	}
	if consumed.Boundary != workflowAsk || consumed.UserReply != nil || len(consumed.UserReplies) != 0 || len(consumed.Work) != 1 ||
		consumed.Work[0].Kind != app.WorkDecision || consumed.Work[0].Item != current.ReopenItem(saved.GroupDigest).Item {
		t.Fatal("another host must receive only the original reopen decision", consumed.Boundary, consumed.UserReply, consumed.Work)
	}
	after := snapshotEngineRunTree(t, root, current.RunID)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("reply retrieval changed the original run files")
	}
}
