//go:build !windows

package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

func TestNativeEditCheckAllowsSiblingResultsAndControl(t *testing.T) {
	t.Parallel()
	f, _, scenario, _ := engineNativeFixtureWith(t, false, []string{"blackbox"})
	project := scenario.workspace
	command := `printf started > "$FORMAL_GATES_WORKSPACE/.gates/tmp/started"; while test ! -e "$FORMAL_GATES_WORKSPACE/.gates/tmp/release"; do sleep 0.02; done; printf original-check`
	checkCommand := nativeEditFixtureCommand(command)
	stageNativeReviewsWithEdit(t, f, scenario, checkCommand, false)
	stageNativeDevelopmentReady(t, f, scenario)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	issued, err := f.AdmitAndAdvance(ctx, app.Session{})
	if err != nil || len(issued.Blocked) != 0 || len(issued.Operations) != 2 {
		t.Fatalf("expected independent development and black-box design operations: %+v %v", issued, err)
	}
	operations := map[string]workflow.ExecutionOperation{}
	var designInput workflow.WorkerInput
	for _, operation := range issued.Operations {
		ref := operation.Material
		body, err := os.ReadFile(operation.Material.Path)
		if err != nil {
			t.Fatal(err)
		}
		var material worker.Material
		if err := json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		input := material.Input
		if operation.Kind != workflow.ExecutionStart || operation.ReadOnly != material.ReadOnly ||
			issued.Run.WorkerMaterials[ref.ActionID] != ref || operation.Ref.RunID != scenario.runID ||
			operation.Ref.AttemptID != input.Pending.AttemptID || ref.ActionID != input.Pending.ActionID ||
			definition.Digest(body) != ref.Digest || input.Validation == nil || input.Validation.Workspace == nil ||
			!vcs.SamePath(operation.Workspace, input.Validation.Workspace.Path) {
			t.Fatal("execution did not preserve its original material and workspace", operation.Ref)
		}
		operations[input.Handler] = operation
		if input.Handler == definition.HandlerQADesign {
			designInput = input
		}
	}
	editor, sibling := operations[definition.HandlerDevelopmentBatch], operations[definition.HandlerQADesign]
	if editor.Ref.ExecutionID == "" || sibling.Ref.ExecutionID == "" || editor.Ref == sibling.Ref ||
		editor.ReadOnly || !sibling.ReadOnly || vcs.SamePath(editor.Workspace, sibling.Workspace) {
		t.Fatalf("expected separate executions bound to development and black-box design: %v", operations)
	}
	await := func(description string, ready func() bool) {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for !ready() {
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v", description, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	scenario.useIssuedExecution(t, editor)
	editorStarted, _ := submitFixtureExecutionObservation(t, f, editor, workflow.ExecutionStarted, "")
	dependencies := harnessDependencies()
	dependencies.NativeStartVerifier = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
		if provider != editor.Provider || !vcs.SamePath(directory, editor.Directory) {
			return "", fmt.Errorf("edit-check writer differs from its original isolated operation")
		}
		var fact workflow.ExecutionObservation
		if err := json.Unmarshal(readTestFileBytes(t, editorStarted.Source), &fact); err != nil ||
			fact.Ref != editor.Ref || fact.RequestDigest != editor.RequestDigest || fact.Kind != workflow.ExecutionStarted {
			return "", fmt.Errorf("edit-check writer has no original isolated acknowledgement")
		}
		return fact.Ref.ExecutionID, nil
	}
	tools, err := newNativeWorkspaceTools(editor.Directory, ExecutionServices{
		AdmitWorkspace: dependencies.AdmitWorkspaceExecution,
		Context:        dependencies.ExecutionContext,
		RecordWrites:   dependencies.RecordWorkerWrites,
	})
	if err != nil {
		t.Fatal(err)
	}
	workspace := editor.Workspace
	if err := os.MkdirAll(filepath.Join(workspace, ".gates", "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"new-source.txt","content":"actual source"}`))
		done <- err
	}()
	completed := false
	t.Cleanup(func() {
		if !completed {
			if err := os.WriteFile(filepath.Join(workspace, ".gates", "tmp", "release"), nil, 0600); err != nil {
				t.Error(err)
			}
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})
	await("the original edit check to hold", func() bool {
		select {
		case err := <-done:
			completed = true
			t.Fatalf("original check did not start: %v", err)
		default:
		}
		_, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "started"))
		return err == nil
	})
	const successOracle = "The command exits zero and emits one nonempty completion line"
	const failureOracle = "Go reports the missing source and emits no completion line"
	design := worker.Design{DesignManifest: worker.DesignManifest{
		Cases: []worker.DesignedCase{
			{
				Scenario: "SUCCESS", PublicEntry: "go run app.go", Preconditions: "the command source is available",
				Steps: "run the public command and capture its exit status and stdout", Oracle: successOracle,
				Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "run", "app.go"}}},
			},
			{
				Scenario: "FAILURE", PublicEntry: "go run app.go", Preconditions: "the command source is accidentally missing",
				Steps: "run the public command and capture its exit status, stdout and stderr", Oracle: failureOracle,
				Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "run", "app.go"}}},
			},
		},
		Coverage: [][]int{{1, 2}},
	}}
	scenario.useIssuedExecution(t, sibling)
	submitFixtureExecutionObservation(t, f, sibling, workflow.ExecutionStarted, "")
	answer, err := json.Marshal(design)
	if err != nil {
		t.Fatal(err)
	}
	designEvent, err := worker.DecodeResultWithFacts(designInput, "independent-blackbox-design", answer, definition.Digest(answer), nil, nil)
	if err != nil || designEvent.Result == nil {
		t.Fatal("independent fixture did not submit its actual design", err)
	}
	designEvent.Result.Execution = sibling.Ref
	accepted, _, err := f.Submit(designEvent)
	if err != nil || accepted.Status != "STAGED" || accepted.ActionID != sibling.Material.ActionID {
		t.Fatalf("independent design did not wait for its original termination: %+v %v", accepted, err)
	}
	submitFixtureExecutionObservation(t, f, sibling, workflow.ExecutionEnded, workflow.ExecutionCompleted)
	statePath := filepath.Join(project, app.EngineNamespace, scenario.runID, "state.json")
	var envelope struct{ Content workflow.State }
	if err := json.Unmarshal(readTestFileBytes(t, statePath), &envelope); err != nil {
		t.Fatal(err)
	}
	result, observed := envelope.Content.Results[sibling.Material.ActionID]
	if !observed || result.Execution != sibling.Ref || result.PayloadDigest != definition.Digest(answer) || result.Validation == nil ||
		result.Validation.Status != "PASS" || result.Validation.Manifest == nil {
		t.Fatalf("the accepted sibling design differs from its original execution and source: %+v", result)
	}
	manifest := result.Validation.Manifest
	if manifest.Binding.ReviewKind != qa.ReviewBlackbox || len(manifest.Cases) != 2 ||
		manifest.Cases[0].Oracle != successOracle || manifest.Cases[1].Oracle != failureOracle ||
		len(manifest.Edges) != 2 || manifest.Edges[0].PointID != "AC-001" || manifest.Edges[1].PointID != "AC-001" ||
		manifest.Edges[0].CaseID != manifest.Cases[0].CaseID || manifest.Edges[1].CaseID != manifest.Cases[1].CaseID {
		t.Fatalf("the accepted sibling design lost its original case and coverage: %+v", manifest)
	}
	control, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	accepted, controlled, err := f.SubmitConversationControl(host.Call{}, control)
	if err != nil || accepted.Status != "ACCEPTED" || controlled.PendingRequirementAsk == nil ||
		controlled.PendingRequirementAsk.RequestID != accepted.RequestID {
		t.Fatalf("the requirement change did not hold the current run: %+v %v", accepted, err)
	}
	select {
	case err := <-done:
		completed = true
		t.Fatalf("check ended before its original release: %v", err)
	default:
	}
	if err := os.WriteFile(filepath.Join(workspace, ".gates", "tmp", "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	err = <-done
	completed = true
	if err != nil {
		t.Fatal(err)
	}
	factNumber := 0
	for number, fact := range tools.facts {
		if fact.Kind == "edit" {
			factNumber = number + 1
			break
		}
	}
	if factNumber == 0 {
		t.Fatal("original mutation fact missing")
	}
	fact := tools.facts[factNumber-1]
	checkDirectory := editCheckDirectory(fact, factNumber, 0)
	value, err := readJSONFile(filepath.Join(checkDirectory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !vcs.SamePath(fact.Job, editor.Directory) || "sha256:"+textOf(getOf(value, "native_request_digest")) != editor.RequestDigest ||
		getOf(getOf(value, "check"), "command") != checkCommand {
		t.Fatal("edit check did not retain its original issued command and execution", value)
	}
	receipt, err := editCheckReceipt(checkDirectory, objectOrEmpty(value))
	if err != nil || !proofcodec.ValuesEqual(receipt["exit_code"], 0) ||
		string(readTestFileBytes(t, filepath.Join(checkDirectory, "stdout.log"))) != "original-check" {
		t.Fatal(receipt, err)
	}
	_, err = tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"forbidden.txt","content":"after control"}`))
	var rejected *workflow.RejectedError
	if !errors.As(err, &rejected) || rejected.Code != workflow.CodeChangeBarrierActive {
		t.Fatal("the pending requirement change did not reject a fresh write", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "forbidden.txt")); !os.IsNotExist(err) {
		t.Fatal("unissued write after control", err)
	}
	t.Log("real admission released before original check completed; sibling result and Phase A control accepted")
}

func submitFixtureExecutionObservation(t *testing.T, f *app.Application, operation workflow.ExecutionOperation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause) (workflow.ExecutionObservation, app.Run) {
	t.Helper()
	handle, err := json.Marshal(map[string]string{"fixtureExecution": operation.Ref.ExecutionID})
	if err != nil {
		t.Fatal(err)
	}
	fact := workflow.ExecutionObservation{
		Ref: operation.Ref, RequestDigest: operation.RequestDigest, Kind: kind, Cause: cause,
		EventID:   operation.Ref.ExecutionID + ":fixture:" + string(kind),
		Source:    filepath.Join(operation.Directory, "fixture-"+string(kind)+".json"),
		Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: handle},
	}
	if err := writeAtomicJSON(fact.Source, fact); err != nil {
		t.Fatal(err)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := f.Submit(event)
	if err != nil || accepted.Status != "ACCEPTED" || accepted.ActionID != operation.Material.ActionID {
		t.Fatal("isolated original execution observation was rejected", accepted, err)
	}
	return fact, run
}
