package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestDriveResumesOriginalAnswerAndReasksInvalidChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, invalid := range []bool{true, false} {
		name := "interrupted"
		if invalid {
			name = "invalid"
		}
		t.Run(name, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, run := reviewGroupWithRun(t, startNativeReviewRun)
			caller := reviewCodeModeCaller(t, run)
			caller.userReply = &workflowUserReply{}
			var disconnect context.CancelFunc
			caller.Context, disconnect = context.WithCancel(context.Background())
			defer disconnect()
			caller.nativeForm = func(value any) error {
				form := value.(*harness.Form)
				var choice any = true
				if invalid {
					choice = "invalid"
				} else {
					disconnect()
				}
				form.Action, form.Content = "accept", mustJSON(t, map[string]any{workflowReviewField(0): choice, "note": "请保留原命令。"})
				form.RawContent = form.Content
				return nil
			}
			displayReviewFixture(t, &caller, f, run)
			_, err := confirmPendingWorkflowDecisions(caller, f, run)
			var rejected *harness.FormReplyRequired
			if invalid && !errors.As(err, &rejected) || !invalid && !errors.Is(err, context.Canceled) {
				t.Fatal("未留存实际表单答复", err)
			}
			caller.Context = context.Background()
			forms := 0
			confirm := func(value any) error {
				forms++
				value.(*harness.Form).Action = "cancel"
				return nil
			}
			view := showDriveView(t, root, caller, nil, confirm)
			if invalid {
				item := showTask(t, view)
				if forms != 0 || !strings.Contains(item.text, "取消后意见未保留") || !strings.Contains(view, rejected.Problem) {
					t.Fatal("无效选项须指出原因并重新提问", forms, view)
				}
				showDriveView(t, root, caller, map[string]any{"reply": map[string]any{"item": item.item}}, confirm)
				if forms != 1 {
					t.Fatal("重新交付题面后没有打开原题", forms)
				}
				return
			}
			decision, err := recordedUserDecision(f, run.PendingAsks[0].RequestID)
			if err != nil || forms != 0 || decision == nil || decision.UserInput.Text != "请保留原命令。" || !strings.Contains(showTask(t, view).text, decision.UserInput.Text) {
				t.Fatal("已答复的问题须沿用原决定且只交付用户原话", forms, decision, err)
			}
		})
	}
}

// showDriveView is what the conversation reads from one drive call.
func showDriveView(t *testing.T, root string, caller IO, args map[string]any, confirm func(any) error) string {
	t.Helper()
	text, _ := driveReply(t, root, caller, args, confirm)
	return text
}

// driveReply is one drive answer: what the conversation reads and what its
// host program acts on.
func driveReply(t *testing.T, root string, caller IO, args map[string]any, confirm func(any) error) (string, workflowHostFacts) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	result, err := callConfirmationTool("drive", mustJSON(t, args), caller, confirm, root, "")
	reply, typed := result.(harness.MCPToolResult)
	if err != nil || !typed {
		t.Fatal(err, result)
	}
	return reply.Text, reply.Program.(workflowHostFacts)
}

func TestDriveShowsCompletedFindingBeforeConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	if root := os.Getenv("FORMAL_GATES_SHOW_PROJECT"); root != "" {
		f, err := testDependencies().Open(testkit.WithVCSRunner(root, frozenGitRunner{}), os.Getenv("FORMAL_GATES_SHOW_RUN"))
		if err != nil {
			t.Fatal(err)
		}
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		caller := reviewCodeModeCaller(t, run)
		view := showDriveView(t, root, caller, map[string]any{"continuation": run.RunID}, func(any) error {
			return errors.New("不能在收悉前打开表单")
		})
		work := showTask(t, view)
		if work.item != os.Getenv("FORMAL_GATES_SHOW_ITEM") || work.text != os.Getenv("FORMAL_GATES_SHOW_TEXT") {
			t.Fatal("新进程没有交付同一份正文或用户原话", work)
		}
		return
	}
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	caller := reviewCodeModeCaller(t, run)
	const fix = "在命令参考中加入两条可直接运行的示例。"
	const note = "  暂不处理。\n保留原文  "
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
			if !strings.HasPrefix(form.Message, "处置审查意见\n\n") || strings.Contains(form.Message, fix) {
				t.Error("表单应只显示意见摘要", form.Message)
			}
			form.Action, form.Content = "cancel", mustJSON(t, map[string]string{"note": note})
			return nil
		})
	}
	missing := showTask(t, drive(nil))
	if !strings.Contains(missing.message, "reply.fix") || !strings.Contains(missing.text, "missing documentation detail") || forms != 0 {
		t.Fatal("原意见没有改法时应先收改法", missing, forms)
	}
	body := showTask(t, drive(map[string]any{"item": missing.item, "fix": fix}))
	checkShowInNewProcess(t, root, run, body)
	recovered := drive(nil)
	again := showTask(t, recovered)
	if forms != 0 || missing.item == body.item || !strings.Contains(body.text, fix) || !strings.Contains(body.text, "missing documentation detail") || again != body {
		t.Fatal("正文丢失或收悉前弹出了表单", body, again, forms)
	}
	response := showTask(t, drive(map[string]any{"item": body.item}))
	checkShowInNewProcess(t, root, run, response)
	replayed := showTask(t, drive(nil))
	if forms != 1 || response.text != note || response != replayed {
		t.Fatal("原话交付中断后丢失或重开窗口", response, replayed, forms)
	}
	for _, reply := range []map[string]any{{"item": response.item}, nil} {
		current := drive(reply)
		reopenDecisionReply(t, current, run.RunID)
		if forms != 1 || strings.Contains(current, note) || len(replyWork(current)) != 1 {
			t.Fatal("收到原话后应只保留重新打开选项", forms, current)
		}
	}
}

func checkShowInNewProcess(t *testing.T, root string, run app.Run, task workReply) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestDriveShowsCompletedFindingBeforeConfirmation$", "-test.count=1")
	cmd.Args[0] = os.Args[0] // 与 installFixtureHost 登记的启动器一致。
	cmd.Env = append(os.Environ(), "FORMAL_GATES_SHOW_PROJECT="+root, "FORMAL_GATES_SHOW_RUN="+run.RunID, "FORMAL_GATES_SHOW_ITEM="+task.item, "FORMAL_GATES_SHOW_TEXT="+task.text)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
}

func showDecisionBody(t *testing.T, streams *IO, f *app.Application, run app.Run) string {
	t.Helper()
	preview := *streams
	preview.holdInteraction = func() { t.Fatal("收悉正文前不应打开表单") }
	_, err := confirmPendingWorkflowDecisions(preview, f, run)
	var display *workflowControlFeedbackRequired
	if !errors.As(err, &display) || display.show.Kind != app.WorkShow || display.feedback == "" || display.show.Text != display.feedback {
		t.Fatal("没有收到原决定的完整正文", err)
	}
	streams.show = workflowReplyInput{Item: display.show.Item}
	return display.feedback
}
