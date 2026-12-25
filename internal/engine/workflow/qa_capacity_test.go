package workflow

import (
	"testing"

	"formal-gates/internal/settings"
)

func TestQAAdmissionQueuesAtItsLimitAndFillsIndependentTotalCapacity(t *testing.T) {
	t.Parallel()
	engine := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t), Capacity: 3}}
	state := &State{Settings: &settings.Effective{Values: settings.Values{Capacity: 3, QACapacity: 1}}}
	state.setPendingFixture("active-qa", PendingAction{Task: TaskKey{Step: "qa.design"}})
	ready := []ReadyTask{{Task: TaskKey{Step: "qa.execution", Scope: "blackbox"}, Step: "qa.execution"}, {Task: TaskKey{Step: "development.worker", Scope: "independent"}, Step: "development.worker"}, {Task: TaskKey{Step: "development.repair", Scope: "other"}, Step: "development.repair"}}
	plan := &Plan{Next: NextResult{Kind: KindReady, Ready: &ReadyPayload{Tasks: ready}}}
	issued, err := engine.selectIssued(state, plan, Admission{Capacity: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 2 || issued[0].Task != ready[1].Task || issued[1].Task != ready[2].Task {
		t.Fatalf("QA limit blocked independent work or over-issued: %+v", issued)
	}
	state.removePendingFixture("active-qa")
	issued, err = engine.selectIssued(state, plan, Admission{Capacity: 3})
	if err != nil || len(issued) != 3 || issued[0].Task != ready[0].Task {
		t.Fatalf("released QA capacity did not resume original order: %+v %v", issued, err)
	}
	if len(plan.Next.Ready.Tasks) != 3 {
		t.Fatal("admission changed canonical plan")
	}
}
