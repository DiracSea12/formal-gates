package app

import (
	"errors"
	"os"
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestReceiptHandoffValidatesBeforeTerminalPublication(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master, child, _, receipt := deliveredChildCheckpoint(t, validationDocument)
	abortCreationChild(t, master)
	// The master's cancellation queues its children; the consumer advances each
	// queued child before the master joins their settled states for cleanup.
	var queued []*Application
	if err := master.f.driveChildren(nil, func(child *Application, _ uint64) { queued = append(queued, child) }); err != nil {
		t.Fatal(err)
	}
	for _, cancelled := range queued {
		if _, err := cancelled.advanceLocal(nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := master.f.driveChildren(nil, nil); err != nil {
		t.Fatal(err)
	}
	settleAbortForPublication(t, master)
	if state := driverState(t, master); state.Phase != workflow.PhaseTerminal || state.ChildCreation == nil {
		t.Fatal("master did not reach its unpublished terminal boundary")
	}
	if _, err := os.Stat(terminalSummaryPath(master.f.stateDir)); !os.IsNotExist(err) {
		t.Fatal("terminal summary was already published", err)
	}
	if err := child.f.handoffSliceReceipt(receipt); err != nil {
		t.Fatal("valid late checkpoint replay was rejected", err)
	}
	incomplete := receipt
	incomplete.Digest = ""
	err := child.f.handoffSliceReceipt(incomplete)
	var rejected *workflow.RejectedError
	if !errors.As(err, &rejected) || rejected.Code != workflow.CodeReceiptConflict {
		t.Fatal("live terminal state bypassed receipt validation", err)
	}
}
