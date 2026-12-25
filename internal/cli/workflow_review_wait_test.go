package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestDriveWaitsForReplacementReview(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	if root := os.Getenv("FORMAL_GATES_REVIEW_PROJECT"); root != "" {
		f, err := testDependencies().Open(testkit.WithVCSRunner(root, frozenGitRunner{}), os.Getenv("FORMAL_GATES_REVIEW_RUN"))
		if err != nil {
			t.Fatal(err)
		}
		caller := runController(t, f)
		streams := connectNativeConsumer(t, IO{Application: f.Dependencies(), Services: testExecutionServices(), owner: &app.OwnerBinding{Session: caller.Session}, nativeCall: &caller, nativeSource: &workflowNativeSource{Session: caller.Session}})
		op := nativeConsumerOperation(t, claimWorkerOperations(t, streams, root, f.RunID()))
		if op.Kind != workflow.ExecutionObserve || op.Material.ActionID != os.Getenv("FORMAL_GATES_REVIEW_ACTION") {
			t.Fatal("新进程没有继续观察同一次重审", op.Kind, op.Material.ActionID)
		}
		waitForReplacementReview(t, streams, f, op)
		return
	}
	for _, source := range []string{"user", "engine"} {
		for _, connection := range []string{"same", "new-process"} {
			t.Run(source+"/"+connection, func(t *testing.T) {
				f, caller := nativeDriveCaller(t, host.Claude)
				caller.nativeTool = "drive"
				streams := connectNativeConsumer(t, caller)
				op := startReplacementReview(t, streams, f, source)
				if connection == "same" {
					waitForReplacementReview(t, streams, f, op)
					return
				}
				streams.consumerRuns.Range(func(_, value any) bool {
					value.(*workflowConsumer).stop()
					return true
				})
				streams.consumerWaits.Wait()
				executable, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestDriveWaitsForReplacementReview$", "-test.count=1")
				cmd.Args[0] = os.Args[0]
				cmd.Env = append(os.Environ(), "FORMAL_GATES_REVIEW_PROJECT="+f.Root(), "FORMAL_GATES_REVIEW_RUN="+f.RunID(), "FORMAL_GATES_REVIEW_ACTION="+op.Material.ActionID)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatal(err, string(output))
				}
			})
		}
	}
}

func submitReviewReport(t *testing.T, f *app.Application, op workflow.ExecutionOperation, status string) app.Run {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	id := op.Material.ActionID
	report := workflow.ReviewResultEvidence{Action: review.ProductReview, DispatchID: id, RequirementRevision: run.Review.RequirementRevision, Status: status, Message: "Product review " + id, Findings: []review.Finding{}}
	event, err := workflow.NewReviewWorkerResultEvent(workflow.EventID("review:"+id), id, op.Provider, "review-result:"+id, report)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = op.Ref
	if _, _, err := f.Submit(event); err != nil {
		t.Fatal(err)
	}
	_, run, err = f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func startReplacementReview(t *testing.T, streams IO, f *app.Application, source string) workflow.ExecutionOperation {
	t.Helper()
	confirm := func(value any) error {
		form := value.(*harness.Form)
		form.Action, form.Content = "accept", json.RawMessage(`{}`)
		return nil
	}
	drive := func(reply map[string]any) (string, workflowHostFacts) {
		t.Helper()
		args := map[string]any{}
		if reply != nil {
			args["reply"] = reply
		}
		return driveReply(t, f.Root(), streams, args, confirm)
	}
	var text string
	var facts workflowHostFacts
	if source == "user" {
		terminalReviewVerification(t, f, review.ProductReview, true, nil)
		text, _ = drive(nil)
		_, shown := drive(map[string]any{"item": replyWork(text)[0].item, "invalidReason": "审查遗漏原始材料，请重审。"})
		call := *streams.nativeCall
		call.CallID = "toolu_invalidate"
		streams.nativeCall = &call
		recordClaudeDisplay(t, call.Session, call.CallID, shown.FeedbackDeliveries[0].ConfirmationMarker)
		text, facts = drive(nil)
		if len(facts.Answers) != 1 || !strings.Contains(facts.Answers[0], "作废") {
			t.Error("用户选择作废，结果里没有只说一次", facts.Answers)
		}
	} else {
		run, err := f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		for id, action := range run.PendingActions {
			if action.ReviewSeries == review.ProductReview {
				op := workflowExecutionFixture(t, f, id)
				if _, _, err := f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")); err != nil {
					t.Fatal(err)
				}
				submitReviewReport(t, f, op, "INCOMPLETE")
			}
		}
		text, facts = drive(nil)
	}
	state := nativeConsumerState(t, f)
	if len(state.RejectedResults) != 1 {
		t.Fatal("未作废原报告", state.RejectedResults, text)
	}
	for _, rejected := range state.RejectedResults {
		if rejected.Status != "REJECTED_INVALID_RESULT" || rejected.Payload.Review == nil {
			t.Fatal("原报告未因无效被拒收", rejected)
		}
	}
	operations := facts.Operations
	if len(operations) != 1 || operations[0].Kind != workflow.ExecutionStart {
		t.Fatal("没有发出重审操作", text)
	}
	op := operations[0].ExecutionOperation
	if _, _, err := f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	return op
}

func waitForReplacementReview(t *testing.T, streams IO, f *app.Application, op workflow.ExecutionOperation) {
	t.Helper()
	reply := driveWhileReviewRuns(t, streams, f, op).(harness.MCPToolResult)
	work := replyWork(reply.Text)
	if len(work) != 1 || work[0].kind != "VERIFY" || !strings.Contains(work[0].text, "Product review "+op.Material.ActionID) ||
		len(reply.Program.(workflowHostFacts).Answers) != 0 {
		t.Fatal("重审后应只交付新核实项", reply.Text)
	}
}

func driveWhileReviewRuns(t *testing.T, streams IO, f *app.Application, op workflow.ExecutionOperation) any {
	t.Helper()
	streams.nativeTool = "drive"
	key := f.Root() + "\x00" + f.RunID()
	incoming := make(chan app.AdvanceRequest)
	current, _ := streams.consumerRuns.Load(key)
	consumer := current.(*workflowConsumer)
	streams.consumerRuns = &sync.Map{}
	streams.consumerRuns.Store(key, &workflowConsumer{requests: incoming, generation: consumer.generation})
	args := mustJSON(t, map[string]string{"continuation": f.RunID()})
	done := make(chan error, 1)
	var result any
	go func() {
		var err error
		result, err = callConfirmationTool("drive", args, streams, func(any) error {
			return errors.New("重审期间不应弹窗")
		}, f.Root(), "")
		done <- err
	}()
	var request app.AdvanceRequest
	select {
	case request = <-incoming:
	case err := <-done:
		t.Fatal("未进入消费者", result, err)
	}
	// 交互上下文由消费者在结算时关闭。后续观察请求与同一消费者同步，
	// 确保先检查 drive 是否已返回，再交付重审结果。
	checked := make(chan struct{})
	interact := request.Session.Interact
	once := sync.OnceFunc(func() { close(checked) })
	request.Session.Interact = func(ctx context.Context, owner *app.Application, run app.Run, hold func()) (bool, error) {
		context.AfterFunc(ctx, once)
		return interact(ctx, owner, run, hold)
	}
	consumer.requests <- request
	early := func(err error) {
		t.Helper()
		t.Fatal("重审完成前 drive 已返回", result, err)
	}
	select {
	case err := <-done:
		early(err)
	case <-checked:
	}
	observed := make(chan struct{})
	consumer.requests <- app.AdvanceRequest{Owner: f, Session: app.Session{ObserveOnly: true, Respond: func(app.AdvanceResult, error) { close(observed) }}}
	<-observed
	if !request.Session.ResponsePending() {
		early(<-done)
	}
	run := submitReviewReport(t, f, op, "PASS")
	if len(run.ReviewVerifications) != 1 || run.ReviewVerifications[0].ActionID != op.Material.ActionID {
		t.Fatal("重审没有形成唯一的核实项", run.ReviewVerifications)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return result
}
