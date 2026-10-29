package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
	"formal-gates/internal/lifecycle"
)

func TestWorkflowPresentationContinuesOnlyOneCurrentInteraction(t *testing.T) {
	ask := facade.PendingAskFace{RequestID: "original-ask", Control: protocol.ControlRecovery, Options: []protocol.AskOption{{ID: "resume", Label: "resume"}}}
	first := facade.ControlCandidate{Root: "original-root", Run: facade.Run{RunID: "first-run", Revision: 4, PendingAsks: []facade.PendingAskFace{ask}}}
	second := facade.ControlCandidate{Root: "original-root", Run: facade.Run{RunID: "second-run", Revision: 4, PendingAsks: []facade.PendingAskFace{ask}}}
	forms := 0
	streams := IO{nativeForm: func(any) error { forms++; return nil }, presentation: []workflowPresentation{{Source: workflowControlFeedbackSource(first, false)}, {Source: workflowControlFeedbackSource(second, false)}}, presentationStep: &workflowPresentationStep{}}
	if err := requireWorkflowControlFeedback(streams, first, false); err != nil {
		t.Fatal("continuation did not select the current interaction", err)
	}
	var feedback *workflowControlFeedbackRequired
	if err := requireWorkflowControlFeedback(streams, second, false); !errors.As(err, &feedback) || forms != 0 {
		t.Fatal("one continuation skipped a different interaction or approved it", err, forms)
	}
	if err := requireWorkflowControlFeedback(streams, first, false); err != nil || forms != 0 {
		t.Fatal("rechecking the same interaction repeated or approved it", err, forms)
	}
}

func TestWorkflowPresentationRoutesConcurrentChildrenAndChangedMaterial(t *testing.T) {
	ask := facade.PendingAskFace{RequestID: "original-ask", Control: protocol.ControlRecovery, Options: []protocol.AskOption{{ID: "resume", Label: "resume"}}}
	children := []facade.ControlCandidate{
		{Root: "original-root", Run: facade.Run{RunID: "first-child", Revision: 4, PendingAsks: []facade.PendingAskFace{ask}}},
		{Root: "original-root", Run: facade.Run{RunID: "second-child", Revision: 4, PendingAsks: []facade.PendingAskFace{ask}}},
	}
	streams := IO{nativeForm: func(any) error { t.Error("routing opened a form"); return nil }, presentationStep: &workflowPresentationStep{}}
	for _, child := range children {
		streams.presentation = append(streams.presentation, workflowPresentation{Source: workflowControlFeedbackSource(child, false)})
	}
	start := make(chan struct{})
	results := make(chan error, len(children))
	for _, child := range children {
		go func(candidate facade.ControlCandidate) {
			<-start
			results <- requireWorkflowControlFeedback(streams, candidate, false)
		}(child)
	}
	close(start)
	continued, waiting := 0, 0
	for range children {
		err := <-results
		var feedback *workflowControlFeedbackRequired
		switch {
		case err == nil:
			continued++
		case errors.As(err, &feedback):
			waiting++
		default:
			t.Fatal(err)
		}
	}
	if continued != 1 || waiting != 1 {
		t.Fatalf("one continuation selected %d children and left %d waiting", continued, waiting)
	}

	changed := children[0]
	changed.Run.Revision++
	streams.presentationStep = &workflowPresentationStep{}
	var feedback *workflowControlFeedbackRequired
	if err := requireWorkflowControlFeedback(streams, changed, false); !errors.As(err, &feedback) || !reflect.DeepEqual(feedback.sources, []map[string]string{workflowControlFeedbackSource(changed, false)}) {
		t.Fatal("changed material did not return its own feedback", err)
	}
}

func TestWorkflowReplyContinuationStaysBoundToOriginalResponse(t *testing.T) {
	original := workflowUserReply{RunID: "first-child", RequestID: "original-ask", Revision: 4, CallID: "original-call", Action: "cancel", Reason: "original text", Content: `{"reason":"original text"}`}
	otherChild := original
	otherChild.RunID = "second-child"
	otherCall := original
	otherCall.CallID = "another-call"
	changed := original
	changed.Content = `{"reason":"changed text"}`
	streams := IO{presentation: []workflowPresentation{{Source: workflowReplyFeedbackSource(original)}}, presentationStep: &workflowPresentationStep{}}
	start := make(chan struct{})
	results := make(chan bool, 4)
	for _, reply := range []workflowUserReply{original, otherChild, otherCall, changed} {
		go func(reply workflowUserReply) {
			<-start
			results <- workflowReplyPresentationContinues(streams, reply)
		}(reply)
	}
	close(start)
	continued := 0
	for range 4 {
		if <-results {
			continued++
		}
	}
	if continued != 1 || streams.presentationStep.key != "" || len(workflowReplyPresentationSources(streams, original.RunID)) != 1 || len(workflowReplyPresentationSources(streams, otherChild.RunID)) != 0 {
		t.Fatal("reply routing crossed original responses or became a decision", continued)
	}
	streams.replyRecoveryOnly = true
	if workflowReplyPresentationContinues(streams, original) {
		t.Fatal("a communication retry used a continuation source to advance")
	}
}

func TestWorkflowPresentationDoesNotDependOnHostTranscript(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	text := workflowReviewFeedback(run.Review)
	for _, source := range []*workflowNativeSource{nil, {Session: "claude-session"}, {Transport: "codex-code-mode"}} {
		forms := 0
		streams := IO{nativeSource: source, nativeMetadata: json.RawMessage(`{"itemId":"unrelated"}`), nativeForm: func(any) error { forms++; return nil }}
		var feedback *workflowReviewFeedbackRequired
		if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &feedback) || feedback.feedback != text || forms != 0 {
			t.Fatal("current review was not returned before its choice", err, forms)
		}
		for _, original := range workflowReviewFeedbackSources(run) {
			streams.presentation = append(streams.presentation, workflowPresentation{Source: original, Problem: "not an approval"})
		}
		if err := requireWorkflowReviewFeedback(streams, run); err != nil || forms != 0 {
			t.Fatal("presentation depended on host metadata or became a user decision", err, forms)
		}
	}
}

func TestWorkflowMCPPresentationFieldsAreNotUserApproval(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request)
	if err != nil {
		t.Fatal(err)
	}
	const problem = "The command lacks a cancellation description."
	const fix = "Add its cancellation description and retain the current workflow."
	source := workflowControlFeedbackSource(request, false)
	streams := reviewSourceConversationCaller(t, request.Run, []map[string]string{source}, problem+"\n"+fix)
	streams.Context = context.Background()
	args := mustJSON(t, map[string]any{"root": root, "candidate": position, "presentation": []workflowPresentation{{Source: source, Problem: problem, Fix: fix}}})
	forms := 0
	_, err = callConfirmationTool("confirm_control", args, streams, func(value any) error {
		forms++
		value.(*harness.Form).Content = mustJSON(t, map[string]string{"choice": "CANCEL", "reason": "User chooses another correction."})
		return nil
	}, root, "")
	current, showErr := f.Show()
	if err == nil || forms != 1 || showErr != nil || current.Revision != request.Run.Revision || current.PendingRequirementAsk != nil {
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
	if err := requireWorkflowReviewFeedback(streams, raw); err != nil {
		t.Fatal("pending empty PASS introduced a read confirmation before independent verification", err)
	}
	current, err := f.Show()
	if err != nil || current.Review.Actions[0].RawResults != 0 || len(current.Review.Actions[0].Unadmitted) != 1 || !reflect.DeepEqual(current.ReviewVerifications, raw.ReviewVerifications) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, raw.RunID)) {
		t.Fatal("skipping presentation admitted or changed the original raw PASS", err)
	}
	_, admitted, err := f.SubmitControl(verification)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.Review.Actions[0].RawResults != 1 || len(admitted.Review.Actions[0].Unadmitted) != 0 {
		t.Fatal("independent verification did not admit the original PASS")
	}
	if err := requireWorkflowReviewFeedback(reviewConversationCaller(t, admitted), admitted); err != nil {
		t.Fatal("admitted empty PASS introduced a read confirmation", err)
	}
}

func TestWorkflowReviewRejectedEmptyPassStillExplainsTheFailure(t *testing.T) {
	run := facade.Run{RunID: "original-run", Review: facade.ReviewFace{Actions: []facade.ReviewActionFace{{Action: "product-review", Unadmitted: []facade.ReviewSourceFace{{Status: "PASS", Admission: "REJECTED", Reason: "原报告的独立核验未通过"}}}}}}
	streams := IO{nativeForm: func(any) error { t.Fatal("feedback opened a form"); return nil }}
	var feedback *workflowReviewFeedbackRequired
	if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &feedback) || !strings.Contains(feedback.feedback, "独立核验未通过") {
		t.Fatal("rejected original PASS was hidden as a valid review", err)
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
	spawn, err := protocol.NewSpawnReceiptEvent("failed-review-spawn", action, provider, "failed-review-session", protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Submit(spawn); err != nil {
		t.Fatal(err)
	}
	event, err := protocol.NewReviewWorkerResultEvent("empty-failed-report", action, provider, "failed-original-result", protocol.ReviewResultEvidence{Action: review.ProductReview, DispatchID: action, RequirementRevision: run.Review.RequirementRevision, Status: "FAIL", Message: "The review returned FAIL without an actionable finding.", Findings: []review.Finding{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, run, err = f.Submit(event); err != nil {
		t.Fatal(err)
	}
	if len(run.Review.Actions[0].Unadmitted) != 1 || run.Review.Actions[0].Unadmitted[0].Status != "FAIL" || run.Review.Actions[0].Unadmitted[0].ResultDigest == "" || run.Review.Actions[0].RawResults != 0 {
		t.Fatal("fixture did not retain the actual unadmitted failed report", run.Review.Actions[0])
	}
	if text := workflowReviewConversationText(run); !strings.Contains(text, "FAIL") || strings.Contains(text, "没有待处理意见") {
		t.Fatal("failed original result was hidden as an empty PASS", text)
	}
	if err := requireWorkflowReviewFeedback(reviewConversationCaller(t, run), run); err != nil {
		t.Fatal("failed result awaiting independent verification requested a chat presentation", err)
	}
	if err := lifecycle.ObserveNativeCompletion(root, run.RunID, action, provider, "failed-review-session"); err != nil {
		t.Fatal(err)
	}
	for index, edge := range []string{protocol.LifecycleStart, protocol.LifecycleStop} {
		event, err := protocol.NewLifecycleEventEvent(protocol.EventID(fmt.Sprintf("failed-review-life-%d", index)), provider, "failed-review-session", edge)
		if err != nil {
			t.Fatal(err)
		}
		if _, run, err = f.Submit(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := requireWorkflowReviewFeedback(reviewConversationCaller(t, run), run); err != nil {
		t.Fatal("failed result awaiting independent verification requested a chat presentation", err)
	}
	if len(run.ReviewVerifications) != 1 {
		t.Fatal("fixture lacks independent verification of the original failed result", run.Next)
	}
	checks := []string{}
	for _, check := range review.RequiredVerificationChecks() {
		checks = append(checks, "The fixture independently compared "+check+" against the original failed report")
	}
	verification, err := f.PrepareControl(facade.ControlInput{ReviewVerification: &facade.ReviewVerificationInput{Result: 1, Verification: checks, Findings: []protocol.ReviewFindingVerification{}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, run, err = f.SubmitControl(verification); err != nil {
		t.Fatal(err)
	}
	if run.Review.Actions[0].RawResults != 1 || len(run.Review.Actions[0].Unadmitted) != 0 || run.Review.Actions[0].Candidates[0].RawStatus != "FAIL" {
		t.Fatal("independent verification did not admit the original failed result", run.Review.Actions[0])
	}
	streams := reviewConversationCaller(t, run)
	var missing *workflowReviewFeedbackRequired
	if err := requireWorkflowReviewFeedback(streams, run); !errors.As(err, &missing) || !strings.Contains(missing.feedback, "FAIL") || strings.Contains(missing.feedback, "没有待处理意见") {
		t.Fatal("admitted failed result was hidden as an empty PASS", err)
	}
	before := snapshotEngineRunTree(t, root, run.RunID)
	const problem = "The original report returned FAIL without actionable findings."
	const fix = "Retain the failure and its blocking status until the user decides the next step."
	streams = reviewSourceConversationCaller(t, run, workflowReviewFeedbackSources(run), problem+"\n"+fix)
	for _, source := range workflowReviewFeedbackSources(run) {
		streams.presentation = append(streams.presentation, workflowPresentation{Source: source, Problem: problem, Fix: fix})
	}
	if err := requireWorkflowReviewFeedback(streams, run); err != nil {
		t.Fatal("actual failed result could not be explained without fabricating a finding", err)
	}
	current, err := f.Show()
	if err != nil || current.Revision != run.Revision || !reflect.DeepEqual(current.Review, run.Review) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("presentation changed the admitted failed report or recorded a decision", err)
	}
}
