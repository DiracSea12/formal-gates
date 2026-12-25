package app

import (
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestWorkItemsKeepOriginalOwnerAndEvidenceAcrossProgress(t *testing.T) {
	run := Run{
		RunID:               "slice-a",
		ReviewVerifications: []workflow.WorkerResult{{Digest: "first"}, {Digest: "second"}},
		Adjudication:        &workflow.AdjudicationInput{Digest: "findings"},
		PendingAsks:         []PendingAskFace{{RequestID: "question", Token: "token", Control: workflow.ControlAbort, Options: []workflow.AskOption{{ID: "abort"}}}},
	}
	items := run.WorkItems()
	if len(items) != 4 || items[0].Item == items[1].Item || items[0].Review.Digest != "first" || items[1].Review.Digest != "second" {
		t.Fatal("lost current originals", items)
	}
	for i, kind := range []string{"VERIFY", "VERIFY", "JUDGE", "DECISION"} {
		owner, got, err := WorkIdentity(items[i].Item)
		if err != nil || owner != run.RunID || got != kind {
			t.Fatal("wrong work owner or kind", owner, got, err)
		}
	}
	run.Revision++
	run.PendingAsks[0].Token = "refreshed"
	run.ReviewVerifications = run.ReviewVerifications[1:]
	for i, item := range run.WorkItems() {
		if item.Item != items[i+1].Item {
			t.Fatal("removing another duty changed a current original", item)
		}
	}
	run.RunID = "slice-b"
	for i, item := range run.WorkItems() {
		if item.Item == items[i+1].Item {
			t.Fatal("another slice reused a work identity", item)
		}
	}
	run.RunID = "slice-a"
	run.Adjudication.Digest = "other findings"
	run.PendingAsks[0].Options[0].ID = "decline"
	changed := run.WorkItems()
	if changed[1].Item == items[2].Item || changed[2].Item == items[3].Item {
		t.Fatal("a changed basis retained stale work")
	}
}
