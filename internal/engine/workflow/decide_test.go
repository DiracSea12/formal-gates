package workflow

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

// testDefinitionSource 构造三个变体的测试图：boot.local -> work.agent -> gate.audit/gate.host -> fin.report。
const testDefVersion definition.DefinitionVersion = "test-1"

func testDefinitionSource(t *testing.T) (*definition.Definition, *definition.Registry) {
	t.Helper()
	reg := definition.NewRegistry()
	for _, h := range []struct {
		id     definition.HandlerID
		runner definition.RunnerKind
	}{
		{"engine.test.boot", definition.RunnerEngineLocal},
		{"engine.test.work", definition.RunnerAgentWorker},
		{"engine.test.gate", definition.RunnerHostAdapter},
		{"engine.test.audit", definition.RunnerEngineLocal},
		{"engine.test.fin", definition.RunnerEngineLocal},
	} {
		if err := reg.RegisterHandler(h.id, h.runner); err != nil {
			t.Fatalf("register handler: %v", err)
		}
	}
	for _, id := range []definition.CodecID{"codec.test.in", "codec.test.out"} {
		if err := reg.RegisterCodec(id); err != nil {
			t.Fatalf("register codec: %v", err)
		}
	}
	if err := reg.RegisterPredicate("pred.test.work"); err != nil {
		t.Fatalf("register predicate: %v", err)
	}
	for _, id := range []definition.SchemaID{"schema.test.gate"} {
		if err := reg.RegisterSchema(id); err != nil {
			t.Fatalf("register schema: %v", err)
		}
	}
	if err := reg.RegisterOperation("op.test.gate"); err != nil {
		t.Fatalf("register operation: %v", err)
	}

	ioWith := func() definition.IO {
		return definition.IO{InputCodec: "codec.test.in", OutputCodec: "codec.test.out"}
	}
	mk := func(s definition.Step, err error) definition.Step {
		if err != nil {
			t.Fatalf("construct step: %v", err)
		}
		return s
	}
	hdr := func(id, node string, deps ...string) definition.Header {
		ds := make([]definition.StepID, 0, len(deps))
		for _, d := range deps {
			ds = append(ds, definition.StepID(d))
		}
		return definition.Header{ID: definition.StepID(id), NodeID: definition.NodeID(node), Dependencies: ds, DefinitionVersion: testDefVersion}
	}
	agentIO := ioWith()
	agentIO.Postconditions = []definition.PredicateRef{{ID: "pred.test.work"}}

	def := &definition.Definition{Version: testDefVersion, EntryNode: "boot", Steps: []definition.Step{
		mk(definition.NewLocalStep(hdr("boot.local", "boot"), ioWith(), definition.LocalSpec{Handler: "engine.test.boot"})),
		mk(definition.NewAgentStep(hdr("work.agent", "work", "boot.local"), agentIO, definition.AgentSpec{
			Handler: "engine.test.work", Reason: definition.ReasonCreativeImplementation, Timeout: time.Minute,
		})),
		mk(definition.NewHostActionStep(hdr("gate.host", "gate", "work.agent"), ioWith(), definition.HostActionSpec{
			Handler: "engine.test.gate", Boundary: definition.BoundaryExternalCapability,
			Operation: "op.test.gate", Schema: "schema.test.gate", Timeout: time.Minute,
		})),
		mk(definition.NewLocalStep(hdr("gate.audit", "gate", "work.agent"), ioWith(), definition.LocalSpec{Handler: "engine.test.audit"})),
		mk(definition.NewLocalStep(hdr("fin.report", "fin", "gate.audit", "gate.host"), ioWith(),
			definition.LocalSpec{Handler: "engine.test.fin"})),
	}}
	return def, reg
}

func testDefinition(t *testing.T) *definition.CompiledDefinition {
	t.Helper()
	def, reg := testDefinitionSource(t)
	cd, err := definition.Compile(def, reg)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return cd
}

func newTestState(t *testing.T) *PlanningState {
	t.Helper()
	s, err := NewPlanningState(testDefVersion, PhaseDevelopmentParallel)
	if err != nil {
		t.Fatalf("new state: %v", err)
	}
	return s
}

func complete(t *testing.T, s *PlanningState, cd *definition.CompiledDefinition, ids ...definition.StepID) {
	t.Helper()
	for _, id := range ids {
		if err := s.CompleteStep(id, cd); err != nil {
			t.Fatalf("complete %s: %v", id, err)
		}
	}
}

func frontierSteps(p *Plan) []string {
	out := make([]string, 0, len(p.Frontier))
	for _, e := range p.Frontier {
		out = append(out, string(e.Step))
	}
	return out
}

func TestSuspendedProgressionPreservesHumanAndOperatorBoundaries(t *testing.T) {
	cd := testDefinition(t)
	for _, host := range []bool{false, true} {
		for _, boundary := range []Kind{KindWait, KindAsk, KindOperator} {
			t.Run(fmt.Sprintf("host=%t/boundary=%s", host, boundary), func(t *testing.T) {
				state := newTestState(t)
				complete(t, state, cd, "boot.local")
				if host {
					complete(t, state, cd, "work.agent")
				}
				state.Suspended = true
				switch boundary {
				case KindAsk:
					state.ControlRequests = []string{"unresolved-user-decision"}
				case KindOperator:
					state.OperatorFacts = []Fact{{Source: SourceReceipt, Key: "validation", Value: "classify the current evidence"}}
				}
				plan, err := Decide(state, Facts{}, cd)
				if err != nil || plan.Next.Kind != boundary {
					t.Fatal("business suspension replaced a semantic boundary", plan, err)
				}
				if boundary == KindWait && plan.Next.Wait.Reason != WaitDependencies {
					t.Fatal("suspended business did not wait on its dependency")
				}
			})
		}
	}
}

// TestDecideKindScenarios 核对 Kind 判定的固定优先级与各形态的产出：
// 内部步骤→Wait(ENGINE_INTERNAL)、agent→Ready、在途排除→Ask、
// 全在途→Wait(TASKS_IN_FLIGHT)、host→HostAction、完成→Complete。
func TestDecideKindScenarios(t *testing.T) {
	cd := testDefinition(t)

	// 初始：frontier 只有 engine-internal 步骤。
	s := newTestState(t)
	p, err := Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if p.Next.Kind != KindWait || p.Next.Wait.Reason != WaitEngineInternal {
		t.Fatalf("initial kind = %s/%v, want WAIT/ENGINE_INTERNAL", p.Next.Kind, p.Next.Wait)
	}

	// boot.local 完成后：frontier = [work.agent]（ordinal 序），
	// agent 可签发 → Ready。
	complete(t, s, cd, "boot.local")
	p, err = Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if got, want := strings.Join(frontierSteps(p), ","), "work.agent"; got != want {
		t.Fatalf("frontier = %q, want %q", got, want)
	}
	if p.Next.Kind != KindReady {
		t.Fatalf("kind = %s, want READY", p.Next.Kind)
	}
	if len(p.Next.Ready.Tasks) != 1 || p.Next.Ready.Tasks[0].Step != "work.agent" {
		t.Fatalf("ready tasks = %v, want [work.agent]", p.Next.Ready.Tasks)
	}
	// frontier 完整性：Ready 只携可签发子集，Plan.Frontier 仍含全部 eligible。
	if len(p.Frontier) != 1 {
		t.Fatalf("plan frontier = %v, want 1 entry", frontierSteps(p))
	}

	agentKey := TaskKey{Node: "work", Step: "work.agent"}
	s.Tasks = map[TaskKey]TaskStatus{agentKey: TaskIssued}
	p, err = Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatal(err)
	}
	if p.Next.Kind != KindWait || p.Next.Wait.Reason != WaitTasksInFlight {
		t.Fatalf("kind = %s/%v, want WAIT/TASKS_IN_FLIGHT", p.Next.Kind, p.Next.Wait)
	}

	// work.agent 完成：frontier = [gate.host] → HostAction。
	complete(t, s, cd, "work.agent")
	p, err = Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if p.Next.Kind != KindHostAction || len(p.Next.HostAction.Steps) != 1 || p.Next.HostAction.Steps[0] != "gate.host" {
		t.Fatalf("kind = %s (%v), want HOST_ACTION([gate.host])", p.Next.Kind, p.Next.HostAction)
	}

	// gate.host 完成：frontier = [gate.audit]（internal）→ Wait。
	complete(t, s, cd, "gate.host")
	p, err = Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if p.Next.Kind != KindWait || p.Next.Wait.Reason != WaitEngineInternal {
		t.Fatalf("kind = %s/%v, want WAIT/ENGINE_INTERNAL", p.Next.Kind, p.Next.Wait)
	}

	// 全部完成 → Complete（非终态 phase 也无空结果：Complete 是非空结果）。
	complete(t, s, cd, "gate.audit", "fin.report")
	p, err = Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if p.Next.Kind != KindComplete || p.Next.Complete == nil {
		t.Fatalf("kind = %s, want COMPLETE", p.Next.Kind)
	}
	if len(p.Frontier) != 0 {
		t.Fatalf("complete plan frontier = %v, want empty", frontierSteps(p))
	}

	// 终态 phase：即使尚有未完成步骤（abort 场景）也投影 Complete。
	s2, err := NewPlanningState(testDefVersion, PhaseTerminal)
	if err != nil {
		t.Fatal(err)
	}
	p, err = Decide(s2, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if p.Next.Kind != KindComplete {
		t.Fatalf("terminal phase kind = %s, want COMPLETE", p.Next.Kind)
	}
}

// TestDecideFrontierOrder 核对 frontier 按 compiled definition 的稳定
// ordinal 排序（gate.audit ordinal 2 先于 gate.host 3——ordinal 是逐轮
// 就绪分配，不是节点分组序）。
func TestDecideFrontierOrder(t *testing.T) {
	cd := testDefinition(t)
	s := newTestState(t)
	complete(t, s, cd, "boot.local", "work.agent")
	p, err := Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	got := frontierSteps(p)
	want := []string{"gate.audit", "gate.host"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("frontier = %v, want %v (ordinal order)", got, want)
	}
	if p.Frontier[0].Ordinal != 2 || p.Frontier[1].Ordinal != 3 {
		t.Fatalf("ordinals = %d,%d, want 2,3", p.Frontier[0].Ordinal, p.Frontier[1].Ordinal)
	}
}

// TestDecideByteStability 核对 canonical Plan 字节稳定：同输入两次编码
// 相同；observation 或 state 变化必须改变字节与 PlanDigest。
func TestDecideByteStability(t *testing.T) {
	cd := testDefinition(t)
	s := newTestState(t)
	complete(t, s, cd, "boot.local")
	obs := Facts{Facts: []Fact{{Source: SourceVCS, Key: "head", Value: "abc"}}}

	p1, err := Decide(s, obs, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	p2, err := Decide(s, obs, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	b1, err1 := p1.CanonicalBytes()
	d1, _ := p1.Digest()
	b2, err2 := p2.CanonicalBytes()
	d2, _ := p2.Digest()
	if err1 != nil || err2 != nil {
		t.Fatalf("canonical bytes: %v / %v", err1, err2)
	}
	if string(b1) != string(b2) || d1 != d2 {
		t.Fatal("same inputs must produce byte-identical plans")
	}

	// 不同 observation → 不同 ObservationDigest → 不同 PlanDigest。
	obs2 := Facts{Facts: []Fact{{Source: SourceVCS, Key: "head", Value: "def"}}}
	p3, err := Decide(s, obs2, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	d3, _ := p3.Digest()
	if d3 == d1 {
		t.Fatal("different observation must change the plan digest")
	}
	if p3.ObservationDigest == p1.ObservationDigest {
		t.Fatal("observation digest must track observation content")
	}

	// 不同 state → 不同 StateDigest → 不同 PlanDigest。
	complete(t, s, cd, "work.agent")
	p4, err := Decide(s, obs, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	d4, _ := p4.Digest()
	if d4 == d1 || p4.StateDigest == p1.StateDigest {
		t.Fatal("state change must change the plan digest")
	}
}

// TestDecideRejectsInconsistentState 核对纯函数入口对不一致 state 的拒绝：
// 版本不符、未知/重复/乱序（依赖未完成）完成。
func TestDecideRejectsInconsistentState(t *testing.T) {
	cd := testDefinition(t)
	mk := func(completed ...definition.StepID) *PlanningState {
		s := newTestState(t)
		s.Completed = completed
		return s
	}
	for name, tc := range map[string]struct {
		s    *PlanningState
		want string
	}{
		"version mismatch":  {&PlanningState{DefinitionVersion: "other", Phase: PhaseDevelopmentParallel}, "version"},
		"unknown step":      {mk("no.such.step"), "not in definition"},
		"duplicated step":   {mk("boot.local", "boot.local"), "duplicated"},
		"out-of-order step": {mk("work.agent"), "out-of-order"},
	} {
		_, err := Decide(tc.s, Facts{}, cd)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, tc.want)
		}
	}
	if _, err := Decide(nil, Facts{}, cd); err == nil {
		t.Error("nil state must be rejected")
	}
	if _, err := Decide(newTestState(t), Facts{}, nil); err == nil {
		t.Error("nil definition must be rejected")
	}
}

// TestDecideRejectsDiagnosticDefinition 核对携带 MISSING_ENGINE_ADAPTER
// marker 的 diagnostic-only 定义不得进入 executable plan。
func TestDecideRejectsDiagnosticDefinition(t *testing.T) {
	def, _ := testDefinitionSource(t)
	// 空 registry + 任意合法定义 → 全部 ID 记为诊断，marker 置位。
	res, err := definition.CompileDiagnostic(def, definition.NewRegistry())
	if err != nil {
		t.Fatalf("diagnostic compile: %v", err)
	}
	if !res.Definition.MissingEngineAdapter {
		t.Fatal("diagnostic compile must carry the marker")
	}
	s := newTestState(t)
	if _, err := Decide(s, Facts{}, res.Definition); err == nil {
		t.Fatal("marker definition must be rejected by Decide")
	}
}

// TestDecideFixtureWorkflowDefinition 在 testkit 工作流夹具上冒烟：初始只剩
// engine-internal frontier；entry 两步完成后 Ready 携 review.worker。
func TestDecideFixtureWorkflowDefinition(t *testing.T) {
	cd, err := definition.Compile(testWorkflow.Workflow(), testWorkflow.Registry())
	if err != nil {
		t.Fatalf("compile fixture definition: %v", err)
	}
	s, err := NewPlanningState(cd.Version, PhaseDevelopmentParallel)
	if err != nil {
		t.Fatalf("new state: %v", err)
	}
	p, err := Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if p.Next.Kind != KindWait || p.Next.Wait.Reason != WaitEngineInternal {
		t.Fatalf("initial kind = %s/%v, want WAIT/ENGINE_INTERNAL", p.Next.Kind, p.Next.Wait)
	}
	complete(t, s, cd, "entry.parse")
	p, err = Decide(s, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if p.Next.Kind != KindReady || len(p.Next.Ready.Tasks) != 1 || p.Next.Ready.Tasks[0].Step != "review.worker" {
		t.Fatalf("kind = %s (%v), want READY([review.worker])", p.Next.Kind, p.Next.Ready)
	}
	// frontier 按 ordinal 同时呈现本地、宿主和代理步骤。
	if got, want := strings.Join(frontierSteps(p), ","), "fan.slice,fan.transport,review.worker"; got != want {
		t.Fatalf("frontier = %q, want %q", got, want)
	}
}
