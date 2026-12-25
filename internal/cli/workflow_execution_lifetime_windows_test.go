//go:build windows

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestWorkflowForegroundCancellationPreservesIssuedExecution(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	serviceCtx, stopService := context.WithCancel(context.Background())
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	var consumers sync.WaitGroup
	streams.Context, streams.consumerContext, streams.consumerWaits = requestCtx, serviceCtx, &consumers
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID")}
	streams.consumerRuns = &sync.Map{}
	streams.nativeChildAvailable = func(provider string) bool {
		return provider == host.Codex
	}
	started, stopped := make(chan struct{}), make(chan struct{})
	var startOnce, stopOnce sync.Once
	streams.nativeChild = func(ctx context.Context, value any) (json.RawMessage, error) {
		operation, ok := value.(workflow.ExecutionOperation)
		if !ok || operation.Ref.Validate() != nil {
			return nil, errors.New("invalid original execution")
		}
		if operation.Kind == workflow.ExecutionStart {
			startOnce.Do(func() { close(started) })
		}
		<-ctx.Done()
		stopOnce.Do(func() { close(stopped) })
		return nil, ctx.Err()
	}
	t.Cleanup(func() {
		stopService()
		consumers.Wait()
	})
	done := make(chan error, 1)
	go func() {
		_, err := consumeWorkflow(streams, f, root, run.RunID)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("original native call did not start")
	}
	cancelRequest()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled foreground retained its original consumer")
	}
	select {
	case <-stopped:
		t.Fatal("foreground cancellation stopped the issued execution")
	default:
	}
	if serviceCtx.Err() != nil {
		t.Fatal("one request cancelled the serving connection")
	}
	stopService()
	consumers.Wait()
	<-stopped
	if _, owned := streams.consumerRuns.Load(f.Root() + "\x00" + run.RunID); owned {
		t.Fatal("connection cancellation retained its consumer scope")
	}

}

func TestHostedDriveWaitsThroughSlowNativeDispatch(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, true)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	service, stop := context.WithCancel(context.Background())
	var consumers sync.WaitGroup
	t.Cleanup(func() {
		stop()
		consumers.Wait()
	})
	request, cancel := context.WithCancel(context.Background())
	defer cancel()
	streams.Context, streams.consumerContext, streams.consumerWaits = request, service, &consumers
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID")}
	streams.consumerRuns = &sync.Map{}
	streams.nativeChildAvailable = func(provider string) bool { return provider == host.Codex }
	started := make(chan context.Context, 1)
	streams.nativeChild = func(ctx context.Context, value any) (json.RawMessage, error) {
		operation, ok := value.(workflow.ExecutionOperation)
		if !ok || operation.Kind != workflow.ExecutionStart || operation.Material.Path == "" ||
			operation.Parent != streams.nativeCall.Session || operation.Ref.Validate() != nil {
			t.Error("native dispatch lost original operation or material", operation.Kind, operation.Ref, operation.Parent)
			return nil, errors.New("invalid dispatch")
		}
		started <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan workflowOutcome, 1)
	go func() {
		result, err := consumeWorkflow(streams, f, root, run.RunID)
		done <- workflowOutcome{result, err}
	}()
	var dispatch context.Context
	select {
	case dispatch = <-started:
	case returned := <-done:
		t.Fatal("drive returned before dispatch", returned.result.Boundary, returned.err)
	case <-time.After(10 * time.Second):
		t.Fatal("native dispatch did not start")
	}
	op := workflowBoundaryRunning(t, f, host.Devin)
	process := filepath.Join(op.Directory, "process.json")
	original := readNativeConsumerFile(t, process)
	select {
	case returned := <-done:
		t.Fatal("drive returned during native dispatch", returned.result.Boundary, returned.err)
	case <-time.After(31 * time.Second):
	}
	cancel()
	select {
	case returned := <-done:
		if !errors.Is(returned.err, context.Canceled) || returned.result.Boundary != workflowInterrupted || len(returned.result.Run.PendingActions) == 0 {
			t.Fatal("cancellation lost the pending dispatch", returned.result.Boundary, returned.result.Blocked, returned.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled drive kept waiting for dispatch")
	}
	if service.Err() != nil || dispatch.Err() != nil {
		t.Fatal("foreground cancellation stopped the independent execution", service.Err(), dispatch.Err())
	}
	if !harness.NativeJobAlive(op.Directory) {
		t.Fatal("foreground cancellation stopped the parallel native job")
	}
	workflowBoundaryPreservesProcess(t, op.Directory, original, readNativeConsumerFile(t, process))
	workflowBoundarySingleLaunch(t, root, op)
}
