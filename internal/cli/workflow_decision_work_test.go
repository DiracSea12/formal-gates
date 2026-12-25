package cli

import (
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func TestNativeDriveWithoutForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	clearHostEnv(t)
	drive := func(t *testing.T, root string, caller IO, reply map[string]any) string {
		t.Helper()
		args := map[string]any{"root": root, "source": map[string]string{"transport": "codex-code-mode"}}
		if reply != nil {
			args["reply"] = reply
		}
		result := serveToolCall(t, []string{"--root", root}, "drive", args, false, nil, caller.nativeMetadata)
		if result["isError"] != false {
			t.Fatal("无表单能力的主会话无法推进", result["content"])
		}
		return replyText(t, result)
	}
	task := func(t *testing.T, view, kind string) workReply {
		t.Helper()
		work := replyWork(view)
		if len(work) != 1 || work[0].kind != kind {
			t.Fatal("未返回原工作项", kind, view)
		}
		return work[0]
	}
	t.Run("recovery", func(t *testing.T) {
		root, f, run, _, _ := workflowRecoveryDecisionFixture(t)
		caller := reviewCodeModeCaller(t, run)
		decision := task(t, drive(t, root, caller, nil), "DECISION")
		if strings.Count(decision.text, "\n- choice = ") != 2 || !strings.Contains(decision.text, "\n- choice = fresh，") || !strings.Contains(decision.text, "\n- choice = abort，") {
			t.Fatal("恢复决定缺少重跑或中止", decision.text)
		}
		view := drive(t, root, caller, map[string]any{"item": decision.item, "choice": "abort"})
		after, err := f.Show()
		if err != nil || after.Status != "ABORTED" {
			t.Fatal("未按对话决定中止运行", after.Status, view, err)
		}
		var summary app.TerminalSummary
		if err := readJSONFileInto(after.SummaryPath, &summary); err != nil {
			t.Fatal(err)
		}
		request := run.PendingAsks[0].RequestID
		if summary.Termination.Decisions[request].Choice != "abort" || !summary.Termination.PendingAsks[request].Resolved {
			t.Fatal("终态记录未保留原恢复决定", request)
		}
	})
	t.Run("invalidation", func(t *testing.T) {
		nativeReviewHome(t)
		root, f, run, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
		caller := reviewCodeModeCaller(t, run)
		original := task(t, drive(t, root, caller, nil), "VERIFY")
		reply := map[string]any{"item": original.item, "invalidReason": "审查遗漏原始材料，请重审。"}
		for _, input := range []map[string]any{reply, nil} {
			current := task(t, drive(t, root, caller, input), "VERIFY")
			if current.item != original.item || current.text != original.text ||
				!strings.Contains(current.message, "用户") || !strings.Contains(current.message, "专用窗口") || !strings.Contains(current.message, "正常核实") {
				t.Fatal("作废申请未保留原报告和正常核实入口", current)
			}
		}
		input := verification.Input.ReviewVerification
		view := drive(t, root, caller, map[string]any{"item": original.item, "verification": input.Verification, "findings": input.Findings})
		after, err := f.Show()
		if err != nil || len(after.ReviewVerifications) != 0 ||
			len(after.Review.Actions[0].Unadmitted) != 0 || len(after.Review.Actions[0].Candidates) != 1 ||
			after.Review.Actions[0].Candidates[0].DispatchID != run.ReviewVerifications[0].ActionID {
			t.Fatal("未按正常核实接纳原报告", view, err)
		}
	})
	t.Run("review finding", func(t *testing.T) {
		nativeReviewHome(t)
		root, f, before, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
		caller := reviewCodeModeCaller(t, before)
		original := task(t, drive(t, root, caller, nil), "VERIFY")
		input := verification.Input.ReviewVerification
		drive(t, root, caller, map[string]any{"item": original.item, "verification": input.Verification, "findings": input.Findings})
		run, err := f.Show()
		if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlReviewFindingDecision {
			t.Fatal("缺少待用户处置的审查意见", run.PendingAsks, err)
		}
		view := drive(t, root, caller, nil)
		if len(replyWork(view)) != 0 || !strings.Contains(view, "用户") || !strings.Contains(view, "专用") || !strings.Contains(view, "窗口") {
			t.Fatal("未说明审查意见须由用户在专用窗口处置", view)
		}
		after, err := f.Show()
		if err != nil || len(after.PendingAsks) != 1 || after.PendingAsks[0].RequestID != run.PendingAsks[0].RequestID {
			t.Fatal("原意见未保留", after.PendingAsks, err)
		}
	})
}

func TestDriveResumesStoredReviewInvalidationAcrossConnections(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	t.Run("decline", func(t *testing.T) {
		driveReviewInvalidation(t, "decline", false, nil)
	})
	t.Run("cancel then decline", func(t *testing.T) {
		driveReviewInvalidation(t, "decline", true, nil)
	})
	t.Run("cancel then accept", func(t *testing.T) {
		driveReviewInvalidation(t, "accept", true, nil)
	})
	t.Run("accept after independent progress", func(t *testing.T) {
		driveReviewInvalidation(t, "accept", true, independentProgress)
	})
	t.Run("accept after the report is admitted", func(t *testing.T) {
		driveReviewInvalidation(t, "accept", true, reportAdmitted)
	})
}

func TestDriveReopensOnceDuringIndependentProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	driveReviewInvalidation(t, "cancel", true, independentProgress)
}

type reviewProgress func(*testing.T, *app.Application, app.ControlInput)

// independentProgress opens and declines a cancellation of the run.
func independentProgress(t *testing.T, f *app.Application, _ app.ControlInput) {
	t.Helper()
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, current, err := f.SubmitConversationControl(host.Call{}, request); err != nil || len(current.PendingAsks) != 1 {
		t.Fatal("missing independent request", err)
	}
	keep, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	if _, current, err := f.SubmitConversationControl(host.Call{}, keep); err != nil || len(current.PendingAsks) != 0 || current.Revision <= request.Run.Revision {
		t.Fatal("independent request did not advance the run", err)
	}
}

// reportAdmitted settles the report the open question would discard.
func reportAdmitted(t *testing.T, f *app.Application, verification app.ControlInput) {
	t.Helper()
	candidate, err := f.PrepareControl(verification)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, _, err := f.SubmitControl(host.Call{}, candidate, nil); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the report was not admitted", accepted, err)
	}
}

func driveReviewInvalidation(t *testing.T, decision string, cancelFirst bool, progress reviewProgress) {
	const note = "  重审时请核对原命令。\n保留空白  "
	root, f, before, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewCodeModeCaller(t, before)
	serve := []string{"--root", root, "--package-root", admission.Target}
	args := map[string]any{"root": root, "source": map[string]string{"transport": "codex-code-mode"}}
	forms := 0
	drive := func(action string) string {
		t.Helper()
		result := serveToolCall(t, serve, "drive", args, true, func(id any, params map[string]any) (any, map[string]any) {
			forms++
			if action == "" || !strings.HasPrefix(params["message"].(string), "重跑原审查\n\n") {
				t.Fatal("unexpected decision", action, params)
			}
			if progress != nil && forms == 2 {
				// The run moves on while the question is still on screen.
				progress(t, f, verification.Input)
			}
			content := map[string]any{}
			if action == "accept" {
				content["reason"] = note
			}
			return id, map[string]any{"action": action, "content": content}
		}, streams.nativeMetadata)
		return replyText(t, result)
	}
	first := drive("")
	work := replyWork(first)
	if len(work) != 1 || work[0].kind != app.WorkVerify {
		t.Fatal("missing original review", first)
	}
	const reason = "审查遗漏原始材料，无法核实结论。请结合原始材料重审。"
	original := work[0]
	args["reply"] = map[string]any{"item": original.item, "invalidReason": reason}
	shown := showTask(t, drive(""))
	if !strings.Contains(shown.text, reason) {
		t.Fatal("the original reason was not shown", shown)
	}
	saved, err := f.PendingReviewInvalidations(before)
	if err != nil || len(saved) != 1 || saved[0].Input.ReviewVerification.InvalidReason != reason || saved[0].Input.ReviewVerification.Digest != before.ReviewVerifications[0].Digest {
		t.Fatal("the displayed decision was not saved for its original review", len(saved), err)
	}
	args["reply"] = map[string]any{"item": shown.item}
	wantForms := 1
	if cancelFirst {
		closed := drive("cancel")
		reopen := reopenDecisionReply(t, closed, "")
		delete(args, "reply")
		again := drive("")
		if forms != 1 || len(replyWork(closed)) != 1 || len(replyWork(again)) != 1 ||
			reopenDecisionReply(t, again, "")["item"] != reopen["item"] {
			t.Fatal("a new connection lost the closed decision", forms, again)
		}
		args["reply"] = reopen
		wantForms++
	}
	result := drive(decision)
	if forms != wantForms {
		t.Fatal("unexpected confirmation count", forms)
	}
	if decision == "cancel" {
		if len(replyWork(result)) != 1 || reopenDecisionReply(t, result, before.RunID)["item"] != args["reply"].(map[string]string)["item"] {
			t.Fatal("independent progress replaced the closed question", result)
		}
		result = drive("accept")
		if forms != wantForms+1 {
			t.Fatal("重开原作废申请应只显示一次窗口", forms)
		}
	}
	if decision != "decline" {
		after, err := f.Show()
		replies := recordedUserReplies(t, f)
		reply := replies[len(replies)-1]
		if err == nil && len(after.Review.Actions[0].Candidates) == 1 {
			if len(after.Review.Actions[0].Unadmitted) != 0 || len(after.PendingAsks) != 1 || reply.Accepted || strings.Count(result, note) != 1 {
				t.Fatal("已接纳的报告不能再作废，原说明须原样退回", reply, result)
			}
			return
		}
		if err != nil || len(after.ReviewVerifications) != 0 || len(after.Review.Actions[0].Unadmitted) != 1 || after.Review.Actions[0].Unadmitted[0].Reason != reason {
			t.Fatal("the original invalidation was not accepted exactly once", forms, err, result)
		}
		show := showTask(t, result)
		if !reply.Accepted || reply.Reason != note || show.text != note || strings.Contains(result, "决定尚未接纳") {
			t.Fatal("原审查已作废，应交付已接纳的原说明", reply, result)
		}
		args["reply"] = map[string]any{"item": show.item}
		if next := drive(""); strings.Contains(next, note) || strings.Contains(next, "决定尚未接纳") {
			t.Fatal("收悉后重复返回作废决定", next)
		}
		return
	}
	delete(args, "reply")
	checkReview := func(view string) {
		t.Helper()
		items := replyWork(view)
		if len(items) != 1 {
			t.Fatal("decline must return only the original review", view)
		}
		if task := items[0]; task.kind != app.WorkVerify || task.item != original.item || task.text != original.text ||
			!strings.Contains(task.message, "用户不同意作废") {
			t.Fatal("decline did not restore the original verification", task)
		}
	}
	checkReview(result)
	checkReview(drive(""))
	expected, err := f.PrepareControl(verification.Input)
	if err != nil {
		t.Fatal(err)
	}
	args["reply"] = map[string]any{
		"item":         original.item,
		"verification": verification.Input.ReviewVerification.Verification,
		"findings":     verification.Input.ReviewVerification.Findings,
	}
	verified := drive("")
	reopened, err := f.Dependencies().Open(root, before.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if recorded, ok, err := reopened.RecordedControl(expected); err != nil || !ok || recorded.Status != "ACCEPTED" {
		t.Fatal("verification did not admit the original report", verified, err)
	}
	after, err := reopened.Show()
	if err != nil || len(after.ReviewVerifications) != 0 || len(after.Review.Actions[0].Unadmitted) != 0 ||
		len(after.Review.Actions[0].Candidates) != 1 || after.Review.Actions[0].Candidates[0].DispatchID != before.ReviewVerifications[0].ActionID ||
		len(after.PendingAsks) != 1 || after.PendingAsks[0].Control != workflow.ControlReviewFindingDecision {
		t.Fatal("verification did not advance to disposition of the original finding", verified, err)
	}
}
