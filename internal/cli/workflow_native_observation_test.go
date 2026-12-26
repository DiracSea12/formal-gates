package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
)

func readNativeConsumerFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
func nativeConsumerState(t *testing.T, f *app.Application) *workflow.State {
	t.Helper()
	_, state, err := readNativeConsumerState(f)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func readNativeConsumerState(f *app.Application) (app.Run, *workflow.State, error) {
	run, err := f.Show()
	if err != nil {
		return run, nil, err
	}
	if run.Termination != nil {
		return run, run.Termination, nil
	}
	body, err := os.ReadFile(filepath.Join(f.Root(), app.EngineNamespace, run.RunID, "state.json"))
	if err != nil {
		return run, nil, err
	}
	var document struct{ Content workflow.State }
	if err := json.Unmarshal(body, &document); err != nil {
		return run, nil, err
	}
	return run, &document.Content, nil
}

func nativeConsumerOperations(f *app.Application) ([]workflow.ExecutionOperation, error) {
	_, state, err := readNativeConsumerState(f)
	if err != nil {
		return nil, err
	}
	var operations []workflow.ExecutionOperation
	for _, attempt := range state.Attempts {
		for _, execution := range attempt.Executions {
			if !app.IssuedExecutionPending(execution) {
				continue
			}
			ref := workflow.ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
			operation, err := f.ExecutionOperation(ref)
			if err != nil {
				return nil, err
			}
			operations = append(operations, operation)
		}
	}
	return operations, nil
}

// stopNativeRunner ends a runner the test issued before the test removes its
// directories. The detached runner is meant to outlive the request that started
// it, so the test owns its stop: the production start entry settles a launch
// still in flight, the supervisor cancellation stops the claimed process tree,
// and the wait ends only when that tree is observed stopped.
func stopNativeRunner(t *testing.T, operation workflow.ExecutionOperation, services harness.ExecutionServices) {
	t.Helper()
	operation.Kind = workflow.ExecutionStart
	fact, err := harness.PerformExecution(context.Background(), operation, services)
	if err != nil {
		t.Errorf("settle native runner %s: %v", operation.Ref.ExecutionID, err)
		return
	}
	if fact.Kind == workflow.ExecutionStartFailed || fact.Kind == workflow.ExecutionNotStarted {
		return
	}
	if err := harness.StopNativeJob(operation.Directory); err != nil {
		t.Errorf("stop native runner %s: %v", operation.Ref.ExecutionID, err)
		return
	}
	deadline := time.Now().Add(time.Minute)
	for !harness.NativeJobStopped(operation.Directory) {
		if time.Now().After(deadline) {
			t.Errorf("native runner %s was not observed stopped", operation.Ref.ExecutionID)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func nativeConsumerOperation[Reply workflowConsumption | hostReply](t *testing.T, view Reply) workflow.ExecutionOperation {
	t.Helper()
	var operations []workflow.ExecutionOperation
	switch reply := any(view).(type) {
	case workflowConsumption:
		operations = reply.Operations
	case hostReply:
		operations = reply.issued()
	}
	if len(operations) != 1 {
		t.Fatalf("expected one exact operation: %+v", view)
	}
	return operations[0]
}

// hostReply is what a host script gets back from one worker call: the facts it
// acts on and the text it gives the conversation.
type hostReply struct {
	workflowHostFacts
	text string
}

func hostAnswer(t *testing.T, value any, err error) hostReply {
	t.Helper()
	if err != nil {
		t.Fatal("the host script's call was rejected", err)
	}
	result := value.(mcp.ToolResult)
	return hostReply{result.Program.(workflowHostFacts), result.Text}
}

func (reply hostReply) issued() []workflow.ExecutionOperation {
	return dispatchedOperations(reply.Operations)
}

func dispatchedOperations(facts []workflowHostOperation) (operations []workflow.ExecutionOperation) {
	for _, operation := range facts {
		operations = append(operations, operation.ExecutionOperation)
	}
	return operations
}

// currentRun is the run as a new read of its state finds it.
func currentRun(t *testing.T, f *app.Application) app.Run {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func nativeConsumerRecord(t *testing.T, path string, record any) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewEncoder(file).Encode(record)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
}
func nativeConsumerSource(t *testing.T, op workflow.ExecutionOperation, child, turn string) host.Invocation {
	t.Helper()
	ref := host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: child, Transcript: filepath.Join(op.Directory, "original-session.jsonl")}
	switch op.Provider {
	case host.Codex:
		model, effort := op.Choice.Model, op.Choice.ReasoningEffort
		if model == "" {
			model = "native-model"
		}
		if effort == "" {
			effort = "high"
		}
		ref.AgentPath = "/root/" + op.Locator
		for _, row := range []any{
			map[string]any{"type": "session_meta", "payload": map[string]any{"id": child, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": op.Parent, "agent_path": ref.AgentPath}}}}},
			map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn}},
			map[string]any{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": model, "effort": effort}},
		} {
			nativeConsumerRecord(t, ref.Transcript, row)
		}
	case host.Claude:
		ref.AgentType, ref.Turn, ref.UsageTranscript = "formal-gates:"+op.Locator, turn, filepath.Join(op.Directory, "native-events.jsonl")
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "user", "uuid": "input-" + turn, "sessionId": op.Parent, "agentId": child, "isSidechain": true, "cwd": op.Workspace, "message": map[string]any{"content": "original native input"}})
		nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "api-request", "id": "request-" + turn, "sessionId": op.Parent, "agentId": child, "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
		nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.step", "event": map[string]any{"turnId": turn, "agentId": child, "index": 0, "model": "claude-opus-model", "effort": "max"}})
	default:
		t.Fatal("unsupported source fixture", op.Provider)
	}
	return ref
}
func nativeConsumerFact(t *testing.T, op workflow.ExecutionOperation, ref host.Invocation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause) workflow.ExecutionObservation {
	t.Helper()
	handle, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Reference: workflow.NativeHandle{Provider: op.Provider, Payload: handle}, Kind: kind, Cause: cause}
	if op.Provider == host.Claude {
		status := "running"
		switch cause {
		case workflow.ExecutionCompleted:
			status = "completed"
		case workflow.ExecutionFailed:
			status = "failed"
		case workflow.ExecutionInterrupted:
			status = "killed"
		}
		fact.Source = filepath.Join(op.Directory, "native-observation-"+string(kind)+".json")
		body, err := json.Marshal(struct {
			workflow.ExecutionObservation
			Native any `json:"native"`
		}{fact, map[string]any{"session": op.Parent, "agent": map[string]any{"id": ref.Session, "type": ref.AgentType, "status": status, "spawnedBy": "formal-gates", "parentId": ""}, "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn}}})
		if err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, fact.Source, string(body))
	}
	return fact
}
func nativeConsumerObserve(t *testing.T, streams IO, root string, op workflow.ExecutionOperation, fact workflow.ExecutionObservation) hostReply {
	t.Helper()
	value, err := callWorkflowWorker(workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "observe", Observation: fact}, streams)
	return hostAnswer(t, value, err)
}

func claimWorkerOperations(t *testing.T, streams IO, root, runID string) hostReply {
	t.Helper()
	streams.nativeTool = "worker"
	reply, err := callWorkflowWorker(workflowWorkerInput{Root: root, RunID: runID, Parent: streams.nativeCall.Session, Operation: "operations"}, streams)
	return hostAnswer(t, reply, err)
}

func TestNativeWorkerObservationBoundsUnavailableReentry(t *testing.T) {
	for _, provider := range []string{host.Claude, host.Codex} {
		t.Run(provider, func(t *testing.T) {
			var f *app.Application
			var root string
			var streams IO
			if provider == host.Claude {
				f, root, streams = claudeConsumer(t)
			} else {
				f, root, streams = codexConsumer(t)
			}
			view, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, view)
			if op.Kind != workflow.ExecutionStart {
				t.Fatal("initial boundary did not issue Start", op)
			}
			for range 2 {
				got := nativeConsumerOperation(t, claimWorkerOperations(t, streams, root, op.Ref.RunID))
				if got.Ref != op.Ref || got.Kind != workflow.ExecutionObserve {
					t.Fatal("reentry reissued unresolved native Start", got)
				}
			}
		})
	}
}
func TestLostNativeDispatchKeepsUnknownOriginalDuty(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	fact := harness.ExecutionOperationErrorFact(op, errors.New("original dispatch reply was lost"))
	nativeConsumerObserve(t, streams, root, op, fact)
	for range 2 {
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		view := claimWorkerOperations(t, streams, root, op.Ref.RunID)
		observed := nativeConsumerOperation(t, view)
		attempt, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || observed.Ref != op.Ref || observed.Kind != workflow.ExecutionObserve || execution.Observed.Kind != workflow.ExecutionStartUncertain || !strings.Contains(view.text, fact.Reason) || attempt.BusinessFailures != 0 {
			t.Fatal("unknown create lost original duty, reason or budget", view, err)
		}
		if outages := currentRun(t, f).ExecutionOutages; len(outages) != 1 || outages[0].LastConfirmed != "unknown" || outages[0].DurationMillis == nil || outages[0].ResultRecorded {
			t.Fatal("unknown create invented a native state or result", outages)
		}
	}
}

func TestClaudeCreationWaitsWithoutUnknownBeforeNativeInput(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	for range 2 {
		view := nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
		_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || execution.Observed != nil || execution.Reference.Provider != "" || view.Acceptance != "" || len(currentRun(t, f).Blocked) != 0 {
			t.Fatal("waiting for an original native event was recorded as unknown or accepted", execution, view, err)
		}
		if next := nativeConsumerOperation(t, view); next.Kind != workflow.ExecutionObserve || next.Ref != op.Ref {
			t.Fatal("normal pending replaced the original claimed creation", next)
		}
	}
	ref := host.Invocation{Provider: host.Claude, Parent: op.Parent, Session: "original-child", AgentType: "formal-gates:" + op.Locator,
		Transcript: filepath.Join(op.Directory, "original-child.jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
	birth := nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionStarted, ""))
	if birth.Acceptance != "ACCEPTED" || birth.Binding == nil {
		t.Fatal("the original creation has no actual acceptance receipt", birth)
	}
	payload, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if err := host.VerifyTool(expired, host.Call{Provider: host.Claude, Session: ref.Session, CallID: "unformed-call"}, payload, "worker", json.RawMessage(workerContextCall)); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("a birth handle granted a tool without original native input", err)
	}
	view := nativeConsumerObserve(t, streams, root, op, workflow.ExecutionObservation{})
	_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	if err != nil || execution.Observed.Kind != workflow.ExecutionStarted || view.Acceptance != "" || len(currentRun(t, f).Blocked) != 0 {
		t.Fatal("pending model input changed the accepted original creation", execution, view, err)
	}
	nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "user", "uuid": "original-input", "sessionId": op.Parent, "agentId": ref.Session, "isSidechain": true, "cwd": op.Workspace})
	nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "api-request", "id": "original-request", "sessionId": op.Parent, "agentId": ref.Session, "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
	nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.start", "event": map[string]any{"agentId": ref.Session, "turnId": "original-turn"}})
	nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.step", "event": map[string]any{"agentId": ref.Session, "turnId": "original-turn", "model": "claude-opus-model", "effort": "max", "index": 0}})
	view = nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	_, execution, err = nativeConsumerState(t, f).Execution(op.Ref)
	var original host.Invocation
	if err == nil {
		err = json.Unmarshal(execution.Reference.Payload, &original)
	}
	if err != nil || original != ref || execution.Observed.Kind != workflow.ExecutionRunning || view.Acceptance != "ACCEPTED" || len(currentRun(t, f).Blocked) != 0 {
		t.Fatal("formed native input did not continue through the original acceptance path", execution, view, err)
	}
}

func TestClaudeColdReadRecoversUnrecordedOriginalCreation(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	ready, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	operation := nativeConsumerOperation(t, ready)
	original := nativeConsumerSource(t, operation, "33333333-3333-4333-8333-333333333333", "original-turn")
	started := nativeConsumerFact(t, operation, original, workflow.ExecutionStarted, "")
	reopened, err := streams.Application.Open(root, operation.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	_, before, err := nativeConsumerState(t, reopened).Execution(operation.Ref)
	if err != nil || before.Observed != nil || before.Reference.Provider != "" {
		t.Fatal("fixture unexpectedly admitted the original creation", err)
	}
	recovered := nativeConsumerObserve(t, streams, root, operation, workflow.ExecutionObservation{})
	_, current, err := nativeConsumerState(t, reopened).Execution(operation.Ref)
	if err != nil || current.Reference.Provider != original.Provider || current.Observed == nil ||
		current.Observed.Kind != workflow.ExecutionStarted || current.Observed.Source != started.Source ||
		recovered.Acceptance != "ACCEPTED" {
		t.Fatal("cold read failed to admit the unrecorded original creation", err)
	}
	revision := currentRun(t, reopened).Revision
	pending := nativeConsumerObserve(t, streams, root, operation, workflow.ExecutionObservation{})
	if run := currentRun(t, reopened); pending.Acceptance != "" || run.Revision != revision || len(run.Blocked) != 0 {
		t.Fatal("the recorded creation was reported as another observation", pending.Acceptance, run.Blocked)
	}
	running := nativeConsumerFact(t, operation, original, workflow.ExecutionRunning, "")
	observed := nativeConsumerObserve(t, streams, root, operation, workflow.ExecutionObservation{})
	_, current, err = nativeConsumerState(t, reopened).Execution(operation.Ref)
	if err != nil || current.Observed == nil || current.Observed.Kind != workflow.ExecutionRunning ||
		current.Observed.Source != running.Source || observed.Acceptance != "ACCEPTED" {
		t.Fatal("cold read missed the original running evidence", err)
	}
}

func TestClaudeUnavailableNativeWorkerReturnsOriginalBoundaryAfterRestart(t *testing.T) {
	testClaudeWorkerRecovery(t, "unobservable")
}
func TestClaudePendingNativeInputRetainsObservableOriginalDispatch(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	ref := nativeConsumerSource(t, op, "original-child", "original-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	f, err = streams.Application.Open(root, op.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	view := claimWorkerOperations(t, streams, root, op.Ref.RunID)
	got := nativeConsumerOperation(t, view)
	attempt, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	if err != nil || got.Ref != op.Ref || got.Kind != workflow.ExecutionObserve || execution.Observed.Kind != workflow.ExecutionRunning || execution.Termination() != nil || attempt.BusinessFailures != 0 {
		t.Fatal("pending original native child was treated as ended", view, err)
	}
}
