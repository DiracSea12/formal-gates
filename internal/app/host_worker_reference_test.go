package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/workflow"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestClaudeHostWorkerReferenceRetainsCurrentContinuationOnRecovery(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted=%t", interrupted), func(t *testing.T) {
			claudeHostWorkerContinuation(t, interrupted)
		})
	}
}

func claudeHostWorkerContinuation(t *testing.T, interrupted bool) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "PROGRAMDATA", "TEMP", "TMP", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, home)
	}
	f, root := workerMaterialHostFacade(t, host.Claude, OwnerBinding{Session: "native-parent"})
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{
			"product-review":  {Provider: fixtureProvider},
			"start-readiness": {Provider: fixtureProvider},
			"development":     {Provider: host.Claude, Model: "opus", ReasoningEffort: "max"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var product workflow.WorkerMaterial
	for _, material := range run.WorkerMaterials {
		product = material
	}
	issued, err := readWorkerMaterial(product)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: issued.Input.RequirementDocument.ContentDigest, provider: fixtureProvider, git: vcs.New(root, nil)}
	plan := commandPlan()
	var commands []string
	for i := range plan.Batches[0].Checks {
		check := &plan.Batches[0].Checks[i]
		commands = append(commands, check.Command)
		check.Goal, check.Command = check.Command, ""
	}
	passPreDevelopmentReviews(t, d, plan)

	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, _ := d.action("engine.development.batch.v6")
	material := d.run.WorkerMaterials[action]

	bindHostWorkerDependencies(f)
	operation, err := fixtureExecution(t, f, action)
	if err != nil {
		t.Fatal(err)
	}
	frozen := readWorkerFile(t, material.Path)
	request := readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))
	reference := claudeWorkerSource(t, operation, "preparation-child", "preparation-turn")
	admitNativeChild(t, f, operation, claudeNativeFact(t, operation, reference, workflow.ExecutionRunning, "", "running"))
	preparation, _ := json.Marshal(map[string]any{"summary": "Prepared checks", "commands": commands, "remainingWork": "Implement the command"})
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, preparation, hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	current, err := f.dependencies.ExecutionContext(operation.Directory)
	if err != nil || current.Validation == nil || current.Validation.Development == nil || current.Validation.Development.Result == nil {
		t.Fatal("live preparation did not update current development context", err)
	}
	if readOnly, err := worker.ReadOnly(current); err != nil || readOnly {
		t.Fatal("accepted commands did not grant current managed implementation", err)
	}
	state, _ := f.engine.Load()
	_, active, _ := state.State.Execution(operation.Ref)
	if active.Termination() != nil {
		t.Fatal("progress submission fabricated native completion")
	}
	complete := func(op workflow.ExecutionOperation, ref host.Invocation) workflow.ExecutionObservation {
		claudeNativeCompletion(t, ref)
		appendNativeRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": ref.Turn, "agentId": ref.Session, "reason": "answer", "isAborted": false}})
		fact := claudeNativeFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed")
		admitNativeChild(t, f, op, fact)
		return fact
	}
	originalEnd := complete(operation, reference)
	next, err := fixtureExecution(t, f, action)
	if err != nil || next.Ref.AttemptID != operation.Ref.AttemptID || next.Ref.ExecutionID == operation.Ref.ExecutionID || next.Material != material || next.SourceResult == "" {
		t.Fatal("completed progress lost immutable duty or original predecessor", next, err)
	}
	nextReference := claudeWorkerSource(t, next, "implementation-child", "implementation-turn")
	admitNativeChild(t, f, next, claudeNativeFact(t, next, nextReference, workflow.ExecutionRunning, "", "running"))
	f, err = f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		admitNativeChild(t, f, operation, originalEnd)
		currentOp, err := f.WorkerExecution(next.Ref, host.Call{Provider: host.Claude, Session: nextReference.Session, Parent: next.Parent})
		if err != nil || currentOp.Ref != next.Ref {
			t.Fatal("old source replay moved the current native reference", err)
		}
		if _, err := f.WorkerExecution(operation.Ref, host.Call{Provider: host.Claude, Session: reference.Session, Parent: operation.Parent}); err == nil {
			t.Fatal("retired native reference retained write qualification")
		}
	}
	if interrupted {
		content := json.RawMessage(`{"action":"create","name":"interrupt.txt","content":"completed work before host interruption\n"}`)
		if _, err := workertest.Tool(next.Directory, "workspace", nextReference.Session, content, hostWorkerServices(f)); err != nil {
			t.Fatal(err)
		}
		changed := filepath.Join(next.Workspace, "interrupt.txt")
		appendNativeRecord(t, nextReference.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"turnId": nextReference.Turn, "agentId": nextReference.Session, "reason": "aborted", "isAborted": true}})
		admitNativeChild(t, f, next, claudeNativeFact(t, next, nextReference, workflow.ExecutionEnded, workflow.ExecutionInterrupted, "killed"))
		f, err = f.dependencies.Open(root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		replacement, err := fixtureExecution(t, f, action)
		if err != nil || replacement.Ref.AttemptID != next.Ref.AttemptID || replacement.Ref.ExecutionID == next.Ref.ExecutionID || replacement.Material != material || !vcs.SamePath(replacement.Workspace, next.Workspace) {
			t.Fatal("interruption lost same-attempt workspace", replacement, err)
		}
		if body, err := os.ReadFile(changed); err != nil || string(body) != "completed work before host interruption\n" {
			t.Fatal("replacement discarded original managed work", err)
		}
		next = replacement
		nextReference = claudeWorkerSource(t, next, "replacement-child", "replacement-turn")
		admitNativeChild(t, f, next, claudeNativeFact(t, next, nextReference, workflow.ExecutionRunning, "", "running"))
	}
	if _, err := workertest.Tool(next.Directory, "submit", nextReference.Session, json.RawMessage(`{"summary":"Continued implementation","remainingWork":"Complete the command"}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	complete(next, nextReference)
	state, _ = f.engine.Load()
	attempt, execution, err := state.State.Execution(next.Ref)
	if err != nil || attempt.BusinessFailures != 0 || execution.Termination() == nil || state.State.Results[action].Execution != next.Ref {
		t.Fatal("continued original result lost exact source or spent retry", err)
	}
	if !bytes.Equal(frozen, readWorkerFile(t, material.Path)) || !bytes.Equal(request, readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json"))) {
		t.Fatal("continuation changed original immutable payload")
	}
}
