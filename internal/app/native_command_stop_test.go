package app

import (
	"context"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestAbortCancelsTheLiveNativeCommandInteraction(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek)
	operation := onlyExecution(t, executionAdvance(t, f, session))
	running := executionStarted(t, operation)
	executionAdvance(t, f, session, executionEvent(t, running))
	f.dependencies.PerformExecution = func(ctx context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if op.Kind == workflow.ExecutionObserve {
			return running, nil
		}
		<-ctx.Done()
		return workflow.ExecutionObservation{}, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered := make(chan struct{})
	stopped := make(chan struct{})
	session.Subscribe = true
	session.Interact = func(call context.Context, _ *Application, _ Run, _ func()) (bool, error) {
		select {
		case <-entered:
			return false, nil
		default:
		}
		BindNativeCommandCancellation(call)
		close(entered)
		<-call.Done()
		close(stopped)
		return false, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.AdmitAndAdvance(ctx, session)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("original command interaction did not start")
	}
	request := testkit.RequestEvent("cancel-native-command-run", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	if _, _, _, err := f.submit(request, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	token, err := f.Freshness(string(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	decision, err := workflow.NewDecideEvent("accept-command-run-cancellation", workflow.RequestID(request.ID), token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, run, _, err := f.submit(decision, "USER_INTERACTION", true); err != nil || run.Status != "ABORTING" {
		t.Fatalf("expected the run to be aborting while its native work still owns the workspace: %s %v", run.Status, err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("the original live command was not cancelled while the run was aborting")
	}
}
