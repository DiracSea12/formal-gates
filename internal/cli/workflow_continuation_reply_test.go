package cli

import (
	"context"
	"errors"
	"formal-gates/internal/host"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestNativeContinuationReplySurvivesUnrelatedControl(t *testing.T) {
	for _, name := range []string{"while window is open", "after reconnect"} {
		t.Run(name, func(t *testing.T) {
			nativeReviewHome(t)
			root, f, _, verification := terminalReviewSourceFixture(t, true, true, startNativeReviewRun)
			_, run, err := f.SubmitControl(host.Call{}, verification, nil)
			if err != nil {
				t.Fatal(err)
			}
			assertNativeReviewConfiguredRoute(t, run)
			index := slices.IndexFunc(run.BusinessNodes, func(n workflow.BusinessNode) bool { return n.Kind == "product-review" }) + 1
			candidate, err := f.PrepareControl(app.ControlInput{Node: index, Reason: "Reopen the completed review."})
			if err != nil {
				t.Fatal(err)
			}
			advanceUnrelated := func() {
				other, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
				if err != nil {
					t.Fatal(err)
				}
				other.Event.Request.Adoption = nil
				_, run, err = f.SubmitConversationControl(host.Call{}, other)
				if err != nil || run.Revision <= candidate.Run.Revision {
					t.Fatal("independent control did not advance the run", run.Revision, err)
				}
			}
			initial := reviewCodeModeCaller(t, candidate.Run)
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			initial.Context, initial.userReply = ctx, &workflowUserReply{}
			reconnect := name == "after reconnect"
			windows := 0
			const reason = "  本人要求重开原审查。\n"
			body := mustJSON(t, map[string]string{"reason": reason})
			initial.nativeForm = func(value any) error {
				windows++
				form := value.(*harness.Form)
				if !form.IsConfirmation() {
					t.Fatal("completed node did not use its native confirmation")
				}
				if reconnect {
					disconnect()
				} else {
					advanceUnrelated()
				}
				form.Action, form.Content = "accept", body
				return nil
			}
			publishFixtureConfirmation(t, &initial, candidate.Run, "confirm_control", func(preview IO) error {
				_, _, err := submitSavedControl(preview, f, candidate, "", false)
				return err
			})
			_, _, err = submitSavedControl(initial, f, candidate, "", false)
			if reconnect {
				if !errors.Is(err, context.Canceled) {
					t.Fatal("original answer did not survive the disconnect boundary", err)
				}
				pending, err := pendingWorkflowUserReply(f, root, run.RunID)
				if err != nil || pending == nil || pending.Control == nil || pending.Accepted {
					t.Fatal("original answer was not saved before the commit", pending, err)
				}
				advanceUnrelated()
				f, err = testDependencies().Open(root, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				caller := replyRetryCaller(t, run)
				caller.nativeConfirmation = func(context.Context, string, any) error {
					t.Fatal("saved answer was repeated in another window")
					return nil
				}
				changed, err := workflowSession(caller, f).Interact(context.Background(), f, run, func() {})
				if err != nil || !changed {
					t.Fatal("reconnected original caller did not complete its answer", changed, err)
				}
			} else if err != nil {
				t.Fatal("original window lost its answer after an independent commit", err)
			}
			receipt, err := recordedUserDecision(f, string(candidate.Event.ID))
			if err != nil || windows != 1 || receipt == nil || receipt.Choice != "approve" || receipt.UserInput == nil ||
				receipt.UserInput.Session != feedbackParent || receipt.UserInput.Action != "accept" || receipt.UserInput.Text != reason ||
				receipt.UserInput.ContentDigest != definition.Digest(body) {
				t.Fatal("decision did not retain the original native result", windows, receipt, err)
			}
			original, accepted, err := f.RecordedControl(candidate)
			if err != nil || !accepted || original.RequestID != receipt.RequestID || original.EventID != string(candidate.Event.ID) {
				t.Fatal("receipt no longer belongs to the exact displayed candidate", original, accepted, err)
			}
			before := snapshotEngineRunTree(t, root, run.RunID)
			replay := initial
			replay.Context, replay.userReply = context.Background(), &workflowUserReply{}
			replayed, _, err := submitSavedControl(replay, f, candidate, "", false)
			after := snapshotEngineRunTree(t, root, run.RunID)
			if err != nil || !reflect.DeepEqual(original, replayed) || windows != 1 || !reflect.DeepEqual(before, after) {
				t.Fatal("same receipt was applied or asked for again", replayed, windows, err)
			}
		})
	}
}
