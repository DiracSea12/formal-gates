package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func nativeConsumerStopFact(t *testing.T, op workflow.ExecutionOperation, ref host.Invocation, result any) workflow.ExecutionObservation {
	t.Helper()
	handle, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	// The Claude driver binds the acceptance to the issued Stop delivery and names its evidence by it.
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionStopAccepted, ControlRequestID: op.ControlRequestID, StopDelivery: op.StopDelivery, Reference: workflow.NativeHandle{Provider: op.Provider, Payload: handle}, Source: filepath.Join(op.Directory, fmt.Sprintf("native-observation-stop-%d.json", op.StopDelivery))}
	body, err := json.Marshal(struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, map[string]any{"session": op.Parent, "agent": map[string]any{"id": ref.Session, "type": ref.AgentType, "status": "running", "spawnedBy": "formal-gates"}, "request": map[string]any{"tool": "TaskStop", "task_id": ref.Session}, "result": result}})
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, fact.Source, string(body))
	return fact
}

func TestClaudeInterruptionWaitsForOriginalTerminalAcrossReentry(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	archiveNativeConsumer(t, root, op)
	ref := nativeConsumerSource(t, op, "native-child", "native-turn")
	running := nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, "")
	nativeConsumerObserve(t, streams, root, op, running)
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := 0
	for index, ask := range run.PendingAsks {
		if ask.Control == workflow.ControlAbort {
			position = index + 1
		}
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: position, Choice: "abort", Reason: "Stop the original isolated native responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, decision); err != nil {
		t.Fatal(err)
	}
	view, err := consumeWorkflow(streams, f, root, op.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var stop workflow.ExecutionOperation
	for _, candidate := range view.Operations {
		if candidate.Kind == workflow.ExecutionStop {
			stop = candidate
		}
	}
	if stop.Ref != op.Ref || stop.ControlRequestID == "" {
		t.Fatal("original abort did not issue exact Stop", view.Operations)
	}
	before := nativeConsumerState(t, f)
	for _, result := range []any{
		map[string]any{"deny": "native permission declined"},
		map[string]any{"isError": true, "text": "native interruption failed"},
		map[string]any{"result": map[string]any{"task_id": "different-child", "task_type": "local_agent"}},
	} {
		fact := nativeConsumerStopFact(t, stop, ref, result)
		if _, err := callWorkflowWorker(workflowWorkerInput{Root: root, Execution: op.Ref, Operation: "observe", Observation: fact}, streams); err == nil {
			t.Fatal("native refusal or different target became accepted")
		}
		if !reflect.DeepEqual(before, nativeConsumerState(t, f)) {
			t.Fatal("rejected stop changed original responsibility")
		}
	}
	fact := nativeConsumerStopFact(t, stop, ref, map[string]any{"result": map[string]any{"task_id": ref.Session, "task_type": "local_agent"}, "text": "original SDK response"})
	nativeConsumerObserve(t, streams, root, stop, fact)
	for range 2 {
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		repeated := nativeConsumerObserve(t, streams, root, op, running)
		_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
		if err != nil || execution.Termination() != nil || execution.StopRequestID == "" {
			t.Fatal("ACK or repeated running discharged Stop", execution.StopRequestID, execution.Termination(), err)
		}
		for _, pending := range repeated.Operations {
			if pending.Kind == workflow.ExecutionStop {
				t.Fatal("reentry resent an accepted original Stop", pending.Ref, pending.ControlRequestID)
			}
		}
	}
	nativeConsumerRecord(t, ref.UsageTranscript, map[string]any{"type": "turn.complete", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "reason": "aborted", "isAborted": true}})
	terminal := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
	nativeConsumerObserve(t, streams, root, op, terminal)
	run = currentRun(t, f)
	state := nativeConsumerState(t, f)
	_, execution, err := state.Execution(op.Ref)
	if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted || run.Status != "ABORTED" || len(state.PendingHostActions) != 0 {
		t.Fatal("actual original terminal did not settle Stop", run.Status, execution, err)
	}
	original := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
	if string(original) != string(op.Request) {
		t.Fatal("Stop rewrote original execution request")
	}
}
