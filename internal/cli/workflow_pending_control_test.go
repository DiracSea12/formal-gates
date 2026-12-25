package cli

import (
	"context"
	"formal-gates/internal/host"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestWorkflowResumesSoleContinuationToCompletedNode(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, _, verification := terminalReviewSourceFixture(t, true, false, startNativeReviewRepository)
	_, completed, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	node := slices.IndexFunc(completed.BusinessNodes, func(node workflow.BusinessNode) bool {
		return node.Kind == "product-review"
	}) + 1
	proposed, err := f.PrepareCurrentControl(app.ControlInput{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	eligible, err := f.ConversationControlEligible(proposed)
	if err != nil || eligible {
		t.Fatal("fixture does not reopen a completed review", eligible, err)
	}
	proposed.Event.Request.Adoption = nil
	_, run, err := f.SubmitConversationControl(host.Call{}, proposed)
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlContinueNode {
		t.Fatal("the original continuation request is not the sole pending action", run.PendingAsks, err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewCodeModeCaller(t, run)
	streams.replyRoot = root
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		if !form.IsConfirmation() || !strings.HasPrefix(form.Message, "确认继续节点") {
			t.Fatal("the continuation did not use its original dedicated form", form.Message)
		}
		form.Action = "decline"
		form.UnacceptedContent = mustJSON(t, map[string]string{"reason": "保留已完成的产品审"})
		return nil
	}
	showDecisionBody(t, &streams, reopened, run)
	_, err = consumeWorkflow(streams, reopened, root, run.RunID)
	decision, readErr := recordedUserDecision(reopened, run.PendingAsks[0].RequestID)
	if err != nil || forms != 1 || readErr != nil || decision == nil || decision.Choice != "decline" ||
		decision.UserInput == nil || decision.UserInput.Text != "保留已完成的产品审" {
		t.Fatal("reopened continuation lost its original keep decision", forms, err, decision, readErr)
	}
}

func TestWorkflowResumesSoleRequestedReset(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, response := range []string{"accept", "decline", "cancel", "disconnect after answer"} {
		t.Run(response, func(t *testing.T) {
			root, f, _, verification := terminalReviewSourceFixture(t, true, false, startReviewCodeModeRun)
			if _, _, err := f.SubmitControl(host.Call{}, verification, nil); err != nil {
				t.Fatal(err)
			}
			request, err := f.PrepareCurrentControl(app.ControlInput{Request: workflow.ControlReset})
			if err != nil {
				t.Fatal(err)
			}
			accepted, run, err := f.SubmitConversationControl(host.Call{}, request)
			if err != nil || accepted.Status != "ACCEPTED" || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlReset {
				t.Fatal("fixture did not admit the sole original Reset request", accepted, run.PendingAsks, err)
			}
			reopened, err := testDependencies().Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			ask := run.PendingAsks[0]
			const note = "  原样保留这一句  "
			forms := 0
			streams := reviewCodeModeCaller(t, run)
			streams.replyRoot = root
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				if !form.IsConfirmation() || !strings.HasPrefix(form.Message, "重置流程") {
					t.Fatal("original reset was not presented in its dedicated form", form.Message)
				}
				answer := mustJSON(t, map[string]string{"reason": note})
				switch response {
				case "cancel", "decline":
					form.Action, form.UnacceptedContent = response, answer
				default:
					form.Action, form.Content = "accept", answer
				}
				if response == "disconnect after answer" {
					return context.Canceled
				}
				return nil
			}
			body := showDecisionBody(t, &streams, reopened, run)
			if !strings.Contains(body, "保留：") || !strings.Contains(body, "清理：") {
				t.Fatal("window was prepared without the original reset scope", body)
			}
			value, consumeErr := consumeWorkflow(streams, reopened, root, run.RunID)
			if forms != 1 {
				t.Fatal("one original request did not reach exactly one native form", forms, value.Boundary, consumeErr)
			}
			if response == "cancel" || response == "disconnect after answer" {
				current, err := reopened.Show()
				if err != nil || current.Revision != run.Revision || !reflect.DeepEqual(current.PendingAsks, run.PendingAsks) {
					t.Fatal("an unsubmitted answer changed the pending request", current.PendingAsks, err)
				}
				reply, err := pendingWorkflowUserReply(reopened, root, run.RunID)
				if err != nil || reply == nil || reply.Accepted || reply.RequestID != ask.RequestID || reply.Reason != note ||
					(reply.Control != nil) != (response == "disconnect after answer") {
					t.Fatal("unsubmitted answer did not keep the exact original response", reply, err)
				}
				if response == "cancel" {
					return
				}
				fresh, err := testDependencies().Open(root, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				streams.nativeForm = func(any) error { t.Fatal("reconnect asked again after the original reply arrived"); return nil }
				value, consumeErr = consumeWorkflow(streams, fresh, root, run.RunID)
			}
			decision, err := recordedUserDecision(reopened, ask.RequestID)
			want := workflow.AskOptionID("proceed")
			if response == "decline" {
				want = "decline"
			}
			if consumeErr != nil || err != nil || decision == nil || decision.Choice != want ||
				decision.UserInput == nil || decision.UserInput.Text != note || decision.UserInput.ContentDigest == "" {
				t.Fatal("the exact native response was not accepted as the original Ask's decision", value.Boundary, consumeErr, decision, err)
			}
			streams.nativeForm = func(any) error { t.Fatal("settled original request reopened"); return nil }
			if _, err := consumeWorkflow(streams, reopened, root, run.RunID); err != nil {
				t.Fatal("settled request could not be resumed", err)
			}
			again, err := recordedUserDecision(reopened, ask.RequestID)
			if err != nil || !reflect.DeepEqual(decision, again) {
				t.Fatal("original decision changed after a repeat call", decision, again, err)
			}
		})
	}
}
