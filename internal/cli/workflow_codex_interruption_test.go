package cli

import (
	"bytes"
	"context"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCodexDriveResumesObservationAfterCancelledCell(t *testing.T) {
	f, root, streams := codexConsumer(t)
	connection, stop := context.WithTimeout(t.Context(), 10*time.Second)
	var consumers sync.WaitGroup
	defer func() {
		stop()
		consumers.Wait()
	}()
	streams.consumerContext, streams.consumerWaits, streams.consumerRuns = connection, &consumers, &sync.Map{}
	cell, cancel := context.WithCancel(connection)
	defer cancel()
	streams.Context, streams.nativeTool = cell, "drive"
	first, err := consumeWorkflow(streams, f, root, f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	op := originalOperation(t, first.Operations, workflow.ExecutionStart)
	ref := nativeConsumerSource(t, op, "01900000-0000-7000-8000-000000000008", "native-turn")
	streams.nativeTool = "worker"
	running := nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	if prior := nativeConsumerOperation(t, running); prior.Kind != workflow.ExecutionObserve || prior.Ref != op.Ref {
		t.Fatal("the original cell lost the live child", prior.Kind, prior.Ref)
	}
	cancel()
	call := writeCodexControllerCell(t, f, op.Parent, "resumed-cell", host.CodexWorkerCell(`"{}"`))
	streams.Context, streams.nativeCall, streams.nativeTool = connection, &call, "drive"
	resumed, err := consumeWorkflow(streams, f, root, f.RunID())
	if err != nil {
		t.Fatal(err)
	}
	observe := nativeConsumerOperation(t, resumed)
	if observe.Kind != workflow.ExecutionObserve || observe.Ref != op.Ref || observe.RequestDigest != op.RequestDigest ||
		observe.StartDelivery != op.StartDelivery || !bytes.Equal(observe.Reference.Payload, running.Binding.Reference.Payload) {
		t.Fatal("the next cell did not recover the original observation", observe.Kind, observe.Ref)
	}
}

func abortNativeConsumer(t *testing.T, f *app.Application) app.Run {
	t.Helper()
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	_, run, err := submitCLIControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	position := askIndex(t, run, workflow.ControlAbort)
	if position == 0 {
		t.Fatal("original abort request is absent")
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: position, Choice: "abort", Reason: "User stops the original native responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitCLIControlWithHost(t, f, decision)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestCodexInterruptionWaitsForOriginalTerminalAcrossReentry(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	ref := nativeConsumerSource(t, op, "01900000-0000-7000-8000-000000000008", "native-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	abortNativeConsumer(t, f)
	view, err := consumeWorkflow(streams, f, root, op.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var stop workflow.ExecutionOperation
	for _, issued := range view.Operations {
		if issued.Kind == workflow.ExecutionStop {
			stop = issued
		}
	}
	if stop.Ref != op.Ref || stop.ControlRequestID == "" || stop.Parent != op.Parent {
		t.Fatal("abort lost original stop target", stop.Ref, stop.ControlRequestID)
	}
	request := readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))
	for range 2 {
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
		state := nativeConsumerState(t, f)
		attempt, execution, err := state.Execution(op.Ref)
		if err != nil || execution.Termination() != nil || attempt.BusinessFailures != 0 || state.PendingHostActions[stop.ControlRequestID].Terminate == nil {
			t.Fatal("running observation discharged original stop", err)
		}
	}
	nativeConsumerRecord(t, ref.Transcript, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "turn_aborted", "turn_id": "native-turn", "reason": "interrupted"}})
	terminal := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
	settled := nativeConsumerObserve(t, streams, root, op, terminal)
	if status := currentRun(t, f).Status; status != "ABORTED" || len(settled.Operations) != 0 {
		t.Fatal("original terminal failed to settle abort", status, settled.Operations)
	}
	for range 2 {
		state := nativeConsumerState(t, f)
		attempt, execution, err := state.Execution(op.Ref)
		if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionInterrupted || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 {
			t.Fatal("reading the settled run changed its original terminal", err)
		}
		if _, pending := state.PendingHostActions[stop.ControlRequestID]; pending {
			t.Fatal("original stopped control remains pending")
		}
		f, err = streams.Application.Open(root, op.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		view, err = consumeWorkflow(streams, f, root, op.Ref.RunID)
		if err != nil || view.Run.Status != "ABORTED" || len(view.Operations) != 0 {
			t.Fatal("reentry reopened a settled abort", view.Run.Status, err)
		}
	}
	if !bytes.Equal(request, readNativeConsumerFile(t, filepath.Join(op.Directory, "native-request.json"))) {
		t.Fatal("stop reentry changed signed request")
	}
}

func TestCodexInterruptionObservationRequiresOriginalExecutionAndCaller(t *testing.T) {
	f, root, streams := codexConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, first)
	ref := nativeConsumerSource(t, op, "01900000-0000-7000-8000-000000000009", "native-turn")
	nativeConsumerObserve(t, streams, root, op, nativeConsumerFact(t, op, ref, workflow.ExecutionRunning, ""))
	abortNativeConsumer(t, f)
	fact := nativeConsumerFact(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
	before := readNativeConsumerFile(t, filepath.Join(root, ".gates", "engine", op.Ref.RunID, "state.json"))
	for _, changed := range []string{"caller", "execution", "request"} {
		candidate, caller := fact, *streams.nativeCall
		switch changed {
		case "caller":
			caller.Session = "other-parent"
		case "execution":
			candidate.Ref.ExecutionID = "another-execution"
		case "request":
			candidate.RequestDigest = "other-request"
		}
		input := workflowWorkerInput{Root: root, Operation: "observe", Execution: op.Ref, Observation: candidate}
		transport := streams
		transport.nativeCall = &caller
		if _, err := callWorkflowWorker(input, transport); err == nil {
			t.Fatal("stale original observation accepted", changed)
		}
		if !bytes.Equal(before, readNativeConsumerFile(t, filepath.Join(root, ".gates", "engine", op.Ref.RunID, "state.json"))) {
			t.Fatal("rejected observation changed state", changed)
		}
	}
	nativeConsumerObserve(t, streams, root, op, fact)
	_, execution, err := nativeConsumerState(t, f).Execution(op.Ref)
	if err != nil || execution.Termination() != nil || execution.Observed.Kind != workflow.ExecutionRunning {
		t.Fatal("reported stop replaced actual live source", execution.Observed, err)
	}
	caller, err := workflowCaller(streams)
	if err != nil || caller.Provider != host.Codex || caller.Session != op.Parent {
		t.Fatal("original parent source changed", caller, err)
	}
}
