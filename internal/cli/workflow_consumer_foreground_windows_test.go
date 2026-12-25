//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

func TestWorkflowParallelChildReplyReturnsBeforeWorkerSettlement(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	streams.owner = &app.OwnerBinding{Session: os.Getenv("CODEX_THREAD_ID"), Provider: host.Codex}
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil || len(parent.SliceChildren) != 2 {
		t.Fatal("fixture requires two independent child workspaces", err)
	}
	ids := slices.Sorted(maps.Values(parent.SliceChildren))
	child, err := testDependencies().Open(root, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	reply := acceptChildNativeReply(t, streams, child)
	childRun, err := child.Drive()
	if err != nil || len(childRun.WorkerMaterials) == 0 {
		t.Fatal("accepted child did not dispatch its next work", err)
	}
	result, err := consumeWorkflow(streams, f, root, parent.RunID)
	if err != nil || result.Boundary != workflowBlocked {
		t.Fatal("independent native work did not retain its foreground boundary", result.Boundary, result.Blocked, err)
	}
	if len(result.Children[ids[0]].Run.PendingActions) == 0 {
		t.Fatal("accepted child's worker already settled")
	}
	var output bytes.Buffer
	caller := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: io.Discard, replyRoot: root}
	if code, err := printCurrentWorkflowConsumption(caller, f, result, true, nil); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	var returned workflowConsumption
	if err := json.Unmarshal(output.Bytes(), &returned); err != nil {
		t.Fatal(err)
	}
	got := returned.Children[ids[0]].UserReply
	if got == nil || !got.Accepted || got.Reason != reply.Reason || got.EventID != reply.EventID || got.RequestID != reply.RequestID || returned.UserReply != nil || len(returned.Children[ids[1]].UserReplies) != 0 || returned.Children[ids[1]].UserReply != nil {
		t.Fatal("foreground boundary lost or misrouted the accepted child reply", output.String())
	}
	item := childReplyDisplay(t, returned, reply)
	if _, err := (workflowReplyInput{Item: item}).submit(&streams, child, app.WorkShow); err != nil {
		t.Fatal(err)
	}
	acknowledged, err := consumeWorkflow(streams, f, root, parent.RunID)
	if err != nil || acknowledged.Children[ids[0]].UserReply != nil || len(acknowledged.Children[ids[0]].UserReplies) != 0 || len(acknowledged.Children[ids[0]].Run.PendingActions) == 0 {
		t.Fatal("parent acknowledgement repeated a child reply or lost its running work", err)
	}
	decision, err := recordedUserDecision(child, reply.RequestID)
	if err != nil || decision == nil || decision.EventID != reply.EventID || decision.UserInput.Text != reply.Reason {
		t.Fatal("parent acknowledgement changed the original child decision", decision, err)
	}
}

func childReplyDisplay(t *testing.T, result workflowConsumption, reply workflowUserReply) string {
	t.Helper()
	original := result.Children[reply.RunID]
	item := original.Run.ReplyDelivery(workflowReplySource(reply)["replyDigest"]).Item
	text := workflowConsumptionText(result)
	if !strings.Contains(text, item) || strings.Count(text, reply.Reason) != 1 ||
		!slices.ContainsFunc(result.Work, func(task workflowWorkItem) bool {
			return task.Kind == app.WorkShow && task.Item == item && task.Text == reply.Reason
		}) {
		t.Fatal("readable child reply lost its original display task", text)
	}
	return item
}

func acceptChildNativeReply(t *testing.T, streams IO, child *app.Application) workflowUserReply {
	t.Helper()
	if _, err := child.RequestWorkflowChoice(); err != nil {
		t.Fatal(err)
	}
	const original = "  并行子运行的补充原话。\n后台结束前送达。  "
	input := app.ControlInput{Ask: 1, Choice: "approve", Reason: original, UserInput: &workflow.ControlUserInput{Session: streams.owner.Session, Choice: "accept", Text: original, Action: "accept"}}
	candidate, err := child.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	var reply workflowUserReply
	childStreams := streams
	childStreams.userReply, childStreams.replyRoot = &reply, child.Root()
	childStreams.nativeForm = func(any) error {
		return nil
	}
	if err := captureWorkflowUserReply(childStreams, candidate, workflowUserReply{Choice: "accept", Reason: original, Content: string(mustJSON(t, map[string]string{"reason": original})), Action: "accept"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := child.SubmitUserControl(host.Call{}, candidate, func(any) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	recordWorkflowUserReply(childStreams, candidate, "accept", original)
	return reply
}

func TestFinishedParentDeliversOriginalChildReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := testkit.ShortRoot(t)
	writeWriterRequirement(t, root)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "independent command components\n")
	commitWorkflowInputs(t, root)
	base, err := (vcs.ExecRunner{}).Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRun(t, root, strings.TrimSpace(base))
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeTool: "drive", nativeCall: &host.Call{Provider: host.ZCode, Session: feedbackParent}, owner: &app.OwnerBinding{Session: feedbackParent, Provider: host.ZCode}}
	workflowSplitFixture(t, f, root)
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil || len(parent.SliceChildren) != 2 {
		t.Fatal("fixture requires two original child workspaces", err)
	}
	ids := slices.Sorted(maps.Values(parent.SliceChildren))
	child, err := streams.Application.Open(root, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	reply := acceptChildNativeReply(t, streams, child)
	abort, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "The user stopped this run before receiving that reply."})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, abort); err != nil {
		t.Fatal(err)
	}
	parent, err = f.Drive()
	if err != nil || parent.Status != "ABORTED" {
		t.Fatal("parent did not finish cleanup", parent.Status, err)
	}
	for _, id := range append(ids, parent.RunID) {
		if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, id, "state.json")); !os.IsNotExist(err) {
			t.Fatal("the parent or child did not retire its active writer", id, err)
		}
	}
	after := deliverFinishedChildReply(t, streams, parent, child, ids[1], reply)
	if after.Children[ids[0]].UserReply != nil {
		t.Fatal("acknowledged reply was delivered again")
	}
}

func deliverFinishedChildReply(t *testing.T, streams IO, parent app.Run, child *app.Application, sibling string, reply workflowUserReply) workflowConsumption {
	t.Helper()
	root, id := child.Root(), child.RunID()
	stored, err := pendingWorkflowUserReplies(child, root, id)
	if err != nil || len(stored) != 1 || !stored[0].Accepted || stored[0].session != streams.owner.Session {
		t.Fatal("retired child did not keep its original accepted reply and session", stored, err)
	}
	drive := func(args ...string) workflowConsumption {
		t.Helper()
		var out, stderr bytes.Buffer
		current := streams
		current.Stdout, current.Stderr = &out, &stderr
		args = append([]string{"--root", root, "--machine"}, args...)
		var returned workflowConsumption
		if code, err := runWorkflowDrive(args, current); err != nil || code != 0 || json.Unmarshal(out.Bytes(), &returned) != nil {
			t.Fatal(code, err, stderr.String(), out.String())
		}
		return returned
	}
	recovered := drive("--run", "1")
	original := recovered.Children[id]
	if recovered.Boundary != "ABORTED" || recovered.Run.RunID != parent.RunID || recovered.UserReply != nil || recovered.Children[sibling].UserReply != nil ||
		original.UserReply == nil || !bytes.Equal(mustJSON(t, original.UserReply), mustJSON(t, reply)) || len(original.FeedbackSources) != 1 {
		t.Fatal("terminal parent changed or misrouted its child's exact reply", recovered.Boundary, original.UserReply)
	}
	source := original.FeedbackSources[0]
	if len(recovered.Work) != 1 || recovered.Work[0].Kind != app.WorkShow || recovered.Work[0].Text != reply.Reason ||
		recovered.Work[0].Item != original.Run.ReplyDelivery(source["replyDigest"]).Item {
		t.Fatal("missing the original child reply's display task", recovered.Work)
	}
	after := drive("--reply", string(mustJSON(t, workflowReplyInput{Item: recovered.Work[0].Item})))
	if after.Run.RunID != parent.RunID || after.Run.Revision != recovered.Run.Revision || after.UserReply != nil || len(after.Work) != 0 {
		t.Fatal("acknowledgement changed the terminal parent or repeated a reply", after.Run.RunID, after.Work)
	}
	path := filepath.Join(workflowNativeReplyDirectory(root, id, workflowPresentedRepliesPayload), "payload-"+workflowReplyDigest(source))
	var receipt map[string]string
	if err := readJSONFileInto(path, &receipt); err != nil || !maps.Equal(receipt, source) {
		t.Fatal("acknowledgement did not bind the original child's reply", receipt, err)
	}
	return after
}

func TestHostedProgramHostBoundaryRetainsContinuationAndSibling(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams, run := workflowProgramHostFixture(t)
	first, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	original := map[string]workflow.ExecutionOperation{}
	references := map[string]host.Invocation{}
	for _, operation := range first.Operations {
		if operation.Parent == "" {
			continue
		}
		if operation.Kind != workflow.ExecutionStart {
			t.Fatal("first boundary did not issue Start", operation.Kind)
		}
		original[operation.Ref.RunID] = operation
	}
	if len(original) != len(run.SliceChildren) {
		for id, child := range first.Children {
			t.Log("child projection", id, child.Run.Status, child.Run.PendingActions, child.Run.PendingAsks)
		}
		t.Fatal("program host lost independent workers", len(original), first.Blocked, run.SliceChildren)
	}
	ids := slices.Sorted(maps.Keys(original))
	for index, id := range ids {
		op := original[id]
		reference := nativeConsumerSource(t, op, fmt.Sprintf("01900000-0000-7000-8000-%012d", index+1), "original-child-turn")
		references[id] = reference
		nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, reference, workflow.ExecutionRunning, ""))
	}
	continued := original[ids[0]]
	reference := references[ids[0]]
	observe := continued
	observe.Kind = workflow.ExecutionObserve
	failure := harness.ExecutionOperationErrorFact(observe, errors.New("original sibling observation disconnected"))
	blocked := nativeConsumerObserve(t, streams, root, continued, failure)
	interrupted, err := streams.Application.Open(root, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if outages := currentRun(t, interrupted).ExecutionOutages; len(outages) != 1 || outages[0].Execution != continued.Ref || !strings.Contains(blocked.text, "original sibling observation disconnected") {
		t.Fatal("current original child lost its observation outage", outages, blocked.text)
	}
	other, err := streams.Application.Open(root, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	otherView, err := other.Show()
	if err != nil || len(otherView.ExecutionOutages) != 0 || len(otherView.Blocked) != 0 {
		t.Fatal("an independent sibling inherited another execution's outage", otherView.ExecutionOutages, otherView.Blocked, err)
	}
	nativeConsumerObserve(t, streams, root, continued, nativeConsumerFact(t, continued, reference, workflow.ExecutionRunning, ""))
	material := readNativeConsumerFile(t, continued.Material.Path)
	request := readNativeConsumerFile(t, filepath.Join(continued.Directory, "native-request.json"))
	answer := json.RawMessage(`{"summary":"Read the original component","remainingWork":"Implement its public command"}`)
	if _, err := workertest.Tool(continued.Directory, "submit", reference.Session, answer, streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerRecord(t, reference.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": "original-child-turn"}})
	next := nativeConsumerObserve(t, streams, root, continued, nativeConsumerFact(t, continued, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	if next.Acceptance != "ACCEPTED" || len(next.Runs) != 1 || next.Runs[continued.Ref.RunID] == nil {
		t.Fatal("child callback lost its target or returned its parent's unrelated sibling", next.Acceptance, next.Runs)
	}
	var replacement workflow.ExecutionOperation
	for _, op := range next.issued() {
		if op.Ref.RunID == continued.Ref.RunID && op.Kind == workflow.ExecutionStart {
			replacement = op
		}
	}
	if replacement.Ref.ExecutionID == "" || replacement.Ref == continued.Ref || replacement.Ref.AttemptID != continued.Ref.AttemptID || replacement.Material != continued.Material || replacement.SourceResult == "" {
		t.Fatal("continuation lost original obligation or source", replacement.Ref, replacement.SourceResult)
	}
	if !bytes.Equal(material, readNativeConsumerFile(t, continued.Material.Path)) || !bytes.Equal(request, readNativeConsumerFile(t, filepath.Join(continued.Directory, "native-request.json"))) {
		t.Fatal("continuation changed original frozen evidence")
	}
	sibling, err := streams.Application.Open(root, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if op, err := sibling.WorkerExecution(original[ids[1]].Ref, host.Call{Provider: host.Codex, Session: references[ids[1]].Session}); err != nil || op.Ref != original[ids[1]].Ref {
		t.Fatal("continuation retired independent sibling", err)
	}
	if token, ok := streams.consumerRuns.Load(f.Root() + "\x00" + run.RunID); !ok || token == nil {
		t.Fatal("foreground return lost original connection consumer")
	}
}

func workflowProgramHostFixture(t *testing.T, serial ...bool) (*app.Application, string, IO, app.Run) {
	t.Helper()
	var plan *developmentplan.GranularityReview
	if len(serial) != 0 {
		plan = consumerSerialPlan()
	}
	f, root, streams := workflowHostBoundaryPlanFixture(t, false, plan)
	cliGit(t, root, "config", "user.name", "Consumer Test")
	cliGit(t, root, "config", "user.email", "consumer@example.invalid")
	if plan == nil {
		reviseWorkflowSliceDeliverables(t, f, root)
	}
	if len(serial) != 0 {
		if _, err := settings.EditConfiguration(root, os.Getenv("HOME"), "project", "parallel", nil, func(value *settings.Configuration) error {
			gates := []string{"implementation-quality-gate"}
			value.Gates = &gates
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range run.SliceChildren {
		child, err := testDependencies().Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		_, err = child.RequestWorkflowChoice()
		if err != nil {
			t.Fatal(err)
		}
		current, err := child.Show()
		if err != nil {
			t.Fatal(err)
		}
		if len(current.PendingAsks) != 0 {
			candidate, err := child.PrepareControl(app.ControlInput{Ask: 1, Choice: "approve"})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := child.SubmitConversationControl(host.Call{}, candidate); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := child.Drive(); err != nil {
			t.Fatal(err)
		}
	}
	parent := os.Getenv("CODEX_THREAD_ID")
	call := codexControllerCall(t, f, parent)
	service, stop := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	streams.Context, streams.consumerContext, streams.consumerWaits = service, service, &consumers
	streams.owner = &app.OwnerBinding{Session: parent, Provider: host.Codex}
	streams.nativeCall = &call
	streams.consumerRuns = &sync.Map{}
	streams.nativeSource = &call.Source
	t.Cleanup(func() {
		stop()
		consumers.Wait()
	})
	return f, root, streams, run
}

// The first component has completed development and waits at its ordinary gate.
// Its dependent editing unit remains unsigned until that gate passes.
func TestHostedProgramHostGateReleasesSerialSuccessor(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams, run := workflowProgramHostFixture(t, true)
	ids := slices.Sorted(maps.Values(run.SliceChildren))
	// The child claims its work under the program host's own assembly.
	child, err := streams.Application.Open(root, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	prepareConsumerGate(t, child, root)
	first, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	original := map[string]workflow.ExecutionOperation{}
	references := map[string]host.Invocation{}
	for _, op := range first.Operations {
		if op.Parent != "" && op.Kind == workflow.ExecutionStart {
			original[op.Ref.RunID] = op
		}
	}
	if len(original) != len(ids) {
		t.Fatal("gate boundary lost independent work", len(original), first.Blocked)
	}
	for index, id := range ids {
		op := original[id]
		reference := nativeConsumerSource(t, op, fmt.Sprintf("01900000-0000-7000-8000-%012d", index+1), "original-child-turn")
		references[id] = reference
		nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, reference, workflow.ExecutionRunning, ""))
	}
	gate := original[ids[0]]
	current, err := child.Show()
	if err != nil || current.ValidationInputs[gate.Material.ActionID].Gate == nil {
		t.Fatal("normal precondition did not issue an ordinary gate", err)
	}
	reference := references[ids[0]]
	if _, err := workertest.Tool(gate.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerRecord(t, reference.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": "original-child-turn"}})
	next := nativeConsumerObserve(t, streams, root, gate, nativeConsumerFact(t, gate, reference, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	successor := false
	for _, op := range next.Operations {
		if op.Ref.RunID == gate.Ref.RunID && op.Kind == workflow.ExecutionStart && op.Material.ActionID != gate.Material.ActionID {
			view, err := child.Show()
			if err != nil {
				t.Fatal(err)
			}
			successor = view.ValidationInputs[op.Material.ActionID].Development != nil
		}
	}
	if !successor {
		t.Fatal("passing the gate did not deliver its independent editing successor", next.text)
	}
	sibling, err := streams.Application.Open(root, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if op, err := sibling.WorkerExecution(original[ids[1]].Ref, host.Call{Provider: host.Codex, Session: references[ids[1]].Session}); err != nil || op.Ref != original[ids[1]].Ref {
		t.Fatal("successor stopped unrelated original child", err)
	}
}

func prepareConsumerGate(t *testing.T, f *app.Application, root string) {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for action, input := range run.ValidationInputs {
		if input.Development == nil {
			continue
		}
		batch := input.Development.Batch
		for _, path := range batch.Artifacts {
			mustWriteCLI(t, filepath.Join(input.Workspace.Path, filepath.FromSlash(path)), "package main\n")
		}
		completion := &developmentplan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "Isolated component is ready for its ordinary gate"}
		for _, item := range batch.DoD {
			completion.DoD[item.ID] = item.Description + " verified"
		}
		for _, point := range batch.RequirementPoints {
			completion.RequirementResults = append(completion.RequirementResults, requirement.PointResult{PointID: point, Status: "PASS", Evidence: "The isolated component implements " + point})
		}
		operation := workflowExecutionFixture(t, f, action)
		if accepted, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal(accepted, err)
		}
		event := workflow.Event{ID: "completed-development-result", Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{
			Execution: operation.Ref, ActionID: action, Provider: host.Codex, Outcome: workflow.OutcomePass, PayloadDigest: "completed-development-evidence",
			Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{
				Completion: completion, Paths: batch.Artifacts, Summary: "Implemented isolated component",
				Commands: []string{`pwsh -NoProfile -Command "Write-Output built"`, `pwsh -NoProfile -Command "Write-Output suite"`},
			}},
		}}
		if accepted, _, err := f.Submit(event); err != nil || accepted.Status != "STAGED" {
			t.Fatal(accepted, err)
		}
		if accepted, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted)); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal(accepted, err)
		}
	}
	for {
		run, err = f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		for _, input := range run.ValidationInputs {
			if input.Gate != nil {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func consumerSerialPlan() *developmentplan.GranularityReview {
	plan := &developmentplan.GranularityReview{Reason: "Two independent components; each consumes its prior unit through an ordinary gate", VerificationTier: "FINAL"}
	for _, owner := range []string{"core", "tooling", "master-merge"} {
		batch := developmentplan.DevelopmentBatch{ID: owner, Owner: owner, Subtasks: []developmentplan.DevelopmentSubtask{{ID: owner + "-entry", Description: "Implement the public component"}}, Deliverable: owner + " command", PublicEntry: owner + " command", Artifacts: []string{owner + ".go"}, Interfaces: "Documented arguments", StateBoundary: "No persistent command state", Risk: "Incorrect output", DoD: []developmentplan.DevelopmentCriterion{{ID: owner + "-contract", Description: "Valid and invalid inputs have documented outcomes"}}, Checks: []developmentplan.DevelopmentCheck{{ID: owner + "-build", Purpose: developmentplan.CheckFullBuild, Goal: "Build complete component"}, {ID: owner + "-tests", Purpose: developmentplan.CheckFullTests, Goal: "Run complete component suite"}}, Rollback: "Revert component", Recovery: "Retry confirmed source", Handoff: "Document interface and checks", ContextCost: "One independent command"}
		plan.Batches = append(plan.Batches, batch)
		if owner == "master-merge" {
			continue
		}
		next := batch
		next.ID = owner + "-consumer"
		next.Subtasks = []developmentplan.DevelopmentSubtask{{ID: next.ID + "-entry", Description: "Consume the documented predecessor interface"}}
		next.DependsOn = []string{batch.ID}
		next.Artifacts = []string{next.ID + ".go"}
		plan.Batches = append(plan.Batches, next)
	}
	return plan
}

func waitNativeCalls(t *testing.T, ctx context.Context, finished <-chan struct{}, arrivals ...<-chan struct{}) {
	t.Helper()
	for _, arrived := range arrivals {
		select {
		case <-arrived:
		case <-finished:
			t.Fatal("consumer stopped before both original native calls arrived")
		case <-ctx.Done():
			t.Fatal("original native calls did not finish preparation", ctx.Err())
		}
	}
}

func TestPlanReplacementKeepsUnreadOriginalChildReply(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := testkit.ShortRoot(t)
	writeWriterRequirement(t, root)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "independent command components\n")
	commitWorkflowInputs(t, root)
	base, err := (vcs.ExecRunner{}).Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f := startAdmittedEngineRun(t, root, strings.TrimSpace(base))
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeTool: "drive", nativeCall: &host.Call{Provider: host.ZCode, Session: feedbackParent}, owner: &app.OwnerBinding{Session: feedbackParent, Provider: host.ZCode}}
	workflowSplitFixture(t, f, root)
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil || len(parent.SliceChildren) != 2 {
		t.Fatal("fixture requires two original child workspaces", err)
	}
	retiredID := parent.SliceChildren["tooling"]
	if retiredID == "" {
		t.Fatal("expected the real tooling child")
	}
	child, err := streams.Application.Open(root, retiredID)
	if err != nil {
		t.Fatal(err)
	}
	reply := acceptChildNativeReply(t, streams, child)
	reviseWorkflowSliceDeliverables(t, f, root, func(plan *developmentplan.GranularityReview) {
		for index := range plan.Batches {
			if plan.Batches[index].Owner == "tooling" {
				plan.Batches[index].Owner = "diagnostic"
			}
		}
	})
	updated, err := f.Show()
	if err != nil || updated.SliceChildren["tooling"] != "" || updated.SliceChildren["diagnostic"] == "" {
		t.Fatal("replan did not actually replace the original tooling child", updated.SliceChildren, err)
	}
	replacement := updated.SliceChildren["diagnostic"]
	t.Logf("the adopted plan retired %s and created %s", retiredID, replacement)
	active := streams
	active.consumerObserveOnly = true
	active.replyRoot = root
	ctx, stop := context.WithCancel(context.Background())
	var waits sync.WaitGroup
	active.Context, active.consumerContext, active.consumerWaits, active.consumerRuns = ctx, ctx, &waits, &sync.Map{}
	t.Cleanup(func() { stop(); waits.Wait() })
	value, err := consumeWorkflow(active, f, root, parent.RunID)
	if err != nil || workflowFinished(value.Run.Status) {
		t.Fatal("the parent did not deliver its reply at the active boundary", value.Run.Status, err)
	}
	if former := value.Children[retiredID]; former.UserReply == nil ||
		!bytes.Equal(mustJSON(t, former.UserReply), mustJSON(t, reply)) || former.Run.MasterRunID != parent.RunID ||
		len(former.Run.PendingAsks) != 0 || len(former.Run.PendingActions) != 0 || len(former.Operations) != 0 {
		t.Fatal("the active boundary lost the original reply or exposed replaced work", former.Run.RunID, former.UserReply)
	}
	runs, err := f.ControlRunStates()
	if err != nil || slices.ContainsFunc(runs, func(run app.Run) bool { return run.RunID == retiredID }) {
		t.Fatal("the original reply inserted a retired child into current control positions", err)
	}
	var transported workflowConsumption
	if err := json.Unmarshal(mustJSON(t, value), &transported); err != nil {
		t.Fatal(err)
	}
	childReplyDisplay(t, transported, reply)
	other := active
	other.nativeCall = &host.Call{Provider: host.ZCode, Session: "unrelated-conversation"}
	other.owner = nil
	unrelated, err := consumeWorkflow(other, f, root, parent.RunID)
	if _, found := unrelated.Children[retiredID]; err != nil || found {
		t.Fatal("a different conversation was sent the retired child's reply", err)
	}
	stop()
	waits.Wait()
	abort, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "The user stopped this run before receiving that reply."})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, abort); err != nil {
		t.Fatal(err)
	}
	parent, err = f.Drive()
	if err != nil || parent.Status != "ABORTED" {
		t.Fatal("parent did not finish cleanup", parent.Status, err)
	}
	for _, id := range []string{retiredID, replacement, parent.RunID} {
		if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, id, "state.json")); !os.IsNotExist(err) {
			t.Fatal("the parent or child did not retire its active writer", id, err)
		}
	}
	after := deliverFinishedChildReply(t, streams, parent, child, replacement, reply)
	if _, listed := after.Children[retiredID]; listed {
		t.Fatal("acknowledgement retained a retired reply projection")
	}
	selectRun := ""
	if _, _, err := streams.selectWorkflowRun(root, &selectRun, 1, io.Discard); err == nil || selectRun != "" {
		t.Fatal("an acknowledged reply kept the original terminal run selectable", selectRun, err)
	}
}
