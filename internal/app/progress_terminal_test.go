package app

import (
	"os"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestProgressReadsTerminalStateBeforeSummaryPublication(t *testing.T) {
	d := nativeMasterDriver(t)
	for id := range d.run.PendingActions {
		d.receipt(id)
	}
	request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	d.submit(request)
	token, err := d.f.Freshness(string(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	d.submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: token, Choice: "abort"}})
	settleAbortForPublication(t, d)
	_, statErr := os.Stat(terminalSummaryPath(d.f.stateDir))
	if !os.IsNotExist(statErr) {
		t.Fatalf("expected unpublished summary, got %v", statErr)
	}
	_, err = d.f.ProgressSince(0)
	if err != nil {
		t.Fatalf("progress unavailable before terminal summary: %v", err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.f.freezeCleanupSummary(snapshot.State); err != nil {
		t.Fatal(err)
	}
	summary, err := d.f.readTerminalIntent()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.f.store.CleanupTerminal(); err != nil {
		t.Fatal(err)
	}
	check := func(wantStatus, wantPath string) {
		t.Helper()
		run, err := d.f.Show()
		if err != nil || run.Status != wantStatus || run.SummaryPath != wantPath || run.Revision != summary.Revision {
			t.Fatalf("show lost terminal evidence: status=%s path=%s revision=%d error=%v", run.Status, run.SummaryPath, run.Revision, err)
		}
		progress, err := d.f.ProgressSince(0)
		if err != nil || progress.Revision != summary.Revision {
			t.Fatalf("progress lost terminal evidence: revision=%d error=%v", progress.Revision, err)
		}
	}
	check("FINALIZING_CLEANUP", "")
	if err := d.f.writeSummaryValue(summary); err != nil {
		t.Fatal(err)
	}
	check("ABORTED", terminalSummaryPath(d.f.stateDir))
	if _, err := os.Stat(terminalIntentPath(d.f.stateDir)); err != nil {
		t.Fatalf("readers changed the pending cleanup intent: %v", err)
	}
}
