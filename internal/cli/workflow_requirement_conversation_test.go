package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
)

func TestRequirementChangeUsesConversationAcrossTheOriginalBarrier(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	original, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "requirements.md")
	beforeDocument, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	forms := 0
	confirm := func(any) error { forms++; return nil }
	call := func(candidate facade.ControlCandidate) {
		t.Helper()
		position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
		if err != nil {
			t.Fatal(err)
		}
		_, err = callConfirmationTool("confirm_conversation", mustJSON(t, map[string]any{"root": root, "candidate": position}), IO{}, confirm, root, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	request, err := f.PrepareCurrentControl(facade.ControlInput{Request: protocol.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	call(request)
	frozen, err := f.Show()
	if err != nil || frozen.Revision != original.Revision+1 || len(frozen.PendingAsks) != 1 || frozen.PendingAsks[0].Control != protocol.ControlRequestRequirementChange {
		t.Fatal("the user's request did not freeze the original run", frozen.PendingAsks, err)
	}
	if body, err := os.ReadFile(path); err != nil || !bytes.Equal(beforeDocument, body) {
		t.Fatal("freezing edited the requirement", err)
	}
	var output, diagnostics bytes.Buffer
	if code, err := runRequirement([]string{"edit", "--root", root, "--run", "1", "--item", "1", "--requirement", "The engine keeps the run binding and accepts the revised input."}, IO{Stdout: &output, Stderr: &diagnostics}); err != nil || code != 0 {
		t.Fatal("could not edit the same formal requirement", code, err, diagnostics.String())
	}
	changed, err := os.ReadFile(path)
	if err != nil || bytes.Equal(changed, beforeDocument) || !strings.Contains(string(changed), "accepts the revised input") {
		t.Fatal("requirement edit lost its user's change", err)
	}
	work := make([]facade.WorkChoice, len(frozen.RequirementWork))
	for i := range work {
		work[i] = facade.WorkChoice{Disposition: protocol.RequirementWorkCarry, Reason: "The user chose to retain this work."}
	}
	input := facade.ControlInput{Request: protocol.ControlRequestRequirementChange, Ask: 1, Requirement: &facade.RequirementChangeInput{
		Classification: protocol.RequirementClassificationChanged,
		Work:           work,
		Impact:         protocol.RequirementImpact{ChangedItems: []string{"The accepted input changes."}, CarryReasons: []string{"Existing work remains applicable."}},
	}}
	packageCandidate, err := f.PrepareCurrentControl(input)
	if err != nil {
		t.Fatal(err)
	}
	call(packageCandidate)
	bound, err := f.Show()
	if err != nil || bound.Revision != frozen.Revision+1 || bound.PendingRequirementAsk == nil || bound.PendingRequirementAsk.Package == nil || bound.Review.RequirementRevision != original.Review.RequirementRevision {
		t.Fatal("preparing the new package applied a decision", err)
	}
	decision, err := f.PrepareCurrentControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "The user confirms the changed requirement and the affected work choices."})
	if err != nil {
		t.Fatal(err)
	}
	call(decision)
	updated, err := f.Show()
	if err != nil || updated.Review.RequirementRevision != decision.Intake.Revision || len(updated.PendingAsks) != 0 {
		t.Fatal("conversation decision did not accept the exact new requirement", err)
	}
	if forms != 0 {
		t.Fatalf("conversation requested %d native forms", forms)
	}
	accepted, recorded, err := f.RecordedControl(decision)
	if err != nil || !recorded || accepted.Confirmation != "conversation" {
		t.Fatal("requirement decision did not retain its actual conversation source", accepted, err)
	}
	decisions, err := f.RecordedUserDecisions(string(decision.Event.Decide.Request))
	if err != nil || len(decisions) != 0 {
		t.Fatal("conversation decision was mistaken for a missing native response", decisions, err)
	}
	beforeReplay := snapshotEngineRunTree(t, root, updated.RunID)
	call(decision)
	if after := snapshotEngineRunTree(t, root, updated.RunID); !reflect.DeepEqual(beforeReplay, after) {
		t.Fatal("replaying the accepted conversation decision changed its facts")
	}
}

func TestRunCancellationUsesTheOriginalConversationDecision(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	for _, input := range []facade.ControlInput{{Request: protocol.ControlAbort}, {Ask: 1, Choice: "abort", Reason: "The user cancelled this run."}} {
		candidate, err := f.PrepareControl(input)
		if err != nil {
			t.Fatal(err)
		}
		position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
		if err != nil {
			t.Fatal(err)
		}
		_, err = callConfirmationTool("confirm_conversation", mustJSON(t, map[string]any{"root": root, "candidate": position}), IO{}, func(any) error {
			t.Fatal("run cancellation requested a native form")
			return nil
		}, root, "")
		if err != nil {
			t.Fatal("chat cancellation was not accepted", err)
		}
		accepted, recorded, err := f.RecordedControl(candidate)
		if err != nil || !recorded || candidate.Event.Decide != nil && accepted.Confirmation != "conversation" {
			t.Fatal("cancellation lost its original event or conversation source", accepted, err)
		}
	}
}

func TestDevelopmentPlanCanBeConfirmedInConversation(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || !requested {
		t.Fatal("route request was not published", err)
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "The user confirms this development plan."})
	if err != nil || candidate.DevelopmentPlan == nil {
		t.Fatal("original development plan is unavailable", err)
	}
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	_, err = callConfirmationTool("confirm_conversation", mustJSON(t, map[string]any{"root": root, "candidate": position}), IO{}, func(any) error {
		t.Fatal("development plan requested a native form")
		return nil
	}, root, "")
	if err != nil {
		t.Fatal(err)
	}
	accepted, recorded, err := f.RecordedControl(candidate)
	if err != nil || !recorded || accepted.Confirmation != "conversation" {
		t.Fatal("confirmed plan lost the conversation source", accepted, err)
	}
}

func TestConversationPlanWaitsForConcurrentConfigurationSave(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &protocol.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || !requested {
		t.Fatal("route request was not published", err)
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "approve", Reason: "The user confirms this plan and current configuration."})
	if err != nil || candidate.Event.Decide.Review == nil || candidate.Event.Decide.Review.Route == nil || len(candidate.Event.Decide.Review.Route.Selected) == 0 {
		t.Fatal("fixture needs a selected route", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, candidate.Run.RunID)
	entered, release := make(chan struct{}), make(chan struct{})
	written := make(chan error, 1)
	go func() {
		_, err := settings.EditConfiguration(root, home, "project", candidate.Run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
			close(entered)
			<-release
			empty := []string{}
			configuration.Gates = &empty
			return nil
		})
		written <- err
	}()
	select {
	case <-entered:
	case err := <-written:
		t.Fatal("configuration save did not enter its locked window", err)
	case <-time.After(5 * time.Second):
		t.Fatal("configuration save did not start")
	}
	result := make(chan error, 1)
	go func() {
		_, _, err := f.SubmitConversationControl(candidate)
		result <- err
	}()
	select {
	case err := <-result:
		close(release)
		t.Fatal("decision did not wait for the in-progress configuration save", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-written; err != nil {
		t.Fatal("configuration save failed", err)
	}
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "configuration changed") {
			t.Fatal("old plan was accepted after the configuration changed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("plan confirmation deadlocked with configuration save")
	}
	if after := snapshotEngineRunTree(t, root, candidate.Run.RunID); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected stale configuration changed the workflow")
	}
}

func TestUserWindowRejectsConfigurationChangedDuringConfirmation(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "The user requested this reset."})
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, pending.RunID)
	_, _, err = f.SubmitUserControl(candidate, func(any) error {
		_, err := settings.EditConfiguration(root, home, "project", candidate.Run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
			empty := []string{}
			configuration.Gates = &empty
			return nil
		})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "configuration changed") {
		t.Fatal("the original user confirmation accepted a changed configuration", err)
	}
	if after := snapshotEngineRunTree(t, root, pending.RunID); !reflect.DeepEqual(before, after) {
		t.Fatal("a stale user confirmation changed the workflow")
	}
}

func TestConversationRoutesCompletedNodeDecisionToOriginalUserWindow(t *testing.T) {
	for _, choice := range []string{"confirm", "cancel", "empty-action", "dismiss"} {
		t.Run(choice, func(t *testing.T) {
			nativeReviewHome(t)
			root := t.TempDir()
			f := startAdmittedEngineRun(t, root)
			request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlReset})
			if err != nil {
				t.Fatal(err)
			}
			_, pending, err := f.SubmitConversationControl(request)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "The user requested the original reset."})
			if err != nil {
				t.Fatal(err)
			}
			position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, pending.RunID, "control"), candidate)
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, pending.RunID)
			forms := 0
			form := func(value any) error {
				forms++
				actual := value.(*harness.Form)
				if !strings.Contains(actual.Message, "清理") || !strings.Contains(actual.Message, "保留") {
					t.Fatal("window omitted the original reset effects", actual.Message)
				}
				switch choice {
				case "empty-action":
					actual.Content = mustJSON(t, map[string]string{"choice": "confirm"})
				case "dismiss":
					actual.Action, actual.Content = "cancel", mustJSON(t, map[string]string{"choice": "confirm"})
				default:
					actual.Action, actual.Content = "accept", mustJSON(t, map[string]string{"choice": choice})
				}
				return nil
			}
			arguments := map[string]any{"root": root, "candidate": position}
			view, err := callConfirmationTool("confirm_conversation", mustJSON(t, arguments), IO{}, form, root, "")
			feedback, ok := view.(map[string]any)
			if err != nil || !ok || feedback["boundary"] != "HOST_FEEDBACK" || forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, pending.RunID)) {
				t.Fatal("the original effects did not return to chat before the window", view, err)
			}
			arguments["presentation"] = []workflowPresentation{{Source: workflowControlFeedbackSource(candidate, false)}}
			_, err = callConfirmationTool("confirm_conversation", mustJSON(t, arguments), IO{}, form, root, "")
			if forms != 1 {
				t.Fatal("the real user window did not open exactly once", forms, err)
			}
			if choice != "confirm" {
				if err == nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, pending.RunID)) {
					t.Fatal("user cancellation changed the pending operation", err)
				}
				return
			}
			if err != nil {
				t.Fatal("the native confirmation was not accepted", err)
			}
			current, err := f.Show()
			if err != nil || current.Revision <= pending.Revision {
				t.Fatal("the user's native decision did not reach the original run", err)
			}
		})
	}
}
