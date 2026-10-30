package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
)

func reviewRequirementCandidate(t *testing.T) (string, *facade.Facade, facade.ControlCandidate) {
	t.Helper()
	root, f, _, verification := terminalReviewSourceFixture(t, false, true, startNativeReviewRun)
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "CONFIRM", Reason: "Accept the original documentation concern"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = f.SubmitUserControl(decision, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "requirements.md")
	mustWriteCLI(t, path, cliStructuredRequirement("Engine entries preserve the authoritative run binding and reject legacy writes.")+"\n## 方案\n\nUse the engine namespace and its public entry points; legacy write commands must reject this run.\nClarify the documented command detail.\n")
	var work []facade.WorkChoice
	for range run.RequirementWork {
		work = append(work, facade.WorkChoice{Disposition: protocol.RequirementWorkCarry, Reason: "Documentation preserves the original execution obligations"})
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlRequestRequirementChange, Requirement: &facade.RequirementChangeInput{Classification: protocol.RequirementClassificationPreserved, Review: 1, Candidate: 1, Finding: 1, Work: work, Impact: protocol.RequirementImpact{ChangedItems: []string{"Documented command explanation"}, CarryReasons: []string{"Same execution obligations"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Event.Request.Package.Source != protocol.RequirementSourceReviewFindingP2 || candidate.Intake == nil || len(candidate.ReviewDelta) == 0 {
		t.Fatal("fixture lost the original review material package")
	}
	return root, f, candidate
}

func TestReviewRequirementNativeConfirmationRejectsChangesWhileAwaitingUser(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, change := range []string{"candidate file", "material file", "parallel revision", "cancelled context"} {
		t.Run(change, func(t *testing.T) {
			root, f, request := reviewRequirementCandidate(t)
			if _, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
				t.Fatal(err)
			}
			before := snapshotEngineRunTree(t, root, request.Run.RunID)
			var changed map[string]string
			streams := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			streams.Context = ctx
			streams.nativeForm = func(value any) error {
				value.(*harness.Form).Content = json.RawMessage(`{"choice":"CONFIRM"}`)
				switch change {
				case "candidate file":
					paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, request.Run.RunID, "control"))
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
				case "parallel revision":
					other, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err = f.SubmitUserControl(other, func(any) error { return nil }); err != nil {
						t.Fatal(err)
					}
					changed = snapshotEngineRunTree(t, root, request.Run.RunID)
				case "cancelled context":
					cancel()
				}
				return nil
			}
			confirm, err := workflowUserControlConfirmation(streams, f, request)
			if err != nil {
				t.Fatal(err)
			}
			if change == "candidate file" {
				paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, request.Run.RunID, "control"))
				if err != nil {
					t.Fatal(err)
				}
				confirm, err = confirmSavedFile(paths[0], confirm)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := f.SubmitUserControl(request, confirm); err == nil {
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

func TestReviewRequirementNativeEligibilityUsesOriginalSourceAndEffectiveFinding(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	_, _, original := reviewRequirementCandidate(t)
	for _, action := range []string{"product-review", "start-readiness"} {
		for _, severity := range []string{"P0", "P1", "P2", "P3"} {
			var candidate facade.ControlCandidate
			if err := json.Unmarshal(mustJSON(t, original), &candidate); err != nil {
				t.Fatal(err)
			}
			candidate.Run.Review.Actions[0].Action = action
			finding := &candidate.Run.Review.Actions[0].Candidates[0].Findings[0]
			finding.Severity = severity
			pkg := candidate.Event.Request.Package
			pkg.Source = protocol.RequirementSourceReviewFindingP2
			if severity == "P0" || severity == "P1" {
				pkg.Source = protocol.RequirementSourceReviewFindingP1
			}
			if !workflowReviewRequirementPackage(candidate.Run, pkg) {
				t.Fatal("original accepted review source was not eligible", action, severity)
			}
			for _, disposition := range []string{"", "DISMISS", "DEFER"} {
				finding.EffectiveDecision = disposition
				if workflowReviewRequirementPackage(candidate.Run, pkg) {
					t.Fatal("unaccepted original finding became eligible", disposition)
				}
			}
			finding.EffectiveDecision = "CONFIRM"
			pkg.FindingDigest = "another-original-finding"
			if workflowReviewRequirementPackage(candidate.Run, pkg) {
				t.Fatal("foreign finding became eligible")
			}
		}
	}
	for _, source := range []string{protocol.RequirementSourceUserInitiated, protocol.RequirementSourceReset, ""} {
		pkg := *original.Event.Request.Package
		pkg.Source = source
		if workflowReviewRequirementPackage(original.Run, &pkg) {
			t.Fatal("unrelated operation inherited native review authority", source)
		}
	}
}

func reviewRequirementText(t *testing.T, candidate facade.ControlCandidate) string {
	t.Helper()
	return workflowControlFeedbackText(candidate, false)
}

// The peer receives the original MCP form and supplies its actual schema-shaped response.
func reviewRequirementNativeCall(t *testing.T, root string, candidate facade.ControlCandidate, outputs []string, capability bool, reply func(map[string]any) map[string]any, sources ...[]map[string]string) (map[string]any, int) {
	t.Helper()
	caller := reviewRequirementConversationCaller(t, candidate, outputs...)
	if len(outputs) != 0 {
		caller = reviewPresentedRequirementCaller(t, candidate, outputs...)
	}
	if len(sources) != 0 {
		caller = reviewPresentedSourceCaller(t, candidate.Run, sources[0], outputs...)
	}
	return reviewRequirementNativeCallAs(t, root, candidate, caller, capability, reply)
}

func reviewRequirementNativeCallAs(t *testing.T, root string, candidate facade.ControlCandidate, caller IO, capability bool, reply func(map[string]any) map[string]any) (map[string]any, int) {
	t.Helper()
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	input, hostWriter := io.Pipe()
	hostReader, output := io.Pipe()
	defer input.Close()
	defer hostWriter.Close()
	defer hostReader.Close()
	defer output.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var diagnostics bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run("formal-gates", []string{"workflow", "serve", "--root", root}, IO{Context: ctx, Stdin: input, Stdout: output, Stderr: &diagnostics})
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
		if params["mode"] != "form" || len(properties) != 2 || properties["reason"].(map[string]any)["type"] != "string" || !reflect.DeepEqual(schema["required"], []any{"choice"}) || !reflect.DeepEqual(properties["choice"].(map[string]any)["enum"], []any{"CONFIRM", "CANCEL"}) || properties["choice"].(map[string]any)["default"] != nil || strings.Contains(params["message"].(string), "Documented command explanation") {
			t.Fatal("native form lost its short semantic decision contract", params)
		}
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
	root, f, request := reviewRequirementCandidate(t)
	result, forms := reviewRequirementNativeCall(t, root, request, []string{reviewRequirementText(t, request)}, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM"}}
	})
	if result["isError"] != false || forms != 1 {
		t.Fatal("original material decision was not accepted", result, forms)
	}
	reply := nativeReplyResult(t, result)["userReply"].(map[string]any)
	run, err := f.Show()
	if err != nil || run.Revision != request.Run.Revision+2 || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != request.Intake.Revision || !run.Review.Actions[0].Candidates[0].Findings[0].Revised {
		t.Fatal("one native decision lost its original material binding", run, err)
	}
	var saved struct{ Content protocol.State }
	body, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, run.RunID, "state.json"))
	if err != nil || json.Unmarshal(body, &saved) != nil {
		t.Fatal("original accepted state unavailable", err)
	}
	digest, err := request.Event.Digest()
	if err != nil || saved.Content.Events[string(request.Event.ID)].Digest != digest || saved.Content.Events[reply["eventId"].(string)].Acceptance.RequestID != string(request.Event.ID) {
		t.Fatal("native decision replaced the request or lost its exact decision receipt", err)
	}
	paths, err := facade.OriginalPayloadPaths(workflowPayloadDirectory(root, run.RunID, "intake"))
	if err != nil {
		t.Fatal(err)
	}
	stored := false
	for _, path := range paths {
		var intake facade.IntakePreview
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
	caller := replyRetryCaller(t, run, result, "exec")
	result, forms = reviewRequirementNativeCallAs(t, root, request, caller, false, func(map[string]any) map[string]any { t.Fatal("accepted request replay asked again"); return nil })
	if result["isError"] != false || forms != 0 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("original request replay was not exact and idempotent", result, forms)
	}
}

func TestReviewRequirementNativeConfirmationRetainsPendingOnRefusalAndResume(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	if _, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, request.Run.RunID, "control"), request); err != nil {
		t.Fatal(err)
	}
	caller := reviewPresentedRequirementCaller(t, request, reviewRequirementText(t, request))
	for _, response := range []map[string]any{{"action": "cancel"}, {"action": "decline"}, {"action": "accept"}, {"action": "accept", "content": map[string]any{}}, {"action": "accept", "content": map[string]any{"choice": "CANCEL"}}, {"action": "accept", "content": map[string]any{"choice": "CONFIRM", "approved": true}}} {
		before := snapshotEngineRunTree(t, root, request.Run.RunID)
		result, forms := reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any { return response })
		after := snapshotEngineRunTree(t, root, request.Run.RunID)
		view, _ := result["structuredContent"].(map[string]any)
		if reply, ok := view["userReply"].(map[string]any); ok {
			assertOnlyNativeReplyEvidenceAdded(t, before, after, reply)
		} else if !reflect.DeepEqual(before, after) {
			t.Fatal("a refusal without a native response changed the original request", response, result)
		}
		if result["isError"] != true || forms != 1 {
			t.Fatal("non-decision changed the original request", response, result, forms)
		}
		caller = replyRetryCaller(t, request.Run, result, "exec")
		caller.presentation = append(caller.presentation, workflowPresentation{Source: workflowControlFeedbackSource(request, false)})
	}
	result, forms := reviewRequirementNativeCallAs(t, root, request, caller, false, func(map[string]any) map[string]any { t.Fatal("unsupported host opened a form"); return nil })
	if result["isError"] != true || forms != 0 {
		t.Fatal("absent native capability approved the request", result)
	}
	if _, err := facade.Open(root, request.Run.RunID); err != nil {
		t.Fatal(err)
	}
	caller = replyRetryCaller(t, request.Run, result, "exec")
	caller.presentation = append(caller.presentation, workflowPresentation{Source: workflowControlFeedbackSource(request, false)})
	result, forms = reviewRequirementNativeCallAs(t, root, request, caller, true, func(map[string]any) map[string]any {
		return map[string]any{"action": "accept", "content": map[string]any{"choice": "CONFIRM"}}
	})
	run, err := f.Show()
	if err != nil || result["isError"] != false || forms != 1 || run.Revision != request.Run.Revision+2 || run.PendingRequirementAsk != nil || run.Review.RequirementRevision != request.Intake.Revision {
		t.Fatal("same original request did not resume", result, forms, err)
	}
}

func TestReviewRequirementSubmissionRetainsOriginalEvidenceAcrossPublicInputs(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	for _, entry := range []string{"semantic flags", "custom candidate file"} {
		t.Run(entry, func(t *testing.T) {
			root, f, request := reviewRequirementCandidate(t)
			directory := workflowPayloadDirectory(root, request.Run.RunID, "control")
			paths, err := facade.OriginalPayloadPaths(directory)
			if err != nil || len(paths) != 0 {
				t.Fatal("fixture must begin with no canonical control candidate", paths, err)
			}
			args := []string{"--root", root, "--machine", "--single-step"}
			custom := ""
			var customBody []byte
			if entry == "semantic flags" {
				args = append(args, "--request", "REQUEST_REQUIREMENT_CHANGE", "--classification", "PRESERVED", "--requirement-review", "1", "--requirement-candidate", "1", "--requirement-finding", "1", "--changed-item", "Documented command explanation", "--carry-reason", "Same execution obligations")
				for i, work := range request.Input.Requirement.Work {
					args = append(args, "--work", strconv.Itoa(i+1), "--work-disposition", work.Disposition, "--work-reason", work.Reason)
				}
			} else {
				custom = filepath.Join(t.TempDir(), "selected-material.json")
				decisionPath := filepath.Join(t.TempDir(), "material-input.json")
				mustWriteCLI(t, decisionPath, string(mustJSON(t, request.Input)))
				var output, diagnostics bytes.Buffer
				if code, err := runWorkflowNext([]string{"--root", root, "--machine", "--decision", decisionPath, "--save-candidate", custom}, IO{Stdout: &output, Stderr: &diagnostics}); code != 0 || err != nil {
					t.Fatal("public custom candidate preparation failed", code, err, diagnostics.String())
				}
				if err := readJSONFileInto(custom, &request); err != nil {
					t.Fatal(err)
				}
				customBody, err = os.ReadFile(custom)
				if err != nil {
					t.Fatal(err)
				}
				paths, err = facade.OriginalPayloadPaths(directory)
				if err != nil || len(paths) != 0 {
					t.Fatal("custom preparation unexpectedly saved a default candidate", paths, err)
				}
				args = append(args, "--confirmation", custom)
			}
			var output, diagnostics bytes.Buffer
			streams := reviewPresentedRequirementCaller(t, request, workflowReviewConversationText(request.Run), reviewRequirementText(t, request))
			streams.Stdout, streams.Stderr = &output, &diagnostics
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			streams.Context = requirementAskCancellation{Context: ctx, f: f, cancel: cancel}
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				form := value.(*harness.Form)
				choice := form.RequestedSchema["properties"].(map[string]any)["choice"].(map[string]any)
				if !reflect.DeepEqual(choice["enum"], []string{"CONFIRM", "CANCEL"}) || choice["default"] != nil {
					t.Fatal("public submit lost actual semantic confirmation", form.RequestedSchema)
				}
				form.Content = json.RawMessage(`{"choice":"CONFIRM"}`)
				return nil
			}
			code, err := runWorkflowSubmit(args, streams)
			if code == 0 || err == nil || forms != 1 {
				t.Fatal("interruption did not preserve the accepted public request before its decision", code, err, forms, diagnostics.String())
			}
			run, err := f.Show()
			if err != nil || run.PendingRequirementAsk == nil || run.Revision != request.Run.Revision+1 {
				t.Fatal("accepted public request lost its original pending package", err)
			}
			paths, err = facade.OriginalPayloadPaths(directory)
			if err != nil || len(paths) != 1 {
				t.Fatal("accepted request did not retain its complete canonical evidence", paths, err)
			}
			if custom != "" {
				body, err := os.ReadFile(custom)
				if err != nil || !bytes.Equal(body, customBody) {
					t.Fatal("acceptance rewrote the public custom candidate", err)
				}
			}
			var stored facade.ControlCandidate
			if err := readJSONFileInto(paths[0], &stored); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(mustJSON(t, stored.Event), mustJSON(t, request.Event)) || !bytes.Equal(mustJSON(t, stored.Intake), mustJSON(t, request.Intake)) || !bytes.Equal(mustJSON(t, stored.ReviewDelta), mustJSON(t, request.ReviewDelta)) {
				t.Fatal("canonical evidence differs from the original confirmed package")
			}
			beforeReplay := snapshotEngineRunTree(t, root, run.RunID)
			if _, _, err := f.SubmitUserControl(request, func(any) error { t.Fatal("accepted request replay asked again"); return nil }); err != nil || !reflect.DeepEqual(beforeReplay, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("accepted replay repeated evidence or event side effects", err)
			}
			reopened, err := facade.Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "requirements.md")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			mustWriteCLI(t, path, string(body)+"Later ordinary edit beyond the original pending package.\n")
			resumed := replyRetryCaller(t, run, nil, "missing")
			resumed.nativeForm = func(any) error { t.Fatal("resume form preceded its complete original material output"); return nil }
			consumed, err := consumeWorkflow(resumed, reopened, root, run.RunID)
			if err != nil || consumed.Boundary != "USER_REPLY" || consumed.UserReply == nil || consumed.UserReply.Accepted || consumed.UserReply.Choice != "CONFIRM" || consumed.UserReply.Content != `{"choice":"CONFIRM"}` {
				t.Fatal("accepted request lost its unaccepted native reply", err, consumed.UserReply)
			}
			delivered := map[string]any{"isError": false, "structuredContent": map[string]any{"boundary": consumed.Boundary, "userReply": consumed.UserReply}}
			resumed = replyRetryCaller(t, run, delivered, "exec")
			resumed.nativeForm = func(any) error { t.Fatal("resume form preceded its complete original material output"); return nil }
			consumed, err = consumeWorkflow(resumed, reopened, root, run.RunID)
			if err != nil || consumed.Boundary != "HOST_FEEDBACK" || !strings.Contains(consumed.Feedback, "Documented command explanation") || strings.Contains(consumed.Feedback, "Later ordinary edit") {
				t.Fatal("accepted public request could not restore its original package", err, consumed.Boundary)
			}
			delivered = map[string]any{"isError": false, "structuredContent": map[string]any{"boundary": consumed.Boundary, "feedbackSources": consumed.FeedbackSources}}
			resumed = replyRetryCaller(t, consumed.Run, delivered, "exec", consumed.Feedback)
			for _, source := range append(workflowReviewFeedbackSources(consumed.Run), consumed.FeedbackSources...) {
				resumed.presentation = append(resumed.presentation, workflowPresentation{Source: source})
			}
			resumed.nativeForm = func(any) error {
				t.Fatal("keeping the original requirement opened an ordinary decision form")
				return nil
			}
			consumed, err = consumeWorkflow(resumed, reopened, root, run.RunID)
			if err != nil || consumed.Boundary != "ASK" || consumed.Run.PendingRequirementAsk == nil || consumed.Run.Review.RequirementRevision != request.Run.Review.RequirementRevision {
				t.Fatal("original package did not wait for the user's conversation decision", err)
			}
			decision, err := reopened.PrepareCurrentControl(facade.ControlInput{Ask: 1, Choice: "abort", Reason: "The user chose to keep the original confirmed requirement."})
			if err != nil {
				t.Fatal(err)
			}
			position, err := facade.SaveOriginalCandidate(directory, decision)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := callConfirmationTool("confirm_conversation", mustJSON(t, map[string]any{"root": root, "candidate": position}), resumed, resumed.nativeForm, root, ""); err != nil {
				t.Fatal("the public conversation input did not keep the original requirement", err)
			}
			current, err := reopened.Show()
			if err != nil || current.PendingRequirementAsk != nil || current.Review.RequirementRevision != request.Run.Review.RequirementRevision {
				t.Fatal("conversation recovery changed the original confirmed requirement", err)
			}
		})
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
			forms := 0
			streams.nativeForm = func(value any) error {
				forms++
				choice := "CONFIRM"
				if refusal == "cancel" {
					choice = "CANCEL"
				}
				value.(*harness.Form).Content = mustJSON(t, map[string]string{"choice": choice})
				return nil
			}
			confirm, err := workflowUserControlConfirmation(streams, f, request)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.SubmitUserControl(request, confirm); err == nil || forms != 1 {
				t.Fatal("refused or unretained request was accepted", refusal, err, forms)
			}
			current, err := f.Show()
			if err != nil || current.Revision != request.Run.Revision || current.PendingRequirementAsk != nil || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, request.Run.RunID)) {
				t.Fatal("confirmation/evidence failure changed the authoritative request or payloads", refusal, err)
			}
			if refusal == "cancel" {
				paths, err := facade.OriginalPayloadPaths(directory)
				if err != nil || len(paths) != 0 {
					t.Fatal("cancelled request published evidence", paths, err)
				}
			}
		})
	}
}

func TestReviewRequirementConsumerDisplaysOriginalPackageBeforeSemanticChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root, f, request := reviewRequirementCandidate(t)
	_, run, err := f.SubmitUserControl(request, func(any) error { return nil })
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
	if err != nil || forms != 0 || consumed.Boundary != "HOST_FEEDBACK" || !strings.Contains(consumed.Feedback, "Documented command explanation") {
		t.Fatal("consumer asked before displaying the original package", err, forms, consumed.Boundary)
	}
	streams = reviewPresentedSourceCaller(t, consumed.Run, append(workflowReviewFeedbackSources(consumed.Run), consumed.FeedbackSources...), workflowReviewConversationText(consumed.Run), consumed.Feedback)
	streams.nativeForm = func(any) error {
		forms++
		t.Fatal("an undecided requirement opened an automatic native form")
		return nil
	}
	consumed, err = consumeWorkflow(streams, f, root, run.RunID)
	if err != nil || forms != 0 || consumed.Boundary != "ASK" || consumed.Run.Revision != run.Revision || !reflect.DeepEqual(consumed.Run.PendingAsks, run.PendingAsks) || consumed.Run.PendingRequirementAsk == nil || !reflect.DeepEqual(consumed.Run.PendingRequirementAsk.Package, run.PendingRequirementAsk.Package) {
		t.Fatal("displaying the material changed the original undecided package", err, forms, consumed.Boundary)
	}
	decision, err := f.PrepareCurrentControl(facade.ControlInput{Ask: 1, Choice: "proceed", Reason: "The user confirmed this exact original material in chat."})
	if err != nil || decision.Event.Decide == nil || string(decision.Event.Decide.Request) != run.PendingAsks[0].RequestID || decision.Intake == nil || !reflect.DeepEqual(decision.Intake, request.Intake) {
		t.Fatal("the conversation decision lost its original Ask or material evidence", err)
	}
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, run.RunID, "control"), decision)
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
	position, err := facade.SaveOriginalCandidate(workflowPayloadDirectory(root, candidate.Run.RunID, "control"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, candidate.Run.RunID)
	streams := reviewConversationCaller(t, candidate.Run)
	forms := 0
	result, err := callConfirmationTool("confirm_control", mustJSON(t, map[string]any{"root": root, "candidate": position}), streams, func(any) error { forms++; return nil }, root, "")
	if err != nil || forms != 0 {
		t.Fatal("unshown package did not return its complete feedback boundary", err, forms)
	}
	view := result.(map[string]any)
	text, _ := view["feedback"].(string)
	expected := workflowControlFeedbackText(candidate, false)
	if view["boundary"] != "HOST_FEEDBACK" || text != expected || !strings.Contains(text, "Documented command explanation") {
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
			root, f, request := reviewRequirementCandidate(t)
			_, run, err := f.SubmitUserControl(request, func(any) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			initial := reviewConversationCaller(t, run, workflowReviewConversationText(run))
			initial.nativeForm = func(any) error { t.Fatal("unshown initial package opened a form"); return nil }
			if _, err := consumeWorkflow(initial, f, root, run.RunID); err != nil {
				t.Fatal(err)
			}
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
			if result.Boundary != "HOST_FEEDBACK" || !strings.Contains(feedback, "Documented command explanation") || strings.Contains(feedback, "Further ordinary material edit") || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("neutral display lost the original package or wrote state", result.Boundary)
			}
			preview, err := f.PendingRequirementPreview()
			if err != nil {
				t.Fatal(err)
			}
			expected := strings.TrimSuffix(workflowControlFeedbackText(preview, false), "\n\n"+workflowReviewConversationText(run))
			if feedback != expected || !strings.Contains(feedback, "本次需决定：是否采用") || !bytes.Equal(mustJSON(t, preview.Intake.Materials), mustJSON(t, request.Intake.Materials)) {
				t.Fatal("pending display invented an intent or changed the original material text")
			}
			if !bytes.Equal(mustJSON(t, preview.ReviewDelta), mustJSON(t, request.ReviewDelta)) {
				t.Fatal("pending display changed the original delta")
			}
			streams = reviewPresentedSourceCaller(t, run, append(workflowReviewFeedbackSources(run), result.FeedbackSources...), workflowReviewConversationText(run), feedback)
			streams.nativeForm = respond
			result, err = consumeWorkflow(streams, f, root, run.RunID)
			if err != nil || forms != 0 || result.Boundary != "ASK" || result.Run.PendingRequirementAsk == nil || !reflect.DeepEqual(result.Run.PendingAsks, run.PendingAsks) || !reflect.DeepEqual(result.Run.PendingRequirementAsk.Package, run.PendingRequirementAsk.Package) || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("displaying the original package consumed a decision or changed evidence", forms, err)
			}
			decision, err := f.PrepareCurrentControl(facade.ControlInput{Ask: 1, Choice: choice, Reason: "The user explicitly chose this operation on the original pending material in chat."})
			if err == nil {
				if decision.Event.Decide == nil || string(decision.Event.Decide.Request) != run.PendingAsks[0].RequestID {
					t.Fatal("the selected conversation operation lost its original Ask")
				}
				_, _, err = f.SubmitConversationControl(decision)
			}
			current, showErr := f.Show()
			if showErr != nil || forms != 0 {
				t.Fatal("conversation submission opened a native form or lost the current run", forms, showErr)
			}
			if choice == "abort" {
				if err != nil || current.PendingRequirementAsk != nil || current.Review.RequirementRevision != request.Run.Review.RequirementRevision || current.Revision != run.Revision+1 {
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
