package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func TestExternalTurnRetryReportsOriginalFailureWhileWaiting(t *testing.T) {
	task := workflow.TaskKey{Step: "review"}
	ref := workflow.ExecutionRef{RunID: "original-run", ExecutionID: "original-execution", Task: task}
	failure := workflow.ExecutionObservation{Ref: ref, Kind: workflow.ExecutionTurnFailed, FailureClass: definition.FailureTransientEngine,
		TurnID: "original-turn", EventID: "original-failure", Source: "native-events.jsonl", Reason: "original inference service unavailable"}
	execution := workflow.Execution{ID: ref.ExecutionID, Observed: &workflow.ExecutionObservation{Kind: workflow.ExecutionRunning},
		TurnRetry: &workflow.ExecutionTurnRetry{Failure: failure}}
	run := app.Run{RunID: ref.RunID, Status: "ACTIVE", Next: workflow.NextResult{Kind: workflow.KindWait},
		Attempts: map[workflow.TaskKey]workflow.Attempt{task: {Executions: []workflow.Execution{execution}}}}
	project := func() workflowConsumption {
		result := workflowConsumptionFrom(app.AdvanceResult{Run: run})
		attachWorkflowExecutionFeedback(&result)
		return result
	}
	value := project()
	source := map[string]string{"kind": "execution-observation", "runId": ref.RunID, "executionId": ref.ExecutionID, "eventId": failure.EventID, "source": failure.Source}
	if value.Boundary != "WAIT" || len(value.Blocked) != 0 || len(value.Run.PendingAsks) != 0 ||
		!strings.Contains(value.Feedback, failure.Reason) || !reflect.DeepEqual(value.FeedbackSources, []map[string]string{source}) {
		t.Fatalf("automatic retry lost its original diagnostic or changed its public boundary: %+v", value)
	}
	question := nativeQuestionFeedback(ref.RunID, "请选择港口")
	question.Run = run
	parent := workflowConsumption{Boundary: workflowHostFeedback, Children: map[string]workflowConsumption{ref.RunID: question}}
	attachWorkflowExecutionFeedback(&parent)
	child := parent.Children[ref.RunID]
	if child.Feedback != question.Feedback || child.FeedbackProblem != value.Feedback ||
		!reflect.DeepEqual(child.FeedbackSources, append(question.FeedbackSources, source)) {
		t.Fatal("the original child question and retry diagnosis must remain distinct", child.Feedback, child.FeedbackProblem, child.FeedbackSources)
	}
	execution.TurnRetry.StartedTurn = "acknowledged-original-continuation"
	if value := project(); value.Feedback != "" || len(value.FeedbackSources) != 0 {
		t.Fatal("a live acknowledged continuation repeated its previous error", value.Feedback)
	}
}

func TestNativeOutageDiagnosesOriginalExecutionAcrossReopen(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex, true)
	root, parent := f.Root(), session.Parent
	call := func(name string, fields map[string]any, caller string) hostReply {
		t.Helper()
		fields["source"] = map[string]string{"transport": "codex-code-mode"}
		metadata := map[string]any{"callId": "original-" + name, "itemId": session.Caller.ItemID,
			"x-codex-turn-metadata": map[string]string{"thread_id": caller, "turn_id": session.Caller.Turn}}
		result := serveConfirmationCall(t, []string{"--root", root}, name, fields, false, "", nil, nil, metadata)
		if result["isError"] != false {
			t.Fatal("public invocation rejected the original caller", name, result)
		}
		return hostReply{replyFacts(t, result), replyText(t, result)}
	}
	issued := originalOperation(t, call("drive", map[string]any{}, parent).issued(), workflow.ExecutionStart)
	child := nativeConsumerSource(t, issued, "88888888-8888-4888-8888-888888888888", "original-native-turn")
	observe := func(fact workflow.ExecutionObservation) hostReply {
		t.Helper()
		return call("worker", map[string]any{"operation": "observe", "execution": issued.Ref, "observation": fact}, parent)
	}
	running := nativeConsumerFact(t, issued, child, workflow.ExecutionRunning, "")
	observe(running)
	operation := issued
	operation.Kind = workflow.ExecutionObserve
	failure := func(reason string) workflow.ExecutionObservation {
		fact := harness.ExecutionOperationErrorFact(operation, errors.New(reason))
		fact.Kind = ""
		return fact
	}
	check := func(value hostReply, reason string, resultRecorded bool) app.ExecutionOutage {
		t.Helper()
		run := currentRun(t, f)
		if len(run.ExecutionOutages) != 1 || len(run.PendingAsks) != 0 || strings.Contains(value.text, "工作项 ") {
			t.Fatal("current original outage is missing or invented a user decision", value.text, run.ExecutionOutages, run.PendingAsks)
		}
		outage := run.ExecutionOutages[0]
		if outage.Execution != issued.Ref || outage.LastConfirmed != "running" || outage.DurationMillis == nil || outage.Since == nil || outage.Reason != reason || outage.Parent != parent || outage.Workspace != issued.Workspace || outage.Directory != issued.Directory || outage.ResultRecorded != resultRecorded {
			t.Fatal("current outage lost original source, directory, state, elapsed time or result status", outage)
		}
		if next := originalOperation(t, value.issued(), workflow.ExecutionObserve); next.Ref != issued.Ref || next.Parent != parent || next.Workspace != issued.Workspace {
			t.Fatal("recovery did not retain the available original observation", next.Ref, next.Parent)
		}
		wantSource := map[string]string{"kind": "execution-observation", "runId": issued.Ref.RunID, "executionId": issued.Ref.ExecutionID,
			"source": outage.Source, "eventId": outage.EventID, "since": outage.Since.Format(time.RFC3339Nano)}
		if len(value.FeedbackDeliveries) != 1 || !reflect.DeepEqual(value.FeedbackDeliveries[0].FeedbackSources, []map[string]string{wantSource}) {
			t.Fatal("the outage was not reported exactly once", value.FeedbackDeliveries)
		}
		for _, told := range []string{value.text, value.FeedbackDeliveries[0].Feedback} {
			if !strings.Contains(told, "「产品审」的执行失去联系，") || !strings.Contains(told, "\n宿主原文："+reason) || !strings.Contains(told, "worker 的 operations") {
				t.Fatal("the original parent was not told what to do about the outage", told)
			}
		}
		return outage
	}
	const firstReason = "original observation channel disconnected"
	firstFact := failure(firstReason)
	firstView := observe(firstFact)
	first := check(firstView, firstReason, false)
	originalSource := readNativeConsumerFile(t, first.Source)
	originalRequest := readNativeConsumerFile(t, filepath.Join(issued.Directory, "native-request.json"))
	before := nativeConsumerState(t, f)
	if string(originalSource) != firstFact.Source || firstView.Acceptance == "" {
		t.Fatal("outage projection replaced original event evidence", firstView.Acceptance, string(originalSource))
	}
	replay := check(observe(firstFact), firstReason, false)
	opened, err := f.Dependencies().Open(root, issued.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	read := check(call("worker", map[string]any{"operation": "operations", "parent": parent}, parent), firstReason, false)
	if !read.Since.Equal(*first.Since) || !replay.Since.Equal(*first.Since) || *read.DurationMillis <= *first.DurationMillis || read.EventID != first.EventID || read.Source != first.Source {
		t.Fatal("repeat or reopen reset the start, source, or duration", first, replay, read)
	}
	t.Logf("original outage state=%s elapsed %dms → %dms after reopening, source=%s", read.LastConfirmed, *first.DurationMillis, *read.DurationMillis, read.Source)
	if current := nativeConsumerState(t, opened); !reflect.DeepEqual(current.Events[firstView.Acceptance], before.Events[firstView.Acceptance]) || !reflect.DeepEqual(current.RecoveryRecords, before.RecoveryRecords) {
		t.Fatal("repeated fault observation rewrote the original receipts")
	}
	if result := observe(running); len(currentRun(t, f).ExecutionOutages) != 0 || strings.Contains(result.text, firstReason) || len(result.FeedbackDeliveries) != 0 {
		t.Fatal("same confirmed native fact did not restore the original observation", result.text)
	}
	if result := observe(firstFact); len(currentRun(t, f).ExecutionOutages) != 0 || strings.Contains(result.text, firstReason) || len(result.FeedbackDeliveries) != 0 ||
		result.Acceptance != firstView.Acceptance {
		t.Fatal("a historical callback replay supplied new outage feedback after recovery", result.text, result.FeedbackDeliveries, result.Acceptance)
	}
	if _, err := workertest.Tool(issued.Directory, "submit", child.Session, json.RawMessage(`{"findings":[]}`), testExecutionServices()); err != nil {
		t.Fatal("original running worker could not leave a normal result", err)
	}
	if state := nativeConsumerState(t, opened); state.StagedResults[issued.Ref.ExecutionID].Execution != issued.Ref {
		t.Fatal("the original result was not staged for the exact execution", state.StagedResults)
	}
	const secondReason = "original observation disconnected again"
	second := check(observe(failure(secondReason)), secondReason, true)
	if !second.Since.After(*first.Since) || second.EventID == first.EventID || !bytes.Equal(originalSource, readNativeConsumerFile(t, first.Source)) ||
		!bytes.Equal(originalRequest, readNativeConsumerFile(t, filepath.Join(issued.Directory, "native-request.json"))) {
		t.Fatal("later outage changed the original signed request or first source", first, second)
	}
	t.Logf("new outage has original saved result=%t and signed workspace=%s", second.ResultRecorded, second.Workspace)
}
