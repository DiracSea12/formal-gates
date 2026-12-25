package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func registerWorkflowPeer(t *testing.T, root, runID string) {
	t.Helper()
	// Complete the plugin fixture's registered artifact so the public drive
	// entry performs its real installation checks before reaching the consumer.
	var original app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &original); err != nil {
		t.Fatal(err)
	}
	var registry installation.RegistryDocument
	if err := readJSONFileInto(original.AdmissionRegistryPath, &registry); err != nil {
		t.Fatal(err)
	}
	record := &registry.Records[0]
	manifest, err := os.ReadFile(filepath.Join("..", "..", "formal-gates.manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(record.Target, "formal-gates.manifest.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record.LauncherPath, program, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(record.Target, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(record.Target, "bin", "formal-gates.exe"), program, 0700); err != nil {
		t.Fatal(err)
	}
	artifact, err := installation.PackageReceipt(record.Target)
	if err != nil {
		t.Fatal(err)
	}
	record.InstalledDigest = artifact.Digest
	if err := os.WriteFile(original.AdmissionRegistryPath, mustJSON(t, registry), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(original.AdmissionRegistryPath+".bootstrap.json", mustJSON(t, installation.BootstrapReceipt{Accepted: true, PackageDigest: record.PackageDigest, Records: registry.Records}), 0600); err != nil {
		t.Fatal(err)
	}
	argument := os.Args[0]
	os.Args[0] = record.LauncherPath
	t.Cleanup(func() { os.Args[0] = argument })
}

func TestWorkflowDriveWaitsForExternalRunner(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, _ := workerCallbackApplication(t, host.Devin)
	root := f.Root()
	t.Setenv("WORKFLOW_HOST_BOUNDARY_PEER", "1")
	t.Setenv("WORKFLOW_HOST_BOUNDARY_CALLS", filepath.Join(root, ".gates", "supervisor-calls"))
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	registerWorkflowPeer(t, root, run.RunID)
	op := workflowBoundaryStart(t, f, host.Devin)
	workflowBoundarySingleLaunch(t, root, op)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dependencies, services := nativePeerDependencies()
	var out, diagnostics bytes.Buffer
	streams := IO{Application: dependencies, Services: services, Context: ctx, Stdout: &out, Stderr: &diagnostics}
	called := make(chan struct{}, 1)
	perform := dependencies.PerformExecution
	streams.Application.PerformExecution = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if operation.Ref != op.Ref || operation.Kind != workflow.ExecutionObserve {
			return workflow.ExecutionObservation{}, errors.New("drive replaced the original execution")
		}
		fact, err := perform(ctx, operation)
		select {
		case called <- struct{}{}:
		default:
		}
		return fact, err
	}
	done := make(chan int, 1)
	go func() {
		done <- Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run-id", run.RunID, "--machine"}, streams)
	}()
	select {
	case <-called:
	case code := <-done:
		t.Fatal("drive did not observe the original process", code, diagnostics.String(), out.String())
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case code := <-done:
		t.Fatal("drive returned while the external process was running", code, diagnostics.String())
	case <-time.After(700 * time.Millisecond):
	}
	mustWriteCLI(t, filepath.Join(op.Directory, "release"), "finish the original execution\n")
	if code := <-done; code != 0 {
		t.Fatal("drive failed", code, diagnostics.String())
	}
	var view workflowConsumption
	if err := json.Unmarshal(out.Bytes(), &view); err != nil || view.Boundary != workflowAsk || askIndex(t, view.Run, workflow.ControlRecovery) == 0 {
		t.Fatal("drive lost the original recovery request", err, view.Boundary, view.Blocked)
	}
	if len(view.Run.RecoveryRecords) != 1 || view.Run.RecoveryRecords[0].AttemptID != op.Ref.AttemptID {
		t.Fatal("recovery belongs to a different execution", view.Run.RecoveryRecords)
	}
	workflowBoundarySingleLaunch(t, root, op)
}

func TestHostedDriveFollowsRunnerPermissionToRecovery(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	registerWorkflowPeer(t, root, run.RunID)
	t.Setenv("WORKFLOW_PENDING_NATIVE_QUESTION", "1")
	op := workflowBoundaryStart(t, f, host.Devin)
	workflowBoundaryWait(t, func() bool {
		_, err := os.Stat(filepath.Join(op.Directory, "interaction-pending.json"))
		return err == nil
	}, "original native permission")
	service, stop := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	t.Cleanup(func() { stop(); consumers.Wait() })
	request, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	streams.Context, streams.consumerContext, streams.consumerWaits = request, service, &consumers
	streams.consumerRuns = &sync.Map{}
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID")}
	streams.nativeChildAvailable = func(provider string) bool { return provider == host.Codex }
	var nativeWaiting atomic.Int32
	streams.nativeChild = func(ctx context.Context, value any) (json.RawMessage, error) {
		operation, ok := value.(workflow.ExecutionOperation)
		if !ok || operation.Ref.Validate() != nil || operation.Parent != streams.nativeCall.Session || operation.Provider != host.Codex {
			return nil, errors.New("invalid original native operation")
		}
		nativeWaiting.Add(1)
		defer nativeWaiting.Add(-1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	var answered atomic.Int32
	streams.confirmationChannel = host.ConfirmationElicitation
	streams.nativeForm = func(value any) error {
		candidate, ok := value.(harness.NativeAnswerCandidate)
		if !ok || candidate.Directory != op.Directory || candidate.Pending["request_id"] != "peer-permission" {
			return errors.New("permission changed its original identity")
		}
		answered.Add(1)
		return nil
	}
	streams.nativeConfirmation = func(_ context.Context, scope string, value any) error {
		if scope != f.Root()+"\x00"+run.RunID {
			return errors.New("permission scope changed")
		}
		return streams.nativeForm(value)
	}
	done := make(chan error, 1)
	args := mustJSON(t, map[string]any{"root": root, "run": 1})
	go func() {
		value, err := callConfirmationTool("drive", args, streams, streams.nativeForm, root, "")
		if err == nil {
			text := value.(harness.MCPToolResult).Text
			if shown := quotedText(text); !strings.Contains(shown, "执行中断") || !strings.Contains(shown, "- 开始新执行：") {
				err = errors.New("expected the original recovery presentation, got " + text)
			}
		}
		done <- err
	}()
	var consumed map[string]any
	workflowBoundaryWait(t, func() bool {
		return readJSONFileInto(filepath.Join(op.Directory, "peer-answer-consumed.json"), &consumed) == nil
	}, "original permission consumption")
	if answered.Load() != 1 || consumed["request_id"] != "peer-permission" || consumed["option"] != "allow-once" {
		t.Fatal("original permission was not answered", consumed)
	}
	select {
	case err := <-done:
		t.Fatal("drive ended before the execution failed", err)
	case <-time.After(31 * time.Second):
	}
	mustWriteCLI(t, filepath.Join(op.Directory, "release"), "finish the original execution\n")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	current, err := f.Show()
	if err != nil || askIndex(t, current, workflow.ControlRecovery) == 0 || nativeWaiting.Load() == 0 {
		t.Fatal("drive lost the recovery request or stopped the independent worker", err, current.PendingAsks)
	}
}

func TestHostedParentWaitsForEveryOriginalChildInteraction(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	reviseWorkflowSliceDeliverables(t, f, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if run.Next.Operator == nil || len(run.Next.Operator.Facts) != 1 || run.Next.Operator.Facts[0].Source != "RECEIPT" || run.Next.Operator.Facts[0].Key != "validation" || run.Next.Operator.Facts[0].Value != "the retained master run waits for slice receipts: 0/2 accepted" {
		t.Fatal("fixture did not retain its original master receipt wait", run.Next)
	}
	children := map[string]*app.Application{}
	for _, id := range run.SliceChildren {
		child, err := streams.Application.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := child.RequestWorkflowChoice(); err != nil {
			t.Fatal(err)
		}
		request, err := child.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
		if err != nil {
			t.Fatal(err)
		}
		request.Event.Request.Adoption = nil
		if _, _, err := child.SubmitConversationControl(host.Call{}, request); err != nil {
			t.Fatal(err)
		}
		children[id] = child
	}
	if len(children) != 2 {
		t.Fatal("fixture needs two independent children")
	}
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID"), Turn: workflowHostBoundaryTurn}
	streams.confirmationChannel = host.ConfirmationElicitation
	streams.nativeForm = func(any) error { return errors.New("child form omitted its run scope") }
	hosted := func(confirm func(context.Context, string, any) error) (IO, func()) {
		ctx, cancel := context.WithCancel(context.Background())
		consumers := &sync.WaitGroup{}
		current := streams
		current.Context, current.consumerContext, current.consumerWaits, current.consumerRuns = ctx, ctx, consumers, &sync.Map{}
		current.nativeConfirmation = confirm
		return current, func() { cancel(); consumers.Wait() }
	}

	// Route and abort decisions stay with each child's projection; no form opens for them.
	routing, stop := hosted(func(context.Context, string, any) error {
		t.Error("a route or abort decision opened a native form")
		return errors.New("route or abort decisions are decided in conversation")
	})
	routed, err := consumeWorkflow(routing, f, root, run.RunID)
	stop()
	if err != nil || routed.Boundary != workflowAsk || len(routed.Children) != len(children) {
		t.Fatal("parent did not return the children's original decisions", routed.Boundary, routed.Blocked, err)
	}
	for id, child := range children {
		view := routed.Children[id].Run
		if view.RunID != id || len(view.PendingAsks) != 2 || askIndex(t, view, workflow.ControlSelectRoute) == 0 || askIndex(t, view, workflow.ControlAbort) == 0 {
			t.Fatal("child decisions were not kept in the parent's children", id, view.PendingAsks)
		}
		for _, decision := range []struct {
			control workflow.ControlKind
			choice  string
		}{{workflow.ControlSelectRoute, "approve"}, {workflow.ControlAbort, "decline"}} {
			current, err := child.Show()
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := child.PrepareControl(app.ControlInput{Ask: askIndex(t, current, decision.control), Choice: decision.choice})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := child.SubmitConversationControl(host.Call{}, candidate); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Each child's developer transfer is a native-form decision of that child.
	type question struct {
		request string
		note    string
		opened  chan struct{}
		answer  chan struct{}
	}
	questions := map[string]*question{}
	for id, child := range children {
		current, err := child.Drive()
		if err != nil {
			t.Fatal(err)
		}
		action := ""
		for candidate, input := range current.ValidationInputs {
			if input.Handler == "engine.development.batch.v6" {
				action = candidate
			}
		}
		if action == "" {
			t.Fatal("child has no original developer", id, current.PendingActions)
		}
		current = requestWorkflowHandoff(t, child, action)
		recovery := current.PendingAsks[askIndex(t, current, workflow.ControlRecovery)-1]
		questions[root+"\x00"+id] = &question{recovery.RequestID, "移交子运行 " + id, make(chan struct{}), make(chan struct{})}
	}
	var answers atomic.Int32
	answering, stop := hosted(func(ctx context.Context, scope string, value any) error {
		original := questions[scope]
		form, ok := value.(*harness.Form)
		if original == nil || !ok {
			return errors.New("form changed its original child scope")
		}
		fields := form.RequestedSchema["properties"].(map[string]any)
		choice, _ := fields["choice"].(map[string]any)
		if choice == nil || fields["reason"] == nil || !slices.Equal(choice["enum"].([]string), []string{"fresh", "abort"}) {
			return errors.New("child form changed its original transfer decision")
		}
		content := map[string]string{"choice": "fresh", "reason": original.note}
		select {
		case <-original.opened:
			return errors.New("original child form was repeated")
		default:
			close(original.opened)
		}
		select {
		case <-original.answer:
			form.Action, form.Content = "accept", mustJSON(t, content)
			answers.Add(1)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	t.Cleanup(stop)
	wait, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	answering.Context = wait
	display, err := consumeWorkflow(answering, f, root, run.RunID)
	if err != nil || len(display.Work) != len(questions) {
		t.Fatal("missing the two original child questions", display.Work, err)
	}
	completed := make(chan workflowOutcome, len(questions))
	var original []*question
	for _, task := range display.Work {
		item := task.Item
		id, kind, err := app.WorkIdentity(item)
		question := questions[root+"\x00"+id]
		child := display.Children[id]
		if err != nil || kind != app.WorkShow || question == nil || slices.Contains(original, question) ||
			child.Boundary != workflowHostFeedback || child.Feedback == "" || task.Text != child.Feedback {
			t.Fatal("display lost a child's original question", task, err)
		}
		current := answering
		if _, err := (workflowReplyInput{Item: item}).submit(&current, children[id], kind); err != nil {
			t.Fatal(err)
		}
		go func() {
			result, err := consumeWorkflow(current, children[id], root, id)
			completed <- workflowOutcome{result, err}
		}()
		select {
		case <-question.opened:
			original = append(original, question)
		case value := <-completed:
			t.Fatal("parent returned before both original questions", len(original), id, value.result.Boundary, value.result.Feedback, value.result.Blocked, value.err)
		case <-wait.Done():
			t.Fatal("child did not open its question", len(original)+1, id, wait.Err())
		}
	}
	request := awaitParentQARecovery(t, f)
	close(original[0].answer)
	workflowBoundaryWait(t, func() bool { return answers.Load() == 1 }, "first developer's answer")
	select {
	case value := <-completed:
		t.Fatal("one answer released another child's unfinished interaction", value.result.Boundary, value.err)
	case <-time.After(time.Second):
	}
	close(original[1].answer)
	for index := range original {
		var value workflowOutcome
		select {
		case value = <-completed:
		case <-wait.Done():
			t.Fatal("parent did not return after the last original answer", index+1, answers.Load(), wait.Err())
		}
		if value.err != nil || value.result.Run.RunID != run.RunID || len(value.result.Children) != len(questions) || answers.Load() != 2 {
			t.Fatal("completed child interactions did not release their parent snapshot", value.result.Boundary, len(value.result.Blocked), len(value.result.Work), value.err, answers.Load())
		}
		for id, child := range value.result.Children {
			question := questions[root+"\x00"+id]
			if child.Boundary != workflowBlocked || !slices.ContainsFunc(slices.Collect(maps.Values(child.Blocked)), func(reason string) bool {
				return strings.Contains(reason, "HOST_SUBAGENT_UNAVAILABLE")
			}) {
				t.Fatal("child lost its original operation failure", id, child.Boundary, len(child.Blocked))
			}
			if question == nil || child.UserReply == nil || child.UserReply.RunID != id || child.UserReply.RequestID != question.request || child.UserReply.Reason != question.note || !child.UserReply.Accepted || askIndex(t, child.Run, workflow.ControlRecovery) != 0 {
				t.Fatal("parent snapshot lost an original accepted child reply", id, child.UserReply, child.Run.PendingAsks)
			}
			item := child.Run.ReplyDelivery(workflowReplySource(*child.UserReply)["replyDigest"]).Item
			if !slices.ContainsFunc(value.result.Work, func(task workflowWorkItem) bool {
				return task.Item == item && task.Kind == app.WorkShow && task.Text == question.note
			}) {
				t.Fatal("parent did not deliver the original child reply", item)
			}
		}
		assertParentRecoveryDisplay(t, value.result, request)
	}
}

// Withdrawing a single foreground call cannot withdraw a shared decision
// from the other child waiting on the same connection.
func TestHostedParentDeliversRecoveryAfterOneChildWithdraws(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil || len(parent.SliceChildren) != 2 {
		t.Fatal("expected two active children", err)
	}
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID"), Turn: workflowHostBoundaryTurn}
	streams.nativeTool = "drive"
	streams.confirmationChannel = host.ConfirmationElicitation
	streams.nativeForm = func(any) error { return errors.New("form opened before the parent display") }
	requests := make(chan app.AdvanceRequest)
	release := make(chan struct{})
	withdrawn := make(chan string, 1)
	replies := make(chan workflowOutcome, 1)
	first := true
	for _, id := range parent.SliceChildren {
		child, err := streams.Application.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := child.RequestWorkflowChoice(); err != nil {
			t.Fatal(err)
		}
		current := streams
		call, cancel := context.WithCancel(t.Context())
		defer cancel()
		current.Context = call
		response := &workflowResponse{ctx: call, replies: replies}
		current.consumerResponse = response
		session := workflowSession(current, child)
		started := make(chan struct{})
		interact := session.Interact
		session.Interact = func(ctx context.Context, owner *app.Application, run app.Run, hold func()) (bool, error) {
			if run.RunID == id {
				hold()
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			if run.RunID == parent.RunID && askIndex(t, run, workflow.ControlRecovery) != 0 {
				cancel()
				if !response.withdraw() {
					t.Error("the selected foreground had already claimed operations or returned")
				}
				withdrawn <- id
			}
			return interact(ctx, owner, run, hold)
		}
		if first {
			first = false
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan struct{})
			session.Subscribe, session.Requests = true, requests
			go func() {
				defer close(done)
				_, _ = child.AdmitAndAdvance(ctx, session)
			}()
			defer func() {
				stop()
				<-done
			}()
		} else {
			requests <- app.AdvanceRequest{Owner: child, Session: session}
		}
		select {
		case <-started:
		case reply := <-replies:
			t.Fatal("drive returned before the child interaction", reply.result.Boundary, reply.err)
		}
	}
	request := awaitParentQARecovery(t, f)
	cancelled := <-withdrawn
	close(release)
	select {
	case id := <-withdrawn:
		t.Fatal("repeated the original question after one withdrawal", cancelled, id)
	case reply := <-replies:
		if reply.err != nil {
			t.Fatal(reply.err)
		}
		assertParentRecoveryDisplay(t, reply.result, request)
	}
}

func awaitParentQARecovery(t *testing.T, f *app.Application) string {
	t.Helper()
	qa := workflowBoundaryRunning(t, f, host.Devin)
	if qa.Ref.RunID != f.RunID() || qa.Ref.Task.Step != "qa.design" {
		t.Fatal("expected the parent's independent QA design", qa.Ref)
	}
	mustWriteCLI(t, filepath.Join(qa.Directory, "release"), "finish the original QA design\n")
	var request string
	workflowBoundaryWait(t, func() bool {
		_, state, err := readNativeConsumerState(f)
		if err != nil {
			return false
		}
		for id, ask := range state.PendingAsks {
			if !ask.Resolved && ask.Control == workflow.ControlRecovery && ask.Execution != nil && *ask.Execution == qa.Ref {
				request = string(id)
				return true
			}
		}
		return false
	}, "parent's original QA recovery request")
	return request
}

func assertParentRecoveryDisplay(t *testing.T, result workflowConsumption, request string) {
	t.Helper()
	if len(result.Run.PendingAsks) != 1 || result.Run.PendingAsks[0].RequestID != request {
		t.Fatal("lost the pending parent recovery", request, result.Run.PendingAsks)
	}
	if result.Boundary != workflowHostFeedback || !strings.Contains(result.Feedback, "controlled native failure") ||
		!slices.ContainsFunc(result.Work, func(task workflowWorkItem) bool {
			id, kind, err := app.WorkIdentity(task.Item)
			return err == nil && id == result.Run.RunID && kind == app.WorkShow && task.Text == result.Feedback
		}) {
		t.Fatal("child answers lost the parent's QA recovery display", request, result.Boundary, len(result.Work), result.Feedback)
	}
}
