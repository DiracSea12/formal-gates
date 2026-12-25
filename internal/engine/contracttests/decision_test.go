package contracttests

import (
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
)

// mkState 是 NewState 的夹具薄包装；fxState 绑定夹具定义版本。
func mkState(t *testing.T, version definition.DefinitionVersion, phase workflow.RunPhase) *workflow.PlanningState {
	t.Helper()
	s, err := workflow.NewPlanningState(version, phase)
	if err != nil {
		t.Fatalf("NewState: %v", err)
	}
	return s
}

func fxState(t *testing.T, phase workflow.RunPhase) *workflow.PlanningState {
	t.Helper()
	return mkState(t, fxDefVersion, phase)
}

func fxDecide(t *testing.T, state *workflow.PlanningState, obs workflow.Facts, cd *definition.CompiledDefinition) *workflow.Plan {
	t.Helper()
	plan, err := workflow.Decide(state, obs, cd)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	return plan
}

// 用例：State 构造校验版本与 phase 枚举；phase/task 迁移经静态表校验；
// 未登记任务键缺省按 QUEUED 解释。
func TestStateValidatesAndTransitionsPhaseAndTasks(t *testing.T) {
	if _, err := workflow.NewPlanningState("", workflow.PhaseDevelopmentParallel); err == nil {
		t.Error("empty definition version must be rejected")
	}
	if _, err := workflow.NewPlanningState(fxDefVersion, workflow.RunPhase("DAYDREAM")); err == nil {
		t.Error("invalid phase must be rejected")
	} else {
		wantErrContaining(t, err, "invalid")
	}

	s := workflow.NewState(*fxState(t, workflow.PhaseDevelopmentParallel))
	if err := s.TransitionPhase(workflow.PhaseSliceReady); err != nil {
		t.Fatalf("legal phase transition rejected: %v", err)
	}
	if s.Phase != workflow.PhaseSliceReady {
		t.Fatalf("phase = %s, want SNAPSHOT_READY", s.Phase)
	}
	if err := s.TransitionPhase(workflow.PhaseIntakeRegistered); err == nil {
		t.Error("backward phase transition must be rejected")
	} else {
		wantErrContaining(t, err, "illegal phase transition")
	}

	key := workflow.TaskKey{Node: "n1", Step: "s.review"}
	if got := s.TaskStatusOf(key); got != workflow.TaskQueued {
		t.Fatalf("unregistered task status = %s, want QUEUED", got)
	}
	invalid := workflow.TaskKey{Step: "s.review"}
	if err := s.TransitionTask(invalid, workflow.TaskIssued); err == nil {
		t.Error("invalid task key must be rejected")
	} else {
		wantErrContaining(t, err, "task key")
	}
	if len(s.Tasks) != 0 {
		t.Fatal("invalid task key changed the authoritative task state")
	}
	if err := s.TransitionTask(key, workflow.TaskIssued); err != nil {
		t.Fatalf("QUEUED -> ISSUED must be legal: %v", err)
	}
	if got := s.TaskStatusOf(key); got != workflow.TaskIssued {
		t.Fatalf("task status = %s, want ISSUED", got)
	}
	if err := s.TransitionTask(key, workflow.TaskQueued); err == nil {
		t.Error("task rollback must be rejected")
	}

	// canonical 字节的空集编码为 []（不是 null）。
	fresh := fxState(t, workflow.PhaseDevelopmentParallel)
	b, err := fresh.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"completed": []`) || !strings.Contains(string(b), `"tasks": []`) {
		t.Fatalf("state canonical bytes must encode empty sets as []: %s", b)
	}
	d, err := fresh.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d, "sha256:") {
		t.Fatalf("state digest %q must carry sha256: prefix", d)
	}
}

// 用例：CompleteStep 是运行时边界的接口校验——版本绑定不符、未知步骤、
// 重复完成、乱序/遗漏依赖四类拒绝；Completed 维持有序，使 canonical 字节
// 与完成登记顺序无关。
func TestCompleteStepEnforcesFrontierDisciplineAndSortedCanonicalBytes(t *testing.T) {
	cd := fxCompile(t, fxDefinition(t), fxRegistry(t))

	fresh := fxState(t, workflow.PhaseDevelopmentParallel)
	if err := fresh.CompleteStep("s.parse", nil); err == nil {
		t.Error("nil definition must be rejected")
	}

	mismatch, _ := workflow.NewPlanningState("9", workflow.PhaseDevelopmentParallel)
	if err := mismatch.CompleteStep("s.parse", cd); err == nil {
		t.Error("version mismatch must be rejected")
	} else {
		wantErrContaining(t, err, "definition version")
	}

	s := fxState(t, workflow.PhaseDevelopmentParallel)
	if err := s.CompleteStep("s.ghost", cd); err == nil {
		t.Error("unknown step must be rejected")
	} else {
		wantErrContaining(t, err, "not in definition")
	}
	if err := s.CompleteStep("s.dispatch", cd); err == nil {
		t.Error("out-of-order completion (dependency missing) must be rejected")
	} else {
		wantErrContaining(t, err, "out-of-order or skipped")
	}
	if err := s.CompleteStep("s.parse", cd); err != nil {
		t.Fatalf("valid completion rejected: %v", err)
	}
	if err := s.CompleteStep("s.parse", cd); err == nil {
		t.Error("duplicate completion must be rejected")
	} else {
		wantErrContaining(t, err, "duplicate")
	}

	// 有序插入：完成顺序不影响 Completed 排序与 canonical 字节。
	a := fxState(t, workflow.PhaseDevelopmentParallel)
	for _, id := range []string{"s.parse", "s.review", "s.dispatch"} {
		if err := a.CompleteStep(definition.StepID(id), cd); err != nil {
			t.Fatalf("a: complete %q: %v", id, err)
		}
	}
	b := fxState(t, workflow.PhaseDevelopmentParallel)
	for _, id := range []string{"s.parse", "s.dispatch", "s.review"} {
		if err := b.CompleteStep(definition.StepID(id), cd); err != nil {
			t.Fatalf("b: complete %q: %v", id, err)
		}
	}
	if got, want := a.Completed, []definition.StepID{"s.dispatch", "s.parse", "s.review"}; len(got) != len(want) {
		t.Fatalf("Completed = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("Completed = %v, want %v", got, want)
			}
		}
	}
	ba, err := a.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	bb, err := b.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if string(ba) != string(bb) {
		t.Fatalf("state canonical bytes depend on completion order:\n%s\n%s", ba, bb)
	}
}

// 用例：Observation 的 canonical 字节完整保留 source/key/value，按
// source、key、value 排序而与采样顺序无关，逐字节稳定；空观察编码为
// "facts": []。
func TestObservationCanonicalBytesStable(t *testing.T) {
	obs := workflow.Facts{Facts: []workflow.Fact{
		{Source: workflow.SourceVCS, Key: "zz", Value: "1"},
		{Source: workflow.SourceFile, Key: "m", Value: "3"},
		{Source: workflow.SourceVCS, Key: "aa", Value: "2"},
	}}
	want := `{
  "facts": [
    {
      "source": "FILE",
      "key": "m",
      "value": "3"
    },
    {
      "source": "VCS",
      "key": "aa",
      "value": "2"
    },
    {
      "source": "VCS",
      "key": "zz",
      "value": "1"
    }
  ]
}
`
	for i := 0; i < 2; i++ {
		data, err := obs.CanonicalBytes()
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Fatalf("observation canonical bytes = %s, want %s", data, want)
		}
	}
	empty := workflow.Facts{}
	data, err := empty.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\n  \"facts\": []\n}\n" {
		t.Fatalf("empty observation canonical bytes = %s", data)
	}
}

// 用例：eligible frontier 完整且按 compiled ordinal 固定排序——新鲜 state 的
// frontier 是入口根步骤；完成根步骤后 frontier 精确等于依赖已满足且未完成
// 的全部步骤（跨全部三种 Kind）。
func TestDecideFrontierCompleteAndOrdered(t *testing.T) {
	cd := fxCompile(t, fxDefinition(t), fxRegistry(t))
	s := fxState(t, workflow.PhaseDevelopmentParallel)

	plan := fxDecide(t, s, workflow.Facts{}, cd)
	if len(plan.Frontier) != 1 || string(plan.Frontier[0].Step) != "s.parse" ||
		plan.Frontier[0].Ordinal != 0 || plan.Frontier[0].Kind != definition.KindLocal {
		t.Fatalf("fresh frontier = %+v, want [s.parse(0, LOCAL)]", plan.Frontier)
	}

	if err := s.CompleteStep("s.parse", cd); err != nil {
		t.Fatal(err)
	}
	plan = fxDecide(t, s, workflow.Facts{}, cd)
	want := []struct {
		id      string
		ordinal int
		kind    definition.StepKind
	}{
		{"s.dispatch", 1, definition.KindHostAction},
		{"s.review", 2, definition.KindAgent},
	}
	if len(plan.Frontier) != len(want) {
		t.Fatalf("frontier after root = %+v, want %+v", plan.Frontier, want)
	}
	for i, w := range want {
		e := plan.Frontier[i]
		if string(e.Step) != w.id || e.Ordinal != w.ordinal || e.Kind != w.kind {
			t.Fatalf("frontier[%d] = {step %s ordinal %d kind %s}, want {%s %d %s}",
				i, e.Step, e.Ordinal, e.Kind, w.id, w.ordinal, w.kind)
		}
	}
}

// 用例：NextResult Kind 判定优先级固定 Complete > Ready > HostAction > Wait。
// agent/host 同时 eligible 时只产出 READY；已签发任务不进入可签发集；
// 全部签发后降级；终态 phase 或全部完成压倒一切。
func TestDecideKindPriorityCompleteOverReadyHostWait(t *testing.T) {
	cd := fxCompile(t, fxDefinition(t), fxRegistry(t))

	newState := func(t *testing.T) *workflow.PlanningState {
		s := fxState(t, workflow.PhaseDevelopmentParallel)
		if err := s.CompleteStep("s.parse", cd); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// agent/host 同时 eligible：只产出 READY（agent 任务集）。
	s := newState(t)
	plan := fxDecide(t, s, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindReady {
		t.Fatalf("kind = %s, want READY (agent dispatched first)", plan.Next.Kind)
	}
	if len(plan.Next.Ready.Tasks) != 1 {
		t.Fatalf("ready tasks = %+v, want exactly the agent task", plan.Next.Ready.Tasks)
	}
	tk := plan.Next.Ready.Tasks[0].Task
	if tk.String() != "n1/s.review" || string(plan.Next.Ready.Tasks[0].Step) != "s.review" {
		t.Fatalf("ready task = {%s %s}, want {n1/s.review s.review}", tk.String(), plan.Next.Ready.Tasks[0].Step)
	}
	if plan.Next.HostAction != nil || plan.Next.Ask != nil || plan.Next.Wait != nil || plan.Next.Complete != nil {
		t.Fatal("payloads outside READY must be nil")
	}
	if err := plan.Next.Validate(); err != nil {
		t.Fatal(err)
	}

	// agent 在途：降级为 HOST_ACTION。
	s = newState(t)
	s.Tasks = map[workflow.TaskKey]workflow.TaskStatus{{Node: "n1", Step: "s.review"}: workflow.TaskIssued}
	plan = fxDecide(t, s, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindHostAction || len(plan.Next.HostAction.Steps) != 1 ||
		string(plan.Next.HostAction.Steps[0]) != "s.dispatch" {
		t.Fatalf("next = %+v, want HOST_ACTION [s.dispatch]", plan.Next)
	}

	// 全部外部步骤在途：WAIT/TASKS_IN_FLIGHT。
	s = newState(t)
	s.Tasks = map[workflow.TaskKey]workflow.TaskStatus{
		{Node: "n1", Step: "s.review"}:   workflow.TaskIssued,
		{Node: "n1", Step: "s.dispatch"}: workflow.TaskIssued,
	}
	plan = fxDecide(t, s, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindWait || plan.Next.Wait.Reason != workflow.WaitTasksInFlight {
		t.Fatalf("next = %+v, want WAIT/TASKS_IN_FLIGHT", plan.Next)
	}

	// 终态 phase 压倒一切（frontier 仍有可签发项）。
	terminal := mkState(t, fxDefVersion, workflow.PhaseTerminal)
	if err := terminal.CompleteStep("s.parse", cd); err != nil {
		t.Fatal(err)
	}
	plan = fxDecide(t, terminal, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindComplete {
		t.Fatalf("terminal phase next = %s, want COMPLETE", plan.Next.Kind)
	}

	// 全部步骤完成：COMPLETE 且 frontier 为空（空集编码为 []）。
	s = fxState(t, workflow.PhaseDevelopmentParallel)
	for _, id := range []string{"s.parse", "s.dispatch", "s.review", "s.cost"} {
		if err := s.CompleteStep(definition.StepID(id), cd); err != nil {
			t.Fatalf("complete %q: %v", id, err)
		}
	}
	plan = fxDecide(t, s, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindComplete {
		t.Fatalf("all-completed next = %s, want COMPLETE", plan.Next.Kind)
	}
	if len(plan.Frontier) != 0 {
		t.Fatalf("frontier after completion = %+v, want empty", plan.Frontier)
	}
	b, err := plan.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"frontier": []`) {
		t.Fatalf("plan canonical bytes must encode empty frontier as []: %s", b)
	}
}

// 用例：frontier 只剩 engine-internal 步骤时投影为 WAIT/ENGINE_INTERNAL。
func TestDecideWaitsForEngineInternalFrontier(t *testing.T) {
	cd := fxCompile(t, fxDefinition(t), fxRegistry(t))

	// 新鲜 state：唯一 frontier 步骤是 LOCAL。
	s := fxState(t, workflow.PhaseDevelopmentParallel)
	plan := fxDecide(t, s, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindWait || plan.Next.Wait.Reason != workflow.WaitEngineInternal {
		t.Fatalf("fresh next = %+v, want WAIT/ENGINE_INTERNAL", plan.Next)
	}

	// 外部步骤全部完成后只剩 engine-internal：回到 WAIT/ENGINE_INTERNAL。
	s2 := fxState(t, workflow.PhaseDevelopmentParallel)
	for _, id := range []string{"s.parse", "s.dispatch", "s.review"} {
		if err := s2.CompleteStep(definition.StepID(id), cd); err != nil {
			t.Fatal(err)
		}
	}
	plan = fxDecide(t, s2, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindWait || plan.Next.Wait.Reason != workflow.WaitEngineInternal {
		t.Fatalf("engine-only next = %+v, want WAIT/ENGINE_INTERNAL", plan.Next)
	}
}

// 用例：Decide 对输入一致性硬拒绝——nil state/definition、版本不符、重复
// 完成、完成不在定义内的步骤、依赖未完成的先序完成（手工构造 state 的
// 二次复核），绝不静默产出空结果。
func TestDecideRejectsInconsistentInputs(t *testing.T) {
	cd := fxCompile(t, fxDefinition(t), fxRegistry(t))
	obs := workflow.Facts{}

	if _, err := workflow.Decide(nil, obs, cd); err == nil {
		t.Error("nil state must be rejected")
	}
	if _, err := workflow.Decide(fxState(t, workflow.PhaseDevelopmentParallel), obs, nil); err == nil {
		t.Error("nil definition must be rejected")
	}
	wrong, _ := workflow.NewPlanningState("9", workflow.PhaseDevelopmentParallel)
	if _, err := workflow.Decide(wrong, obs, cd); err == nil {
		t.Error("version mismatch must be rejected")
	} else {
		wantErrContaining(t, err, "definition version")
	}

	dup := &workflow.PlanningState{DefinitionVersion: fxDefVersion, Phase: workflow.PhaseDevelopmentParallel,
		Completed: []definition.StepID{"s.parse", "s.parse"}}
	if _, err := workflow.Decide(dup, obs, cd); err == nil {
		t.Error("duplicated completed step must be rejected")
	} else {
		wantErrContaining(t, err, "duplicated")
	}

	unknown := &workflow.PlanningState{DefinitionVersion: fxDefVersion, Phase: workflow.PhaseDevelopmentParallel,
		Completed: []definition.StepID{"s.ghost"}}
	if _, err := workflow.Decide(unknown, obs, cd); err == nil {
		t.Error("completed step outside definition must be rejected")
	} else {
		wantErrContaining(t, err, "not in definition")
	}

	outOfOrder := &workflow.PlanningState{DefinitionVersion: fxDefVersion, Phase: workflow.PhaseDevelopmentParallel,
		Completed: []definition.StepID{"s.dispatch"}}
	if _, err := workflow.Decide(outOfOrder, obs, cd); err == nil {
		t.Error("completion before dependency must be rejected")
	} else {
		wantErrContaining(t, err, "before dependency")
	}
}

// 用例：携带 MISSING_ENGINE_ADAPTER marker 的 diagnostic-only 定义不得进入
// executable plan——Decide 经 canonical 编码拒绝 marker 定义。
func TestDecideRejectsDiagnosticOnlyDefinition(t *testing.T) {
	res, err := definition.CompileDiagnostic(fxDefinition(t), fxRegistryWithout(t, "h.s.review"))
	if err != nil {
		t.Fatalf("diagnostic compile: %v", err)
	}
	if !res.Definition.MissingEngineAdapter {
		t.Fatal("fixture must carry the marker for this case")
	}
	s := fxState(t, workflow.PhaseDevelopmentParallel)
	_, err = workflow.Decide(s, workflow.Facts{}, res.Definition)
	if err == nil {
		t.Fatal("marker definition must not produce an executable plan")
	}
	wantErrContaining(t, err, "MISSING_ENGINE_ADAPTER")
}

// 用例：Plan canonical 字节是 (definition, state, observation) 的纯函数——
// 相同输入逐字节稳定；改变 observation 只改 ObservationDigest 与 PlanDigest；
// 改变 state 只改 StateDigest 与 PlanDigest；三类输入 digest 绑定进 Plan。
// NextResult.Validate 拒绝 Kind 与 payload 不匹配。
func TestPlanCanonicalBytesStableAndDigestBound(t *testing.T) {
	cd := fxCompile(t, fxDefinition(t), fxRegistry(t))
	s := fxState(t, workflow.PhaseDevelopmentParallel)
	obs := workflow.Facts{}

	p1 := fxDecide(t, s, obs, cd)
	p2 := fxDecide(t, s, obs, cd)
	b1, err := p1.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	b2, err := p2.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if string(b1) != string(b2) {
		t.Fatal("same state+observation must yield byte-identical plan")
	}
	d1, d2 := mustDigest(t, p1), mustDigest(t, p2)
	if d1 != d2 {
		t.Fatal("plan digest must be stable across identical decisions")
	}

	// 改变 observation：ObservationDigest/PlanDigest 变，其余不变。
	obs2 := workflow.Facts{Facts: []workflow.Fact{
		{Source: workflow.SourceVCS, Key: "head", Value: "abc"},
	}}
	p3 := fxDecide(t, s, obs2, cd)
	if p3.ObservationDigest == p1.ObservationDigest {
		t.Error("observation digest must react to observation change")
	}
	if p3.StateDigest != p1.StateDigest || p3.DefinitionDigest != p1.DefinitionDigest {
		t.Error("state/definition digests must not react to observation change")
	}
	if mustDigest(t, p3) == d1 {
		t.Error("plan digest must react to observation change")
	}

	// 改变 state：StateDigest/PlanDigest 变，ObservationDigest 不变。
	s2 := fxState(t, workflow.PhaseDevelopmentParallel)
	if err := s2.CompleteStep("s.parse", cd); err != nil {
		t.Fatal(err)
	}
	p4 := fxDecide(t, s2, obs2, cd)
	if p4.StateDigest == p3.StateDigest {
		t.Error("state digest must react to state change")
	}
	if p4.ObservationDigest != p3.ObservationDigest {
		t.Error("observation digest must not react to state change")
	}
	if mustDigest(t, p4) == mustDigest(t, p3) {
		t.Error("plan digest must react to state change")
	}

	// tagged union 校验：Kind 与 payload 必须恰好匹配。
	bad := []workflow.NextResult{
		{Kind: workflow.KindReady},
		{Kind: workflow.KindWait, Wait: &workflow.WaitPayload{Reason: workflow.WaitEngineInternal}, Complete: &workflow.CompletePayload{}},
		{Kind: workflow.Kind("FREE_FORM")},
	}
	for i, n := range bad {
		if err := n.Validate(); err == nil {
			t.Errorf("bad next result %d must fail Validate", i)
		}
	}
	if err := (workflow.NextResult{Kind: workflow.KindWait, Wait: &workflow.WaitPayload{Reason: workflow.WaitEngineInternal}}).Validate(); err != nil {
		t.Errorf("well-formed next result must validate: %v", err)
	}
}

func mustDigest(t *testing.T, p *workflow.Plan) string {
	t.Helper()
	d, err := p.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// twoAgentFixture：两个 agent 步骤同时 eligible，供 SelectIssued 用例使用。
func twoAgentFixture(t *testing.T) (*definition.CompiledDefinition, *workflow.PlanningState) {
	t.Helper()
	root := mkLocalStep(t, fxHeader("a.root", "n0"), fxIO(),
		definition.LocalSpec{Handler: "h.r"})
	io := fxIO()
	io.Postconditions = []definition.PredicateRef{{ID: "pred.ok"}}
	a1 := mkAgentStep(t, fxHeader("a.one", "n1", "a.root"), io,
		definition.AgentSpec{Handler: "h.a1", Reason: definition.ReasonCreativeImplementation, Timeout: time.Minute})
	a2 := mkAgentStep(t, fxHeader("a.two", "n1", "a.root"), io,
		definition.AgentSpec{Handler: "h.a2", Reason: definition.ReasonIndependentReview,
			ReviewSeries: definition.ReviewSeriesUnaffiliated, Timeout: time.Minute})
	reg := definition.NewRegistry()
	for _, h := range []struct {
		id     definition.HandlerID
		runner definition.RunnerKind
	}{
		{"h.r", definition.RunnerEngineLocal},
		{"h.a1", definition.RunnerAgentWorker},
		{"h.a2", definition.RunnerAgentWorker},
	} {
		if err := reg.RegisterHandler(h.id, h.runner); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []definition.CodecID{"c.in", "c.out"} {
		if err := reg.RegisterCodec(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.RegisterPredicate("pred.ok"); err != nil {
		t.Fatal(err)
	}
	cd := fxCompile(t, fxDefinition(t, root, a1, a2), reg)
	s := fxState(t, workflow.PhaseDevelopmentParallel)
	if err := s.CompleteStep("a.root", cd); err != nil {
		t.Fatal(err)
	}
	return cd, s
}

// 用例：SelectIssued 按容量机械裁剪——可签发 N、容量 C 时恰好 min(C,N) 个，
// 顺序固定为 Plan 顺序；actionID 由 TaskKey 确定性派生；非 READY 计划、
// 负容量、nil plan 拒绝。
func TestSelectIssuedCapacityAndDeterministicActionIDs(t *testing.T) {
	cd, s := twoAgentFixture(t)
	plan := fxDecide(t, s, workflow.Facts{}, cd)
	if plan.Next.Kind != workflow.KindReady || len(plan.Next.Ready.Tasks) != 2 {
		t.Fatalf("fixture plan = %+v, want READY with 2 tasks", plan.Next)
	}

	issued, err := workflow.SelectIssued(plan, workflow.Admission{Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 1 || issued[0].ActionID != "act:n1/a.one" || issued[0].Task.String() != "n1/a.one" ||
		string(issued[0].Step) != "a.one" {
		t.Fatalf("capacity 1 issued = %+v, want [a.one with act:n1/a.one]", issued)
	}

	issued, err = workflow.SelectIssued(plan, workflow.Admission{Capacity: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 2 {
		t.Fatalf("capacity 5 issued = %d, want 2 (min(C,N))", len(issued))
	}
	if issued[0].ActionID != "act:n1/a.one" || issued[1].ActionID != "act:n1/a.two" {
		t.Fatalf("issued order = [%s %s], want plan order [a.one a.two]", issued[0].ActionID, issued[1].ActionID)
	}
	// actionID 确定性：两次签发同一任务得到同一 actionID。
	again, err := workflow.SelectIssued(plan, workflow.Admission{Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	if again[0].ActionID != "act:n1/a.one" {
		t.Fatalf("actionID not deterministic: %s", again[0].ActionID)
	}
	// 容量 0：返回空签发集。
	issued, err = workflow.SelectIssued(plan, workflow.Admission{Capacity: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 0 {
		t.Fatalf("capacity 0 must issue an empty set, got %+v", issued)
	}

	// 拒绝路径。
	if _, err := workflow.SelectIssued(plan, workflow.Admission{Capacity: -1}); err == nil {
		t.Error("negative capacity must be rejected")
	}
	if _, err := workflow.SelectIssued(nil, workflow.Admission{}); err == nil {
		t.Error("nil plan must be rejected")
	}
	waitPlan := fxDecide(t, fxState(t, workflow.PhaseDevelopmentParallel), workflow.Facts{}, cd)
	if _, err := workflow.SelectIssued(waitPlan, workflow.Admission{Capacity: 2}); err == nil {
		t.Error("non-READY plan must not be issuable")
	} else {
		wantErrContaining(t, err, "not READY")
	}
}
