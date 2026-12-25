package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestReservedSpawnObservesOriginalChildFromAnotherConversation(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(operation.Directory, "native-request.json")
	original, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	wrong := reference
	wrong.Parent = "another-parent"
	if _, err := observeHostWorker(f, operation, wrong); err == nil {
		t.Fatal("another parent's native child was registered")
	}
	recordedHostWorker(t, f, operation, reference)
	f, err = f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := f.engine.Load()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := f.ExecutionOperation(operation.Ref)
			if err != nil || got.Ref != operation.Ref || got.Parent != operation.Parent || got.Reference.Provider != host.Codex {
				t.Error("read-only projection lost original native child", got, err)
			}
		}()
	}
	wg.Wait()
	after, _ := f.engine.Load()
	if before.Revision != after.Revision {
		t.Fatal("read-only projection changed authority")
	}
	if _, err := f.WorkerExecution(operation.Ref, host.Call{Provider: host.Codex, Session: "another-parent"}); err == nil {
		t.Fatal("observation granted another parent worker access")
	}
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": messageTurn})
	recordedHostWorker(t, f, operation, reference)
	f, err = f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _ := f.engine.Load()
	_, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionCompleted {
		t.Fatal("reopen lost original native completion", err)
	}
	if body, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(original, body) {
		t.Fatal("source registration rewrote signed request", err)
	}
}

func TestInterruptedControllerKeepsUnknownReservationUntilNativeEvidence(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	fact := harness.ExecutionOperationErrorFact(operation, errors.New("original controller connection interrupted"))
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: host.Codex, Session: operation.Parent}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f, err = f.dependencies.Open(root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := fixtureExecution(t, f, material.ActionID)
		state, _ := f.engine.Load()
		attempt, execution, stateErr := state.State.Execution(operation.Ref)
		if err != nil || stateErr != nil || got.Kind != workflow.ExecutionObserve || got.Ref != operation.Ref || execution.Observed.Kind != workflow.ExecutionStartUncertain || attempt.BusinessFailures != 0 {
			t.Fatal("lost acknowledgement became a second Start", got, err, stateErr)
		}
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, reference)
	state, _ := f.engine.Load()
	_, execution, _ := state.State.Execution(operation.Ref)
	if execution.Observed.Kind != workflow.ExecutionRunning {
		t.Fatal("late original creation was not admitted", execution.Observed)
	}
}

func TestUnavailableControllerCannotReserveHostWorker(t *testing.T) {
	requireEndToEnd(t)
	f, _, material := hostWorkerFacade(t, messageParent)
	before, _ := f.engine.Load()
	if _, err := f.prepareExecution(t.Context(), material.ActionID, controlledBy(t, f, Session{Provider: host.Codex, Parent: messageParent})); err == nil || !strings.Contains(err.Error(), "HOST_SUBAGENT_UNAVAILABLE") {
		t.Fatal("unavailable parent channel claimed work", err)
	}
	after, _ := f.engine.Load()
	if after.Revision != before.Revision {
		t.Fatal("unavailable parent channel changed execution authority")
	}
}
