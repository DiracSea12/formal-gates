package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

func TestWorkflowReportsConfigurationStopDetails(t *testing.T) {
	run := app.Run{RunID: "run", Next: workflow.NextResult{Kind: workflow.KindWait, Wait: &workflow.WaitPayload{Reason: workflow.WaitConfigurationUnavailable, Detail: "bound configuration 工作 does not exist"}}}
	for name, text := range map[string]string{
		"show":  workflowStateText([]app.Run{run}),
		"drive": workflowConsumptionText(workflowConsumption{Run: run, Boundary: string(workflow.KindWait)}),
	} {
		if strings.Count(text, "程序检查原文：bound configuration 工作 does not exist") != 1 {
			t.Error("the configuration failure was hidden or repeated", name, text)
		}
	}
}

func TestWorkflowStateListsSelectableNodesAtTheirPositions(t *testing.T) {
	t.Parallel()
	text := workflowStateText([]app.Run{
		{RunID: "main", BusinessNodes: []workflow.BusinessNode{
			{Label: "需求受理"},
			{Label: "路线", Missing: []string{"先通过原流程取得该职责的确认输入或完成依赖"}},
			{Label: "产品审", Missing: []string{"该职责已由用户关闭"}, Unavailable: "该职责已由用户关闭"},
			{Label: "质量门", Missing: []string{"先冻结最终验证候选"}},
			{Label: "清理"},
		}},
		{RunID: "slice", BusinessNodes: []workflow.BusinessNode{
			{Label: "开发", Missing: []string{"分片已并入主线"}, Unavailable: "分片已并入主线"},
			{Label: "终止"},
			{Label: "分片交付", Missing: []string{"先通过原流程取得该职责的确认输入或完成依赖"}},
		}},
	})
	for _, listed := range []string{
		"可以回到或跳到的节点（node）：\n1. 需求受理\n5. 清理\n前置完成后才进入：2. 路线、4. 质量门\n",
		"可以回到或跳到的节点（node）：\n7. 终止\n前置完成后才进入：8. 分片交付",
	} {
		if !strings.Contains(text, listed) {
			t.Errorf("selectable nodes are not listed at their positions: missing %q in\n%s", listed, text)
		}
	}
	for _, unavailable := range []string{"产品审", "开发"} {
		if strings.Contains(text, ". "+unavailable) {
			t.Errorf("a node that cannot be selected is offered: %s", unavailable)
		}
	}
}

func TestWorkflowViewShowsCurrentSemanticEvidenceAndChoices(t *testing.T) {
	t.Parallel()
	run := app.Run{RunID: "run", Status: "ACTIVE", Next: workflow.NextResult{Kind: workflow.KindAsk}, PendingAsks: []app.PendingAskFace{{RequestID: "opaque-request", Token: "opaque-token", Control: workflow.ControlReviewFindingDecision, Options: []workflow.AskOption{{ID: "confirm:opaque-finding", Label: "Confirm the finding"}}}}, WorkerMaterials: map[string]workflow.WorkerMaterial{"opaque-action": {Path: "other-role-material"}}}
	finding := review.Finding{ID: "opaque-finding", Digest: "opaque-digest", Severity: "P1", Message: "Normal command drops output", SeverityRationale: "Required output is unusable without a workaround", Requirement: "Required stdout", NormalPath: "app valid", ActualError: "Empty output", DeferralImpact: "No usable result", SuggestedChange: "Write the required output", Locations: []string{"app.go:3"}, Verification: review.FindingVerification{Reproduction: "Observed actual stdout"}}
	run.Review.Actions = []app.ReviewActionFace{{Action: "product-review", Completed: 2, Candidates: []app.ReviewCandidateFace{{Excluded: true}, {DispatchID: "opaque-dispatch", Findings: []app.ReviewFindingFace{{ID: finding.ID, Digest: finding.Digest, Severity: finding.Severity, Message: finding.Message, Evidence: finding}}}}}}
	before, _ := json.Marshal(run)
	text := workflowStateText([]app.Run{run})
	for _, forbidden := range []string{"opaque-", "other-role-material", "technical-dispatch"} {
		if strings.Contains(text, forbidden) {
			t.Fatal("the run's state exposed internal data", forbidden, text)
		}
	}
	for _, want := range []string{"待决定的问题 1（ask）", "- choice = confirm，", "review = 1，candidate = 2，finding = 1", finding.ActualError, finding.SeverityRationale, finding.DeferralImpact, finding.SuggestedChange} {
		if !strings.Contains(text, want) {
			t.Error("the run's state lost what the decision needs", want, text)
		}
	}
	after, _ := json.Marshal(run)
	if !bytes.Equal(before, after) {
		t.Fatal("presentation mutated the program projection")
	}
}

func TestWorkflowConfirmationShowsOnlyTheRequestedRecoveryEvidence(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("the original worker was not issued", err, run.WorkerMaterials)
	}
	const cause = "The native invocation stopped before completing its original review."
	operation, run := workflowFailedExecutionFixture(t, f, cause)
	action := operation.Material.ActionID
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	var original workflow.RecoveryRecord
	for _, record := range candidate.Run.RecoveryRecords {
		if record.Action == workflow.RecoveryAsk && record.RequestID == string(candidate.Event.Decide.Request) {
			original = record
		}
	}
	if original.ActionID != action || original.AttemptID == "" || original.InterruptionReason != cause {
		t.Fatal("the recovery lost its original execution evidence", original)
	}
	historical := original
	historical.RequestID, historical.InterruptionReason = "another-request", "unrelated historical interruption"
	historical.Class = definition.FailureAgentRecoverable
	nonAsk := original
	nonAsk.Action, nonAsk.InterruptionReason = workflow.RecoveryRetryEffect, "another recovery route"
	nonAsk.Class = definition.FailureInvariantViolation
	candidate.Run.RecoveryRecords = append([]workflow.RecoveryRecord{historical, nonAsk}, candidate.Run.RecoveryRecords...)
	before, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	text := workflowControlPresentation(candidate, false).text()
	if strings.Count(text, "\n宿主原文："+cause+"\n") != 1 || strings.Contains(text, original.ActionID) || strings.Contains(text, original.Detail) {
		t.Fatal("confirmation did not explain its original recovery record", text)
	}
	if strings.Contains(text, historical.InterruptionReason) || strings.Contains(text, nonAsk.InterruptionReason) {
		t.Fatal("confirmation included unrelated recovery history", text)
	}
	after, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, "state.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("recovery confirmation display changed authoritative state", err)
	}
}

func workflowFailedExecutionFixture(t *testing.T, f *app.Application, reason string) (workflow.ExecutionOperation, app.Run) {
	t.Helper()
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("expected one original worker", err)
	}
	var action string
	for id := range run.WorkerMaterials {
		action = id
	}
	operation := workflowExecutionFixture(t, f, action)
	if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	failed := workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionFailed)
	failed.Execution.Reason = reason
	failed.Execution.FailureClass = definition.FailureUserActionRequired
	_, run, err = f.Submit(failed)
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlRecovery {
		t.Fatal("native failure lost its original recovery duty", run.PendingAsks, err)
	}
	return operation, run
}

func TestWorkflowRecoveryQuestionNamesWhoReportedTheFailure(t *testing.T) {
	const reason = "Account unavailable: subscription expired"
	task := workflow.TaskKey{Node: "review", Step: "review.worker"}
	for _, test := range []struct {
		class  definition.FailureClass
		quoted string
	}{{definition.FailureUserActionRequired, "宿主原文："}, {definition.FailureAgentRecoverable, "执行者原文："}} {
		run := app.Run{
			PendingAsks: []app.PendingAskFace{{RequestID: "recovery", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: task}, Options: []workflow.AskOption{{ID: "abort", Label: "终止流程"}}}},
			RecoveryRecords: []workflow.RecoveryRecord{
				{Task: task, RequestID: "historical", Action: workflow.RecoveryAsk, Class: definition.FailureAgentRecoverable, InterruptionReason: "historical failure"},
				{Task: task, Action: workflow.RecoveryRetryEffect, Class: definition.FailureInvariantViolation, InterruptionReason: "different route"},
				{Task: task, RequestID: "recovery", Action: workflow.RecoveryAsk, Class: test.class, InterruptionReason: reason},
			},
		}
		text := workflowQuestions(run)[0].Text
		if strings.Count(text, "\n"+test.quoted+reason+"\n") != 1 || strings.Contains(text, "historical failure") || strings.Contains(text, "different route") || strings.Contains(text, string(test.class)) {
			t.Errorf("recovery question misattributed the original failure: %s", text)
		}
	}
}

func TestWorkflowPermissionRecoveryBeforeChoice(t *testing.T) {
	const reason = "node --test: spawnSync node EPERM"
	const guidance = "请先调整相关权限或换到允许该操作的环境"
	choices := []workflow.AskOption{{ID: "fresh", Label: "开始新执行"}, {ID: "abort", Label: "终止流程"}}
	for _, denied := range []string{"parent", "child", ""} {
		runs := []app.Run{{RunID: "parent", SliceChildren: map[string]string{"slice": "child"}}, {RunID: "child", MasterRunID: "parent"}}
		for i := range runs {
			run := &runs[i]
			task := workflow.TaskKey{Node: "validation", Step: "development.worker", Scope: run.RunID}
			run.PendingAsks = []app.PendingAskFace{{RequestID: "current", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: task}, Options: choices}}
			run.DutyNames = map[workflow.TaskKey]string{task: "开发：" + run.RunID}
			record := workflow.RecoveryRecord{
				RequestID: "current", ActionID: run.RunID + "-action", Action: workflow.RecoveryAsk,
				Class: definition.FailureUserActionRequired, InterruptionReason: run.RunID + ": " + reason,
				Task: task,
			}
			run.PendingActions = map[string]workflow.PendingAction{record.ActionID: {ActionID: record.ActionID, Task: record.Task}}
			if run.RunID == denied {
				record.BlockingFact = workflow.BlockingHostPermissionDenied
			}
			run.RecoveryRecords = []workflow.RecoveryRecord{
				{RequestID: "resolved", Action: workflow.RecoveryAsk, Task: workflow.TaskKey{Node: "review", Step: "review.worker"}, BlockingFact: workflow.BlockingHostPermissionDenied},
				record,
			}
		}
		state := workflowStateText(runs)
		if strings.Count(state, "\n- choice = fresh，") != len(runs) || strings.Count(state, "\n- choice = abort，") != len(runs) {
			t.Fatal("the state does not offer each run's choices", state)
		}
		for i, run := range runs {
			text := workflowQuestions(run)[0].Text
			if !strings.Contains(state, fmt.Sprintf("待决定的问题 %d（ask）", i+1)) || !strings.Contains(text, "原文："+run.RunID+": "+reason) {
				t.Fatal("recovery changed the original question", text, state)
			}
			if strings.Contains(text, guidance) != (run.RunID == denied) {
				t.Error("guidance must follow only the recorded denial before the user chooses", text)
			}
		}
		parent := workflowConsumption{Run: runs[0], Boundary: workflowAsk, Children: map[string]workflowConsumption{"child": {Run: runs[1], Boundary: workflowAsk}}}
		want := 0
		if denied != "" {
			want = 1
		}
		for name, answer := range map[string]string{
			"drive":             workflowConsumptionText(parent),
			"worker operations": workflowRunsConversation(map[string]workflowConsumption{"parent": parent}).text(),
		} {
			if strings.Count(answer, guidance) != want {
				t.Errorf("%s guidance for %q missing or duplicated: %s", name, denied, answer)
			}
			for _, run := range runs {
				if strings.Count(answer, run.RunID+": "+reason) != 1 {
					t.Errorf("%s lost or repeated the original %s interruption: %s", name, run.RunID, answer)
				}
			}
		}
	}
}

func TestWorkflowAbortConfirmationIncludesOnlyItsCurrentOperation(t *testing.T) {
	t.Parallel()
	f, _, _ := startEngineRunForWriterTest(t)
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) == 0 {
		t.Fatal("the original run did not issue worker material", err)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err = submitCLIControlWithHost(t, f, request)
	if err != nil || len(run.PendingAsks) != 1 {
		t.Fatal("the original abort request did not create its Ask", err, run.PendingAsks)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: string(run.PendingAsks[0].Options[0].ID), Reason: "Stop the current workflow"})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Run.Settings == nil || len(candidate.Run.FlowNodes) == 0 || len(candidate.Run.ExecutionNodes) == 0 || len(candidate.Run.BusinessNodes) == 0 || len(candidate.Run.WorkerMaterials) == 0 {
		t.Fatal("the original run omitted the unrelated projection used by this check")
	}
	before, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := printWorkflowCandidate(IO{Application: testDependencies(), Stdout: &out}, f, candidate, 1); err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, want := range []string{"已准备好候选 1，尚未提交。", "终止当前流程", "停止进行中的工作，已记录的结果保留。", "workflow submit --confirmation-candidate 1 --confirm"} {
		if !strings.Contains(body, want) {
			t.Fatal("abort confirmation lost its operation, its effect or the next step", want, body)
		}
	}
	for _, path := range candidate.Run.Settings.Files {
		if path != "" && strings.Contains(body, path) {
			t.Fatal("abort confirmation exposed a host settings path", path)
		}
	}
	for _, material := range candidate.Run.WorkerMaterials {
		if material.Path != "" && strings.Contains(body, material.Path) {
			t.Fatal("abort confirmation exposed another role's material", material.Path)
		}
	}
	after, err := json.Marshal(candidate)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("confirmation display changed the original saved candidate", err)
	}
}

func TestWorkflowPublicViewKeepsMachineOutputAndSavedCandidate(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	statePath := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"show", "status", "next"} {
		var out, stderr bytes.Buffer
		args := []string{"workflow", command, "--root", root, "--run-id", "writer-exclusive"}
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(stderr.String())
		}
		if strings.Contains(out.String(), "envelope") || strings.Contains(out.String(), "workerMaterials") || strings.Contains(out.String(), "adapterIntents") {
			t.Fatal("default CLI exposed program dispatch data", out.String())
		}
		out.Reset()
		if code := Run("formal-gates", append(args, "--machine"), IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(stderr.String())
		}
		if command == "next" {
			var actual workflow.NextResult
			expected, err := f.Next()
			if err != nil || json.Unmarshal(out.Bytes(), &actual) != nil || !reflect.DeepEqual(actual, expected) {
				t.Fatal("machine Next changed the original projection", err)
			}
		} else {
			if !strings.Contains(out.String(), "envelope") {
				t.Fatal("machine run omitted program identity")
			}
		}
	}
	var out, stderr bytes.Buffer
	saved := filepath.Join(t.TempDir(), "confirmation.json")
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--run-id", "writer-exclusive", "--decision", "-", "--save-candidate", saved}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	if strings.Contains(out.String(), `"event"`) || strings.Contains(out.String(), "opaque") || strings.Contains(out.String(), "workerMaterials") {
		t.Fatal("confirmation display exposed the event or other roles", out.String())
	}
	body, err := os.ReadFile(saved)
	var candidate app.ControlCandidate
	if err != nil || json.Unmarshal(body, &candidate) != nil || candidate.Event.ID == "" || candidate.Event.Request == nil || candidate.Run.RunID != "writer-exclusive" {
		t.Fatal("saved confirmation lost its complete original program object", err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("read-only presentation/preparation changed workflow state", err)
	}
}

func TestWorkflowNodeSelectionSavesOriginalPreviewWithoutWriting(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Show()
	if err != nil || len(run.BusinessNodes) == 0 {
		t.Fatal("current business targets unavailable", err)
	}
	statePath := filepath.Join(root, app.EngineNamespace, run.RunID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	saved := filepath.Join(t.TempDir(), "node-choice.json")
	args := []string{"workflow", "next", "--root", root, "--run-id", run.RunID, "--node", "1", "--save-candidate", saved}
	if code := runWithHostConfirmation(t, args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	body, err := os.ReadFile(saved)
	var candidate app.ControlCandidate
	if err != nil || json.Unmarshal(body, &candidate) != nil || candidate.Continuation == nil || candidate.Continuation.To.ID != run.BusinessNodes[0].ID || candidate.Event.Request.Control != workflow.ControlContinueNode {
		t.Fatal("selected number lost its exact program-generated preview", err)
	}
	if strings.Contains(out.String(), "businessNodes") || strings.Contains(out.String(), candidate.Continuation.Digest) || strings.Contains(out.String(), string(candidate.Event.ID)) || strings.Contains(out.String(), `"freshnessToken"`) {
		t.Fatal("default view did not present semantic choices", out.String())
	}
	if text := out.String(); !strings.Contains(text, "尚未提交。") || !strings.Contains(text, candidate.Continuation.To.Label) || !strings.Contains(text, "workflow submit --confirmation 加上保存的文件") {
		t.Fatal("continuation display lost its node or how to submit it", text)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("node preview authorized or changed current", err)
	}
}

func TestWorkflowViewPreservesExecutionExitAndMachineConsumption(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Drive()
	if err != nil || len(run.WorkerMaterials) != 1 {
		t.Fatal("original issued material is unavailable", err)
	}
	value := workflowConsumption{Run: run, Boundary: workflowBlocked, Blocked: map[string]string{"action": "original execution failure"}}
	attachWorkflowExecutionFeedback(&value)
	before, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	state := snapshotEngineRunTree(t, root, run.RunID)
	for _, machine := range []bool{false, true} {
		for _, failure := range []error{nil, context.Canceled, errors.New("original execution error")} {
			var out, stderr bytes.Buffer
			code, err := printCurrentWorkflowConsumption(IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}, f, value, machine, failure)
			want := 0
			if failure == context.Canceled {
				want = 130
			} else if failure != nil {
				want = 1
			}
			if err != nil || code != want || !strings.Contains(out.String(), "original execution failure") {
				t.Fatalf("presentation changed the execution boundary: %d %v %s", code, err, out.String())
			}
			if strings.Contains(out.String(), "workerMaterials") != machine {
				t.Fatal("machine and default execution views have wrong visibility")
			}
			if failure == nil && stderr.Len() != 0 || failure != nil && stderr.String() != failure.Error()+"\n" {
				t.Fatal("presentation changed original execution error output", stderr.String())
			}
			if machine {
				var actual bytes.Buffer
				if err := json.Compact(&actual, out.Bytes()); err != nil || !bytes.Equal(actual.Bytes(), before) {
					t.Fatal("machine consumption changed the complete original projection", err)
				}
			}
		}
	}
	after, err := json.Marshal(value)
	if err != nil || !bytes.Equal(before, after) || !reflect.DeepEqual(state, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("execution presentation changed the original value or authoritative files", err)
	}
}

func TestWorkflowConfirmationUsesPreparedAskAndPreservesPreparationErrors(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	statePath := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var request app.ControlCandidate
	for _, machine := range []bool{false, true} {
		args := []string{"workflow", "next", "--root", root, "--run-id", "writer-exclusive", "--decision", "-"}
		if machine {
			args = append(args, "--machine")
		}
		var out, stderr bytes.Buffer
		code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"ask":1,"choice":"proceed"}`), Stdout: &out, Stderr: &stderr})
		if code == 0 || out.Len() != 0 || strings.Contains(stderr.String(), "outside the current") || !strings.Contains(stderr.String(), "当前没有可选择的待决定事项，原流程未改变") || !strings.Contains(stderr.String(), "workflow next") || !strings.Contains(stderr.String(), "--request REQUEST_REQUIREMENT_CHANGE") {
			t.Fatalf("preparation error was lost: code=%d stdout=%s stderr=%s", code, out.String(), stderr.String())
		}
		out.Reset()
		stderr.Reset()
		saved := filepath.Join(t.TempDir(), "request.json")
		if code := Run("formal-gates", append(args, "--save-candidate", saved), IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"ABORT","ask":1}`), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(stderr.String())
		}
		data, err := os.ReadFile(saved)
		if err != nil || json.Unmarshal(data, &request) != nil || request.Event.Request == nil || request.Event.Decide != nil || request.Input.Ask != 1 {
			t.Fatal("request preview changed the complete saved candidate", err)
		}
		if !machine && (!strings.Contains(out.String(), "已准备好候选，尚未提交。") || strings.Contains(out.String(), "（ask）")) {
			t.Fatal("new request claimed an unbound Ask", out.String())
		}
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("preparation or error display changed run state", err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	ask := run.PendingAsks[0]
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: string(ask.Options[0].ID), Reason: "Choose the original offered control"})
	if err != nil {
		t.Fatal(err)
	}
	// The event owns its original Ask; input.Ask supplies the display number.
	candidate.Input.Ask = 99
	if text := workflowControlPresentation(candidate, false).text(); !strings.Contains(text, "终止当前流程") || candidate.Event.Decide.Request != workflow.RequestID(ask.RequestID) {
		t.Fatal("confirmation did not use the prepared event's original Ask", text)
	}
}

func TestWorkflowConfirmationUsesSavedTargetAndOriginalBindings(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	saved := filepath.Join(t.TempDir(), "confirmation.json")
	var out, stderr bytes.Buffer
	if code := runWithHostConfirmation(t, []string{"workflow", "next", "--root", root, "--run-id", "writer-exclusive", "--decision", "-", "--save-candidate", saved}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	for _, target := range [][]string{{"--root", t.TempDir()}, {"--run-id", "different-run"}} {
		out.Reset()
		stderr.Reset()
		args := append([]string{"workflow", "submit", "--confirmation", saved, "--single-step"}, target...)
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), "confirmation belongs to a different project or run") || out.Len() != 0 {
			t.Fatalf("conflicting explicit target was accepted: %d %s", code, stderr.String())
		}
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
			t.Fatal("conflicting target changed the original run")
		}
	}
	args := []string{"workflow", "submit", "--confirmation", saved, "--conversation", "--single-step"}
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatalf("saved target did not submit: %d %s", code, stderr.String())
	}
	accepted := snapshotEngineRunTree(t, root, "writer-exclusive")
	if _, err := f.Show(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 || !reflect.DeepEqual(accepted, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatalf("reopened replay changed the original event or run: %d %s", code, stderr.String())
	}
}

func TestWorkflowStateLeavesInternalFactsToDrive(t *testing.T) {
	t.Parallel()
	run := app.Run{RunID: "run", Revision: 12, Next: workflow.NextResult{Kind: workflow.KindOperator, Operator: &workflow.OperatorPayload{Facts: []workflow.Fact{{Value: "submit EXECUTION_SCOPE observation for original-wave"}, {Value: "native effect is UNKNOWN; observe and submit its typed completion evidence"}}}}}
	original, _ := json.Marshal(run)
	if text := workflowStateText([]app.Run{run}); strings.Contains(text, "observation") || strings.Contains(text, "typed completion evidence") {
		t.Fatal("the state instructs the main agent to submit internal observations", text)
	}
	after, _ := json.Marshal(run)
	if !bytes.Equal(original, after) {
		t.Fatal("display changed authoritative operator facts")
	}
}

func TestWorkflowSplitFixtureUsesEachReviewExecutionProvider(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	writeWriterRequirement(t, root)
	runner := vcs.ExecRunner{}
	mustWriteCLI(t, filepath.Join(root, "README.md"), "two independent command components\n")
	commitWorkflowInputs(t, root)
	base, err := runner.Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	testkit.ConfigureNativePaths(t, root, "workbuddy")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	choices := map[string]settings.ExecutionChoice{"product-review": {Provider: "workbuddy"}, "start-readiness": {Provider: "zcode"}}
	if _, err := settings.SaveConfiguration(root, home, "project", "review-platforms", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "review-platforms", nil, func(configuration *settings.Configuration) error {
		configuration.Execution = choices
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "review-platforms", nil); err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRun(t, root, strings.TrimSpace(base))
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	dependencies := testDependencies()
	dependencies.NativeExecutionBinding = nil
	f, err = dependencies.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	workflowSplitFixture(t, f, root)
	run, err = f.Show()
	if err != nil || len(run.SliceChildren) != 2 {
		t.Fatal("configured reviews did not reach the original split", err)
	}
	if flow := run.FlowProgress; !flow.PlanConfirmed || flow.PlanSource != "confirmed" || len(flow.DevelopmentBatches) != 3 {
		t.Fatalf("the original reviewed split was not confirmed: %+v", flow)
	}
	for _, machine := range []bool{false, true} {
		args := []string{"workflow", "show", "--root", root, "--run-id", run.RunID}
		if machine {
			args = append(args, "--machine")
		}
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(stderr.String())
		}
		if machine {
			var view struct{ FlowProgress workflow.FlowProgress }
			if err := json.Unmarshal(out.Bytes(), &view); err != nil || !reflect.DeepEqual(view.FlowProgress, run.FlowProgress) {
				t.Fatalf("machine output lost the original reviewed split: %+v %v", view, err)
			}
			continue
		}
		for _, batch := range run.FlowProgress.DevelopmentBatches {
			if !strings.Contains(out.String(), batch.Deliverable) {
				t.Fatal("the reviewed split is not shown", batch.Deliverable, out.String())
			}
		}
	}
	for _, id := range append([]string{run.RunID}, run.SliceChildren["core"], run.SliceChildren["tooling"]) {
		child, err := testDependencies().Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		current, err := child.Show()
		if err != nil || !reflect.DeepEqual(current.Configuration.Configuration.Execution, choices) {
			t.Fatal("reopened run lost per-review execution choices", id, err)
		}
		var request app.StartRequest
		if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, id, "request.json"), &request); err != nil || request.Provider != host.Claude {
			t.Fatal("worker selection changed the original controller", id, request.Provider, err)
		}
	}
}

// An actual install, Git baseline and ordinary split producer supply both run
// identities. The CLI receives only the displayed node and Ask numbers; the
// user confirms the request and its decision through direct user interaction.
func TestWorkflowDirectNodeRequestSelectsOriginalChild(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	writeWriterRequirement(t, root)
	runner := vcs.ExecRunner{}
	mustWriteCLI(t, filepath.Join(root, "README.md"), "two independent command components\n")
	commitWorkflowInputs(t, root)
	base, err := runner.Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRun(t, root, strings.TrimSpace(base))
	workflowSplitFixture(t, f, root)
	runs, err := f.ControlRuns()
	if err != nil || len(runs) < 2 {
		t.Fatal("real child was not created", err)
	}
	childRun := runs[1]
	node := len(runs[0].BusinessNodes) + 1
	for i, n := range childRun.BusinessNodes {
		if n.Kind == "route" {
			node = len(runs[0].BusinessNodes) + i + 1
			break
		}
	}
	child, err := testDependencies().Open(root, childRun.RunID)
	if err != nil {
		t.Fatal(err)
	}
	// Returning to or skipping a selected node is user-initiated in the panel or
	// an interactive terminal; non-interactive input cannot submit the request.
	before := snapshotEngineRunTree(t, root, childRun.RunID)
	var stdout, stderr bytes.Buffer
	args := []string{"workflow", "submit", "--root", root, "--node", fmt.Sprint(node), "--single-step"}
	if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), workflowUserControlRequired) {
		t.Fatalf("non-interactive node request was accepted: %d %s", code, stderr.String())
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, childRun.RunID)) {
		t.Fatal("rejected node request changed the original child")
	}
	requested := filepath.Join(t.TempDir(), "child-request.json")
	stdout.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--node", fmt.Sprint(node), "--save-candidate", requested}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	var request app.ControlCandidate
	if err := readJSONFileInto(requested, &request); err != nil || request.Run.RunID != childRun.RunID || request.Continuation == nil || request.Continuation.To.Kind != "route" {
		t.Fatal("global node number did not select the actual child route", err)
	}
	request.Event.Request.Adoption = nil
	if _, _, err := submitCLIControlWithHost(t, child, request); err != nil {
		t.Fatal(err)
	}
	current, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	var nodeAsk app.PendingAskFace
	for _, a := range current.PendingAsks {
		if a.Control == workflow.ControlContinueNode {
			nodeAsk = a
		}
	}
	if nodeAsk.RequestID == "" || nodeAsk.Continuation.To.Kind != "route" {
		t.Fatal("direct parent request was not bound to actual child")
	}
	runs, err = f.ControlRuns()
	if err != nil {
		t.Fatal(err)
	}
	question := 0
	found := false
	for _, r := range runs {
		for _, a := range r.PendingAsks {
			question++
			if a.RequestID == nodeAsk.RequestID {
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	saved := filepath.Join(t.TempDir(), "child-confirmation.json")
	stdout.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--ask", fmt.Sprint(question), "--choice", "approve", "--reason", "continue the child route responsibility", "--save-candidate", saved}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	var candidate app.ControlCandidate
	if err := readJSONFileInto(saved, &candidate); err != nil || candidate.Run.RunID != childRun.RunID {
		t.Fatal("confirmation lost actual child identity", err)
	}
	if _, _, err := submitCLIControlWithHost(t, child, candidate); err != nil {
		t.Fatal(err)
	}
	current, err = child.Show()
	if err != nil || current.NodeContinuation == nil || current.NodeContinuation.Receipt.RequestID != nodeAsk.RequestID || current.NodeContinuation.Status != "APPLIED" {
		t.Fatal("original child authority was not applied", err)
	}
	t.Logf("actual parent global node %d -> original child Ask -> saved confirmation owner %s", node, childRun.RunID)
}

func workflowSplitFixture(t *testing.T, f *app.Application, root string) {
	t.Helper()
	workflowTopologyFixture(t, f, root, &developmentplan.TopologyDecision{Decision: "split", Slices: []string{"core", "tooling"}, SplitCount: 2, Parallel: "two independent components", ACOwners: []developmentplan.ACOwner{{AC: "AC-001", Owner: "master-merge"}}})
}

func workflowTopologyFixture(t *testing.T, f *app.Application, root string, topology *developmentplan.TopologyDecision, pendingOnly ...bool) {
	t.Helper()
	workflowTopologyPlanFixture(t, f, root, topology, workflowComponentPlan(), pendingOnly...)
}

// workflowComponentPlan is the readiness plan of two independent components
// and their mainline integration.
func workflowComponentPlan() *developmentplan.GranularityReview {
	plan := &developmentplan.GranularityReview{Reason: "two independent components and their mainline integration", VerificationTier: "FINAL"}
	for _, owner := range []string{"core", "tooling", "master-merge"} {
		plan.Batches = append(plan.Batches, developmentplan.DevelopmentBatch{ID: owner, Owner: owner, Subtasks: []developmentplan.DevelopmentSubtask{{ID: owner + "-entry", Description: "implement the public " + owner + " responsibility"}}, Deliverable: owner + " public command behavior", PublicEntry: owner + " command", Artifacts: []string{owner + ".go"}, Interfaces: "documented command arguments", StateBoundary: "no persistent command state", Risk: "incorrect command output", DoD: []developmentplan.DevelopmentCriterion{{ID: owner + "-contract", Description: "public valid and invalid inputs have documented outcomes"}}, Checks: []developmentplan.DevelopmentCheck{{ID: owner + "-build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the complete component project"}, {ID: owner + "-tests", Purpose: developmentplan.CheckFullTests, Goal: "Run the complete component project suite"}}, Rollback: "revert this component", Recovery: "retry from the confirmed source", Handoff: "document the component interface and checks", ContextCost: "one independent command component"})
	}
	return plan
}

// workflowReviewFixture passes the issued product and readiness reviews of
// the current requirement revision; a preserved product PASS is not redone.
func workflowReviewFixture(t *testing.T, f *app.Application, root string, plan *developmentplan.GranularityReview) app.Run {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var requestBinding app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, run.RunID, "request.json"), &requestBinding); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	submit := func(event workflow.Event) {
		t.Helper()
		var accepted workflow.Acceptance
		accepted, run, err = f.Submit(event)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original node fixture event was not accepted", accepted, err)
		}
	}
	for _, action := range []review.Action{review.ProductReview, review.StartReadiness} {
		provider := run.Configuration.Configuration.EffectiveExecutionChoice(string(action), settings.ExecutionChoice{Provider: requestBinding.Provider}).Provider
		id := ""
		for key, pending := range run.PendingActions {
			if pending.ReviewSeries == action {
				id = key
			}
		}
		if id == "" && action == review.ProductReview {
			preserved := false
			for _, original := range run.Review.Actions {
				if original.Action == string(action) && original.EffectiveStatus == "PASS" {
					preserved = true
				}
			}
			if preserved {
				continue
			}
		}
		if id == "" {
			t.Fatal("ordinary review was not issued", action)
		}
		material := run.WorkerMaterials[id]
		body, err := os.ReadFile(material.Path)
		if err != nil {
			t.Fatal(err)
		}
		var issued worker.Material
		if err := json.Unmarshal(body, &issued); err != nil {
			t.Fatal(err)
		}
		if issued.Input.Pending.ActionID != id || issued.Input.Provider != provider || issued.Input.Review == nil || issued.Input.Review.Action != action || issued.Input.Review.RequirementRevision != run.IntakeConfirmationReceipt.RequirementRevision || issued.Input.RequirementDocument.Content == "" {
			t.Fatal("independent check found a different or incomplete original review input")
		}
		if action == review.StartReadiness {
			for i := range plan.Batches {
				if plan.Batches[i].Owner == "master-merge" {
					plan.Batches[i].RequirementPoints = requirement.PointIDs(issued.Input.RequirementPoints)
				}
			}
		}
		operation := workflowExecutionFixture(t, f, id)
		submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, ""))
		evidence := workflow.ReviewResultEvidence{Action: action, DispatchID: id, RequirementRevision: run.IntakeConfirmationReceipt.RequirementRevision, Status: "PASS", Findings: []review.Finding{}}
		if action == review.StartReadiness {
			evidence.GranularityReview = plan
		}
		event, err := workflow.NewReviewWorkerResultEvent(workflow.EventID("review:"+id), id, provider, "review-output:"+id, evidence)
		if err != nil {
			t.Fatal(err)
		}
		event.Result.Execution = operation.Ref
		var staged workflow.Acceptance
		staged, run, err = f.Submit(event)
		if err != nil || staged.Status != "STAGED" {
			t.Fatal("original review result was not retained before its native termination", staged, err)
		}
		submit(workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted))
		if len(run.ReviewVerifications) != 1 {
			t.Fatal("original raw review did not require independent acceptance", run.ReviewVerifications)
		}
		raw := run.ReviewVerifications[0]
		if raw.ActionID != id || raw.Provider != provider || raw.Review == nil || !reflect.DeepEqual(*raw.Review, evidence) || len(raw.Review.Findings) != 0 {
			t.Fatal("independent check found changed raw content or an unexpected finding", raw)
		}
		if action == review.StartReadiness {
			if err := developmentplan.ValidateGranularity(raw.Review.GranularityReview); err != nil {
				t.Fatal(err)
			}
			if err := developmentplan.ValidateProjectChecks(raw.Review.GranularityReview); err != nil {
				t.Fatal(err)
			}
			for _, batch := range raw.Review.GranularityReview.Batches {
				var owned []string
				if batch.Owner == "master-merge" {
					owned = requirement.PointIDs(issued.Input.RequirementPoints)
				}
				if !reflect.DeepEqual(batch.RequirementPoints, owned) {
					t.Fatal("component duty differs from the original confirmed points", batch)
				}
			}
		}
		candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: raw.Digest, Findings: []workflow.ReviewFindingVerification{}, Verification: []string{
			"Compared the original action, provider and confirmed requirement revision in the complete issued material.",
			"The original raw PASS has no findings; the readiness contract, when supplied, passes the finite-duty and project-check validators.",
			"Read the complete original requirement and compared the retained raw result with the submitted component contract.",
			"The original report has no finding rows or locations to validate; its input points come from the confirmed document.",
			"The native Git baseline declares independent command components and readiness names their public entries.",
			"Compared readiness component duties with the original issued requirement point IDs.",
			"The submitted content concerns this product or readiness action and its original run only.",
			"The original report has zero findings; no unsupported severity or disposition is introduced.",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		accepted, next, err := submitCLIControlWithHost(t, f, candidate)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("independent original review acceptance failed", accepted, err)
		}
		run = next
		run, err = f.Drive()
		if err != nil {
			t.Fatal(err)
		}
	}
	return run
}

func workflowTopologyPlanFixture(t *testing.T, f *app.Application, root string, topology *developmentplan.TopologyDecision, plan *developmentplan.GranularityReview, pendingOnly ...bool) {
	t.Helper()
	if topology.Decision == "no-split" {
		for index := range plan.Batches {
			plan.Batches[index].Owner = "master-merge"
		}
	}
	workflowReviewFixture(t, f, root, plan)
	if topology.Decision == "no-split" || len(pendingOnly) != 0 && pendingOnly[0] {
		return
	}
	candidate := workflowPlanDecisionFixture(t, f)
	if accepted, _, err := submitCLIControlWithHost(t, f, candidate); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the plan was not adopted", accepted, err)
	}
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsSeparateQAExecutionGroupsFromFlowSwitch(t *testing.T) {
	configured := settings.DefaultConfiguration()
	configured.Execution = map[string]settings.ExecutionChoice{"qa-whitebox": {Provider: "codex", Model: "careful"}}
	_, switches, _ := strings.Cut(settingsText(settings.Values{}, nil, settings.ConfigurationOption{Name: "工作", Configuration: configured}), "流程节点（flow-node）：\n")
	switches, execution, _ := strings.Cut(switches, "各项工作由谁执行（execution-node）：\n")
	switches, _, _ = strings.Cut(switches, "\n\n")
	execution, _, _ = strings.Cut(execution, "\n\n")
	if strings.Count(switches, "\n")+1 != 7 || strings.Count(switches, "QA") != 1 || strings.Contains(switches, "平台") {
		t.Fatal("QA is not one flow switch without an execution choice", switches)
	}
	if strings.Count(execution, "\n")+1 != 8 || !strings.Contains(execution, "4. 黑盒 QA：沿用运行设置\n5. 白盒 QA：平台 codex，模型 careful\n") {
		t.Fatal("the two QA groups are not executed by their own choices", execution)
	}
}

// workflowPlanDecisionFixture adopts every offered finding and the plan in one response.
func workflowPlanDecisionFixture(t *testing.T, f *app.Application) app.ControlCandidate {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var inputs []app.ControlInput
	for index, ask := range run.PendingAsks {
		if ask.Control != workflow.ControlReviewFindingDecision {
			t.Fatal("unexpected plan control", ask)
		}
		inputs = append(inputs, app.ControlInput{Ask: index + 1, Choice: "CONFIRM"})
	}
	candidate, err := f.PrepareControlDecisions(run, inputs)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}
