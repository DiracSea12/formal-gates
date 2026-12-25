package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/workertest"
)

// A worker pull returns progress while the original execution remains active.
func TestDispatchedWorkerReturnsProgressWithoutTerminalEvidence(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	first, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(first, err)
	}
	checkWorkerProgress(t, streams, f, first, 0)
	original := nativeConsumerOperation(t, first)
	ref := nativeConsumerSource(t, original, "original-child", "original-turn")
	running := nativeConsumerObserve(t, streams, root, original, nativeConsumerFact(t, original, ref, workflow.ExecutionRunning, ""))
	if running.Acceptance != "ACCEPTED" {
		t.Fatal("the running report was not admitted", running)
	}
	reread := func(want int) workflowConsumption {
		t.Helper()
		observer := streams
		observer.consumerObserveOnly = true
		current, err := consumeWorkflow(observer, f, root, original.Ref.RunID)
		if err != nil {
			t.Fatal(err)
		}
		checkWorkerProgress(t, streams, f, current, want)
		return current
	}
	reread(1)
	request := readNativeConsumerFile(t, filepath.Join(original.Directory, "native-request.json"))
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	streams.Context = ctx
	f, err = streams.Application.Open(root, original.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	result := claimWorkerOperations(t, streams, root, original.Ref.RunID)
	if len(result.Operations) != 1 {
		t.Fatal("persisted dispatch did not return its original observation", result.text)
	}
	reread(1)
	for _, issued := range result.Operations {
		if issued.Directory != original.Directory || issued.Material != original.Material || issued.Kind != workflow.ExecutionObserve || issued.Ref != original.Ref {
			t.Fatal("progress replaced the signed dispatch", issued)
		}
	}
	if string(request) != string(readNativeConsumerFile(t, filepath.Join(original.Directory, "native-request.json"))) {
		t.Fatal("progress rewrote the original request")
	}
	if _, err := workertest.Tool(original.Directory, "submit", ref.Session, json.RawMessage(`{"findings":[]}`), streams.Services); err != nil {
		t.Fatal(err)
	}
	nativeConsumerComplete(t, ref, "answer")
	nativeConsumerObserve(t, streams, root, original, nativeConsumerFact(t, original, ref, workflow.ExecutionEnded, workflow.ExecutionCompleted))
	ended := reread(0)
	if len(ended.Run.ReviewVerifications) != 1 || ended.Run.ReviewVerifications[0].ActionID != original.Material.ActionID {
		t.Fatal("completion did not reach the original result boundary", ended.Run.ReviewVerifications)
	}
}

func checkWorkerProgress(t *testing.T, streams IO, f *app.Application, result workflowConsumption, want int) {
	t.Helper()
	progress, err := f.ProgressSince(0)
	if err != nil || progress.Running != want || result.Run.Revision != progress.Revision {
		t.Fatalf("worker progress at %s: drive at %d progress=%d at %d want=%d err=%v", result.Boundary, result.Run.Revision, progress.Running, progress.Revision, want, err)
	}
	var output bytes.Buffer
	streams.Stdout = &output
	if code, err := printCurrentWorkflowConsumption(streams, f, result, true, nil); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	var printed workflowConsumption
	if err := json.Unmarshal(output.Bytes(), &printed); err != nil || printed.Run.Revision != progress.Revision {
		t.Fatalf("the printed run is not current: revision=%d want=%d err=%v", printed.Run.Revision, progress.Revision, err)
	}
}
