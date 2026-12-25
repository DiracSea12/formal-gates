package workflow

import (
	"testing"
)

func TestUnboundControllerCostRecordsOnlyUnavailable(t *testing.T) {
	engine, _, _, _ := preparedEngine(t)
	before := engine.LoadMustSucceed(t)
	for _, entry := range []OwnerCost{
		{Source: CostTranscript, TotalInputTokens: 1},
		{Source: CostUnavailable, TotalInputTokens: 1, Reason: "unmeasured"},
		{Source: CostUnavailable},
	} {
		if err := engine.RecordOwnerCost(entry, fixtureObservation{}); err == nil {
			t.Fatal("unbound owner accepted fabricated or unexplained usage")
		}
	}
	if after := engine.LoadMustSucceed(t); after.Revision != before.Revision {
		t.Fatal("rejected owner entries changed the original run")
	}
	entry := OwnerCost{Source: CostUnavailable, Reason: "additional controlling conversation has no bound usage interval"}
	if err := engine.RecordOwnerCost(entry, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if err := engine.RecordOwnerCost(entry, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	after := engine.LoadMustSucceed(t)
	if after.State.OwnerSession != before.State.OwnerSession || after.State.OwnerTranscript != before.State.OwnerTranscript || after.State.Cost == nil || after.State.Cost.Owner == nil || *after.State.Cost.Owner != entry {
		t.Fatal("unavailable controller cost changed original ownership")
	}
}
