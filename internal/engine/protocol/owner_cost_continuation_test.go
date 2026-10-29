package protocol

import (
	"testing"

	"formal-gates/internal/cost"
)

func TestUnboundControllerCostRecordsOnlyUnavailable(t *testing.T) {
	engine, _, _, _ := preparedEngine(t)
	before := engine.LoadMustSucceed(t)
	for _, entry := range []cost.OwnerCost{
		{Source: cost.SourceTranscript, TotalInputTokens: 1},
		{Source: cost.SourceUnavailable, TotalInputTokens: 1, Reason: "unmeasured"},
		{Source: cost.SourceUnavailable},
	} {
		if err := engine.RecordOwnerCost(entry, Observation{}); err == nil {
			t.Fatal("unbound owner accepted fabricated or unexplained usage")
		}
	}
	if after := engine.LoadMustSucceed(t); after.Revision != before.Revision {
		t.Fatal("rejected owner entries changed the original run")
	}
	entry := cost.OwnerCost{Source: cost.SourceUnavailable, Reason: "additional controlling conversation has no bound usage interval"}
	if err := engine.RecordOwnerCost(entry, Observation{}); err != nil {
		t.Fatal(err)
	}
	if err := engine.RecordOwnerCost(entry, Observation{}); err != nil {
		t.Fatal(err)
	}
	after := engine.LoadMustSucceed(t)
	if after.State.OwnerSession != before.State.OwnerSession || after.State.OwnerTranscript != before.State.OwnerTranscript || after.State.Cost == nil || after.State.Cost.Owner == nil || *after.State.Cost.Owner != entry {
		t.Fatal("unavailable controller cost changed original ownership")
	}
}
