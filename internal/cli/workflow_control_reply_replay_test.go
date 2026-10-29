package cli

import (
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
)

func TestWorkflowOrdinaryDecisionReplayDoesNotRequireNativeFormInput(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, choice := range []string{"resume", "fresh"} {
		t.Run(choice, func(t *testing.T) {
			root, f, run, resume, fresh := workflowRecoveryDecisionFixture(t)
			candidate := resume
			if choice == "fresh" {
				candidate = fresh
			}
			accepted, current, err := f.SubmitControl(candidate, func(any) error { return nil })
			if err != nil || accepted.Status != "ACCEPTED" || accepted.EventID != string(candidate.Event.ID) || current.Revision != run.Revision+1 {
				t.Fatal("ordinary host control did not accept its exact event", accepted, current, err)
			}
			caller := reviewCodeModeCaller(t, current)
			caller.userReply = &workflowUserReply{}
			before := snapshotEngineRunTree(t, root, run.RunID)
			for _, reopen := range []bool{false, true} {
				if reopen {
					f, err = facade.Open(root, run.RunID)
					if err != nil {
						t.Fatal(err)
					}
				}
				decisions, err := f.RecordedUserDecisions(string(candidate.Event.Decide.Request))
				if err != nil || len(decisions) != 0 {
					t.Fatal("ordinary permission was treated as a missing native form reply", decisions, err)
				}
				if restored, err := recoverWorkflowUserReply(caller, f, root, string(candidate.Event.Decide.Request)); err != nil || restored || caller.userReply.RunID != "" {
					t.Fatal("ordinary replay fabricated or required native input", restored, err, caller.userReply)
				}
				replayed, _, err := f.SubmitControl(candidate, func(any) error { t.Fatal("exact replay requested permission"); return nil })
				if err != nil || !reflect.DeepEqual(accepted, replayed) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
					t.Fatal("normal or restarted ordinary replay changed its receipt or state", replayed, err)
				}
			}
		})
	}
}

func TestWorkflowUserExclusiveDecisionWithoutInputRemainsUnavailable(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, control := range []string{"requirement", "review", "recovery abort"} {
		t.Run(control, func(t *testing.T) {
			nativeReviewHome(t)
			var root string
			var f *facade.Facade
			var decision facade.ControlCandidate
			var err error
			switch control {
			case "requirement":
				var request facade.ControlCandidate
				root, f, request = reviewRequirementCandidate(t)
				if _, _, err = f.SubmitUserControl(request, func(any) error { return nil }); err != nil {
					t.Fatal(err)
				}
				decision, err = f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "Original accepted material decision without retained native input"})
			case "review":
				var verification facade.ControlCandidate
				root, f, _, verification = terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
				if _, _, err = f.SubmitControl(verification); err != nil {
					t.Fatal(err)
				}
				decision, err = f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "CONFIRM", Reason: "Original accepted review decision without retained native input"})
			case "recovery abort":
				root, f, _, _, _ = workflowRecoveryDecisionFixture(t)
				decision, err = f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "abort", Reason: "Original accepted abort decision without retained native input"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.SubmitControl(decision, func(any) error { t.Fatal("ordinary permission reached protected control"); return nil }); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") {
				t.Fatal("ordinary permission granted user-exclusive authority", err)
			}
			_, current, err := f.SubmitUserControl(decision, func(any) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			f, err = facade.Open(root, current.RunID)
			if err != nil {
				t.Fatal(err)
			}
			decisions, err := f.RecordedUserDecisions(string(decision.Event.Decide.Request))
			if err != nil || len(decisions) != 1 || decisions[0].UserInput != nil || decisions[0].EventID != string(decision.Event.ID) {
				t.Fatal("protected missing input was skipped or invented", decisions, err)
			}
			if control != "recovery abort" {
				caller := reviewCodeModeCaller(t, current)
				caller.userReply = &workflowUserReply{}
				before := snapshotEngineRunTree(t, root, current.RunID)
				if restored, err := recoverWorkflowUserReply(caller, f, root, string(decision.Event.Decide.Request)); restored || err == nil || !strings.Contains(err.Error(), "USER_INPUT_UNAVAILABLE") || caller.userReply.RunID != "" || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
					t.Fatal("protected historical native input was guessed delivered", restored, err, caller.userReply)
				}
			}
		})
	}
}
