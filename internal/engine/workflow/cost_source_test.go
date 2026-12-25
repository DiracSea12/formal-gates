package workflow

import (
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
)

// costSourceProbe 是可控的计量来源解析器（测试观察解析调用与返回三态）。
type costSourceProbe struct {
	state  CostSourceState
	usage  TokenUsage
	reason string
	called int
}

func (p *costSourceProbe) sample(state *State, action string) fixtureObservation {
	attempt, ok := state.AttemptForAction(action)
	if !ok {
		panic("cost fixture action was not issued")
	}
	execution, ok := attempt.CurrentExecution()
	if !ok {
		panic("cost fixture execution was not claimed")
	}
	ref := ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
	p.called++
	return fixtureObservation{Costs: map[CostSourceRef]ResolvedCostSource{{Execution: ref, RunID: state.RunID, ActionID: action, Provider: attempt.Choice.Provider}: {State: p.state, Usage: p.usage, Reason: p.reason}}}
}

// costEngineFixture 构造已初始化、绑定计量解析器的引擎（非审查 agent 步，
// 普通 PASS 结果即可完成步骤）。
func costEngineFixture(t *testing.T) *fixtureEngine {
	t.Helper()
	cd, reg := costAgentFixture(t)
	store, err := persistence.NewStore(t.TempDir(), persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := newFixtureEngine(store, Config{InternalSteps: fixtureInternalSteps(), Definition: cd, Registry: reg, Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewPlanningState(cd.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	if err := view.CompleteStep("prep.parse", cd); err != nil {
		t.Fatal(err)
	}
	if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, "cost-run", nil, "", "", nil); err != nil {
		t.Fatal(err)
	}
	return engine
}

// costAgentFixture 是两个非审查 agent 步的最小定义（capacity 1 一次签发
// 一个；PASS 完成步骤并补位）。
func costAgentFixture(t *testing.T) (*definition.CompiledDefinition, *definition.Registry) {
	t.Helper()
	reg := definition.NewRegistry()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	must(reg.RegisterHandler("engine.cost.parse", definition.RunnerEngineLocal))
	must(reg.RegisterHandler("engine.cost.worker", definition.RunnerAgentWorker))
	must(reg.RegisterCodec("codec.any.in"))
	must(reg.RegisterCodec("codec.any.out"))
	must(reg.RegisterPredicate(reviewResultPredicate))
	header := func(id string, deps ...string) definition.Header {
		ds := make([]definition.StepID, 0, len(deps))
		for _, d := range deps {
			ds = append(ds, definition.StepID(d))
		}
		return definition.Header{ID: definition.StepID(id), NodeID: "cost", Dependencies: ds, DefinitionVersion: "1"}
	}
	io := definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
		Postconditions: []definition.PredicateRef{{ID: reviewResultPredicate}}}
	parse, err := definition.NewLocalStep(header("prep.parse"), definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}, definition.LocalSpec{Handler: "engine.cost.parse"})
	must(err)
	worker, err := definition.NewAgentStep(header("cost.worker", "prep.parse"), io, definition.AgentSpec{
		Handler: "engine.cost.worker", Reason: definition.ReasonCreativeImplementation, Timeout: time.Minute,
	})
	must(err)
	cd, err := definition.Compile(&definition.Definition{
		Version: "1", EntryNode: "cost", Steps: []definition.Step{parse, worker},
	}, reg)
	must(err)
	return cd, reg
}

// dispatchPassResult 签发首个 agent 任务、落 SPAWNED 回执并提交 PASS 结果，
// 返回 acceptance（错误由调用方断言）。
func dispatchPassResult(t *testing.T, engine *fixtureEngine, eventID string, probe *costSourceProbe) (Acceptance, error) {
	t.Helper()
	observedInput := fixtureObservation{}
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 1}, observedInput)
	if err != nil || len(issued) != 1 {
		t.Fatalf("issue = %+v err=%v", issued, err)
	}
	action := issued[0].ActionID
	if _, err := engine.Submit(executionStartedEvent(t, engine, "cost-spawn", action, "agent-cost-1"), observedInput); err != nil {
		t.Fatal(err)
	}
	event, err := NewWorkerResultEvent(EventID(eventID), action, testProvider, OutcomePass, "sha256:cost-payload", "")
	if err != nil {
		t.Fatal(err)
	}
	observedInput = completedResultObservation(t, engine, &event)
	if probe != nil {
		observedInput.Costs = probe.sample(engine.LoadMustSucceed(t).State, action).Costs
	}
	return engine.Submit(event, observedInput)
}

// TestWorkerResultHeldAtCostPending：lifecycle stop 未到（PENDING）——结果滞
// 留回执边界：acceptance＝COST_PENDING、不完成步骤、不写用量；stop 证据落
// 定的下一事务在同一配对路径补齐（READY 精确用量入账、结果完成）。
func TestWorkerResultHeldAtCostPending(t *testing.T) {
	t.Parallel()
	probe := &costSourceProbe{state: CostSourcePending}
	engine := costEngineFixture(t)
	observedInput := fixtureObservation{}
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 1}, observedInput)
	if err != nil || len(issued) != 1 {
		t.Fatalf("issue = %+v err=%v", issued, err)
	}
	action := issued[0].ActionID
	if _, err := engine.Submit(executionStartedEvent(t, engine, "cost-spawn", action, "agent-cost-1"), observedInput); err != nil {
		t.Fatal(err)
	}
	event, err := NewWorkerResultEvent("cost-result", action, testProvider, OutcomePass, "sha256:cost-payload", "")
	if err != nil {
		t.Fatal(err)
	}
	observedInput = completedResultObservation(t, engine, &event)
	observedInput.Costs = probe.sample(engine.LoadMustSucceed(t).State, action).Costs
	acceptance, err := engine.Submit(event, observedInput)
	if err != nil {
		t.Fatalf("submit pending-cost result: %v", err)
	}
	if acceptance.Status != StatusCostPending {
		t.Fatalf("acceptance = %+v, want COST_PENDING", acceptance)
	}
	snap := engine.LoadMustSucceed(t)
	if _, admitted := snap.State.Results[action]; admitted {
		t.Fatal("pending-cost result was admitted into Results")
	}
	if _, staged := snap.State.StagedResults[event.Result.Execution.ExecutionID]; !staged {
		t.Fatal("pending-cost result was not held at the receipt boundary")
	}
	if len(snap.State.Completed) != 1 {
		t.Fatalf("pending-cost result completed steps: %+v", snap.State.Completed)
	}
	// 持留期只建空投影（零数字），不预记任何派发条目——精确用量在来源落
	// 定的下一事务回填。
	if snap.State.Cost != nil && len(snap.State.Cost.Dispatches) != 0 {
		t.Fatalf("pending source pre-recorded a cost entry: %+v", snap.State.Cost)
	}
	// stop 证据到达：来源转 READY（精确用量），同一配对路径完成并记录用量。
	probe.state, probe.usage = CostSourceReady, TokenUsage{InputCacheMissTokens: 120, OutputTokens: 30}
	if _, _, err := engine.Drive(probe.sample(snap.State, action)); err != nil {
		t.Fatal(err)
	}
	snap = engine.LoadMustSucceed(t)
	if _, admitted := snap.State.Results[action]; !admitted {
		t.Fatalf("resolved source did not complete the held result: staged=%+v", snap.State.StagedResults)
	}
	entry := snap.State.Cost.Dispatches[event.Result.Execution.ExecutionID]
	if entry.Source != CostTranscript || entry.InputCacheMissTokens != 120 || entry.OutputTokens != 30 || entry.TotalInputTokens != 120 {
		t.Fatalf("cost entry = %+v", entry)
	}
	if snap.State.Cost.TotalInputTokens != 120 || snap.State.Cost.OutputTokens != 30 {
		t.Fatalf("run totals = %+v", snap.State.Cost)
	}
	if len(snap.State.Completed) != 2 {
		t.Fatalf("resolved result did not complete its step: %+v", snap.State.Completed)
	}
}

// TestUnavailableSourceFallsBackToRequestGuard：来源明确不可用——记
// UNAVAILABLE 条目（零数字、不伪造）后照常完成，request/attempt guard 继续
// 生效。
func TestUnavailableSourceFallsBackToRequestGuard(t *testing.T) {
	t.Parallel()
	probe := &costSourceProbe{state: CostSourceUnavailable, reason: "dispatch stop has no transcript path"}
	engine := costEngineFixture(t)
	acceptance, err := dispatchPassResult(t, engine, "cost-result", probe)
	if err != nil || acceptance.Status != "ACCEPTED" {
		t.Fatalf("unavailable-source result = %+v err=%v", acceptance, err)
	}
	snap := engine.LoadMustSucceed(t)
	attempt, _ := snap.State.AttemptForAction(acceptance.ActionID)
	execution, _ := attempt.CurrentExecution()
	entry := snap.State.Cost.Dispatches[execution.ID]
	if entry.Source != CostUnavailable || entry.Reason != probe.reason || entry.TotalInputTokens != 0 || entry.OutputTokens != 0 {
		t.Fatalf("unavailable entry = %+v", entry)
	}
	if _, admitted := snap.State.Results[acceptance.ActionID]; !admitted {
		t.Fatal("unavailable source blocked result admission")
	}
}

// TestNoCostSourceCompletesWithoutProjection：未装 bridge（nil）时不参与判定——结
// 果照常完成、无 cost 投影。
func TestMissingCostSourceRecordsExplicitUnavailable(t *testing.T) {
	t.Parallel()
	engine := costEngineFixture(t)
	acceptance, err := dispatchPassResult(t, engine, "cost-result", nil)
	if err != nil || acceptance.Status != "ACCEPTED" {
		t.Fatalf("result = %+v err=%v", acceptance, err)
	}
	snap := engine.LoadMustSucceed(t)
	attempt, _ := snap.State.AttemptForAction(acceptance.ActionID)
	execution, _ := attempt.CurrentExecution()
	if snap.State.Cost == nil || snap.State.Cost.Dispatches[execution.ID].Source != CostUnavailable || snap.State.Cost.Dispatches[execution.ID].Reason == "" {
		t.Fatal("missing source was not explicit", snap.State.Cost)
	}
}
