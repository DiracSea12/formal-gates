package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func TestExecutionContinuationKeepsMaterialAndProjectsCurrentQualification(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	plan := commandPlan()
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{
		{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check each source edit"},
		{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build project"},
		{ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Test project"},
	}
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, plan, "quality")
	action, _ := d.action("engine.development.batch.v6")
	original, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	if !original.ReadOnly || !original.Material.ReadOnly {
		t.Fatal("preparation did not preserve read-only policy")
	}
	d.receipt(action)
	material, err := os.ReadFile(original.Material.Path)
	if err != nil {
		t.Fatal(err)
	}
	var frozen worker.Material
	if err := json.Unmarshal(material, &frozen); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.f.admission.Target, "prompts", "actions", "development-worker.md"), []byte("# Future development source\nA later task has a different role source.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	invocation, err := d.f.readNativeWorkerInvocation(original.Directory)
	if err != nil {
		t.Fatal(err)
	}
	input, err := d.f.workerContext(invocation)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(worker.DevelopmentContinuation{Commands: []string{commandfixture.Shell("printf edit", "[Console]::WriteLine('edit')"), commandfixture.Shell("printf build", "[Console]::WriteLine('build')"), commandfixture.Shell("printf tests", "[Console]::WriteLine('tests')")}, Summary: "Prepared original calls", RemainingWork: "Implement original responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, d.eventID(), answer, definition.Digest(answer), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = original.Ref
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatal("active progress was not accepted", accepted)
	}
	context, err := d.f.dependencies.ExecutionContext(original.Directory)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := worker.ReadOnly(context)
	if err != nil || readOnly || context.Validation.Development.Result == nil || context.Validation.Development.Result.Digest == "" {
		t.Fatal("active continuation lost current business qualification", readOnly, err)
	}
	before := driverState(t, d)
	if _, execution, err := before.Execution(original.Ref); err != nil || execution.Termination() != nil {
		t.Fatal("checkpoint fabricated native termination", err)
	}
	d.submit(fixtureExecutionFact(t, d.f, original, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	replacement, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Ref.ExecutionID == original.Ref.ExecutionID || replacement.Ref.AttemptID != original.Ref.AttemptID || replacement.Material != original.Material || replacement.ReadOnly || replacement.SourceResult != before.Results[action].Digest {
		t.Fatal("continuation changed original attempt/material or lost current execution policy")
	}
	request := fixtureNativeRequest(t, replacement)
	if request["read_only"] != false {
		t.Fatal("new request did not carry the current policy")
	}
	prompt := request["prompt"].(string)
	if strings.Contains(prompt, "先提交缺少的编辑检查调用") || !strings.Contains(prompt, "工作区允许本职责范围内的编辑。") || !strings.Contains(prompt, "读取 progress") {
		t.Fatal("native continuation prompt does not describe its current writable responsibility")
	}
	if strings.Contains(prompt, "Future development source") || strings.Count(prompt, frozen.Prompts.Actions[0].Content) != 1 {
		t.Fatal("current duty rendering replaced its originally selected role source")
	}
	tools := nativeToolDeclarations(t, replacement.Directory, hostWorkerServices(d.f))
	projected, err := frozen.Render(context)
	if err != nil || fixturePrompt(t, replacement, projected) != prompt {
		t.Fatal("the continuation prompt differs from its current duty", err)
	}
	schema, err := worker.ResultSchema(context)
	if err != nil || !jsonValuesEqual(tools[1]["inputSchema"], schema) {
		t.Fatal("the continuation did not declare the format of its duty", err)
	}
	if body, err := os.ReadFile(original.Material.Path); err != nil || !bytes.Equal(body, material) {
		t.Fatal("continuation changed frozen material bytes", err)
	}
	d.reopen()
	observed, err := d.f.ExecutionOperation(replacement.Ref)
	if err != nil || observed.ReadOnly || observed.Material != original.Material {
		t.Fatal("reopen lost signed current request policy", err)
	}
	var group sync.WaitGroup
	operations := make(chan workflow.ExecutionOperation, 2)
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Error(err)
				return
			}
			operations <- operation
		}()
	}
	group.Wait()
	close(operations)
	for operation := range operations {
		if operation.Ref != replacement.Ref || !bytes.Equal(operation.Request, replacement.Request) {
			t.Fatal("parallel observation changed the current continuation request")
		}
	}
	if _, err := os.Stat(filepath.Join(replacement.Directory, "native-request.json")); err != nil {
		t.Fatal(err)
	}
}

func TestManagedProgressUpdatesCurrentQualificationWithoutEndingNativeWriter(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	plan := commandPlan()
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check each source edit"}, {ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build project"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Test project"}}
	plan.Batches[0].Artifacts = append(plan.Batches[0].Artifacts, "continued.txt")
	d := plannedValidationDriverAtVCS(t, root, host.Codex, nil, base, nil, plan, "quality")
	action, _ := d.action("engine.development.batch.v6")
	bindHostWorkerDependencies(d.f)
	controller := messageControllerSession(t, d)
	operation, err := fixtureExecution(t, d.f, action, controller)
	if err != nil {
		t.Fatal(err)
	}
	const child = "11111111-1111-4111-8111-111111111111"
	const turn = "33333333-3333-4333-8333-333333333333"
	rollout := filepath.Join(operation.Directory, "original-native-events.jsonl")
	appendRecord := func(kind string, payload any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"type": kind, "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(rollout, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.Write(append(body, '\n'))
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	agent := "/root/" + operation.Locator
	appendRecord("session_meta", map[string]any{"id": child, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": operation.Parent, "agent_path": agent}}}})
	appendRecord("event_msg", map[string]string{"type": "task_started", "turn_id": turn})
	model, effort := operation.Choice.Model, operation.Choice.ReasoningEffort
	if model == "" {
		model = "original-model"
	}
	if effort == "" {
		effort = "high"
	}
	appendRecord("turn_context", map[string]string{"turn_id": turn, "model": model, "effort": effort, "cwd": operation.Workspace})
	reference, _ := json.Marshal(host.Invocation{Provider: host.Codex, Parent: operation.Parent, Session: child, Transcript: rollout, AgentPath: agent})
	started := executionStarted(t, operation)
	started.Reference = workflow.NativeHandle{Provider: host.Codex, Payload: reference}
	d.submit(executionEvent(t, started))
	_, submittedExecution, err := driverState(t, d).Execution(operation.Ref)
	if err != nil {
		t.Fatal(err)
	}
	dependencies := d.f.dependencies
	services := hostWorkerServices(d.f)
	originalBytes, err := os.ReadFile(operation.Material.Path)
	if err != nil {
		t.Fatal(err)
	}
	commands := []string{commandfixture.Shell("printf edit", "[Console]::WriteLine('edit')"), commandfixture.Shell("printf build", "[Console]::WriteLine('build')"), commandfixture.Shell("printf tests", "[Console]::WriteLine('tests')")}
	preparation, _ := json.Marshal(worker.DevelopmentContinuation{Commands: commands, Summary: "Prepared original calls", RemainingWork: "Implement original responsibility"})
	for range 2 {
		if _, err := workertest.Tool(operation.Directory, "submit", child, preparation, services); err != nil {
			t.Fatal("original managed preparation", err)
		}
	}
	first := driverState(t, d)
	originalResult := first.Results[action]
	if originalResult.Validation == nil || originalResult.Validation.Status != "CONTINUE" || originalResult.SourceResult != "" {
		t.Fatal("managed preparation was not admitted as original progress")
	}
	_, execution, err := first.Execution(operation.Ref)
	if err != nil || execution.Termination() != nil || !reflect.DeepEqual(execution.Observed, submittedExecution.Observed) {
		t.Fatal("preparation ended the native writer", err)
	}
	current, err := dependencies.ExecutionContext(operation.Directory)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := worker.ReadOnly(current)
	if err != nil || readOnly {
		t.Fatal("managed progress did not unlock current qualification", err)
	}
	if current.Pending.ActionID != action || current.Pending.AttemptID != operation.Ref.AttemptID ||
		!reflect.DeepEqual(current.Validation.Development.Result, &originalResult) {
		t.Fatal("current context did not retain the original duty and accepted progress")
	}
	if prompt := fixtureNativeRequest(t, operation)["prompt"].(string); !strings.Contains(prompt, "被接纳之后可以在本职责范围内编辑") || strings.Contains(prompt, "工作区只读。") {
		t.Fatal("the first prompt did not tell the child when it may edit")
	}
	progressValue, err := workertest.Tool(operation.Directory, "workspace", child, json.RawMessage(`{"action":"context","section":"progress","entry":1}`), services)
	if err != nil {
		t.Fatal("read accepted progress through the original workspace", err)
	}
	page := progressValue.(map[string]any)
	var toolProgress struct {
		worker.DevelopmentContinuation
		Status string `json:"status"`
	}
	if err := json.Unmarshal(contextBody(t, page, "progress", 1), &toolProgress); err != nil || toolProgress.Status != "CONTINUE" ||
		toolProgress.Summary != "Prepared original calls" || toolProgress.RemainingWork != "Implement original responsibility" ||
		!reflect.DeepEqual(toolProgress.Commands, commands) {
		t.Fatalf("workspace lost the accepted progress and its original entry: %+v %v", page, err)
	}
	if _, err := workertest.Tool(operation.Directory, "workspace", child, json.RawMessage(`{"action":"create","name":"continued.txt","content":"accepted continuation"}`), services); err != nil {
		t.Fatal("managed write after accepted progress", err)
	}
	if body, err := os.ReadFile(filepath.Join(operation.Workspace, "continued.txt")); err != nil || string(body) != "accepted continuation" {
		t.Fatal("managed write did not preserve its actual content", string(body), err)
	}
	beforeInvalid := driverState(t, d)
	factsPath := filepath.Join(filepath.Dir(operation.Directory), "tool-facts.jsonl")
	beforeFacts, err := os.ReadFile(factsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"summary":"Prepared implementation; not submitting a completion candidate"}`,
		`{"summary":"Implemented","completion":{"dod":[],"handoff":"  "}}`,
	} {
		if _, err := workertest.Tool(operation.Directory, "submit", child, json.RawMessage(raw), services); err == nil {
			t.Fatal("invalid completion was accepted before publication")
		}
	}
	afterInvalid := driverState(t, d)
	afterFacts, err := os.ReadFile(factsPath)
	if err != nil || !bytes.Equal(beforeFacts, afterFacts) || !reflect.DeepEqual(beforeInvalid, afterInvalid) {
		t.Fatal("invalid completion changed the original state, attempt or tool facts", err)
	}
	progressBody := worker.DevelopmentContinuation{Summary: "Prepared implementation structure", RemainingWork: "Complete original implementation"}
	progress, _ := json.Marshal(progressBody)
	disconnected := services
	disconnected.Observed = func(context.Context, string, ...string) error {
		return errors.New("original callback channel unavailable")
	}
	if _, err := workertest.Tool(operation.Directory, "submit", child, progress, disconnected); err == nil || !strings.Contains(err.Error(), "original callback channel unavailable") {
		t.Fatal("submission did not retain its actual callback failure", err)
	}
	if !reflect.DeepEqual(afterInvalid, driverState(t, d)) {
		t.Fatal("disconnected callback changed the original attempt before admission")
	}
	publishedFacts, err := os.ReadFile(factsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(publishedFacts), []byte("\n"))
	var published struct {
		Kind    string `json:"kind"`
		Content []byte `json:"content"`
	}
	if err := json.Unmarshal(lines[len(lines)-1], &published); err != nil {
		t.Fatal(err)
	}
	var submitted worker.DevelopmentContinuation
	if err := json.Unmarshal(published.Content, &submitted); err != nil || published.Kind != "semantics" || !reflect.DeepEqual(submitted, progressBody) {
		t.Fatal("disconnected callback lost its valid original semantic evidence", err)
	}
	if _, err := workertest.Tool(operation.Directory, "submit", child, progress, services); err != nil {
		t.Fatal("second managed progress", err)
	}
	if recovered, err := os.ReadFile(factsPath); err != nil || !bytes.Equal(publishedFacts, recovered) {
		t.Fatal("callback replay changed the original immutable evidence", err)
	}
	second := driverState(t, d)
	if second.Results[action].SourceResult != originalResult.Digest || second.Results[action].Digest == originalResult.Digest {
		t.Fatal("next progress lost the original predecessor")
	}
	if _, err := workertest.Tool(operation.Directory, "submit", child, preparation, services); err != nil {
		t.Fatal("repeated original progress", err)
	}
	replayed := driverState(t, d)
	if !reflect.DeepEqual(second.Results, replayed.Results) || !reflect.DeepEqual(second.RecoverableResults, replayed.RecoverableResults) {
		t.Fatal("old preparation was reinterpreted as new progress")
	}
	if body, err := os.ReadFile(operation.Material.Path); err != nil || !bytes.Equal(body, originalBytes) {
		t.Fatal("managed progress changed frozen material", err)
	}
	appendRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": turn})
	source, err := harness.HostWorkerResultSource(operation.Directory, services)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := harness.NativeWorkerResultEvidence(host.Codex, operation.Directory, source, services)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Digest != second.Results[action].PayloadDigest || evidence.SourceResult != originalResult.Digest {
		t.Fatal("terminal evidence replaced the original progress identity")
	}
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "original-live-progress-ended"
	ended.SourceResult = filepath.Join(operation.Directory, "source.json")
	if _, err := d.f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, executionEvent(t, ended)); err != nil {
		t.Fatal(err)
	}
	after := driverState(t, d)
	if !reflect.DeepEqual(second.Results, after.Results) || !reflect.DeepEqual(second.RecoverableResults, after.RecoverableResults) {
		t.Fatal("native termination admitted progress twice")
	}
	next, err := fixtureExecution(t, d.f, action, controller)
	if err != nil {
		t.Fatal(err)
	}
	if next.Ref.AttemptID != operation.Ref.AttemptID || next.Ref.ExecutionID == operation.Ref.ExecutionID || next.SourceResult != second.Results[action].Digest {
		t.Fatal("continuation replacement lost original duty or predecessor")
	}
	currentInvocation := codexWorkerSource(t, next, "44444444-4444-4444-8444-444444444444", "completed-development")
	currentReference, err := json.Marshal(currentInvocation)
	if err != nil {
		t.Fatal(err)
	}
	currentStarted := executionStarted(t, next)
	currentStarted.Reference = workflow.NativeHandle{Provider: host.Codex, Payload: currentReference}
	d.submit(executionEvent(t, currentStarted))
	listing, err := workertest.Tool(next.Directory, "workspace", currentInvocation.Session, json.RawMessage(`{"action":"list"}`), services)
	if err != nil {
		t.Fatal(err)
	}
	entries := listing.(map[string]any)
	var entry int
	for _, value := range entries["entries"].([]any) {
		item := value.(map[string]any)
		if item["name"] == "app.go" {
			entry = item["entry"].(int)
		}
	}
	if entry == 0 {
		t.Fatal("current native workspace did not publish the original implementation")
	}
	readArguments, _ := json.Marshal(map[string]any{"action": "read", "listing": entries["listing"], "entry": entry})
	read, err := workertest.Tool(next.Directory, "workspace", currentInvocation.Session, readArguments, services)
	if err != nil {
		t.Fatal(err)
	}
	editArguments, _ := json.Marshal(map[string]any{"action": "replace", "read": read.(map[string]any)["read"], "from": 2, "to": 2, "content": "func main() { println(\"ready\") }\n"})
	if _, err := workertest.Tool(next.Directory, "workspace", currentInvocation.Session, editArguments, services); err != nil {
		t.Fatal("continued native implementation edit", err)
	}
	if body, err := os.ReadFile(filepath.Join(next.Workspace, "app.go")); err != nil || string(body) != "package main\nfunc main() { println(\"ready\") }\n" {
		t.Fatal("continued native edit did not preserve its actual candidate bytes", string(body), err)
	}
	currentInput, err := dependencies.ExecutionContext(next.Directory)
	if err != nil {
		t.Fatal(err)
	}
	evidenceCompletion := batchEvidence(*currentInput.Validation).Completion
	completion := &worker.Completion{Handoff: evidenceCompletion.Handoff}
	for _, criterion := range currentInput.Validation.Development.Batch.DoD {
		completion.DoD = append(completion.DoD, evidenceCompletion.DoD[criterion.ID])
	}
	for _, point := range evidenceCompletion.RequirementResults {
		completion.Requirements = append(completion.Requirements, point.Evidence)
	}
	completedAnswer, err := json.Marshal(worker.Development{Summary: "Implemented the original candidate; approved checks remain owned by the program", Completion: completion})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := workertest.Tool(next.Directory, "submit", currentInvocation.Session, completedAnswer, services); err != nil {
			t.Fatal("original completed native candidate", err)
		}
	}
	completionState := driverState(t, d)
	completedResult, staged := completionState.StagedResults[next.Ref.ExecutionID]
	if !staged {
		t.Fatal("live native candidate did not retain its staged completion before original termination")
	}
	if completedResult.Validation.Status != "PASS" || completedResult.SourceResult != second.Results[action].Digest || !reflect.DeepEqual(completedResult.Validation.Development.Commands, commands) || !jsonValuesEqual(completedResult.Validation.Development.Completion, evidenceCompletion) {
		t.Fatalf("completed native candidate lost prepared commands, predecessor or required evidence: staged=%t status=%s source=%s wantSource=%s development=%+v wantCompletion=%+v rejected=%+v", staged, completedResult.Validation.Status, completedResult.SourceResult, second.Results[action].Digest, completedResult.Validation.Development, evidenceCompletion, completionState.RejectedResults[action])
	}
	appendHostWorkerRecord(t, currentInvocation.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": "completed-development"})
	currentEnded := currentStarted
	currentEnded.Kind, currentEnded.Cause, currentEnded.EventID = workflow.ExecutionEnded, workflow.ExecutionCompleted, "completed-native-development"
	currentEnded.SourceResult = filepath.Join(next.Directory, "source.json")
	if _, err := d.f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, executionEvent(t, currentEnded)); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.drive()
	completedState := driverState(t, d)
	if completedState.TaskStatusOf(next.Ref.Task) != workflow.TaskTerminal || !reflect.DeepEqual(completedState.Results[action], completedResult) {
		t.Fatal("approved real checks did not complete the original native responsibility")
	}
	checks := completedState.Results[action].Validation.Development.Commands
	if !reflect.DeepEqual(checks, commands) || !bytes.Equal(originalBytes, readWorkerFile(t, operation.Material.Path)) {
		t.Fatal("completion rewrote approved calls or frozen material")
	}
	verifiedChecks := map[string]bool{}
	for _, receipt := range completedState.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.AdapterEvidence == nil {
			continue
		}
		body, err := json.Marshal(receipt.AdapterEvidence.Values)
		if err != nil {
			t.Fatal(err)
		}
		var evidence workflow.CheckEvidence
		if err := json.Unmarshal(body, &evidence); err != nil {
			t.Fatal(err)
		}
		if evidence.SourceActionID != action {
			continue
		}
		var request checkExecutionRequest
		if err := json.Unmarshal(readWorkerFile(t, filepath.Join(evidence.Directory, "request.json")), &request); err != nil {
			t.Fatal(err)
		}
		name := ""
		for i, command := range commands {
			argv, err := qa.CommandInvocation(command)
			if err != nil {
				t.Fatal(err)
			}
			if reflect.DeepEqual(request.Argv, argv) {
				name = []string{"edit", "build", "tests"}[i]
			}
		}
		if name == "" || evidence.ExitCode != 0 || !strings.Contains(string(readWorkerFile(t, filepath.Join(evidence.Directory, "stdout.log"))), name) || len(readWorkerFile(t, filepath.Join(evidence.Directory, "stderr.log"))) != 0 {
			t.Fatal("approved check differs from its original prepared call or actual streams", request.Argv, evidence)
		}
		verifiedChecks[name] = true
	}
	if len(verifiedChecks) != 3 {
		t.Fatal("completion lacks all three original approved check execution records")
	}
}
