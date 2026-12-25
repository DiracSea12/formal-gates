package cli

import (
	"context"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestWorkflowInteractionWaitsForOriginalDecisionAdmission(t *testing.T) {
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSource(t, false, true, startNativeReviewRun, []review.Finding{
		{Title: "保留原说明", Severity: "P2", Message: "Retain the original note with the group.", ActualError: "说明尚未送达。", DeferralImpact: "无法查阅原说明。", SuggestedChange: "连同原回复交付说明。"},
		{Title: "保留原组", Severity: "P3", Message: "Keep the original group bound to its form.", ActualError: "原组尚未处置。", DeferralImpact: "无法继续原决定。", SuggestedChange: "沿原表单接纳原组。"},
	})
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	response := &workflowResponse{ctx: ctx, replies: make(chan workflowOutcome, 1)}
	streams := reviewCodeModeCaller(t, run)
	streams.Context, streams.replyRoot, streams.consumerResponse = ctx, root, response
	const note = "  原决定附说明。\n无需解释即可继续  "
	streams.nativeForm = func(value any) error {
		form, ok := value.(*harness.Form)
		if !ok {
			t.Fatal("original review did not use its form")
		}
		form.Action, form.Content = "accept", mustJSON(t, map[string]string{"note": note})
		return nil
	}
	showDecisionBody(t, &streams, f, run)
	session := workflowSession(streams, f)
	interact := session.Interact
	prepared, release, stopped := make(chan error, 1), make(chan struct{}), make(chan struct{})
	session.Interact = func(ctx context.Context, owner *app.Application, current app.Run, hold func()) (bool, error) {
		changed, err := interact(ctx, owner, current, hold)
		prepared <- err
		select {
		case <-release:
		case <-ctx.Done():
		}
		return changed, err
	}
	go func() { defer close(stopped); _, _ = f.AdmitAndAdvance(ctx, session) }()
	t.Cleanup(func() { cancel(); <-stopped })
	select {
	case err := <-prepared:
		if err != nil || ctx.Err() != nil {
			t.Fatal("original form did not complete its decision", err, ctx.Err())
		}
	case <-ctx.Done():
		t.Fatal("original reply was not prepared", ctx.Err())
	}
	select {
	case reply := <-response.replies:
		t.Fatal("drive answered before the original interaction settled", reply.result.Boundary, reply.err)
	default:
	}
	close(release)
	select {
	case reply := <-response.replies:
		if reply.err != nil || reply.result.Boundary == workflowUserReplyBoundary || reply.result.UserReply == nil || reply.result.UserReply.Reason != note || !reply.result.UserReply.Accepted || len(userDecisions(reply.result.Run)) != 0 {
			t.Fatal("original answer and admission were not delivered together", reply.result.Boundary, reply.result.Feedback, reply.err)
		}
	case <-ctx.Done():
		t.Fatal("original diagnostic did not reach its response", ctx.Err())
	}
}
