package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

func TestManagedEditCheckClaimsTheOriginalSourceAndRecoversItsReceipt(t *testing.T) {
	const approved = "go test '' '$literal'"
	work := commandPlan()
	work.Batches[0].Checks = append(work.Batches[0].Checks, plan.DevelopmentCheck{ID: "edit", Purpose: plan.CheckEdit, Goal: "Verify the original edit"})
	d, caller, preparation := controllerCommandRunner(t, work, true)
	f := d.f
	issued := fixtureNativeRequest(t, preparation)
	controller, _ := signedRequestGrant(issued)["handoff"].(map[string]any)
	if !preparation.ReadOnly || controller["editChecks"] != true {
		t.Fatalf("original preparation did not sign its controller while read-only: %+v", issued)
	}
	action := preparation.Material.ActionID
	input, ok := driverState(t, d).WorkerInput(action, f.definition)
	if !ok {
		t.Fatal("original preparation has no issued worker input")
	}
	answer, err := json.Marshal(worker.DevelopmentContinuation{Commands: []string{approved}, Summary: "Prepared original edit check", RemainingWork: "Implement original responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, d.eventID(), answer, definition.Digest(answer), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = preparation.Ref
	if result := d.submit(event); result.Status != "ACCEPTED" {
		t.Fatal("original preparation was not admitted", result)
	}
	accepted := driverState(t, d).Results[action]
	const thread = "original-codex-thread"
	handle := workflow.NativeHandle{Provider: host.Codex, Payload: json.RawMessage(`{"threadId":"` + thread + `","toolsDigest":"original-tools"}`)}
	f.dependencies.WorkerResultEvidence = func(provider, directory string, source map[string]any) (worker.ResultSource, error) {
		if provider != host.Codex || directory != preparation.Directory || source["threadId"] != thread {
			return worker.ResultSource{}, fmt.Errorf("continuation differs from the original Codex turn")
		}
		return worker.ResultSource{Digest: accepted.PayloadDigest, SourceResult: accepted.SourceResult, TurnID: accepted.TurnID,
			Continuation: func() (workflow.NativeHandle, error) { return handle, nil }}, nil
	}
	ended := fixtureExecutionFact(t, f, preparation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	ended.Execution.SourceResult = filepath.Join(preparation.Directory, "source.json")
	if err := os.WriteFile(ended.Execution.SourceResult, []byte(`{"threadId":"`+thread+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.submit(ended)
	op, err := f.prepareExecution(t.Context(), action, Session{Provider: caller.Provider, Parent: caller.Session, Caller: caller})
	if err != nil || op == nil || op.ReadOnly || op.Ref.AttemptID != preparation.Ref.AttemptID {
		t.Fatalf("original preparation did not continue as a writable duty: %+v %v", op, err)
	}
	requestContinuation := fixtureNativeRequest(t, *op)
	if !jsonValuesEqual(requestContinuation["continuation"], handle) || !jsonValuesEqual(signedRequestGrant(requestContinuation), signedRequestGrant(issued)) {
		t.Fatal("continuation changed the signed controller or native thread")
	}
	d.submit(executionEvent(t, executionStarted(t, *op)))
	material, err := readWorkerMaterial(op.Material)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(op.Workspace, "app.go")
	if err := os.WriteFile(file, []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := worker.EditCheckWorkspaceDigest(material.Input, lifecycle.VCSRuntimeFiles(f.runtimeFiles))
	if err != nil {
		t.Fatal(err)
	}
	check := workflow.NativeEditCheck{Edit: 1, Check: 1, Argv: []string{"go", "test", "", "$literal"}, Environment: map[string]string{"FORMAL_GATES_WORKSPACE": op.Workspace}, SourceDigest: source}
	directory := workflow.NativeEditCheckDirectory(op.Directory, check.Edit, check.Check)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"argv": check.Argv, "cwd": op.Workspace, "stdin": check.Stdin, "environment": check.Environment, "source_digest": source}
	body, err := proofcodec.CanonicalBody(request)
	if err != nil {
		t.Fatal(err)
	}
	check.RequestDigest = strings.TrimPrefix(definition.Digest(body), "sha256:")
	if err := os.WriteFile(filepath.Join(directory, "request.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	access, err := f.dependencies.AdmitWorkspaceExecution(op.Directory, requestContinuation)
	if err != nil || access.NativeEditCheck == nil {
		t.Fatalf("typed check is unavailable on the issued runner: %+v %v", access, err)
	}
	poll, err := access.NativeEditCheck("original-tool-edit:edit:1:1", check)
	access.Release()
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.RelayNativeCommands(caller)
	if err != nil || changed || len(ready) != 1 {
		t.Fatalf("original check action was not issued once: %+v %v", ready, err)
	}
	if err := os.WriteFile(file, []byte("package main\n// changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if claim, err := f.ClaimNativeCommand(ready[0].ActionID, caller); claim != nil || err == nil || !strings.Contains(err.Error(), "source differs") {
		t.Fatalf("changed source was eligible to execute: %+v %v", claim, err)
	}
	if err := os.WriteFile(file, []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	claim, err := f.ClaimNativeCommand(ready[0].ActionID, caller)
	if err != nil || claim == nil || claim.Delivery.ResultPath != filepath.Join(directory, "exit.json") {
		t.Fatalf("original edit check has a different execution or receipt: %+v %v", claim, err)
	}
	result := json.RawMessage(`{"exit_code":130,"error":"CANCELLED","dispatched":false}`)
	body, err = json.Marshal(map[string]any{"session": caller.Session, "turn": caller.Turn,
		"callId": claim.Delivery.NativeCall, "marker": NativeCommandMarker(*claim), "result": result})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claim.Delivery.ResultPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	if pending, err := poll(); err != nil || pending != nil {
		t.Fatalf("worker accepted a result before engine acceptance: %s %v", pending, err)
	}
	reconnected, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate, err := reconnected.ClaimNativeCommand(claim.ActionID, caller); err != nil || duplicate != nil {
		t.Fatalf("reconnection claimed the original check again: %+v %v", duplicate, err)
	}
	if _, changed, err := reconnected.RelayNativeCommands(host.Call{}); !changed || err != nil {
		t.Fatalf("original check result was not recovered: %v %v", changed, err)
	}
	if accepted, err := poll(); err != nil || !bytes.Equal(accepted, result) {
		t.Fatalf("worker did not receive its original cancelled check result: %s %v", accepted, err)
	}
	if err := CheckInstallationUpgrade(f.root, f.runID); err != nil {
		t.Fatalf("a DSH receipt retains the same installation contract: %v", err)
	}
}
