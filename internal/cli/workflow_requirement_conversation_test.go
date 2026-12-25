package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestFurtherRedoOfAdoptedFindingUsesConversationWithoutNativeForm(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, pending := range []bool{false, true} {
		name := "complete revision"
		if pending {
			name = "pending revision"
		}
		t.Run(name, func(t *testing.T) {
			root, f, candidate := reviewRequirementCandidate(t)
			if required, err := f.UserControlRequired(candidate); err != nil || !required {
				t.Fatal("a redo the finding does not require skipped the user's decision", err)
			}
			if pending {
				candidate.Event.Request.Adoption = nil
				_, run, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				if offers, err := f.PrepareControlDecisionGroup(run, nil, app.DecisionNativeForm); err != nil || len(offers) != 0 {
					t.Fatal("consumer routed the adopted revision to a native form", err)
				}
				candidate, err = f.PrepareCurrentControl(app.ControlInput{Ask: 1, Choice: "proceed", Reason: "用户在对话中同意重新确认路线。"})
				if err != nil {
					t.Fatal(err)
				}
			}
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: func(any) error {
				t.Fatal("conversation decision opened a native form")
				return nil
			}}
			accepted, _, err := submitSavedControl(streams, f, candidate, "", true)
			if err != nil || accepted.Confirmation != "conversation" {
				t.Fatal("explicit chat decision was not accepted", accepted, err)
			}
			before := snapshotEngineRunTree(t, root, candidate.Run.RunID)
			replay, _, err := submitSavedControl(streams, f, candidate, "", true)
			if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, candidate.Run.RunID)) {
				t.Fatal("replayed chat decision changed its receipt or run", err)
			}
		})
	}
}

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
	confirm := func(any) error {
		forms++
		return nil
	}
	call := func(candidate app.ControlCandidate) {
		t.Helper()
		_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
		if err != nil {
			t.Fatal(err)
		}
		_, err = callConfirmationTool("confirm_conversation", mustJSON(t, map[string]any{"root": root, "candidate": position}), IO{Application: testDependencies(), Services: testExecutionServices()}, confirm, root, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	edit := []string{"edit", "--root", root, "--run", "1", "--item", "1", "--requirement", "The engine keeps the run binding and accepts the revised input."}
	if code, err := runRequirement(edit, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}); code == 0 || err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL") {
		t.Fatal("frozen requirement was edited without a requirement change", code, err)
	}
	if body, err := os.ReadFile(path); err != nil || !bytes.Equal(beforeDocument, body) {
		t.Fatal("rejected edit changed the frozen requirement", err)
	}
	request, err := f.PrepareCurrentControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	call(request)
	frozen, err := f.Show()
	if err != nil || frozen.Revision != original.Revision+1 || len(frozen.PendingAsks) != 1 || frozen.PendingAsks[0].Control != workflow.ControlRequestRequirementChange {
		t.Fatal("the user's request did not freeze the original run", frozen.PendingAsks, err)
	}
	if body, err := os.ReadFile(path); err != nil || !bytes.Equal(beforeDocument, body) {
		t.Fatal("freezing edited the requirement", err)
	}
	var output, diagnostics bytes.Buffer
	if code, err := runRequirement(edit, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); err != nil || code != 0 {
		t.Fatal("could not edit the same formal requirement", code, err, diagnostics.String())
	}
	changed, err := os.ReadFile(path)
	if err != nil || bytes.Equal(changed, beforeDocument) || !strings.Contains(string(changed), "accepts the revised input") {
		t.Fatal("requirement edit lost its user's change", err)
	}
	work := make([]app.WorkChoice, len(frozen.RequirementWork))
	for i := range work {
		work[i] = app.WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The user chose to retain this work."}
	}
	input := app.ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: 1, Requirement: &app.RequirementChangeInput{
		Classification: workflow.RequirementClassificationChanged,
		Work:           work,
		Impact:         workflow.RequirementImpact{ChangedItems: []string{"The accepted input changes."}, CarryReasons: []string{"Existing work remains applicable."}},
	}}
	packageCandidate, err := f.PrepareCurrentControl(input)
	if err != nil {
		t.Fatal(err)
	}
	// The chat decision on the complete revision is one submission: the
	// program binds the package to the open barrier and adopts it.
	call(packageCandidate)
	updated, err := f.Show()
	if err != nil || updated.Review.RequirementRevision != packageCandidate.Intake.Revision || len(updated.PendingAsks) != 0 {
		t.Fatal("conversation decision did not accept the exact new requirement", err)
	}
	if forms != 0 {
		t.Fatalf("conversation requested %d native forms", forms)
	}
	if _, recorded, err := f.RecordedControl(packageCandidate); err != nil || !recorded {
		t.Fatal("requirement revision lost its original event", err)
	}
	if native, err := recordedUserDecision(f, frozen.PendingAsks[0].RequestID); err != nil || native != nil {
		t.Fatal("conversation decision was recorded as a native response", native, err)
	}
	beforeReplay := snapshotEngineRunTree(t, root, updated.RunID)
	call(packageCandidate)
	if after := snapshotEngineRunTree(t, root, updated.RunID); !reflect.DeepEqual(beforeReplay, after) {
		t.Fatal("replaying the accepted conversation decision changed its facts")
	}
}

func TestRunCancellationUsesTheOriginalConversationDecision(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "The user cancelled this run."})
	if err != nil {
		t.Fatal(err)
	}
	position, err := app.SaveOriginalControlCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	if current := workflowReviewFixture(t, f, root, workflowSerialPlan()); current.Revision <= candidate.Run.Revision {
		t.Fatal("the accepted review did not advance the original run")
	}
	_, err = callConfirmationTool("confirm_conversation", mustJSON(t, map[string]any{"root": root, "candidate": position}), IO{Application: testDependencies(), Services: testExecutionServices()}, func(any) error {
		t.Fatal("run cancellation requested a native form")
		return nil
	}, root, "")
	if err != nil {
		t.Fatal("chat cancellation was not accepted", err)
	}
	accepted, recorded, err := f.RecordedControl(candidate)
	if err != nil || !recorded || accepted.EventID != string(candidate.Event.ID) {
		t.Fatal("cancellation lost its original event", accepted, err)
	}
}

func TestPlanDecisionRequiresUserDisposition(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &plan.TopologyDecision{Decision: "no-split"})
	candidate := workflowPlanDecisionFixture(t, f)
	before := snapshotEngineRunTree(t, root, candidate.Run.RunID)
	if _, _, err := f.SubmitConversationControl(host.Call{}, candidate); err == nil {
		t.Fatal("chat approval replaced the plan's protected disposition")
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, candidate.Run.RunID)) {
		t.Fatal("rejected chat approval changed the plan")
	}
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil || !run.FlowProgress.PlanConfirmed || !run.Review.RouteConfirmed || len(run.PendingAsks) != 0 {
		t.Fatal("one disposition did not confirm plan and route", err)
	}
}

func TestPlanDispositionWaitsForConcurrentConfigurationSave(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	workflowTopologyFixture(t, f, root, &plan.TopologyDecision{Decision: "no-split", Note: "Keep the reviewed responsibilities together"})
	if requested, err := f.RequestWorkflowChoice(); err != nil || requested {
		t.Fatal("route request was not published", err)
	}
	candidate := workflowPlanDecisionFixture(t, f)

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
		_, _, err := submitCLIControlWithHost(t, f, candidate)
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
		if err == nil || !strings.Contains(err.Error(), "保存配置已变化") {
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
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "proceed", Reason: "The user requested this reset."})
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, pending.RunID)
	_, _, err = f.SubmitUserControl(host.Call{}, candidate, func(any) error {
		_, err := settings.EditConfiguration(root, home, "project", candidate.Run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
			empty := []string{}
			configuration.Gates = &empty
			return nil
		})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "保存配置已变化") {
		t.Fatal("the original user confirmation accepted a changed configuration", err)
	}
	if after := snapshotEngineRunTree(t, root, pending.RunID); !reflect.DeepEqual(before, after) {
		t.Fatal("a stale user confirmation changed the workflow")
	}
}

func TestConversationRoutesCompletedNodeDecisionToOriginalUserWindow(t *testing.T) {
	for _, choice := range []string{"accept", "reject", "empty-action", "dismiss"} {
		t.Run(choice, func(t *testing.T) {
			nativeReviewHome(t)
			root := t.TempDir()
			f := startAdmittedEngineRun(t, root)
			request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlReset})
			if err != nil {
				t.Fatal(err)
			}
			_, pending, err := f.SubmitConversationControl(host.Call{}, request)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "proceed", Reason: "The user requested the original reset."})
			if err != nil {
				t.Fatal(err)
			}
			_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, pending.RunID, "control"), candidate)
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, pending.RunID)
			forms := 0
			form := func(value any) error {
				forms++
				actual := value.(*harness.Form)
				if !strings.HasPrefix(actual.Message, "重置流程\n") || !strings.Contains(actual.Message, "清理当前进度，重新确认需求后继续。") || len(actual.RequestedSchema["properties"].(map[string]any)) != 1 {
					t.Fatal("window lost its operation, adopted effects or optional note", actual.Message, actual.RequestedSchema)
				}
				switch choice {
				case "empty-action":
					actual.Content = mustJSON(t, map[string]string{})
				case "dismiss":
					actual.Action, actual.UnacceptedContent = "cancel", mustJSON(t, map[string]string{})
					return errors.New("native confirmation cancel")
				case "reject":
					actual.Action, actual.UnacceptedContent = "decline", mustJSON(t, map[string]string{"reason": "先不重置"})
					return errors.New("native confirmation decline")
				default:
					actual.Action, actual.Content = "accept", mustJSON(t, map[string]string{})
				}
				return nil
			}
			arguments := map[string]any{"root": root, "candidate": position}
			caller := IO{Application: testDependencies(), Services: testExecutionServices(), nativeCall: intakeFixtureCaller(t)}
			result, err := callConfirmationTool("confirm_conversation", mustJSON(t, arguments), caller, form, root, "")
			shown, ok := result.(harness.MCPToolResult)
			if err != nil || !ok || forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, pending.RunID)) {
				t.Fatal("the original effects did not return to chat before the window", result, err)
			}
			for _, effects := range [][]string{candidate.Reset.Preserve, candidate.Reset.Clear} {
				if !strings.Contains(quotedText(shown.Text), strings.Join(effects, "；")) {
					t.Fatal("the original reset scope was missing from the displayed body", shown.Text)
				}
			}
			if deliveries := shown.Program.(workflowHostFacts).FeedbackDeliveries; len(deliveries) != 1 || len(deliveries[0].FeedbackSources) != 1 {
				t.Fatal("window lost the original prepared source", deliveries)
			}
			recordConfirmationProof(t, pending, *caller.nativeCall, "confirm_conversation", shown.Text)
			decided, err := callConfirmationTool("confirm_conversation", mustJSON(t, arguments), caller, form, root, "")
			if forms != 1 {
				t.Fatal("the real user window did not open exactly once", forms, err)
			}
			if choice == "reject" {
				// Rejecting settles the Ask with its keep-current option and
				// returns the user's note to the agent.
				current, showErr := f.Show()
				if err != nil || showErr != nil || len(current.PendingAsks) != 0 || current.Status != "ACTIVE" || !strings.Contains(decided.(harness.MCPToolResult).Text, "先不重置") {
					t.Fatal("the user's rejection did not keep the current run", err, showErr)
				}
				return
			}
			if choice != "accept" {
				reply, replyErr := pendingWorkflowUserReply(f, root, pending.RunID)
				after := snapshotEngineRunTree(t, root, pending.RunID)
				directory := filepath.Join("native", workflowRepliesPayload) + string(filepath.Separator)
				for path := range after {
					if _, existed := before[path]; !existed && strings.HasPrefix(path, directory) {
						delete(after, path)
					}
				}
				if err == nil || replyErr != nil || reply == nil || reply.Accepted || reply.RequestID != pending.PendingAsks[0].RequestID || reply.Content != "{}" || !reflect.DeepEqual(before, after) {
					t.Fatal("user cancellation changed the pending operation or lost its original reply", err, reply, replyErr)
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
