package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestDSHPlanDecisionWaitsForOriginalDisplayChannel(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startReviewRunForHost(t, root, host.DeepSeek)
	workflowTopologyFixture(t, f, root, &plan.TopologyDecision{Decision: "no-split"})
	run, err := f.Show()
	if err != nil || run.Review.PlanProposal == nil {
		t.Fatal("expected the plan decision", run.PendingAsks, err)
	}
	streams := IO{
		Application: testDependencies(), Services: testExecutionServices(),
		nativeCall: &host.Call{Provider: host.DeepSeek, Session: feedbackParent},
		nativeForm: func(any) error {
			t.Error("form opened without a display receipt")
			return errUserControlCancelled
		},
	}
	original := workflowPlanDecisionFixture(t, f)
	confirm, err := workflowUserControlConfirmation(streams, original)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = submitWorkflowUserControl(streams, f, original, confirm)
	var feedback *workflowControlFeedbackRequired
	if !errors.As(err, &feedback) || feedback.feedback == "" || len(feedback.sources) == 0 || !strings.Contains(feedback.problem, "程序无法核对 DeepSeek Harness 主对话是否已显示正文") {
		t.Fatal("explicit confirmation did not hand its body to the main conversation", err)
	}
	if !strings.Contains(feedback.feedback, "新增开发单元「core public command behavior」") || !strings.Contains(feedback.feedback, "本次操作：采纳。") {
		t.Fatal("explicit confirmation did not state the plan it adopts", feedback.feedback)
	}
	waiting, err := consumeWorkflow(streams, f, root, run.RunID)
	body, sources := waiting.Feedback, waiting.FeedbackSources
	if err != nil || !strings.HasPrefix(feedback.feedback, body) || len(sources) == 0 {
		t.Fatal("the pending decision and its explicit confirmation show different plans", body, sources, err)
	}
	for _, submitted := range []string{"", host.ConfirmationMarker(workflowReviewFeedbackSources(run), body)} {
		streams.presentation = workflowPresentation{Shown: submitted}
		result, err := consumeWorkflow(streams, f, root, run.RunID)
		if err != nil || result.Feedback != body || result.FeedbackProblem != "" || !reflect.DeepEqual(result.FeedbackSources, sources) ||
			len(result.Work) != 1 || result.Work[0].Kind != app.WorkShow || result.Work[0].Text != body {
			t.Fatalf("an unprepared call changed the display request: %q, sources=%v, err=%v", result.FeedbackProblem, result.FeedbackSources, err)
		}
		if result.Run.Revision != run.Revision || !reflect.DeepEqual(result.Run.PendingAsks, run.PendingAsks) || result.UserReply != nil {
			t.Fatal("waiting for the display changed the original decisions", result.Run.PendingAsks)
		}
	}
	streams.presentation = workflowPresentation{}
	streams.inlineConfirmation = &workflowInlineConfirmation{}
	result, err := consumeWorkflow(streams, f, root, run.RunID)
	display := result.confirmationDisplay()
	if err != nil || display == nil || display.run.id != run.RunID || display.marker == "" || display.body != body || len(result.Work) != 0 {
		t.Fatal("the original interactive session could not prepare the pending confirmation", display, err)
	}
}

// A platform that declares nothing about displays and one that reads its own
// displayed messages open the same short form, each only after the body was
// handed to the main conversation.
func TestEveryPlatformShowsTheBodyBeforeTheSameShortForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	const question, detail = "请选择实际停靠的码头。", "水位较低时仍可停靠"
	shown := ""
	receipts := &host.Descriptor{ID: "display-receipts", ManifestName: "Receipts", ReadDisplayedMessage: func(_ host.Call, _, _ string, matches func(string) bool) (string, error) {
		if matches(shown) {
			return shown, nil
		}
		return "", nil
	}}
	minimal := &host.Descriptor{ID: "minimal-platform", ManifestName: "Minimal"}
	root := t.TempDir()
	f := startReviewRunForHost(t, root, host.Codex)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var forms []string
	for _, platform := range []*host.Descriptor{minimal, receipts} {
		if err := host.Register(platform); err != nil {
			t.Fatal(err)
		}
		pending := []any{map[string]any{"connection": 1, "request_id": platform.ID, "status": "pending", "method": "item/tool/requestUserInput", "questions": []any{
			map[string]any{"id": "place", "header": "码头", "question": question, "options": []any{
				map[string]string{"label": "东岸", "description": detail}, map[string]string{"label": "西岸", "description": "只停小船"},
			}},
		}}}
		job := filepath.Join(root, app.EngineNamespace, run.RunID, "jobs", platform.ID)
		writeLiveNativePendingCLI(t, host.Codex, filepath.Join(job, "interaction-pending.json"), string(mustJSON(t, pending)))
		opened := 0
		streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeCall: &host.Call{Provider: platform.ID, Session: feedbackParent}, nativeForm: func(value any) error {
			opened++
			form := value.(*harness.Form)
			forms = append(forms, string(mustJSON(t, map[string]any{"message": form.Message, "schema": form.RequestedSchema})))
			form.Action, form.Content = "accept", json.RawMessage(`{"choice":"2"}`)
			return nil
		}}
		_, err := relayWorkflowNativeInteractions(streams, root, run)
		var feedback *workflowControlFeedbackRequired
		if !errors.As(err, &feedback) || opened != 0 || len(feedback.sources) != 1 || !strings.Contains(feedback.feedback, question) || !strings.Contains(feedback.feedback, detail) {
			t.Fatal("a form opened before its body was shown", platform.ID, opened, err)
		}
		if strings.Contains(feedback.problem, "程序无法核对") != (platform == minimal) {
			t.Fatal("the display request misstates what the program can verify", platform.ID, feedback.problem)
		}
		streams.presentation = workflowPresentation{Shown: feedback.sources[0][workflowPreparedConfirmation]}
		if platform == receipts {
			if _, err := relayWorkflowNativeInteractions(streams, root, run); opened != 0 || err == nil {
				t.Fatal("the caller's own word replaced the host's own display receipt", opened, err)
			}
			shown = feedback.feedback
		}
		if changed, err := relayWorkflowNativeInteractions(streams, root, run); err != nil || !changed || opened != 1 {
			t.Fatal("the shown question did not open its form", platform.ID, changed, opened, err)
		}
		var answer map[string]any
		if err := readJSONFileInto(filepath.Join(job, "interaction-answer.json"), &answer); err != nil || !strings.Contains(string(mustJSON(t, answer)), "西岸") {
			t.Fatal("the short option did not return the original answer", answer, err)
		}
	}
	if forms[0] != forms[1] || strings.Contains(forms[0], question) || strings.Contains(forms[0], detail) || !strings.Contains(forms[0], "西岸") {
		t.Fatal("platforms opened different forms or a form carried the body", forms)
	}
}

func TestWorkflowNativeFormRequiresOriginalDisplay(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	streams.nativeCall.CallID = "toolu_drive"
	streams.nativeTool = "drive"
	streams.confirmationChannel = host.ConfirmationHostPermission
	directory := filepath.Join(root, app.EngineNamespace, run.RunID)
	job := filepath.Join(directory, "jobs", "questions")
	long := strings.Repeat("请保留原问题。\n", 512) + "选哪个码头？"
	detail := strings.Repeat("原选项的说明。", 512) + "末尾"
	questions := []any{
		map[string]any{"header": "出发地", "question": long, "options": []any{
			map[string]string{"label": "东岸", "description": detail}, map[string]string{"label": "西岸", "description": "原渡口"},
		}},
		map[string]any{"header": "行李", "question": "带哪些箱子？", "multiSelect": true, "options": []any{
			map[string]string{"label": "红箱", "description": "轻拿轻放"}, map[string]string{"label": "蓝箱", "description": "保持干燥"},
		}},
	}
	pending := []any{map[string]any{
		"connection": 7, "request_id": "worker-question", "status": "pending", "method": "can_use_tool",
		"tool_name": "AskUserQuestion", "tool_use_id": "worker-tool", "input": map[string]any{"questions": questions},
	}}
	writeLiveNativePendingCLI(t, "claude", filepath.Join(job, "interaction-pending.json"), string(mustJSON(t, pending)))
	opened := 0
	answered := make(chan struct{})
	streams.nativeForm = func(value any) error {
		opened++
		form := value.(*harness.Form)
		if form.Message != workerInputFormMessage || strings.Contains(string(mustJSON(t, form.RequestedSchema)), "原渡口") || len(form.Questions) != 2 {
			t.Fatal("original questions changed", form)
		}
		form.Action = "accept"
		form.Content = json.RawMessage(`{"choice_1":"2","option_2_1":true,"option_2_2":true,"text_2":"本人备注"}`)
		save := form.OnAnswerQueued
		form.OnAnswerQueued = func() error {
			if err := save(); err != nil {
				return err
			}
			close(answered)
			return nil
		}
		return nil
	}
	start, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || start.Boundary != workflowHostActionBoundary || len(start.FeedbackSources) != 0 || opened != 0 {
		t.Fatal("start did not return before display", start.Boundary, start.FeedbackSources, opened, err)
	}
	op := nativeConsumerOperation(t, start)
	if op.Kind != workflow.ExecutionStart || op.Ref.RunID != run.RunID || op.Parent != streams.nativeCall.Session {
		t.Fatal("unexpected native start", op.Kind, op.Ref, op.Parent)
	}
	worker := *streams.nativeCall
	worker.CallID = "toolu_worker"
	streams.nativeCall = &worker
	hook := claimWorkerOperations(t, streams, root, run.RunID)
	if observe := nativeConsumerOperation(t, hook); observe.Kind != workflow.ExecutionObserve || observe.Ref != op.Ref {
		t.Fatal("the parent hook lost the original observation", observe.Kind, observe.Ref)
	}
	ref := nativeConsumerSource(t, op, "native-child", "native-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	call := *streams.nativeCall
	call.CallID = "toolu_display"
	streams.nativeCall = &call
	preview, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || preview.Boundary != workflowHostFeedback || len(preview.Operations) != 0 || len(preview.FeedbackSources) != 1 || opened != 0 {
		t.Fatal("drive did not wait for display", preview.Boundary, preview.Blocked, preview.FeedbackSources, opened, err)
	}
	source := preview.FeedbackSources[0]
	marker := source[workflowPreparedConfirmation]
	if marker == "" || source["runId"] != run.RunID || source["formDigest"] == "" {
		t.Fatal("display lost its original question", source)
	}
	for _, part := range []string{"出发地\n\n" + long, "行李\n\n带哪些箱子？", "1. 东岸 — " + detail + "\n2. 西岸 — 原渡口", "第2题：行李 — 红箱 — 轻拿轻放\n第2题：行李 — 蓝箱 — 保持干燥"} {
		if !strings.Contains(preview.Feedback, part) {
			t.Fatalf("missing original question text %q", part)
		}
	}
	for _, file := range []string{"interaction-status.json", "interaction-answer.json"} {
		if _, err := os.Stat(filepath.Join(job, file)); !os.IsNotExist(err) {
			t.Fatal("display boundary recorded a dismissal or answer", file, err)
		}
	}
	material, err := harness.NativeRequestPayloadDirectory(directory, 1)
	if err != nil || source["material"] != material {
		t.Fatal("display was not bound to the original worker request", source, material, err)
	}
	unlock, err := coordination.AcquirePathInDirectory(filepath.Join(material, "presentation.lock"), "original question")
	if err != nil {
		t.Fatal("presentation remained locked while awaiting display", err)
	}
	unlock()
	if len(preview.Work) != 0 {
		t.Fatal("Claude must use its native display receipt", preview.Work)
	}
	recordClaudeDisplay(t, streams.nativeCall.Session, streams.nativeCall.CallID, marker)
	streams = connectNativeConsumer(t, streams)
	done := make(chan workflowOutcome, 1)
	go func() {
		view, err := consumeWorkflow(streams, f, root, run.RunID)
		done <- workflowOutcome{view, err}
	}()
	select {
	case reply := <-done:
		t.Fatal("receipt did not deliver the answer", reply.result.Boundary, reply.err)
	case <-answered:
	}
	var answer map[string]any
	if err := readJSONFileInto(filepath.Join(job, "interaction-answer.json"), &answer); err != nil ||
		answer["connection"] != float64(7) || answer["request_id"] != "worker-question" ||
		!reflect.DeepEqual(answer["answers"], map[string]any{long: "西岸", "带哪些箱子？": "红箱, 蓝箱, 本人备注"}) {
		t.Fatal("original worker did not receive its own complete answer", answer, err)
	}
	if _, err := workertest.Tool(op.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerComplete(t, ref, "answer")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	reply := <-done
	if reply.err != nil || opened != 1 || len(reply.result.Operations) != 0 || len(reply.result.Run.ReviewVerifications) != 1 {
		t.Fatal("receipt did not open the original form once and resume the review", opened, reply.result.Boundary, reply.err)
	}
}

func TestDriveRequiresEachNativeFormsOwnDisplay(t *testing.T) {
	const question = "放在哪里？"
	for _, provider := range []string{host.Codex, host.WorkBuddy} {
		t.Run(provider+"/same text", func(t *testing.T) { checkNativeFormDisplay(t, provider, question, question) })
		t.Run(provider+"/different text", func(t *testing.T) { checkNativeFormDisplay(t, provider, question, "放在哪边？") })
	}
}

func TestNativeFormDisplayWithRetainedDiagnostics(t *testing.T) {
	for _, entry := range []string{"drive", "operations", "observe"} {
		t.Run(entry, func(t *testing.T) {
			f, _, caller := nativeQuestionOwner(t)
			root := f.Root()
			op := pendingExecutionQuestion(t, f)
			observe, err := f.ExecutionOperation(op.Ref)
			if err != nil {
				t.Fatal(err)
			}
			fact := harness.ExecutionOperationErrorFact(observe, errors.New("observation disconnected"))
			failure, err := f.ExecutionObservation(op.Ref, fact, caller)
			if err != nil {
				t.Fatal(err)
			}
			if accepted, _, err := f.Submit(failure); err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal("expected the original outage", accepted, err)
			}
			failed := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "jobs", "sender")
			mustWriteCLI(t, filepath.Join(failed, "interaction-pending.json"), `[{"connection":1,"request_id":"prior","method":"PreToolUse","status":"invalidated"}]`)
			mustWriteCLI(t, filepath.Join(failed, "interaction-status.json"), `[{"connection":1,"request_id":"prior","method":"PreToolUse","status":"answer-send-failed","attemptedAnswerDigest":"original-digest","error":"sender disconnected"}]`)
			originalOutage := func(source map[string]string) bool {
				return source["kind"] == "execution-observation" && source["runId"] == op.Ref.RunID &&
					source["executionId"] == op.Ref.ExecutionID && source["eventId"] == failure.Execution.EventID &&
					source["source"] == failure.Execution.Source
			}
			if entry != "drive" {
				args := map[string]any{"root": root, "operation": entry}
				if entry == "operations" {
					args["parent"] = caller.Session
				} else {
					args["execution"], args["observation"] = op.Ref, fact
				}
				claim := callNativeQuestion(t, root, caller, "worker", args, 0)
				deliveries := replyFacts(t, claim).FeedbackDeliveries
				if len(deliveries) != 1 || len(deliveries[0].FeedbackSources) != 1 || !originalOutage(deliveries[0].FeedbackSources[0]) {
					t.Fatal("worker lost the source of the original diagnostics", deliveries)
				}
				for _, text := range []string{"NATIVE_ANSWER_SEND_FAILED", "sender disconnected", "observation disconnected"} {
					if !strings.Contains(deliveries[0].Feedback, text) || !strings.Contains(replyText(t, claim), text) {
						t.Fatal("worker lost the original diagnostics", text, replyText(t, claim))
					}
				}
			}
			reply := replyText(t, callNativeQuestion(t, root, caller, "drive", map[string]any{"root": root, "run": 1}, 0))
			show := showTask(t, reply)
			if owner, _, err := app.WorkIdentity(show.item); err != nil || owner != op.Ref.RunID || strings.Count(reply, "Choose actual content") != 1 || !strings.Contains(show.text, "Choose actual content") {
				t.Fatal("the question lost its original body or run", reply, err)
			}
			for _, text := range []string{"NATIVE_ANSWER_SEND_FAILED", "sender disconnected", "observation disconnected"} {
				if !strings.Contains(reply, text) || strings.Contains(show.text, text) {
					t.Errorf("expected %q beside the question to show, got %q", text, reply)
				}
			}
			answered := callNativeQuestion(t, root, caller, "drive", map[string]any{"root": root, "reply": map[string]any{"item": show.item}}, 1)
			checkNativeQuestionAnswer(t, op.Directory)
			feedback, _, _ := strings.Cut(replyText(t, answered), "工作项 ")
			if !strings.Contains(feedback, "sender disconnected") || !strings.Contains(feedback, "observation disconnected") || strings.Contains(feedback, "Choose actual content") {
				t.Errorf("after answering, only the outstanding diagnostics should remain in feedback: %q", feedback)
			}
		})
	}
}

func TestNativeQuestionUsesBoundSliceWithoutDevelopmentPlan(t *testing.T) {
	var child app.Run
	if err := json.Unmarshal([]byte(`{"runId":"child","masterRunId":"parent","sliceId":"core"}`), &child); err != nil {
		t.Fatal(err)
	}
	form := &harness.Form{RequestMaterial: "original", Message: "从哪个码头出发？", RequestedSchema: map[string]any{
		"type": "object", "properties": map[string]any{"dock": map[string]any{"type": "string"}},
	}}
	item := workflowNativeQuestion(child, form)
	if !strings.Contains(item.problem, "提问来源：分片「core」的") || item.source["runId"] != "child" {
		t.Fatal("question lost the original slice without a development plan", item)
	}
}

func TestWorkerOperationsDistinguishesIdenticalQuestionsAcrossRuns(t *testing.T) {
	first, run, caller := nativeQuestionOwner(t)
	root := first.Root()
	admission, err := app.UnfinishedRunAdmission(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := first.Dependencies().Start(app.StartOptions{
		Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Owner: app.OwnerBinding{Session: caller.Session}, Admission: admission,
		Request: app.StartRequest{RunID: "another-run", Provider: host.Codex, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)},
	})
	if err != nil {
		t.Fatal(err)
	}
	shown := pendingExecutionQuestion(t, first)
	waiting := pendingExecutionQuestion(t, second)
	if shown.Ref.Task != waiting.Ref.Task || shown.Parent != caller.Session || waiting.Parent != caller.Session {
		t.Fatal("expected identical tasks for the same parent", shown.Ref, waiting.Ref)
	}
	args := map[string]any{"root": root, "operation": "operations", "parent": caller.Session}
	reply := callNativeQuestion(t, root, caller, "worker", args, 0)
	runs := replyFacts(t, reply).Runs
	if len(runs) != 2 {
		t.Fatal("worker did not return both original runs", slices.Sorted(maps.Keys(runs)))
	}
	selection := replyText(t, callNativeQuestion(t, root, caller, "drive", map[string]any{"root": root}, 0))
	var receipt map[string]any
	for _, op := range []workflow.ExecutionOperation{shown, waiting} {
		id := op.Ref.RunID
		number := regexp.MustCompile(`(?m)^(\d+)\. ` + regexp.QuoteMeta(id) + `，`).FindStringSubmatch(selection)
		if _, claimed := runs[id]; !claimed || number == nil {
			t.Fatal("worker and drive did not identify the same run", id, runs, selection)
		}
		position, err := strconv.Atoi(number[1])
		if err != nil {
			t.Fatal(err)
		}
		show := showTask(t, replyText(t, callNativeQuestion(t, root, caller, "drive", map[string]any{"root": root, "run": position}, 0)))
		if owner, _, err := app.WorkIdentity(show.item); err != nil || owner != id || !strings.Contains(show.text, "Choose actual content") || !strings.Contains(show.text, "提问来源：「产品审」") {
			t.Fatal("the original run and duty must identify each question", id, show, err)
		}
		if id == shown.Ref.RunID {
			receipt = map[string]any{"item": show.item}
		}
	}
	callNativeQuestion(t, root, caller, "drive", map[string]any{"root": root, "reply": receipt}, 1)
	checkNativeQuestionAnswer(t, shown.Directory)
	if _, err := os.Stat(filepath.Join(waiting.Directory, "interaction-answer.json")); !os.IsNotExist(err) {
		t.Fatal("another run received an answer without its own display", err)
	}
}

func nativeQuestionOwner(t *testing.T) (*app.Application, app.Run, host.Call) {
	t.Helper()
	nativeReviewHome(t)
	t.Setenv("CODEX_THREAD_ID", feedbackParent)
	root := testkit.ShortRoot(t)
	f := startAdmittedEngineRunForOwner(t, root, host.Codex, app.OwnerBinding{Session: feedbackParent}, nil)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	return f, run, *writeIntakeFixtureCaller(t, run.Settings.Values.Native["codexConfigRoot"])
}

func callNativeQuestion(t *testing.T, root string, caller host.Call, tool string, args map[string]any, wantForms int) map[string]any {
	t.Helper()
	meta := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	forms := 0
	reply := serveToolCall(t, []string{"--root", root}, tool, args, true, func(id any, params map[string]any) (any, map[string]any) {
		if params["mode"] != "form" || params["message"] != workerInputFormTitle || params["requestedSchema"] == nil {
			t.Fatal("expected the original question", params)
		}
		forms++
		return id, map[string]any{"action": "accept", "content": map[string]any{"text": "East"}}
	}, meta)
	if reply["isError"] != false {
		t.Fatal(reply["content"])
	}
	if forms != wantForms {
		t.Errorf("opened %d native forms, want %d", forms, wantForms)
	}
	return reply
}

func checkNativeQuestionAnswer(t *testing.T, directory string) {
	t.Helper()
	var answer map[string]any
	if err := readJSONFileInto(filepath.Join(directory, "interaction-answer.json"), &answer); err != nil ||
		answer["connection"] != float64(1) || answer["request_id"] != "original-question" ||
		!reflect.DeepEqual(answer["answers"], map[string]any{"original-answer": map[string]any{"answers": []any{"East"}}}) {
		t.Fatal("answer did not reach the original question", answer, err)
	}
}

func TestDriveShowsWhichChildAskedTheSameQuestion(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, run, caller, jobs := pendingChildQuestions(t)
	forms := 0
	respond := func(id any, params map[string]any) (any, map[string]any) {
		if params["mode"] != "form" || params["message"] != workerInputFormTitle || params["requestedSchema"] == nil {
			t.Fatal("expected the original child question", params)
		}
		forms++
		return id, map[string]any{"action": "cancel"}
	}
	call, close := serveToolConnection(t, []string{"--root", root}, true, respond)
	defer close()
	drive := func(args map[string]any) string {
		t.Helper()
		meta := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
		args["root"] = root
		reply := call("drive", args, meta)
		if reply["isError"] != false {
			t.Fatal(reply["content"])
		}
		return replyText(t, reply)
	}
	bodies, displays := map[string]string{}, map[string]string{}
	for _, item := range replyWork(drive(map[string]any{"run": 1})) {
		owner, kind, err := app.WorkIdentity(item.item)
		if _, asked := jobs[owner]; err != nil || kind != app.WorkShow || !asked || bodies[owner] != "" {
			t.Fatal("display task does not identify its child question", item, err)
		}
		bodies[owner], displays[owner] = item.text, item.item
	}
	if len(bodies) != 2 || forms != 0 {
		t.Fatal("one drive must publish both questions before opening a form", len(bodies), forms)
	}
	for owner, id := range run.SliceChildren {
		body := bodies[id]
		task := jobs[id].Ref.Task
		if strings.Contains(body, "Answer") || !strings.Contains(body, "请填写回答") {
			t.Error("the question's only field has no readable label", body)
		}
		if !strings.Contains(body, "提问来源：分片「"+owner+"」的「开发：") || !strings.Contains(body, "Choose actual content") ||
			strings.Contains(body, id) || strings.Contains(body, task.String()) || strings.Contains(body, root) || strings.Contains(body, filepath.Base(jobs[id].Directory)) {
			t.Error("question must name its slice and duty without internal identities", owner, task, body)
		}
	}
	shown, waiting := run.SliceChildren["core"], run.SliceChildren["tooling"]
	if bodies[shown] == bodies[waiting] {
		t.Error("the two child questions have the same visible source")
	}
	firstClosed := drive(map[string]any{"reply": map[string]any{"item": displays[shown]}})
	if forms != 1 {
		t.Error("showing only the core question opened", forms, "forms")
	}
	checkNativeFormDismissal(t, jobs[shown].Directory, "original-question", jobs[waiting].Directory)
	firstItem := reopenDecisionReply(t, firstClosed, shown)["item"]
	if item := showTask(t, firstClosed); item.item != displays[waiting] || item.text != bodies[waiting] {
		t.Fatal("another child's receipt changed or hid the outstanding question", item)
	}
	both := drive(map[string]any{"reply": map[string]any{"item": displays[waiting]}})
	if forms != 2 || len(replyWork(both)) != 2 {
		t.Fatal("one drive must keep both dismissed questions", forms, both)
	}
	for id := range bodies {
		item := reopenDecisionReply(t, both, id)["item"]
		owner, kind, err := app.WorkIdentity(item)
		if err != nil || owner != id || kind != "DECISION" || id == shown && item != firstItem {
			t.Fatal("another child's reply displaced the original question", id, item, err)
		}
	}
}

func pendingChildQuestions(t *testing.T) (string, app.Run, host.Call, map[string]workflow.ExecutionOperation) {
	t.Helper()
	nativeReviewHome(t)
	t.Setenv("CODEX_THREAD_ID", feedbackParent)
	root := testkit.ShortRoot(t)
	if runtime.GOOS == "windows" {
		root = filepath.Join(filepath.Dir(root), strings.ToUpper(filepath.Base(root)))
	}
	writeWriterRequirement(t, root)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "independent command components\n")
	commitWorkflowInputs(t, root)
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	parent := startAdmittedEngineRunForOwner(t, root, host.Codex, app.OwnerBinding{Session: feedbackParent}, nil, base)
	workflowSplitFixture(t, parent, root)
	run, err := parent.Show()
	if err != nil || len(run.SliceChildren) != 2 {
		t.Fatal("expected two independent workspaces", run.SliceChildren, err)
	}
	home := run.Settings.Values.Native["codexConfigRoot"]
	caller := writeIntakeFixtureCaller(t, home)
	claimed, err := parent.AdmitAndAdvance(t.Context(), app.Session{
		Provider: host.Codex, Parent: caller.Session, Caller: *caller,
		ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return true },
	})
	if err != nil || len(claimed.Operations) != len(run.SliceChildren) {
		t.Fatal("expected the parent to claim both child operations", claimed.Blocked, err)
	}
	children := slices.Collect(maps.Values(run.SliceChildren))
	jobs := map[string]workflow.ExecutionOperation{}
	for _, op := range claimed.Operations {
		id := op.Ref.RunID
		if op.Kind != workflow.ExecutionStart || !slices.Contains(children, id) || jobs[id].Directory != "" {
			t.Fatal("expected a distinct start for each child", op.Ref)
		}
		child, err := testDependencies().Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		jobs[id] = queueExecutionQuestion(t, child, op)
	}
	return root, run, *caller, jobs
}

func pendingExecutionQuestion(t *testing.T, f *app.Application) workflow.ExecutionOperation {
	t.Helper()
	issued, err := f.Drive()
	if err != nil || len(issued.WorkerMaterials) != 1 {
		t.Fatal("missing original duty", issued.PendingAsks, err)
	}
	op := workflowExecutionFixture(t, f, slices.Collect(maps.Keys(issued.WorkerMaterials))[0])
	return queueExecutionQuestion(t, f, op)
}

func queueExecutionQuestion(t *testing.T, f *app.Application, op workflow.ExecutionOperation) workflow.ExecutionOperation {
	t.Helper()
	if op.Ref.RunID != f.RunID() || op.Provider != host.Codex {
		t.Fatal("wrong native worker", op.Ref, op.Provider)
	}
	if accepted, _, err := f.Submit(workflowExecutionEvent(t, op, workflow.ExecutionStarted, "")); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal(accepted, err)
	}
	started, ok := proofcodec.ProcessCreationTime(os.Getpid())
	if !ok {
		t.Fatal("cannot identify the live worker process")
	}
	mustWriteCLI(t, filepath.Join(op.Directory, "process.json"), string(mustJSON(t, map[string]any{"pid": os.Getpid(), "started_at": started.Unix()})))
	mustWriteCLI(t, filepath.Join(op.Directory, "interaction-pending.json"), workerPendingQuestion)
	return op
}

// A later worker sorts first. Only its question is shown before reconnecting.
func checkNativeFormDisplay(t *testing.T, provider, interrupted, visible string) {
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("WORKBUDDY_CONFIG_DIR", t.TempDir())
	root, _, run, _, _ := workflowRecoveryDecisionFixture(t)
	directory := filepath.Join(root, app.EngineNamespace, run.RunID)
	jobs := filepath.Join(directory, "jobs")
	home, err := harness.NativeConfigRoot(provider, workflowConfirmationValues(run))
	if err != nil {
		t.Fatal(err)
	}
	var forms []string
	drive := nativeFormDrive(t, root, home, provider, func(id any, params map[string]any) (any, map[string]any) {
		if params["mode"] != "form" || params["requestedSchema"] == nil {
			t.Fatal("expected the worker's original question form", params)
		}
		forms = append(forms, params["message"].(string))
		return id, map[string]any{"action": "cancel"}
	})
	prepare := func(job, question string, display bool) workReply {
		t.Helper()
		pending := []map[string]any{{
			"connection": 1, "request_id": job, "method": "item/tool/requestUserInput", "status": "pending",
			"questions": []map[string]any{{"id": "place", "question": question, "options": []map[string]string{{"label": "东岸"}, {"label": "西岸"}}}},
		}}
		writeLiveNativePendingCLI(t, host.Codex, filepath.Join(jobs, job, "interaction-pending.json"), string(mustJSON(t, pending)))
		material, err := harness.NativeRequestPayloadDirectory(directory, 1)
		if err != nil || !strings.HasPrefix(material, filepath.Join(jobs, job)+string(os.PathSeparator)) {
			t.Fatal("unexpected worker order", job, material, err)
		}
		reply := drive(job, display)
		show := showTask(t, reply)
		if len(forms) != 0 || len(replyWork(reply)) != 1 || !strings.Contains(show.text, question) {
			t.Fatal("expected a display request for this worker only", forms, reply)
		}
		if !strings.Contains(show.message, "原样发给用户") || !strings.Contains(show.message, "reply.item") || strings.Contains(show.message, "presentation") {
			t.Fatal("display request does not say how to deliver this body", show)
		}
		return show
	}
	original := prepare("job-b", interrupted, false)
	if displayed := prepare("job-a", visible, true); original.item == displayed.item {
		t.Fatal("expected distinct preparations with the original worker identities", original, displayed)
	}
	next := drive("resume", false)
	if !slices.Equal(forms, []string{workerInputFormTitle}) || showTask(t, next) != original {
		t.Fatal("dismissing the displayed form must leave the interrupted question waiting for its own display", forms, next)
	}
	checkNativeFormDismissal(t, filepath.Join(jobs, "job-a"), "job-a", filepath.Join(jobs, "job-b"))
}

func checkNativeFormDismissal(t *testing.T, shown, request, waiting string) {
	t.Helper()
	var statuses []map[string]any
	if err := readJSONFileInto(filepath.Join(shown, "interaction-status.json"), &statuses); err != nil || !reflect.DeepEqual(statuses, []map[string]any{
		{"connection": float64(1), "request_id": request, "method": "item/tool/requestUserInput", "status": "form-dismissed"},
	}) {
		t.Fatal("dismissal lost the displayed request identity", statuses, err)
	}
	for _, file := range []string{"interaction-status.json", "interaction-answer.json"} {
		if _, err := os.Stat(filepath.Join(waiting, file)); !os.IsNotExist(err) {
			t.Fatal("undisplayed form changed", file, err)
		}
	}
}

func nativeFormDrive(t *testing.T, root, home, provider string, respond func(any, map[string]any) (any, map[string]any)) func(string, bool) string {
	t.Helper()
	transcript := filepath.Join(home, "projects", "main", feedbackParent+".jsonl")
	var rows strings.Builder
	appendRow := func(row map[string]any) {
		rows.Write(mustJSON(t, row))
		rows.WriteByte('\n')
	}
	if provider == host.Codex {
		transcript = filepath.Join(home, "sessions", "2026", "11", "27", "rollout-2026-11-27T10-00-00-"+feedbackParent+".jsonl")
		appendRow(map[string]any{"type": "session_meta", "payload": map[string]string{"id": feedbackParent, "source": "vscode"}})
	}
	args := map[string]any{"root": root, "run": 1}
	return func(turn string, show bool) string {
		t.Helper()
		id := "drive-" + turn
		event := func(kind string, item map[string]any) {
			appendRow(map[string]any{"type": "event_msg", "payload": map[string]any{"type": kind, "turn_id": turn, "thread_id": feedbackParent, "item": item}})
		}
		providerData := func(message string) map[string]any {
			return map[string]any{"conversationRequestId": turn, "messageId": message}
		}
		var meta map[string]any
		if provider == host.Codex {
			event("task_started", nil)
			meta = map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": feedbackParent, "turn_id": turn}}
		} else {
			appendRow(map[string]any{"type": "message", "sessionId": feedbackParent, "providerData": providerData("user-" + turn),
				"role": "user", "content": []map[string]string{{"type": "input_text", "text": "继续"}}})
			appendRow(map[string]any{"type": "function_call", "sessionId": feedbackParent, "providerData": providerData(id),
				"name": "mcp__formal_gates__drive", "callId": "call-" + id, "arguments": string(mustJSON(t, args))})
			meta = map[string]any{"workbuddy.ai/conversationId": feedbackParent, "workbuddy.ai/requestId": turn, "workbuddy.ai/messageId": id}
		}
		mustWriteCLI(t, transcript, rows.String())
		reply := serveToolCall(t, []string{"--root", root}, "drive", args, true, respond, meta)
		text := replyText(t, reply)
		if provider == host.Codex {
			event("item_completed", map[string]any{"type": "McpToolCall", "id": id, "server": "formal-gates", "tool": "drive", "status": "completed", "result": reply, "arguments": args})
			if show {
				event("item_completed", map[string]any{"type": "AgentMessage", "id": "visible", "phase": "final_answer", "delivery": "async", "content": []map[string]any{{"type": "Text", "text": showTask(t, text).text}}})
				event("task_complete", nil)
			} else {
				event("turn_aborted", nil)
			}
		} else {
			appendRow(map[string]any{"type": "function_call_result", "sessionId": feedbackParent, "providerData": providerData(id),
				"callId": "call-" + id, "status": "completed", "output": reply["content"]})
			if show {
				appendRow(map[string]any{"type": "message", "sessionId": feedbackParent, "providerData": providerData("visible"),
					"role": "assistant", "id": "visible", "status": "completed", "content": []map[string]any{{"type": "output_text", "text": showTask(t, text).text}}})
			}
		}
		if show {
			args = map[string]any{"root": root, "reply": map[string]any{"item": showTask(t, text).item}}
		}
		return text
	}
}

func TestReopenedNativeFormRequiresItsOwnDisplay(t *testing.T) {
	root := t.TempDir()
	run := app.Run{RunID: "original"}
	directory := filepath.Join(root, app.EngineNamespace, run.RunID)
	const first, second = "从哪个码头出发？", "在哪个码头下船？"
	pending := []map[string]any{workBuddyFormRequest("original-session", first), workBuddyFormRequest("child-session", second)}
	writeLiveNativePendingCLI(t, host.WorkBuddy, filepath.Join(directory, "jobs", "forms", "interaction-pending.json"), string(mustJSON(t, pending)))
	var closed []string
	dismiss := func(value any) error {
		form := value.(*harness.Form)
		closed = append(closed, form.Message)
		form.Action = "cancel"
		return nil
	}
	if changed, err := harness.RelayNativeInteractions(directory, "original-host", nil, dismiss, nil); changed ||
		!errors.Is(err, harness.ErrNativeFormDismissed) || !slices.Equal(closed, []string{first, second}) {
		t.Fatal("did not dismiss both original forms", closed, err)
	}
	parent := intakeFixtureCaller(t)
	reopen := func(position int) {
		t.Helper()
		material, err := harness.NativeRequestPayloadDirectory(directory, position)
		if err != nil {
			t.Fatal(err)
		}
		if err := harness.ReopenNativeForm(material, *parent); err != nil {
			t.Fatal(err)
		}
	}
	relay := func(streams IO) error {
		_, err := relayWorkflowNativeInteractions(streams, root, run)
		return err
	}
	reopen(1)
	streams := IO{nativeCall: parent, nativeForm: dismiss}
	body := publishFixtureConfirmation(t, &streams, run, "drive", relay)
	reopen(2)
	reconnected := IO{nativeCall: parent, nativeForm: dismiss}
	var feedback *workflowControlFeedbackRequired
	if err := relay(reconnected); !errors.As(err, &feedback) || !strings.Contains(feedback.feedback, second) ||
		!slices.Equal(closed, []string{first, second, workerInputFormMessage}) {
		t.Fatal("reopening the other form invalidated the original display on reconnect", closed, err)
	}
	reopen(1)
	if err := relay(reconnected); !errors.As(err, &feedback) || feedback.feedback != body || len(closed) != 3 {
		t.Fatal("the reopened form reused its previous display", closed, err)
	}
}

func TestNativeQuestionNamesParallelTasksOfTheSameStep(t *testing.T) {
	root := t.TempDir()
	run := app.Run{RunID: "original", Attempts: map[workflow.TaskKey]workflow.Attempt{}, DutyNames: map[workflow.TaskKey]string{}}
	question := func(scope, duty string) (workflow.TaskKey, *harness.Form) {
		t.Helper()
		task := workflow.TaskKey{Node: "validation", Step: "qa.design", Scope: scope}
		material := workflow.WorkerMaterial{Path: filepath.Join(root, "materials", "input.json"), ActionID: "act:" + task.String()}
		directory := app.ExecutionDirectory(material, workflow.ExecutionRef{ExecutionID: "execution:" + task.String()})
		run.Attempts[task] = workflow.Attempt{Executions: []workflow.Execution{{Directory: directory}}}
		run.DutyNames[task] = duty
		request, err := proofcodec.NativeInputPayloadDirectory(directory, map[string]any{"connection": 1, "request_id": "original"})
		if err != nil {
			t.Fatal(err)
		}
		return task, &harness.Form{RequestMaterial: request, Message: "选哪个码头？", RequestedSchema: map[string]any{
			"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}},
		}}
	}
	blackbox, first := question("1:blackbox:1:", "黑盒用例设计")
	_, second := question("1:whitebox:1:", "白盒用例设计")
	a, b := workflowNativeQuestion(run, first), workflowNativeQuestion(run, second)
	if !strings.Contains(a.problem, "提问来源：「黑盒用例设计」") || !strings.Contains(b.problem, "提问来源：「白盒用例设计」") {
		t.Fatal("parallel questions must identify the issuing task", a.problem, b.problem)
	}
	delete(run.Attempts, blackbox)
	if after := workflowNativeQuestion(run, second); after.problem != b.problem || !maps.Equal(after.source, b.source) {
		t.Fatal("another task ending changed the remaining question", after)
	}
}

func TestNativeFormDisplayIncludesSchemaDescription(t *testing.T) {
	const condition = "北码头周末关闭。\n周末请从南码头出发。"
	form := &harness.Form{
		RequestMaterial: "original", Message: "从哪个码头出发？",
		RequestedSchema: map[string]any{
			"type": "object", "title": "出发地", "description": condition,
			"properties": map[string]any{"dock": map[string]any{"type": "string", "title": "码头名称"}},
		},
	}
	display := workflowNativeQuestion(app.Run{RunID: "run"}, form)
	for _, part := range []string{"出发地", "从哪个码头出发？", condition, "码头名称"} {
		if strings.Count(display.problem, part) != 1 {
			t.Errorf("expected %q once in %q", part, display.problem)
		}
	}
}

func TestNativeFormDisplayBindsOptionValues(t *testing.T) {
	option := map[string]any{"title": "东岸", "const": "pier-1"}
	form := &harness.Form{
		RequestMaterial: "original", Message: "从哪个码头出发？",
		RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"choice": map[string]any{"type": "string", "oneOf": []any{option}},
		}},
	}
	run := app.Run{RunID: "run"}
	first := workflowNativeQuestion(run, form)
	option["const"] = "pier-2"
	second := workflowNativeQuestion(run, form)
	if first.problem != second.problem || first.source["formDigest"] == second.source["formDigest"] {
		t.Fatal("a changed option value must require its own display even when the label stays the same")
	}
}

func TestConfirmationRequiresOriginalVisibleBodyInCurrentChat(t *testing.T) {
	root, _, run, _, candidate := workflowRecoveryDecisionFixture(t)
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	home, err := harness.NativeConfigRoot(host.Codex, workflowConfirmationValues(run))
	if err != nil {
		t.Fatal(err)
	}
	const session = "8cc8e49f-9f4a-4e5c-983e-32388971a931"
	const connection = "43f63dbc-f597-4cb6-9584-5aea05ec0657"
	const turn = "current-turn"
	directory := filepath.Join(home, "sessions", "2026", "11", "27")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(directory, "rollout-2026-11-27T10-00-00-"+session+"_"+connection+".jsonl")
	line := func(event string, payload map[string]any) string {
		return string(mustJSON(t, map[string]any{"type": event, "payload": payload})) + "\n"
	}
	prefix := line("session_meta", map[string]any{"id": session, "source": "vscode"}) + line("event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	row := func(thread, rowTurn string, item map[string]any) string {
		return line("event_msg", map[string]any{"type": "item_completed", "thread_id": thread, "turn_id": rowTurn, "item": item})
	}
	message := func(thread, rowTurn, body string) string {
		return row(thread, rowTurn, map[string]any{"type": "AgentMessage", "id": "visible", "phase": "final_answer", "delivery": "async", "content": []map[string]any{{"type": "Text", "text": body}}})
	}
	mustWriteCLI(t, transcript, prefix)
	meta := map[string]any{"x-codex-turn-metadata": map[string]any{"thread_id": session, "turn_id": turn}}
	arguments := map[string]any{"root": root, "candidate": position}
	forms := 0
	connect := func() (func(string, any, ...any) map[string]any, func()) {
		return serveToolConnection(t, []string{"--root", root}, true, func(id any, params map[string]any) (any, map[string]any) {
			forms++
			title, summary, ok := strings.Cut(params["message"].(string), "\n\n")
			if !ok || utf8.RuneCountInString(title) > 12 || utf8.RuneCountInString(summary) > 48 {
				t.Fatal("form exceeded its title or summary allowance", params)
			}
			assertStandardConfirmationSchema(t, params["requestedSchema"].(map[string]any))
			return id, map[string]any{"action": "cancel"}
		})
	}
	call, close := connect()
	prepared := call("confirm_control", arguments, meta)
	reply := replyText(t, prepared)
	body := quotedText(reply)
	marker, _, _ := strings.Cut(reply, "\n")
	if forms != 0 || !strings.HasPrefix(marker, "confirmation:") || reply != marker+"\n当前 Codex 连接未取得本次正文的原生显示回执，原决定仍待处理。请将下面的正文单独原样发给用户（使用 send_message_to_user_async），再用原参数重试同一调用。\n\n"+workflowQuotedText(body) {
		t.Fatalf("unavailable display channel did not leave the original decision pending: %d %q", forms, reply)
	}
	label := workflowChosenOption(candidate, workflowCandidateAsk(candidate)).Label
	if text := "本次操作：" + label; !strings.Contains(body, text) {
		t.Fatalf("prepared body omitted %q: %s", text, body)
	}
	arguments["presentation"] = workflowPresentation{Shown: marker}
	publication := row(session, turn, map[string]any{"type": "McpToolCall", "id": "native-preparation", "server": "formal-gates", "tool": "confirm_control", "status": "completed", "result": prepared})
	before := snapshotEngineRunTree(t, root, run.RunID)
	for _, candidateLog := range []string{
		"",
		publication,
		message(session, turn, body) + publication,
		publication + message(connection, turn, body),
		publication + message(session, "other-turn", body),
		publication + message(session, turn, strings.Replace(body, label, "另选操作", 1)),
	} {
		mustWriteCLI(t, transcript, prefix+candidateLog)
		stillPending := replyText(t, call("confirm_control", arguments, meta))
		if forms != 0 || stillPending != reply {
			t.Fatal("invalid presentation was accepted or preparation changed on retry", stillPending, forms)
		}
	}
	formatted := strings.ReplaceAll(body, "。\n", "！\n")
	if formatted == body {
		t.Fatal("fixture did not change the line endings", body)
	}
	mustWriteCLI(t, transcript, prefix+publication+message(session, turn, formatted))
	close()
	call, close = connect()
	defer close()
	delete(arguments, "presentation")
	result := call("confirm_control", arguments, meta)
	if forms != 1 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("reconnection did not use the original visible body or cancellation changed the Ask", forms, result)
	}
}

func TestClaudeConfirmationUsesOriginalNativeCallAndForm(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	claudeHome := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("The current user selects this intake route."))
	intake, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.IdentifyIntake(&intake.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	_, position, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, intake.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	const session = "parent-claude-session"
	const toolUseID = "toolu_initial"
	recordClaudeSession(t, claudeHome, root, session)
	forms := 0
	call, close := serveToolConnection(t, []string{"--root", root}, true, func(id any, params map[string]any) (any, map[string]any) {
		forms++
		title, summary, ok := strings.Cut(params["message"].(string), "\n\n")
		if !ok || utf8.RuneCountInString(title) > 12 || utf8.RuneCountInString(summary) > 48 {
			t.Fatal("form extended past the original short summary", params)
		}
		assertStandardConfirmationSchema(t, params["requestedSchema"].(map[string]any))
		return id, map[string]any{"action": "cancel"}
	})
	defer close()
	arguments := map[string]any{"root": root, "intake": position, "configuration": settings.DefaultConfigurationName, "source": map[string]string{"session": session}}
	metadata := map[string]string{"claudecode/toolUseId": toolUseID}
	submit := func() claudeReply {
		t.Helper()
		return claudeAnswer(t, call, "select_intake", arguments, toolUseID)
	}
	prepared := submit()
	if len(prepared.facts.FeedbackDeliveries) != 1 || prepared.facts.FeedbackDeliveries[0].ConfirmationMarker == "" {
		t.Fatal("native preparation lost its candidate identity", prepared.facts)
	}
	body := prepared.facts.FeedbackDeliveries[0].Feedback
	expected := "请选择本次要走的路线和配置。\n本次操作：确认后按配置「" + settings.DefaultConfigurationName + "」直接启动。\n影响：需求与方案：requirements.md"
	if prepared.failed || !strings.HasPrefix(body, expected) || forms != 0 ||
		prepared.text != "有决定等用户处理。用原参数再次调用本工具，程序会显示正文并打开表单。" {
		t.Fatal("unexpected preparation or an early form", prepared, forms)
	}
	marker := prepared.facts.FeedbackDeliveries[0].ConfirmationMarker
	recordClaudeDisplay(t, session, toolUseID, marker)
	arguments["source"] = map[string]string{"session": session, "agent": "child"}
	if child := call("select_intake", arguments, metadata); child["isError"] != true || forms != 0 || !strings.Contains(string(mustJSON(t, child["content"])), "native child requires its original worker tool") {
		t.Fatal("a child call used the main conversation's display receipt", child, forms)
	}
	arguments["source"] = map[string]string{"session": session}
	if canceled := submit(); forms != 1 || !canceled.failed || !strings.Contains(canceled.text, errUserControlCancelled.Error()) {
		t.Fatal("the original receipt did not open one short form or preserve its cancellation", canceled, forms)
	}
	if _, err := os.Stat(filepath.Join(root, ".gates", "tmp", "intake-selection", intake.IntakeCandidate.IntakeID)); !os.IsNotExist(err) {
		t.Fatal("a canceled form recorded an intake choice", err)
	}
	if pending := submit(); pending.failed || pending.text != prepared.text || forms != 1 {
		t.Fatal("the consumed display receipt reopened the original form", pending, forms)
	}
}

// claudeReply is one answered call of the Claude conversation: the text its
// model reads and the facts its plugin then asks for.
type claudeReply struct {
	text   string
	facts  workflowHostFacts
	failed bool
}

// claudeAnswer makes one call as the Claude conversation does. Its plugin asks
// for the facts of each answered call by the call's use ID.
func claudeAnswer(t *testing.T, call func(string, any, ...any) map[string]any, tool string, arguments map[string]any, useID string) claudeReply {
	t.Helper()
	metadata := map[string]string{"claudecode/toolUseId": useID}
	result := call(tool, arguments, metadata)
	reply := claudeReply{text: replyText(t, result), failed: result["isError"] == true}
	if reply.failed {
		return reply
	}
	facts := claudePayload(t, call("worker", map[string]any{"root": arguments["root"], "operation": "operations", "arguments": map[string]string{"call": useID}, "source": arguments["source"]}, metadata))
	if err := json.Unmarshal(facts.Result, &reply.facts); err != nil {
		t.Fatal(err)
	}
	return reply
}

// claudeDisplayCalls sends tool calls as the Claude plugin does: a repeated
// call reuses its original arguments and use ID after the display is recorded.
func claudeDisplayCalls(t *testing.T, root string, run app.Run, respond func(id any, params map[string]any) (any, map[string]any)) func(tool, useID string, arguments map[string]any) (first, repeated claudeReply) {
	t.Helper()
	home, err := harness.NativeConfigRoot(host.Claude, workflowConfirmationValues(run))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	const session = "displaying-parent"
	recordClaudeSession(t, home, root, session)
	call, close := serveToolConnection(t, []string{"--root", root}, true, respond)
	t.Cleanup(close)
	return func(tool, useID string, arguments map[string]any) (first, repeated claudeReply) {
		t.Helper()
		submit := func(resumes string) claudeReply {
			t.Helper()
			arguments["root"], arguments["source"] = root, host.CallSource{Session: session, Resumes: resumes}
			return claudeAnswer(t, call, tool, arguments, useID)
		}
		first = submit("")
		if len(first.facts.FeedbackDeliveries) != 1 {
			t.Fatal("the call did not return one body to display", first)
		}
		recordClaudeDisplay(t, session, useID, first.facts.FeedbackDeliveries[0].ConfirmationMarker)
		return first, submit(first.facts.FeedbackDeliveries[0].ResumeRunID)
	}
}

// claudePayload reads the files that carry a reply to the Claude plugin.
func claudePayload(t *testing.T, reply map[string]any) (payload workflowNativePayload) {
	t.Helper()
	var reference workflowNativeResult
	if err := json.Unmarshal([]byte(replyText(t, reply)), &reference); err != nil {
		t.Fatal(err, reply)
	}
	var body bytes.Buffer
	for _, path := range reference.Payloads {
		part, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		body.Write(part)
	}
	if err := json.Unmarshal(body.Bytes(), &payload); err != nil {
		t.Fatal(err, reply)
	}
	return payload
}

func TestClaudeRepeatedCallResumesAcceptedReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, run, verification := terminalReviewSource(t, false, true, func(t *testing.T, root string) *app.Application {
		return startAdmittedEngineRunForHost(t, root, host.Claude, []string{host.Claude})
	}, []review.Finding{{Severity: "P2", Title: "补充命令示例", Message: "missing command example", NormalPath: "documented command invocation",
		ActualError: "missing documentation detail", DeferralImpact: "readers cannot run the command", SuggestedChange: "add the example", Locations: []string{"requirements.md"}}})
	forms := 0
	drive := claudeDisplayCalls(t, root, run, func(id any, _ map[string]any) (any, map[string]any) {
		forms++
		return id, map[string]any{"action": "cancel"}
	})
	items := run.WorkItems()
	if len(items) != 1 || items[0].Kind != app.WorkVerify {
		t.Fatal("missing the original verification", items)
	}
	input := verification.Input.ReviewVerification
	first, repeated := drive("drive", "toolu_verify", map[string]any{"reply": map[string]any{
		"item": items[0].Item, "verification": input.Verification, "findings": input.Findings}})
	if first.facts.FeedbackDeliveries[0].ResumeRunID != run.RunID {
		t.Fatal("the displayed body does not name its run", first.facts)
	}
	if forms != 1 || strings.Contains(repeated.text, "答复未提交") {
		t.Fatal("the accepted reply was handled again instead of opening its form", forms, repeated.text)
	}
	current, err := f.Show()
	if err != nil || len(current.ReviewVerifications) != 0 || len(current.PendingAsks) != 1 {
		t.Fatal("the run lost its accepted verification", current.PendingAsks, err)
	}
	for _, useID := range []string{"toolu_reopen", "toolu_reopen_again"} {
		before := forms
		_, repeated = drive("drive", useID, map[string]any{"reply": reopenDecisionReply(t, repeated.text, run.RunID)})
		if forms != before+1 {
			t.Fatal("the reopened form did not open once after its display", forms, repeated.text)
		}
	}
}

func TestClaudeRepeatedCallReopensAChildQuestion(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := testkit.ShortRoot(t)
	writeWriterRequirement(t, root)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "independent command components\n")
	commitWorkflowInputs(t, root)
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	parent := startAdmittedEngineRunForHost(t, root, host.Claude, []string{host.Claude}, base)
	workflowSplitFixture(t, parent, root)
	run, err := parent.Show()
	if err != nil {
		t.Fatal(err)
	}
	open := func(slice string) *app.Application {
		child, err := testDependencies().Open(root, run.SliceChildren[slice])
		if err != nil {
			t.Fatal(err)
		}
		return child
	}
	child, sibling := open("core"), open("tooling")
	workflowRecoveryChoices(t, child)
	issued, err := sibling.Drive()
	if err != nil || len(issued.WorkerMaterials) != 1 {
		t.Fatal("missing the sibling's duty", err)
	}
	operation := workflowExecutionFixture(t, sibling, slices.Collect(maps.Keys(issued.WorkerMaterials))[0])
	if _, _, err := sibling.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	forms := 0
	drive := claudeDisplayCalls(t, root, run, func(id any, _ map[string]any) (any, map[string]any) {
		forms++
		return id, map[string]any{"action": "cancel"}
	})
	first, repeated := drive("drive", "toolu_drive", map[string]any{"run": 1})
	if first.facts.FeedbackDeliveries[0].ResumeRunID != run.RunID || forms != 1 {
		t.Fatal("the parent did not show and open its child's question", first.facts, forms)
	}
	reopen := reopenDecisionReply(t, repeated.text, child.RunID())
	first, repeated = drive("drive", "toolu_reopen", map[string]any{"reply": reopen})
	if first.facts.FeedbackDeliveries[0].ResumeRunID != run.RunID || forms != 2 {
		t.Fatal("the parent did not reopen its child's question", first.facts, forms, repeated.text)
	}
}

func TestClaudeDriveShowsAndOpensAQuestionBesideItsObservedWorker(t *testing.T) {
	f, root, streams := nativeConsumer(t, host.Claude, "", "")
	started, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	start := originalOperation(t, started.Operations, workflow.ExecutionStart)
	reference, _ := json.Marshal(host.Invocation{Provider: host.Claude, Parent: start.Parent, Session: "original-child"})
	submitOperationFact(t, f, workflow.ExecutionObservation{Ref: start.Ref, RequestDigest: start.RequestDigest, EventID: "original-start",
		Source: filepath.Join(start.Directory, "original-start.json"), Kind: workflow.ExecutionStarted,
		Reference: workflow.NativeHandle{Provider: host.Claude, Payload: reference}})
	pending := startWorkerQuestionJob(t, root, "native-consumer", true)

	forms := 0
	connection, cancel := context.WithCancel(t.Context())
	waits := new(sync.WaitGroup)
	t.Cleanup(func() { cancel(); waits.Wait() })
	streams.Context, streams.consumerContext, streams.consumerRuns, streams.consumerWaits = connection, connection, &sync.Map{}, waits
	streams.nativeTool = "drive"
	streams.nativeConfirmation = func(_ context.Context, _ string, value any) error {
		forms++
		value.(*harness.Form).Action = "cancel"
		return nil
	}
	hook := streams
	hook.nativeTool = "worker"
	drive := func(call IO, late bool) workflowConsumption {
		t.Helper()
		done := make(chan workflowOutcome, 1)
		go func() {
			view, err := consumeWorkflow(call, f, root, "native-consumer")
			done <- workflowOutcome{view, err}
		}()
		if late {
			publishLateWorkerQuestion(t, f, pending)
		}
		reply := <-done
		if reply.err != nil {
			t.Fatal(reply.err)
		}
		if len(reply.result.Operations) != 0 {
			t.Fatal("drive claimed the hook's observation", reply.result.Boundary)
		}
		operations := receiveOriginalOperations(t, hook, root, start.Parent)
		if len(operations) != 1 || operations[0].Kind != workflow.ExecutionObserve || operations[0].Ref != start.Ref || operations[0].RequestDigest != start.RequestDigest {
			t.Fatal("the parent hook lost the original observation", len(operations))
		}
		return reply.result
	}
	shown := drive(streams, true)
	if shown.Boundary != workflowHostFeedback || forms != 0 || !strings.Contains(shown.Feedback, "Choose actual content") || len(shown.FeedbackSources) != 1 {
		t.Fatal("the first reply did not ask for the question's body", shown.Boundary, forms, shown.Feedback)
	}
	recordClaudeDisplay(t, streams.nativeCall.Session, streams.nativeCall.CallID, shown.FeedbackSources[0][workflowPreparedConfirmation])
	material := shown.FeedbackSources[0]["material"]
	var item string
	for _, call := range []string{"closing", "repeated"} {
		retried := drive(streams, false)
		if forms != 1 || retried.Boundary == workflowHostFeedback {
			t.Fatal("the same call did not open the displayed question once", call, forms, retried.Boundary)
		}
		if len(retried.Work) != 1 || material == "" || strings.Contains(string(mustJSON(t, retried.Work)), material) {
			t.Fatal("expected one closed question without the private material", call, retried.Work)
		}
		reply := reopenDecisionReply(t, retried.Work[0].text(), start.Ref.RunID)
		if owner, kind, err := app.WorkIdentity(reply["item"]); err != nil || owner != start.Ref.RunID || kind != "DECISION" || item != "" && item != reply["item"] {
			t.Fatal("the closed question changed identity", call, item, reply, err)
		}
		item = reply["item"]
		for _, text := range []string{"用户已关闭提问表单", "Choose actual content", "再次调用 drive 不会重新打开", "reply.item", "reply.choice", "reopen"} {
			if !strings.Contains(retried.Work[0].Message, text) {
				t.Fatal("the waiting reply does not explain the closed question", call, text, retried.Work)
			}
		}
	}
	checkNativeFormDismissal(t, filepath.Dir(pending), "original-question", start.Directory)
	reopen := streams
	if _, err := replyWorkflowDecision(&reopen, f, workflowReplyInput{Item: item, Choice: "reopen"}); err != nil {
		t.Fatal(err)
	}
	if reopened := drive(reopen, false); forms != 1 || reopened.Boundary != workflowHostFeedback || strings.Contains(reopened.Feedback+reopened.FeedbackProblem, "已关闭") {
		t.Fatal("the reopened question was still reported as closed or skipped its body", forms, reopened.Boundary, reopened.Feedback)
	}
}

// recordClaudeSession writes the conversation as it stands while a tool call
// runs: the host appends that call's tool_use row afterwards.
func recordClaudeSession(t *testing.T, claudeHome, root, session string) {
	t.Helper()
	row := map[string]any{"type": "user", "sessionId": session, "cwd": root, "message": map[string]any{"content": "original request"}}
	mustWriteCLI(t, filepath.Join(claudeHome, "projects", "project", session+".jsonl"), string(mustJSON(t, row))+"\n")
}

func recordClaudeDisplay(t *testing.T, session, toolUseID, marker string) {
	t.Helper()
	root, err := host.NativeResponseRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	directory, err := os.MkdirTemp(root, host.NativeResponseConnection)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	receipt := filepath.Join(directory, toolUseID+"."+strings.Replace(marker, ":", "-", 1)+".json")
	mustWriteCLI(t, receipt, string(mustJSON(t, map[string]string{"session": session, "marker": marker, "requestId": "original-placement"})))
}

func workflowControlFeedbackText(candidate app.ControlCandidate, recovery bool) string {
	item := workflowControlPresentation(candidate, recovery)
	return item.text()
}

// recordConfirmationProof writes what Codex keeps when the conversation reads a
// reply that asks for a display and then sends the user its body.
func recordConfirmationProof(t *testing.T, run app.Run, caller host.Call, tool, reply string) {
	t.Helper()
	result := map[string]any{"content": []map[string]string{{"type": "text", "text": reply}}}
	recordCodexDisplay(t, run, caller, tool, nil, result, quotedText(reply))
}

// preparedReply is the reply that carries a prepared confirmation.
func preparedReply(feedback *workflowControlFeedbackRequired) string {
	return workflowConsumptionText(workflowConsumption{Boundary: workflowHostFeedback, Feedback: feedback.feedback, FeedbackProblem: feedback.problem, FeedbackSources: feedback.sources})
}

func recordCodexDisplay(t *testing.T, run app.Run, caller host.Call, tool string, args, result map[string]any, visible any) {
	t.Helper()
	home, err := harness.NativeConfigRoot(caller.Provider, workflowConfirmationValues(run))
	if err != nil {
		t.Fatal(err)
	}
	thread, err := host.FindCodexThread(home, caller.Session)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []map[string]any{
		{"type": "McpToolCall", "id": "original-formal-gates-prepare", "server": "formal-gates", "tool": tool, "status": "completed", "arguments": args, "result": result},
		{"type": "AgentMessage", "id": "original-visible-message", "phase": "final_answer", "delivery": "async", "content": []map[string]any{{"type": "Text", "text": visible}}},
	} {
		nativeConsumerRecord(t, thread.Path, map[string]any{"type": "event_msg", "payload": map[string]any{
			"type": "item_completed", "thread_id": caller.Session, "turn_id": caller.Turn, "item": item,
		}})
	}
}

func publishFixtureConfirmation(t *testing.T, streams *IO, run app.Run, tool string, trigger func(IO) error) string {
	t.Helper()
	forms := streams.nativeForm
	if streams.nativeCall == nil {
		if run.Settings == nil || run.Settings.Values.Native["codexConfigRoot"] == "" {
			streams.nativeCall = intakeFixtureCaller(t)
		} else {
			caller := reviewCodeModeCaller(t, run)
			streams.nativeCall, streams.nativeMetadata = caller.nativeCall, caller.nativeMetadata
		}
	}
	preview := *streams
	preview.nativeForm = func(any) error {
		t.Fatal("fixture reached a form before documenting the current candidate")
		return nil
	}
	var prepared *workflowControlFeedbackRequired
	if err := trigger(preview); !errors.As(err, &prepared) {
		t.Fatal("the fixture could not prepare its original confirmation", err)
	}
	if prepared.sources[0][workflowPreparedConfirmation] == "" && strings.Contains(prepared.problem, "补齐") {
		for range prepared.sources {
			preview.presentation.Fixes = append(preview.presentation.Fixes, "修订原意见所列的操作步骤，补充缺少的说明与示例。")
		}
		if err := trigger(preview); !errors.As(err, &prepared) || prepared.sources[0][workflowPreparedConfirmation] == "" {
			t.Fatal("the fixture did not supply its concrete remedy", err)
		}
	}
	streams.presentation = workflowPresentation{Shown: prepared.sources[0][workflowPreparedConfirmation], Fixes: preview.presentation.Fixes}
	recordConfirmationProof(t, run, *streams.nativeCall, tool, preparedReply(prepared))
	streams.nativeForm = forms
	return prepared.feedback
}

func displayReviewFixture(t *testing.T, streams *IO, f *app.Application, run app.Run) string {
	t.Helper()
	return publishFixtureConfirmation(t, streams, run, "drive", func(preview IO) error {
		_, err := confirmPendingWorkflowDecisions(preview, f, run)
		return err
	})
}

func displaySavedGroupFixture(t *testing.T, streams *IO, f *app.Application, candidate app.ControlCandidate) string {
	t.Helper()
	return publishFixtureConfirmation(t, streams, candidate.Run, "confirm_control", func(preview IO) error {
		_, _, _, err := confirmWorkflowDecisions(preview, f, candidate.Root, candidate.Run, &candidate)
		return err
	})
}

func TestConfirmationPreparationUsesOriginalProblemAndRejectsChangedFix(t *testing.T) {
	item := workflowConfirmationItem{source: map[string]string{"request": "original"}, problem: "准备程序找不到 output/proof.json。", needsFix: true, effects: "复验 4 条用例。"}
	call := host.Call{Provider: host.Codex, Session: "original"}
	streams := IO{nativeCall: &call, nativeForm: func(any) error { return nil }}
	var feedback *workflowControlFeedbackRequired
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, settings.Values{}, []workflowConfirmationItem{item}); !errors.As(err, &feedback) || feedback.sources[0][workflowPreparedConfirmation] != "" {
		t.Fatal("missing concrete remedy was prepared", err)
	}
	streams.presentation.Fixes = []string{"把产物地址改成 checks/proof.json。"}
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, settings.Values{}, []workflowConfirmationItem{item}); !errors.As(err, &feedback) || !strings.Contains(feedback.feedback, streams.presentation.Fixes[0]) || !strings.Contains(feedback.feedback, item.problem) || !strings.Contains(feedback.feedback, item.effects) {
		t.Fatal("prepared body did not preserve the original issue and effects", err)
	}
	marker := feedback.sources[0][workflowPreparedConfirmation]
	visible := workflowConfirmationDisplayText(feedback.feedback)
	for _, changed := range []string{
		strings.Replace(feedback.feedback, "checks/proof.json", "checks/proof-json", 1),
		strings.Replace(feedback.feedback, "4 条", "3 条", 1),
	} {
		if workflowConfirmationDisplayText(changed) == visible {
			t.Fatal("changed file path or case count matched the prepared body", changed)
		}
	}
	streams.presentation.Fixes = []string{"另改到 checks/other.json。"}
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, settings.Values{}, []workflowConfirmationItem{item}); !errors.As(err, &feedback) || feedback.sources[0][workflowPreparedConfirmation] == marker {
		t.Fatal("a changed remedy reused the original publication", err)
	}
}

func TestConfirmationCardDoesNotCutLongTextOrTrustLogOutput(t *testing.T) {
	for _, text := range [][2]string{{strings.Repeat("题", 13), "摘要"}, {"标题", strings.Repeat("字", 49)}} {
		if message, err := workflowConfirmationCard(text[0], text[1]); err == nil || message != "" {
			t.Fatal("overlong card was truncated or emitted", message, err)
		}
	}
	item := workflowConfirmationItem{source: map[string]string{"request": "original"}, problem: "问题", fix: "改法", effects: "范围"}
	if err := requireWorkflowConfirmation(IO{Stdin: os.Stdin, Stderr: io.Discard}, workflowInlineRun{}, settings.Values{}, []workflowConfirmationItem{item}); err == nil {
		t.Fatal("redirected status was treated as visible to the user")
	}
	candidate := app.ControlCandidate{Run: app.Run{PendingAsks: []app.PendingAskFace{{
		RequestID: "repair", Control: workflow.ControlValidation, Validation: &workflow.ValidationRequest{Kind: "QA_ARTIFACT_REPAIR", Mode: qa.ReviewBlackbox, AffectedCases: []string{"a", "b", "c", "d"}},
		Options: []workflow.AskOption{{ID: "approve", Label: "修订测试材料"}},
	}}}, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "repair", Choice: "approve"}}}
	form, err := workflowControlForm(candidate)
	if err != nil || !strings.HasPrefix(form.Message, "修订测试材料\n") || !strings.Contains(form.Message, "受影响的 4 条用例") || len(form.RequestedSchema["properties"].(map[string]any)) != 1 {
		t.Fatal("short repair card lost its action, scope or one note", form, err)
	}
}

func TestQAMaterialRepairShowsItsFixAndBindsTheOneNativeAnswer(t *testing.T) {
	root := t.TempDir()
	const fix = "登记准备脚本实际写出的 reports/expected.json。"
	candidate := app.ControlCandidate{
		Root: root, Run: app.Run{RunID: "validation", Revision: 7},
		Input: app.ControlInput{Reason: fix},
		Event: workflow.Event{ID: "repair", Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{
			Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "修订测试材料"}}, Adoption: &workflow.ControlAdoption{}, Validation: &workflow.ValidationRequest{
				Kind: "QA_ARTIFACT_REPAIR", Mode: qa.ReviewBlackbox, AffectedCases: []string{"a", "b", "c", "d"}, Digest: "bound-validation", StateRevision: 7,
			},
		}},
	}
	forms := 0
	streams := IO{userReply: &workflowUserReply{}, nativeForm: func(value any) error {
		forms++
		form := value.(*harness.Form)
		title, summary, ok := strings.Cut(form.Message, "\n\n")
		if !ok || title != "修订测试材料" || utf8.RuneCountInString(summary) > 48 || !strings.Contains(summary, "受影响的 4 条用例") || strings.Contains(form.Message, fix) {
			t.Fatal("short card lost the decision, problem or actual scope", form.Message)
		}
		form.HostAction, form.Action, form.Content = "accept", "accept", []byte(`{}`)
		return nil
	}}
	shown := publishFixtureConfirmation(t, &streams, candidate.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, candidate, false)
	})
	if !strings.Contains(shown, fix) {
		t.Fatal("conversation lost the proposed fix", shown)
	}
	confirm, err := workflowUserControlConfirmation(streams, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := confirm(candidate); err != nil || forms != 1 || !workflowControlNeedsInput(candidate, false) {
		t.Fatal("original native choice was not bound for consumption", forms, err)
	}
	reply := streams.userReply
	digest, err := workflowControlReplyDigest(candidate)
	if err != nil || reply.Choice != "accept" || reply.Action != "accept" || reply.Content != `{}` || reply.Control == nil || reply.Control.Session != streams.nativeCall.Session || reply.Control.CandidateDigest != digest {
		t.Fatal("native reply lost its same-session and exact candidate binding", reply, err)
	}
	saved, err := reply.Control.candidateAt(root, reply.Control.CandidateIndex)
	if err != nil || saved.Event.ID != candidate.Event.ID || !saved.Event.Request.AdoptsQAArtifactRepair() {
		t.Fatal("the original captured reply could not resume its exact candidate", saved.Event, err)
	}
	if userTerminal(os.Stdin) && userTerminal(os.Stderr) {
		if err := requireWorkflowControlFeedback(IO{Stdin: os.Stdin, Stderr: os.Stderr}, candidate, false); err != nil {
			t.Fatal("the user at a direct terminal could not read the same repair proposal", err)
		}
	}
	legacy := candidate
	request := *candidate.Event.Request
	request.Adoption = nil
	legacy.Event.Request = &request
	form, err := workflowControlForm(legacy)
	if err != nil || !strings.Contains(form.Message, "本次只登记，随后由你决定是否执行") || strings.Contains(form.Message, "重新验证") {
		t.Fatal("a legacy request was presented as an immediate decision", form, err)
	}
	legacy.Run.PendingAsks = []app.PendingAskFace{{RequestID: "original-ask", Control: workflow.ControlValidation, Validation: request.Validation, Options: request.Options}}
	legacy.Event = workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: "original-ask", Choice: "approve"}}
	proposal := workflowControlPresentation(legacy, false)
	if !strings.Contains(proposal.action, "受影响的 4 条用例") || strings.Contains(proposal.action, "只登记") {
		t.Fatal("the existing Ask could not present the same specific remedy", proposal)
	}
}

func TestRequirementRevisionImpactIsLabelledOnce(t *testing.T) {
	impact := workflowRequirementImpact(app.Run{}, &workflow.RequirementDecisionPackage{
		Impact: &workflow.RequirementImpact{TransitiveImpacts: []string{"重新核对开发路线"}},
	})
	if text := (workflowConfirmationItem{problem: "改变需求", effects: impact}).text(); text != "改变需求\n影响：重新核对开发路线" {
		t.Fatalf("the revision impact must carry one label: %s", text)
	}
}
