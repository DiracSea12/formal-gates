package cli

import (
	"context"
	"errors"
	"formal-gates/internal/host"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestWorkflowPresentationContinuesOnlyPresentedInteractions(t *testing.T) {
	ask := app.PendingAskFace{RequestID: "original-ask", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: workflow.TaskKey{Node: "review", Step: "review.worker"}}, Options: []workflow.AskOption{{ID: "fresh", Label: "fresh"}}}
	first := app.ControlCandidate{Root: "original-root", Run: app.Run{RunID: "first-run", Revision: 4, PendingAsks: []app.PendingAskFace{ask}},
		Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "original-ask", Choice: "fresh"}}}
	second, progressed, changed := first, first, first
	second.Run.RunID = "second-run"
	progressed.Run.Revision++
	ask.Options = append(slices.Clone(ask.Options), workflow.AskOption{ID: "retry", Label: "retry"})
	changed.Run.PendingAsks = []app.PendingAskFace{ask}
	forms := 0
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeCall: intakeFixtureCaller(t), nativeForm: func(any) error {
		forms++
		return nil
	}}
	var shown *workflowControlFeedbackRequired
	if err := requireWorkflowControlFeedback(streams, first, false); !errors.As(err, &shown) {
		t.Fatal("the original operation was not shown first", err)
	}
	streams.presentation.Shown = shown.sources[0][workflowPreparedConfirmation]
	if err := requireWorkflowControlFeedback(streams, first, false); err == nil {
		t.Fatal("the caller's own word replaced the original conversation's display")
	}
	publishFixtureConfirmation(t, &streams, first.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, first, false)
	})
	for _, candidate := range []app.ControlCandidate{first, progressed} {
		if err := requireWorkflowControlFeedback(streams, candidate, false); err != nil {
			t.Fatal("a presented interaction did not continue", err)
		}
	}
	for _, candidate := range []app.ControlCandidate{second, changed} {
		var feedback *workflowControlFeedbackRequired
		if err := requireWorkflowControlFeedback(streams, candidate, false); !errors.As(err, &feedback) || len(feedback.sources) != 1 {
			t.Fatal("an unpresented interaction did not request its own display", err)
		}
		source := feedback.sources[0]
		if marker := source[workflowPreparedConfirmation]; marker == "" || marker == streams.presentation.Shown {
			t.Fatal("an unpresented interaction reused the original display", source)
		}
		delete(source, workflowPreparedConfirmation)
		if !reflect.DeepEqual(source, workflowControlFeedbackSource(candidate, false)) {
			t.Fatal("an unpresented interaction did not return its own source", source)
		}
	}
	if forms != 0 {
		t.Fatal("presentation opened a form", forms)
	}
}

func TestWorkflowReplySourceIgnoresLaterAcceptance(t *testing.T) {
	original := workflowUserReply{RunID: "first-child", RequestID: "original-ask", Revision: 4, Action: "accept", Choice: "fresh", Reason: "original text"}
	accepted := original
	accepted.EventID, accepted.Decision, accepted.Accepted = "original-event", "fresh", true
	changed := original
	changed.Reason = "changed text"
	if !reflect.DeepEqual(workflowReplySource(original), workflowReplySource(accepted)) || reflect.DeepEqual(workflowReplySource(original), workflowReplySource(changed)) {
		t.Fatal("reply source depends on acceptance or ignores the user's text")
	}
}

func TestWorkflowMCPPresentationFieldsAreNotUserApproval(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request)
	if err != nil {
		t.Fatal(err)
	}
	const problem = "The command lacks a cancellation description."
	const fix = "Add its cancellation description and retain the current workflow."
	source := workflowControlFeedbackSource(request, false)
	streams := reviewSourceConversationCaller(t, request.Run, []map[string]string{source}, problem+"\n"+fix)
	streams.Context = context.Background()
	args := map[string]any{"root": root, "candidate": position, "presentation": workflowPresentation{Shown: host.ConfirmationMarker([]map[string]string{source}, workflowControlFeedbackText(request, false)), Fixes: []string{fix}}}
	prepared, err := callConfirmationTool("confirm_control", mustJSON(t, args), streams, func(any) error {
		t.Fatal("the declaration opened a form before the canonical body was displayed")
		return nil
	}, root, "")
	if err != nil {
		t.Fatal(err)
	}
	recordConfirmationProof(t, request.Run, *streams.nativeCall, "confirm_control", prepared.(harness.MCPToolResult).Text)
	forms := 0
	_, err = callConfirmationTool("confirm_control", mustJSON(t, args), streams, func(value any) error {
		forms++
		form := value.(*harness.Form)
		form.Action, form.UnacceptedContent = "decline", mustJSON(t, map[string]string{"reason": "User chooses another correction."})
		return errors.New("native confirmation decline")
	}, root, "")
	current, showErr := f.Show()
	if err == nil || forms != 1 || showErr != nil || current.Revision != request.Run.Revision || current.PendingRequirementAsk.Package != nil {
		t.Fatal("presentation data substituted for the actual user cancellation", forms, err, showErr, current.Revision)
	}
}

func TestWorkflowReviewEmptyPassDoesNotPauseIndependentVerification(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, raw, verification := terminalReviewSourceFixture(t, true, false, startReviewCodeModeRun)
	if len(raw.Review.Actions[0].Unadmitted) != 1 || raw.Review.Actions[0].Unadmitted[0].Status != "PASS" || raw.Review.Actions[0].RawResults != 0 {
		t.Fatal("fixture is not an actual unadmitted empty PASS", raw.Review.Actions[0])
	}
	if len(raw.ReviewVerifications) != 1 || raw.Next.Operator == nil {
		t.Fatal("fixture lacks independent verification of the original PASS", raw.Next)
	}
	before := snapshotEngineRunTree(t, root, raw.RunID)
	streams := reviewConversationCaller(t, raw)
	if changed, err := confirmPendingWorkflowDecisions(streams, f, raw); err != nil || changed {
		t.Fatal("pending empty PASS introduced a read confirmation before independent verification", err)
	}
	current, err := f.Show()
	if err != nil || current.Review.Actions[0].RawResults != 0 || len(current.Review.Actions[0].Unadmitted) != 1 || !reflect.DeepEqual(current.ReviewVerifications, raw.ReviewVerifications) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, raw.RunID)) {
		t.Fatal("skipping presentation admitted or changed the original raw PASS", err)
	}
	_, admitted, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.Review.Actions[0].RawResults != 1 || len(admitted.Review.Actions[0].Unadmitted) != 0 {
		t.Fatal("independent verification did not admit the original PASS")
	}
	if changed, err := confirmPendingWorkflowDecisions(streams, f, admitted); err != nil || changed {
		t.Fatal("admitted empty PASS introduced a read confirmation", err)
	}
}

func TestWorkflowReviewRejectedEmptyPassStillExplainsTheFailure(t *testing.T) {
	run := app.Run{RunID: "original-run", Review: app.ReviewFace{Actions: []app.ReviewActionFace{{Action: "product-review", Unadmitted: []app.ReviewSourceFace{{Status: "PASS", Admission: "REJECTED", Reason: "原报告的独立核验未通过"}}}}}}
	if text := workflowReviewConversationText(run); !strings.Contains(text, "独立核验未通过") {
		t.Fatal("rejected original PASS was hidden as a valid review", text)
	}
}

func TestWorkflowReviewRetainsActualEmptyFailedResult(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startReviewCodeModeRun(t, root)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	action := ""
	for id, pending := range run.PendingActions {
		if pending.ReviewSeries == review.ProductReview {
			action = id
		}
	}
	if action == "" {
		t.Fatal("fixture did not issue product review")
	}
	var material worker.Material
	if err := readJSONFileInto(run.WorkerMaterials[action].Path, &material); err != nil {
		t.Fatal(err)
	}
	provider := material.Input.Provider
	operation := workflowExecutionFixture(t, f, action)
	if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	event, err := workflow.NewReviewWorkerResultEvent("empty-failed-report", action, provider, "failed-original-result", workflow.ReviewResultEvidence{Action: review.ProductReview, DispatchID: action, RequirementRevision: run.Review.RequirementRevision, Status: "FAIL", Message: "The review returned FAIL without an actionable finding.", Findings: []review.Finding{}})
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = operation.Ref
	if _, run, err = f.Submit(event); err != nil {
		t.Fatal(err)
	}
	if len(run.Review.Actions[0].Unadmitted) != 1 || run.Review.Actions[0].Unadmitted[0].Status != "FAIL" || run.Review.Actions[0].Unadmitted[0].ResultDigest == "" || run.Review.Actions[0].RawResults != 0 {
		t.Fatal("fixture did not retain the actual unadmitted failed report", run.Review.Actions[0])
	}
	if text := workflowReviewConversationText(run); !strings.Contains(text, "FAIL") || strings.Contains(text, "没有待处理意见") {
		t.Fatal("failed original result was hidden as an empty PASS", text)
	}
	if changed, err := confirmPendingWorkflowDecisions(reviewConversationCaller(t, run), f, run); err != nil || changed {
		t.Fatal("failed result awaiting independent verification requested a chat presentation", err)
	}
	if _, run, err = f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted)); err != nil {
		t.Fatal(err)
	}
	if len(run.ReviewVerifications) != 1 {
		t.Fatal("fixture lacks independent verification of the original failed result", run.Next)
	}
	checks := []string{}
	for _, check := range review.RequiredVerificationChecks() {
		checks = append(checks, "The fixture independently compared "+check+" against the original failed report")
	}
	// Voiding the whole result is the user's decision in the host window, not
	// a chat or terminal-only operation.
	invalidation, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: run.ReviewVerifications[0].Digest, InvalidReason: "The report omits its required findings."}})
	if err != nil {
		t.Fatal(err)
	}
	if eligible, err := f.ConversationControlEligible(invalidation); err != nil || eligible {
		t.Fatal("result invalidation was accepted as a chat decision", eligible, err)
	}
	var told strings.Builder
	if _, err := printWorkflowCandidate(IO{Application: testDependencies(), Stdout: &told, nativeTool: "workflow_next"}, f, invalidation, 1); err != nil || !strings.Contains(told.String(), "用 confirm_control 提交，candidate = 1") {
		t.Fatal("the conversation was not told to open the user's window", told.String(), err)
	}
	window := IO{Application: testDependencies(), Services: testExecutionServices(), Context: context.Background(), nativeForm: func(any) error {
		return nil
	}}
	if confirm, err := workflowUserControlConfirmation(window, invalidation); err != nil || confirm == nil {
		t.Fatal("result invalidation has no native user window", err)
	}
	verification, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: run.ReviewVerifications[0].Digest, Verification: checks, Findings: []workflow.ReviewFindingVerification{}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, run, err = f.SubmitControl(host.Call{}, verification, nil); err != nil {
		t.Fatal(err)
	}
	if run.Review.Actions[0].RawResults != 1 || len(run.Review.Actions[0].Unadmitted) != 0 || run.Review.Actions[0].Candidates[0].RawStatus != "FAIL" {
		t.Fatal("independent verification did not admit the original failed result", run.Review.Actions[0])
	}
	streams := reviewConversationCaller(t, run)
	if text := workflowReviewConversationText(run); !strings.Contains(text, "FAIL") || strings.Contains(text, "没有待处理意见") {
		t.Fatal("admitted failed result was hidden as an empty PASS", text)
	}
	before := snapshotEngineRunTree(t, root, run.RunID)
	if changed, err := confirmPendingWorkflowDecisions(streams, f, run); err != nil || changed {
		t.Fatal("failed report without a disposition introduced a new decision", err)
	}
	current, err := f.Show()
	if err != nil || current.Revision != run.Revision || !reflect.DeepEqual(current.Review, run.Review) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("presentation changed the admitted failed report or recorded a decision", err)
	}
}
