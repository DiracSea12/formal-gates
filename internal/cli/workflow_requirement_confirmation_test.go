package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

// reviewRequirementCandidate confirms the route again, which the adopted finding
// does not require, so the revision still needs the user's own decision.
func reviewRequirementCandidate(t *testing.T) (string, *app.Application, app.ControlCandidate) {
	t.Helper()
	return reviewRequirementCandidateClassified(t, startOwnedNativeReviewRun, true, workflow.RequirementClassificationChanged, []string{"route"})
}

// The requirement fixtures' submitting conversation is the run's owner, so
// its submission records no additional controller.
func startOwnedNativeReviewRun(t *testing.T, root string) *app.Application {
	t.Helper()
	return startAdmittedEngineRunForOwner(t, root, host.Claude, app.OwnerBinding{Session: feedbackParent}, []string{"codex"})
}

func reviewRequirementCandidateInRepository(t *testing.T) (string, *app.Application, app.ControlCandidate) {
	t.Helper()
	return reviewRequirementCandidateClassified(t, startNativeReviewRepository, true, workflow.RequirementClassificationChanged, []string{"route"})
}

func reviewRequirementCandidateBeforeTechnicalReview(t *testing.T) (string, *app.Application, app.ControlCandidate) {
	t.Helper()
	return reviewRequirementCandidateClassified(t, startNativeReviewRepository, false, workflow.RequirementClassificationChanged, []string{"route"})
}

func reviewRequirementCandidateClassified(t *testing.T, start func(*testing.T, string) *app.Application, reviewOnly bool, classification string, redo []string, findings ...review.Finding) (string, *app.Application, app.ControlCandidate) {
	t.Helper()
	root, f, _, verification := terminalReviewSource(t, false, reviewOnly, start, findings)
	if _, _, err := f.SubmitControl(host.Call{}, verification, nil); err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "CONFIRM", Reason: "Accept the original documentation concern"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = f.SubmitUserControl(host.Call{}, decision, func(any) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "requirements.md")
	mustWriteCLI(t, path, cliStructuredRequirement("Engine entries preserve the authoritative run binding and reject legacy writes.")+"\n## 方案\n\nUse the engine namespace and its public entry points; legacy write commands must reject this run.\nClarify the documented command detail.\n")
	statement := app.RevisionStatement{Change: "Documented command explanation"}
	if len(findings) == 0 {
		changed := classification == workflow.RequirementClassificationChanged
		statement.MeaningChanged = &changed
		if changed {
			statement.Meaning, statement.Points = "The documented command explanation is now part of the requirement", []string{"AC-001"}
		}
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &app.RequirementChangeInput{Redo: redo, Revisions: []app.RevisionStatement{statement}}})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Intake == nil || len(candidate.ReviewDelta) == 0 {
		t.Fatal("fixture lost the original review material package")
	}
	return root, f, candidate
}

// Carrying out the finding the user adopted in the window is not asked again,
// including a changed meaning and the review rerun an adopted P1 requires.
func TestAdoptedFindingRevisionSubmitsWithoutAnotherConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	blocking := review.Finding{Title: "失败路径缺失", Severity: "P1", Message: "The documented command misses its failure path.", ActualError: "命令说明没有失败输出。", DeferralImpact: "用户无法判断命令是否失败。", SuggestedChange: "补齐失败输出说明。"}
	for _, adopted := range []struct {
		classification string
		findings       []review.Finding
		source         string
	}{
		{workflow.RequirementClassificationPreserved, nil, workflow.RequirementSourceReviewFindingP2},
		{workflow.RequirementClassificationChanged, nil, workflow.RequirementSourceReviewFindingP2},
		{workflow.RequirementClassificationChanged, []review.Finding{blocking}, workflow.RequirementSourceReviewFindingP1},
	} {
		_, f, request := reviewRequirementCandidateClassified(t, startNativeReviewRun, true, adopted.classification, nil, adopted.findings...)
		if request.Event.Request.Package.Source != adopted.source {
			t.Fatal("fixture lost the adopted finding source", adopted.source)
		}
		forms := 0
		caller := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: io.Discard, Stderr: io.Discard, nativeForm: func(any) error {
			forms++
			return fmt.Errorf("no window is expected")
		}}
		accepted, _, err := submitSavedControl(caller, f, request, "", false)
		if err != nil || forms != 0 {
			t.Fatal("adopted finding revision asked the user again", adopted.source, err, forms)
		}
		result := workflowConsumption{Boundary: workflowHostActionBoundary, Acceptance: &accepted}
		if text := workflowConsumptionText(result); strings.Count(text, "已沿用用户对这些审查意见的采纳，无须再次确认") != 1 {
			t.Fatal("the reply does not explain why the revision needed no confirmation", text)
		}
		if run, err := f.Show(); err != nil || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != request.Event.Request.Package.CandidateRevision {
			t.Fatal("adopted finding revision was not adopted", adopted.source, err)
		}
	}
}

func pendingReviewRequirementCandidate(t *testing.T) (string, *app.Application, app.ControlCandidate) {
	t.Helper()
	root, f, request := reviewRequirementCandidate(t)
	request.Event.Request.Adoption = nil
	return root, f, request
}

// requestedRevisionRun has a revision the user asked for, which owes no finding.
func requestedRevisionRun(t *testing.T, start func(*testing.T, string) *app.Application) (string, *app.Application, app.Run) {
	t.Helper()
	root := t.TempDir()
	saveReviewOnlyConfiguration(t, root)
	f := start(t, root)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	return root, f, run
}

func userRequirementCandidate(t *testing.T) (string, *app.Application, app.ControlCandidate) {
	t.Helper()
	root, f, _ := requestedRevisionRun(t, startOwnedNativeReviewRun)
	editRevisedRequirement(t, root)
	changed := false
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &app.RequirementChangeInput{Revisions: []app.RevisionStatement{{Change: "Documented command explanation", MeaningChanged: &changed}}}})
	if err != nil {
		t.Fatal(err)
	}
	return root, f, candidate
}

func TestReviewRequirementNativeConfirmationRejectsChangesWhileAwaitingUser(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, change := range []string{"candidate file", "material file", "run cancelled", "cancelled context"} {
		t.Run(change, func(t *testing.T) {
			root, f, request := reviewRequirementCandidate(t)
			if _, _, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, request.Run.RunID)
			var changed map[string]string
			streams := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
			publishFixtureConfirmation(t, &streams, request.Run, "confirm_control", func(preview IO) error {
				return requireWorkflowControlFeedback(preview, request, false)
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			streams.Context = ctx
			streams.nativeForm = func(value any) error {
				value.(*harness.Form).Action, value.(*harness.Form).Content = "accept", json.RawMessage(`{}`)
				switch change {
				case "candidate file":
					paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, request.Run.RunID, "control"))
					if err != nil {
						t.Fatal(err)
					}
					body, err := os.ReadFile(paths[0])
					if err != nil {
						t.Fatal(err)
					}
					mustWriteCLI(t, paths[0], string(body)+"\n")
					changed = snapshotEngineRunTree(t, root, request.Run.RunID)
				case "material file":
					path := filepath.Join(root, "requirements.md")
					body, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					mustWriteCLI(t, path, string(body)+"Another material change.\n")
				case "run cancelled":
					other, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err = f.SubmitUserControl(host.Call{}, other, func(any) error {
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					changed = snapshotEngineRunTree(t, root, request.Run.RunID)
				case "cancelled context":
					cancel()
				}
				return nil
			}
			confirm, err := workflowUserControlConfirmation(streams, request)
			if err != nil {
				t.Fatal(err)
			}
			if change == "candidate file" {
				paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, request.Run.RunID, "control"))
				if err != nil {
					t.Fatal(err)
				}
				confirm, err = confirmSavedFile(paths[0], confirm)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := f.SubmitUserControl(host.Call{}, request, confirm); err == nil {
				t.Fatal("changed original operation was accepted", change)
			}
			if changed == nil {
				changed = before
			}
			if !reflect.DeepEqual(changed, snapshotEngineRunTree(t, root, request.Run.RunID)) {
				t.Fatal("refusal wrote an additional workflow event", change)
			}
		})
	}
}

// The reviewer keeps working while the revision's window is open. The displayed
// content is unchanged, so the first answer adopts it.
func TestRevisionWindowAcceptsAnAnswerAfterWorkerProgress(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	const text = "按展示的内容修订。"
	progressed := uint64(0)
	result, forms := reviewRequirementNativeCall(t, root, request, []string{"当前文档漏了命令说明；本次补齐说明。"}, true, func(map[string]any) map[string]any {
		observeReviewExecution(t, f)
		run, err := f.Show()
		if err != nil {
			t.Fatal(err)
		}
		progressed = run.Revision
		return map[string]any{"action": "accept", "content": map[string]string{"reason": text}}
	})
	if result["isError"] != false || forms != 1 || progressed <= request.Run.Revision {
		t.Fatal("worker progress sent the same revision back to the user", result, forms, progressed)
	}
	acceptance, recorded, err := f.RecordedControl(request)
	if err != nil || !recorded || acceptance.Revision != progressed+1 {
		t.Fatal("the displayed revision was not adopted once", acceptance, recorded, err)
	}
	run, err := f.Show()
	if err != nil || run.Review.RequirementRevision != request.Event.Request.Package.CandidateRevision || run.PendingRequirementAsk != nil {
		t.Fatal("the confirmed document is not the displayed one", err)
	}
}

func TestReviewRequirementNativeEligibilityUsesOriginalSourceAndEffectiveFinding(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, _, original := reviewRequirementCandidate(t)
	for _, action := range []string{"product-review", "start-readiness"} {
		for _, severity := range []string{"P0", "P1", "P2", "P3"} {
			var candidate app.ControlCandidate
			if err := json.Unmarshal(mustJSON(t, original), &candidate); err != nil {
				t.Fatal(err)
			}
			candidate.Run.Review.Actions[0].Action = action
			finding := &candidate.Run.Review.Actions[0].Candidates[0].Findings[0]
			finding.Severity = severity
			candidate.Run.Review.Actions[0].Candidates[0].AdvisoryOnly = severity == "P3"
			pkg := candidate.Event.Request.Package
			pkg.Source = workflow.RequirementSourceReviewFindingP2
			if severity == "P0" || severity == "P1" {
				pkg.Source = workflow.RequirementSourceReviewFindingP1
			}
			if got := workflowReviewRequirementPackage(candidate.Run, pkg); got != (severity != "P3") {
				t.Fatal("original report disposition did not determine eligibility", action, severity, got)
			}
			for _, disposition := range []string{"", "DISMISS", "DEFER"} {
				finding.EffectiveDecision = disposition
				if workflowReviewRequirementPackage(candidate.Run, pkg) {
					t.Fatal("unaccepted original finding became eligible", disposition)
				}
			}
			finding.EffectiveDecision = "CONFIRM"
			pkg.FindingDigests = []string{"another-original-finding"}
			if workflowReviewRequirementPackage(candidate.Run, pkg) {
				t.Fatal("foreign finding became eligible")
			}
		}
	}
	for _, source := range []string{workflow.RequirementSourceUserInitiated, workflow.RequirementSourceReset, ""} {
		pkg := *original.Event.Request.Package
		pkg.Source = source
		if workflowReviewRequirementPackage(original.Run, &pkg) {
			t.Fatal("unrelated operation inherited native review authority", source)
		}
	}
}

func reviewRequirementText(t *testing.T, candidate app.ControlCandidate) string {
	t.Helper()
	return workflowControlFeedbackText(candidate, false)
}

// The peer receives the original MCP form and supplies its actual schema-shaped response.
func reviewRequirementNativeCall(t *testing.T, root string, candidate app.ControlCandidate, outputs []string, capability bool, reply func(map[string]any) map[string]any, sources ...[]map[string]string) (map[string]any, int) {
	t.Helper()
	caller := reviewRequirementConversationCaller(t, candidate, outputs...)
	if len(outputs) != 0 {
		caller = reviewPresentedRequirementCaller(t, candidate, outputs...)
	}
	if len(sources) != 0 {
		caller = reviewPresentedSourceCaller(t, candidate.Run, sources[0], outputs...)
	}
	if capability && len(outputs) != 0 && len(sources) == 0 {
		publishFixtureConfirmation(t, &caller, candidate.Run, "confirm_control", func(preview IO) error {
			return requireWorkflowControlFeedback(preview, candidate, false)
		})
	}
	return reviewRequirementNativeCallAs(t, root, candidate, caller, capability, reply)
}

func reviewRequirementNativeCallAs(t *testing.T, root string, candidate app.ControlCandidate, caller IO, capability bool, reply func(map[string]any) map[string]any) (map[string]any, int) {
	t.Helper()
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	input, hostWriter := io.Pipe()
	hostReader, output := io.Pipe()
	defer input.Close()
	defer hostWriter.Close()
	defer hostReader.Close()
	defer output.Close()
	// The service ends at the host's EOF after the original call returns; the wait bound stops it otherwise.
	var diagnostics bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run("formal-gates", []string{"workflow", "serve", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: testWaitContext(t, t.Context()), Stdin: input, Stdout: output, Stderr: &diagnostics})
		output.Close()
	}()
	encoder, decoder := json.NewEncoder(hostWriter), json.NewDecoder(hostReader)
	capabilities := map[string]any{}
	if capability {
		capabilities["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": capabilities}}); err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	arguments := map[string]any{"root": root, "candidate": position, "presentation": caller.presentation}
	if caller.nativeSource != nil && caller.nativeSource.Transport == "" && caller.nativeSource.Session != "" {
		arguments["source"] = map[string]string{"session": caller.nativeSource.Session}
	}
	if err := encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "confirm_control", "arguments": arguments, "_meta": caller.nativeMetadata}}); err != nil {
		t.Fatal(err)
	}
	forms := 0
	var result map[string]any
	for {
		frame = nil
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == nil {
			if frame["id"] != float64(2) {
				t.Fatal("original confirmation call identity changed", frame)
			}
			result = frame["result"].(map[string]any)
			break
		}
		if frame["method"] != "elicitation/create" || !capability {
			t.Fatal("unexpected native request", frame)
		}
		forms++
		params := frame["params"].(map[string]any)
		schema := params["requestedSchema"].(map[string]any)
		properties := schema["properties"].(map[string]any)
		if params["mode"] != "form" || properties["reason"].(map[string]any)["type"] != "string" || strings.Contains(params["message"].(string), "Documented command explanation") {
			t.Fatal("native form lost its short semantic decision contract", params)
		}
		assertStandardConfirmationSchema(t, schema)
		response := reply(params)
		t.Logf("original elicitation/create request=%v response=%v", params, response)
		if err := encoder.Encode(map[string]any{"id": frame["id"], "result": response}); err != nil {
			t.Fatal(err)
		}
	}
	hostWriter.Close()
	if code := <-done; code != 0 || diagnostics.Len() != 0 {
		t.Fatal("original MCP server failed", code, diagnostics.String())
	}
	return result, forms
}

func TestReviewRequirementNativeConfirmationRetainsExactEventsAndMaterials(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateBeforeTechnicalReview(t)
	result, forms := reviewRequirementNativeCall(t, root, request, []string{reviewRequirementText(t, request)}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{}}
	})
	if result["isError"] != false || forms != 1 {
		t.Fatal("original material decision was not accepted", result, forms)
	}
	replies := recordedUserReplies(t, f)
	if len(replies) != 1 {
		t.Fatal("the one native form did not save one original reply", replies)
	}
	run, err := f.Show()
	if err != nil || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != request.Intake.Revision || !run.Review.Actions[0].Candidates[0].Findings[0].Revised {
		t.Fatal("one native decision lost its original material binding", run, err)
	}
	saved := assertAcceptedMaterialBeforeTechnicalReview(t, f, run, request)
	digest, err := request.Event.Digest()
	if err != nil || saved.Events[string(request.Event.ID)].Digest != digest || saved.Events[replies[0].EventID].Acceptance.RequestID != string(request.Event.Request.Request) {
		t.Fatal("native decision replaced the request or lost its exact decision receipt", err)
	}
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, run.RunID, "intake"))
	if err != nil {
		t.Fatal(err)
	}
	stored := false
	for _, path := range paths {
		var intake app.IntakePreview
		if err := readJSONFileInto(path, &intake); err != nil {
			t.Fatal(err)
		}
		if intake.IntakeCandidate.Digest == request.Intake.IntakeCandidate.Digest {
			stored = intake.Revision == request.Intake.Revision && intake.Content == request.Intake.Content && bytes.Equal(mustJSON(t, intake.Materials), mustJSON(t, request.Intake.Materials))
		}
	}
	if !stored {
		t.Fatal("complete original materials were not persisted")
	}
	before := snapshotEngineRunTree(t, root, run.RunID)
	caller := replyRetryCaller(t, run)
	result, forms = reviewRequirementNativeCallAs(t, root, request, caller, false, func(map[string]any) map[string]any {
		t.Fatal("accepted request replay asked again")
		return nil
	})
	if result["isError"] != false || forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("original request replay was not exact and idempotent", result, forms)
	}
}

func TestReviewRequirementNativeConfirmationRetainsPendingOnRefusalAndResume(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidateInRepository(t)
	if _, _, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
		t.Fatal(err)
	}
	caller := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
	publishFixtureConfirmation(t, &caller, request.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, request, false)
	})
	for _, response := range []map[string]any{{"action": "cancel"}, {"action": "decline"}, {"action": "accept"}, {"action": "accept", "content": map[string]any{"choice": "reject"}}, {"action": "accept", "content": map[string]any{"choice": "accept", "approved": true}}} {
		saved, before := len(recordedUserReplies(t, f)), snapshotEngineRunTree(t, root, request.Run.RunID)
		result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
			return response
		})
		after := snapshotEngineRunTree(t, root, request.Run.RunID)
		if replies := recordedUserReplies(t, f); len(replies) > saved {
			assertOnlyNativeReplyEvidenceAdded(t, before, after, replies[saved])
		} else if !reflect.DeepEqual(before, after) {
			t.Fatal("a refusal without a native response changed the original request", response, result)
		}
		if result["isError"] != true || forms != 1 {
			t.Fatal("non-decision changed the original request", response, result, forms)
		}
	}
	before := snapshotEngineRunTree(t, root, request.Run.RunID)
	result, forms := reviewRequirementNativeCallAs(t, root, request, caller, false, func(map[string]any) map[string]any {
		t.Fatal("unsupported host opened a form")
		return nil
	})
	if result["isError"] != true || forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
		t.Fatal("absent native capability approved the request", result)
	}
	message := fmt.Sprint(result["content"])
	if !strings.Contains(message, "用户") || !strings.Contains(message, "专用窗口") || !strings.Contains(message, "交互终端") {
		t.Fatal("未告诉用户如何在专用窗口中确认原需求", message)
	}
	if _, err := testDependencies().Open(root, request.Run.RunID); err != nil {
		t.Fatal(err)
	}
	result, forms = reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{}}
	})
	run, err := f.Show()
	if err != nil || result["isError"] != false || forms != 1 || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != request.Intake.Revision {
		t.Fatal("same original request did not resume", result, forms, err)
	}
	assertAcceptedMaterialBoundary(t, f, request, result)
}

func TestReviewRequirementSubmissionRetainsOriginalEvidenceAcrossPublicInputs(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	directory := workflowPayloadDirectory(root, request.Run.RunID, "control")
	args := []string{"--root", root, "--machine", "--single-step"}
	custom := filepath.Join(t.TempDir(), "selected-material.json")
	decisionPath := filepath.Join(t.TempDir(), "material-input.json")
	mustWriteCLI(t, decisionPath, string(mustJSON(t, request.Input)))
	var output, diagnostics bytes.Buffer
	if code, err := runWorkflowNext([]string{"--root", root, "--machine", "--decision", decisionPath, "--save-candidate", custom}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &diagnostics}); code != 0 || err != nil {
		t.Fatal("public custom candidate preparation failed", code, err, diagnostics.String())
	}
	if err := readJSONFileInto(custom, &request); err != nil {
		t.Fatal(err)
	}
	customBody, err := os.ReadFile(custom)
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, "--confirmation", custom)
	output.Reset()
	diagnostics.Reset()
	streams := reviewPresentedRequirementCaller(t, request, workflowReviewConversationText(request.Run), reviewRequirementText(t, request))
	publishFixtureConfirmation(t, &streams, request.Run, "confirm_control", func(preview IO) error {
		return requireWorkflowControlFeedback(preview, request, false)
	})
	streams.Stdout, streams.Stderr = &output, &diagnostics
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		if properties := form.RequestedSchema["properties"].(map[string]any); len(properties) != 1 || properties["reason"] == nil {
			t.Fatal("public submit added decision fields", form.RequestedSchema)
		}
		form.Action, form.Content = "accept", json.RawMessage(`{"reason":"采用"}`)
		return nil
	}
	if code, err := runWorkflowSubmit(args, streams); code != 0 || err != nil || forms != 1 {
		t.Fatal("public atomic adoption failed", code, err, forms, diagnostics.String())
	}
	run, err := f.Show()
	if err != nil || run.PendingRequirementAsk != nil || run.Revision != request.Run.Revision+1 || run.Review.RequirementRevision != request.Intake.Revision {
		t.Fatal("one public submission did not adopt the complete revision", err)
	}
	paths, err := app.OriginalPayloadPaths(directory)
	if err != nil || len(paths) != 1 {
		t.Fatal("accepted revision lost its complete canonical evidence", paths, err)
	}
	if body, err := os.ReadFile(custom); err != nil || !bytes.Equal(body, customBody) {
		t.Fatal("acceptance rewrote the public custom candidate", err)
	}
	var stored app.ControlCandidate
	if err := readJSONFileInto(paths[0], &stored); err != nil {
		t.Fatal(err)
	}
	expectedDigest, digestErr := request.Event.Digest()
	storedDigest, storedErr := stored.Event.Digest()
	if digestErr != nil || storedErr != nil || stored.Event.ID != request.Event.ID || storedDigest != expectedDigest || !bytes.Equal(mustJSON(t, stored.Intake), mustJSON(t, request.Intake)) || !bytes.Equal(mustJSON(t, stored.ReviewDelta), mustJSON(t, request.ReviewDelta)) {
		t.Fatal("canonical evidence differs from the original confirmed package", digestErr, storedErr)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := recordedUserDecision(reopened, string(request.Event.Request.Request))
	if err != nil || decision == nil || decision.UserInput.Text != "采用" || decision.UserInput.Choice != "accept" {
		t.Fatal("atomic receipt lost its actual original response", decision, err)
	}
	beforeReplay := snapshotEngineRunTree(t, root, run.RunID)
	if _, _, err := reopened.SubmitUserControl(host.Call{}, request, func(any) error {
		t.Fatal("accepted revision replay asked again")
		return nil
	}); err != nil || !reflect.DeepEqual(beforeReplay, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("accepted replay repeated evidence or event side effects", err)
	}
}

func TestReviewRequirementEvidenceIsRetainedOnlyAfterActualConfirmation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, refusal := range []string{"cancel", "evidence write failure"} {
		t.Run(refusal, func(t *testing.T) {
			root, f, request := reviewRequirementCandidate(t)
			directory := workflowPayloadDirectory(root, request.Run.RunID, "control")
			if refusal == "evidence write failure" {
				mustWriteCLI(t, directory, "Existing file prevents publishing the original control evidence.")
			}
			before := snapshotEngineRunTree(t, root, request.Run.RunID)
			streams := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
			publishFixtureConfirmation(t, &streams, request.Run, "confirm_control", func(preview IO) error {
				return requireWorkflowControlFeedback(preview, request, false)
			})
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				if refusal == "cancel" {
					form.Action, form.UnacceptedContent = "decline", json.RawMessage(`{}`)
					return errors.New("native confirmation decline")
				}
				form.Action, form.Content = "accept", json.RawMessage(`{}`)
				return nil
			}
			confirm, err := workflowUserControlConfirmation(streams, request)
			if err != nil {
				t.Fatal(err)
			}
			accepted, _, submitErr := f.SubmitUserControl(host.Call{}, request, confirm)
			if submitErr == nil || forms != 1 {
				t.Fatal("confirmation or evidence failure was not reported", refusal, submitErr, forms)
			}
			current, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			if refusal == "cancel" {
				if current.Revision != request.Run.Revision || current.PendingRequirementAsk.Package != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
					t.Fatal("cancelled confirmation changed the authoritative request or payloads")
				}
				if _, recorded, err := f.RecordedControl(request); err != nil || recorded {
					t.Fatal("cancelled confirmation recorded an accepted event", recorded, err)
				}
				paths, err := app.OriginalPayloadPaths(directory)
				if err != nil || len(paths) != 0 {
					t.Fatal("cancelled request published evidence", paths, err)
				}
				return
			}
			receipt, recorded, err := f.RecordedControl(request)
			if err != nil || !recorded || receipt.Status != "ACCEPTED" || !reflect.DeepEqual(receipt, accepted) || current.Revision != request.Run.Revision+1 || current.PendingRequirementAsk != nil || current.Review.RequirementRevision != request.Intake.Revision {
				t.Fatal("evidence failure lost the accepted complete revision or its receipt", receipt, recorded, err)
			}
			committed := snapshotEngineRunTree(t, root, current.RunID)["state.json"]
			if committed == "" {
				t.Fatal("accepted revision has no persisted state")
			}
			if err := os.Remove(directory); err != nil {
				t.Fatal(err)
			}
			replayed, _, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
				t.Fatal("accepted revision replay asked again")
				return nil
			})
			if err != nil || !reflect.DeepEqual(receipt, replayed) || snapshotEngineRunTree(t, root, current.RunID)["state.json"] != committed {
				t.Fatal("replay changed the accepted revision while recovering evidence", replayed, err)
			}
			paths, err := app.OriginalPayloadPaths(directory)
			if err != nil || len(paths) != 1 {
				t.Fatal("accepted replay did not restore its original control evidence", paths, err)
			}
			var stored app.ControlCandidate
			if err := readJSONFileInto(paths[0], &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Event.ID != request.Event.ID || !reflect.DeepEqual(stored.Intake, request.Intake) || !reflect.DeepEqual(stored.ReviewDelta, request.ReviewDelta) {
				t.Fatal("recovered control evidence differs from the original confirmed package")
			}
			beforeReplay := snapshotEngineRunTree(t, root, current.RunID)
			replayed, _, err = f.SubmitUserControl(host.Call{}, request, func(any) error {
				t.Fatal("accepted revision replay asked again")
				return nil
			})
			if err != nil || !reflect.DeepEqual(receipt, replayed) || !reflect.DeepEqual(beforeReplay, snapshotEngineRunTree(t, root, current.RunID)) {
				t.Fatal("repeated replay changed the accepted receipt, state or restored evidence", replayed, err)
			}
			if err := saveWorkflowCandidate(paths[0], request); err != nil {
				t.Fatal(err)
			}
			legacy := snapshotEngineRunTree(t, root, current.RunID)
			replayed, _, err = f.SubmitUserControl(host.Call{}, request, func(any) error {
				t.Fatal("accepted revision replay asked again")
				return nil
			})
			if err != nil || !reflect.DeepEqual(receipt, replayed) || !reflect.DeepEqual(legacy, snapshotEngineRunTree(t, root, current.RunID)) {
				t.Fatal("accepted replay duplicated a complete original control payload", replayed, err)
			}
		})
	}
}

func materialShowReceipt(t *testing.T, current workflowConsumption) workflowReplyInput {
	t.Helper()
	for _, work := range current.Work {
		if work.Kind == app.WorkShow && work.Text == current.Feedback {
			return workflowReplyInput{Item: work.Item}
		}
	}
	t.Fatal("没有交付原材料正文", current.Work)
	return workflowReplyInput{}
}

func TestReviewRequirementConsumerDisplaysOriginalPackageBeforeSemanticChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := pendingReviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	streams := reviewConversationCaller(t, run, workflowReviewConversationText(run))
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		value.(*harness.Form).Content = json.RawMessage(`{"choice":"proceed","reason":"Actual original user material decision"}`)
		return nil
	}
	consumed, err := consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || forms != 0 || consumed.Boundary != workflowHostFeedback || !strings.Contains(consumed.Feedback, "Documented command explanation") {
		t.Fatal("consumer asked before displaying the original package", err, forms, consumed.Boundary)
	}
	// The first consumption records the controlling conversation; the pending material is unchanged.
	if consumed.Run.PendingRequirementAsk == nil || consumed.Run.PendingRequirementAsk.RequestID != run.PendingRequirementAsk.RequestID ||
		!reflect.DeepEqual(consumed.Run.PendingRequirementAsk.Package, run.PendingRequirementAsk.Package) {
		t.Fatal("initial consumption changed the original pending material request", consumed.Run.PendingRequirementAsk)
	}
	run = consumed.Run
	streams.show = materialShowReceipt(t, consumed)
	streams.nativeForm = func(any) error {
		forms++
		t.Fatal("an undecided requirement opened an automatic native form")
		return nil
	}
	consumed, err = consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || forms != 0 || consumed.Boundary != workflowAsk || consumed.Run.Revision != run.Revision || !reflect.DeepEqual(consumed.Run.PendingAsks, run.PendingAsks) || consumed.Run.PendingRequirementAsk == nil || !reflect.DeepEqual(consumed.Run.PendingRequirementAsk.Package, run.PendingRequirementAsk.Package) {
		t.Fatal("displaying the material changed the original undecided package", err, forms, consumed.Boundary)
	}
	decision, err := f.PrepareCurrentControl(app.ControlInput{Ask: 1, Choice: "proceed", Reason: "The user confirmed this exact original material in chat."})
	if err != nil || decision.Event.Decide == nil || string(decision.Event.Decide.Request) != run.PendingAsks[0].RequestID || decision.Intake == nil || !reflect.DeepEqual(decision.Intake, request.Intake) {
		t.Fatal("the conversation decision lost its original Ask or material evidence", err)
	}
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, run.RunID, "control"), decision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callConfirmationTool("confirm_conversation", mustJSON(t, map[string]any{"root": root, "candidate": position}), streams, streams.nativeForm, root, ""); err != nil {
		t.Fatal("the user's explicit material decision was not accepted", err)
	}
	current, err := f.Show()
	accepted, recorded, receiptErr := f.RecordedControl(decision)
	if err != nil || receiptErr != nil || !recorded || accepted.Confirmation != "conversation" || forms != 0 || current.Review.RequirementRevision != request.Intake.Revision || current.PendingRequirementAsk != nil {
		t.Fatal("the explicit conversation decision lost its original evidence or receipt", err, receiptErr, accepted)
	}
}

func TestReviewRequirementNativeConfirmationReturnsCompleteUnshownCandidate(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, candidate := reviewRequirementCandidate(t)
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, candidate.Run.RunID)
	streams := reviewConversationCaller(t, candidate.Run)
	forms := 0
	result, err := callConfirmationTool("confirm_control", mustJSON(t, map[string]any{"root": root, "candidate": position}), streams, func(any) error {
		forms++
		return nil
	}, root, "")
	if err != nil || forms != 0 {
		t.Fatal("unshown package did not return its complete feedback boundary", err, forms)
	}
	expected := workflowControlFeedbackText(candidate, false)
	if text := result.(harness.MCPToolResult).Text; quotedText(text) != strings.TrimSpace(expected) || !strings.Contains(text, "Documented command explanation") {
		t.Fatal("feedback lost the original complete material projection", result)
	}
	current, err := f.Show()
	if err != nil || current.Revision != candidate.Run.Revision || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, candidate.Run.RunID)) {
		t.Fatal("unshown package wrote workflow state", err)
	}
}

func TestReviewRequirementPendingChoiceSurvivesFurtherMaterialEdits(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, choice := range []string{"abort", "proceed"} {
		t.Run(choice, func(t *testing.T) {
			candidate := reviewRequirementCandidate
			if choice == "abort" {
				candidate = userRequirementCandidate
			}
			root, f, request := candidate(t)
			request.Event.Request.Adoption = nil
			_, run, err := f.SubmitUserControl(host.Call{}, request, func(any) error {
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			initial := reviewConversationCaller(t, run, workflowReviewConversationText(run))
			initial.nativeForm = func(any) error {
				t.Fatal("unshown initial package opened a form")
				return nil
			}
			presented, err := consumeWorkflow(initial, f, root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if presented.Run.PendingRequirementAsk == nil || presented.Run.PendingRequirementAsk.RequestID != run.PendingRequirementAsk.RequestID ||
				!reflect.DeepEqual(presented.Run.PendingRequirementAsk.Package, run.PendingRequirementAsk.Package) {
				t.Fatal("initial consumption changed the original pending material request", presented.Run.PendingRequirementAsk)
			}
			run = presented.Run
			path := filepath.Join(root, "requirements.md")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			mustWriteCLI(t, path, string(body)+"Further ordinary material edit while its original request is pending.\n")
			streams := reviewConversationCaller(t, run, workflowReviewConversationText(run))
			forms := 0
			respond := func(value any) error {
				forms++
				form := value.(*harness.Form)
				if strings.Contains(form.Message, "Documented command explanation") {
					t.Fatal("native choice contains the original material body")
				}
				form.Content = mustJSON(t, map[string]string{"choice": choice, "reason": "Actual user decision on the original pending material package"})
				return nil
			}
			streams.nativeForm = respond
			before := snapshotEngineRunTree(t, root, run.RunID)
			result, err := consumeWorkflow(streams, f, root, run.RunID)
			if err != nil || forms != 0 {
				t.Fatal("pending package could not be displayed independently of current disk", err, forms)
			}
			feedback := result.Feedback
			if result.Boundary != workflowHostFeedback || !strings.Contains(feedback, "Documented command explanation") || strings.Contains(feedback, "Further ordinary material edit") || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("neutral display lost the original package or wrote state", result.Boundary)
			}
			preview, err := f.PendingRequirementPreview()
			if err != nil {
				t.Fatal(err)
			}
			expected := strings.TrimSuffix(workflowControlFeedbackText(preview, false), "\n\n"+workflowReviewConversationText(run))
			if feedback != expected || !strings.HasPrefix(feedback, "需求修订已经写好，由你决定是否采用。") || !bytes.Equal(mustJSON(t, preview.Intake.Materials), mustJSON(t, request.Intake.Materials)) {
				t.Fatal("pending display invented an intent or changed the original material text")
			}
			if !bytes.Equal(mustJSON(t, preview.ReviewDelta), mustJSON(t, request.ReviewDelta)) {
				t.Fatal("pending display changed the original delta")
			}
			streams.show = materialShowReceipt(t, result)
			result, err = consumeWorkflow(streams, f, root, run.RunID)
			if err != nil || forms != 0 || result.Boundary != workflowAsk || result.Run.PendingRequirementAsk == nil || !reflect.DeepEqual(result.Run.PendingAsks, run.PendingAsks) || !reflect.DeepEqual(result.Run.PendingRequirementAsk.Package, run.PendingRequirementAsk.Package) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("displaying the original package consumed a decision or changed evidence", forms, err)
			}
			decision, err := f.PrepareCurrentControl(app.ControlInput{Ask: 1, Choice: choice, Reason: "The user explicitly chose this operation on the original pending material in chat."})
			if err == nil {
				if decision.Event.Decide == nil || string(decision.Event.Decide.Request) != run.PendingAsks[0].RequestID {
					t.Fatal("the selected conversation operation lost its original Ask")
				}
				_, _, err = f.SubmitConversationControl(host.Call{}, decision)
			}
			current, showErr := f.Show()
			if showErr != nil || forms != 0 {
				t.Fatal("conversation submission opened a native form or lost the current run", forms, showErr)
			}
			if choice == "abort" {
				if err != nil || !settledAt(current, run.Revision+1) || current.Review.RequirementRevision != request.Run.Review.RequirementRevision {
					t.Fatal("keep-current was blocked by proceed material validation", err, current.Revision)
				}
				accepted, recorded, err := f.RecordedControl(decision)
				if err != nil || !recorded || accepted.Confirmation != "conversation" {
					t.Fatal("keep-current lost the original conversation decision", accepted, err)
				}
			} else {
				if err == nil || current.Revision != run.Revision || current.PendingRequirementAsk == nil || !reflect.DeepEqual(current.PendingRequirementAsk.Package, run.PendingRequirementAsk.Package) {
					t.Fatal("proceed bypassed the original material validation", err)
				}
				if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
					t.Fatal("a refused conversation choice changed the original material evidence")
				}
			}
		})
	}
}
