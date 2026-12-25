package definition

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

// golden 定义覆盖三个变体与四个业务节点，验证确定性拓扑序的节点字典序。
// entry.parse 解锁 review.worker、fan.slice、fan.transport；后两步解锁 fan.join 和 report.cost。
const (
	goldenVersion = "wf-v1"
	goldenEntry   = "entry"
)

// golden 注册表条目。goldenRegistry 顺序注册；
// TestCompileIrrelevantToAssemblyAndRegistrationOrder 反序注册同一批条目，
// 证明注册顺序不影响编译产物。
var (
	goldenHandlers = []struct {
		id     HandlerID
		runner RunnerKind
	}{
		{"engine.entry.parse", RunnerEngineLocal},
		{"engine.review.worker.v2", RunnerAgentWorker},
		{"engine.fan.slice", RunnerEngineLocal},
		{"engine.fan.transport", RunnerHostAdapter},
		{"engine.fan.join", RunnerEngineLocal},
		{"engine.report.cost", RunnerEngineLocal},
	}
	goldenCodecs     = []CodecID{"codec.any.in", "codec.any.out"}
	goldenPredicates = []PredicateID{"pred.review.post"}
	goldenSchemas    = []SchemaID{"schema.host.fan.transport"}
	goldenOperations = []OperationID{"op.fan.transport"}
)

// goldenRegistry 注册 golden 定义引用的全部 ID。skip 列出故意不注册的 ID
// （MISSING_ENGINE_ADAPTER 用例）。
func goldenRegistry(t *testing.T, skip ...string) *Registry {
	t.Helper()
	skipSet := make(map[string]bool, len(skip))
	for _, s := range skip {
		skipSet[s] = true
	}
	reg := NewRegistry()
	for _, h := range goldenHandlers {
		if skipSet[string(h.id)] {
			continue
		}
		if err := reg.RegisterHandler(h.id, h.runner); err != nil {
			t.Fatalf("register handler %q: %v", h.id, err)
		}
	}
	for _, id := range goldenCodecs {
		if !skipSet[string(id)] {
			if err := reg.RegisterCodec(id); err != nil {
				t.Fatalf("register codec %q: %v", id, err)
			}
		}
	}
	for _, id := range goldenPredicates {
		if !skipSet[string(id)] {
			if err := reg.RegisterPredicate(id); err != nil {
				t.Fatalf("register predicate %q: %v", id, err)
			}
		}
	}
	for _, id := range goldenSchemas {
		if !skipSet[string(id)] {
			if err := reg.RegisterSchema(id); err != nil {
				t.Fatalf("register schema %q: %v", id, err)
			}
		}
	}
	for _, id := range goldenOperations {
		if !skipSet[string(id)] {
			if err := reg.RegisterOperation(id); err != nil {
				t.Fatalf("register operation %q: %v", id, err)
			}
		}
	}
	return reg
}

// header 构造合法公共头（版本恒为 goldenVersion）。
func goldenHeader(id, node string, deps ...string) Header {
	ds := make([]StepID, 0, len(deps))
	for _, d := range deps {
		ds = append(ds, StepID(d))
	}
	return Header{
		ID:                StepID(id),
		NodeID:            NodeID(node),
		Dependencies:      ds,
		DefinitionVersion: goldenVersion,
	}
}

// typedIO 构造合法共享 IO 段的 codec 引用。
func goldenIO() IO {
	return IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}
}

// goldenSteps 经 authoring constructor 构造的六步表。每次调用产生全新实例，
// 测试可安全增删改。
func goldenSteps() []Step {
	parse, err := NewLocalStep(goldenHeader("entry.parse", "entry"), goldenIO(),
		LocalSpec{Handler: "engine.entry.parse"})
	if err != nil {
		panic(err)
	}
	reviewIO := goldenIO()
	reviewIO.Postconditions = []PredicateRef{{ID: "pred.review.post"}}
	review, err := NewAgentStep(goldenHeader("review.worker", "review", "entry.parse"),
		reviewIO, AgentSpec{
			Handler: "engine.review.worker.v2", Reason: ReasonIndependentReview,
			ReviewSeries: ReviewSeriesProductReview, Timeout: time.Minute,
		})
	if err != nil {
		panic(err)
	}
	slice, err := NewLocalStep(goldenHeader("fan.slice", "fan", "entry.parse"),
		goldenIO(), LocalSpec{Handler: "engine.fan.slice"})
	if err != nil {
		panic(err)
	}
	transport, err := NewHostActionStep(goldenHeader("fan.transport", "fan", "entry.parse"),
		goldenIO(), HostActionSpec{
			Handler: "engine.fan.transport", Boundary: BoundaryAgentDispatchAPI,
			Operation: "op.fan.transport", Schema: "schema.host.fan.transport", Timeout: 10 * time.Second,
		})
	if err != nil {
		panic(err)
	}
	join, err := NewLocalStep(goldenHeader("fan.join", "fan", "fan.slice", "fan.transport"),
		goldenIO(), LocalSpec{Handler: "engine.fan.join"})
	if err != nil {
		panic(err)
	}
	cost, err := NewLocalStep(goldenHeader("report.cost", "report", "fan.join"),
		goldenIO(), LocalSpec{
			Handler: "engine.report.cost", Retry: &RetryPolicy{MaxAttempts: 2},
		})
	if err != nil {
		panic(err)
	}
	return []Step{parse, review, slice, transport, join, cost}
}

func goldenDefinition() *Definition {
	return &Definition{Version: goldenVersion, EntryNode: goldenEntry, Steps: goldenSteps()}
}

// TestCompileGolden 固化 golden 定义的完整编译结果：ordinal、稳定排序、
// authority/runner/kind 物化、版本绑定与 payload 归一化。
func TestCompileGolden(t *testing.T) {
	cd, err := Compile(goldenDefinition(), goldenRegistry(t))
	if err != nil {
		t.Fatalf("golden compile: %v", err)
	}
	if cd.MissingEngineAdapter {
		t.Fatal("fully registered golden must not carry MISSING_ENGINE_ADAPTER marker")
	}
	if cd.Version != goldenVersion || cd.EntryNode != goldenEntry {
		t.Fatalf("envelope not materialized: %+v", cd)
	}

	wantOrd := map[string]int{
		"entry.parse": 0, "fan.slice": 1, "fan.transport": 2, "fan.join": 3, "report.cost": 4, "review.worker": 5,
	}
	wantKind := map[string]struct {
		kind StepKind
		auth DecisionAuthority
		run  RunnerKind
	}{
		"entry.parse":   {KindLocal, AuthorityEngine, RunnerEngineLocal},
		"review.worker": {KindAgent, AuthorityAgent, RunnerAgentWorker},
		"fan.slice":     {KindLocal, AuthorityEngine, RunnerEngineLocal},
		"fan.transport": {KindHostAction, AuthorityEngine, RunnerHostAdapter},
		"fan.join":      {KindLocal, AuthorityEngine, RunnerEngineLocal},
		"report.cost":   {KindLocal, AuthorityEngine, RunnerEngineLocal},
	}
	// 步骤位置期望：按 (nodeID, ordinal, id) 排序——ask < entry < fan < report < review。
	wantOrder := []string{"entry.parse", "fan.slice", "fan.transport", "fan.join", "report.cost", "review.worker"}
	if len(cd.Steps) != len(wantOrd) {
		t.Fatalf("step count = %d, want %d", len(cd.Steps), len(wantOrd))
	}
	for i, cs := range cd.Steps {
		id := string(cs.Header.ID)
		w := wantKind[id]
		if cs.Header.Ordinal != wantOrd[id] {
			t.Errorf("step %q ordinal = %d, want %d", id, cs.Header.Ordinal, wantOrd[id])
		}
		if cs.Header.Kind != w.kind || cs.Header.Authority != w.auth || cs.Header.Runner != w.run {
			t.Errorf("step %q kind/auth/runner = %s/%s/%s, want %s/%s/%s",
				id, cs.Header.Kind, cs.Header.Authority, cs.Header.Runner, w.kind, w.auth, w.run)
		}
		if cs.Header.DefinitionVersion != goldenVersion {
			t.Errorf("step %q definitionVersion = %q, want %q", id, cs.Header.DefinitionVersion, goldenVersion)
		}
		if id != wantOrder[i] {
			t.Errorf("steps[%d] = %q, want %q (stable (nodeID, ordinal, id) sort)", i, id, wantOrder[i])
		}
	}

	// payload 物化 spot check。
	byID := map[StepID]CompiledStep{}
	for _, cs := range cd.Steps {
		byID[cs.Header.ID] = cs
	}
	if p, ok := byID["fan.transport"].Payload.(CompiledHostActionStep); !ok ||
		p.Boundary != BoundaryAgentDispatchAPI || p.Operation != "op.fan.transport" || p.Schema != "schema.host.fan.transport" {
		t.Fatalf("host action payload not materialized: %+v", byID["fan.transport"].Payload)
	}
	// report.cost 的可选 retry 指针物化。
	if p, ok := byID["report.cost"].Payload.(CompiledLocalStep); !ok || p.Retry == nil || p.Retry.MaxAttempts != 2 {
		t.Fatalf("local optional retry not materialized: %+v", byID["report.cost"].Payload)
	}
}

func TestCompileRetrySnapshot(t *testing.T) {
	for _, withRetry := range []bool{false, true} {
		for _, diagnostic := range []bool{false, true} {
			t.Run(fmt.Sprintf("retry=%t/diagnostic=%t", withRetry, diagnostic), func(t *testing.T) {
				want := RetryPolicy{MaxAttempts: 2, Backoff: time.Second}
				var retry *RetryPolicy
				if withRetry {
					r := want
					retry = &r
				}
				step, err := NewLocalStep(goldenHeader("entry.work", "entry"), goldenIO(),
					LocalSpec{Handler: "engine.entry.parse", Retry: retry})
				if err != nil {
					t.Fatal(err)
				}
				def := defWith(step)
				var cd *CompiledDefinition
				if diagnostic {
					result, compileErr := CompileDiagnostic(def, goldenRegistry(t))
					err = compileErr
					if result != nil {
						cd = result.Definition
					}
				} else {
					cd, err = Compile(def, goldenRegistry(t))
				}
				if err != nil {
					t.Fatal(err)
				}
				got := cd.Steps[0].Payload.(CompiledLocalStep).Retry
				if !withRetry {
					if got != nil {
						t.Fatalf("absent retry became %+v", got)
					}
					return
				}
				*retry = RetryPolicy{MaxAttempts: 3, Backoff: 2 * time.Second}
				if got == nil || *got != want {
					t.Fatalf("compiled retry changed with authoring input: got %+v, want %+v", got, want)
				}
			})
		}
	}
}

// TestCompileIrrelevantToAssemblyAndRegistrationOrder：同一定义不同 assembly
// 顺序、同一 registry 条目不同注册顺序，编译产物完全相同（ordinal 是图性质
// 的函数——assembly 顺序不得泄漏进制品，ADR-001 验收 2 在 IR 层的前置）。
func TestCompileIrrelevantToAssemblyAndRegistrationOrder(t *testing.T) {
	fwd, err := Compile(goldenDefinition(), goldenRegistry(t))
	if err != nil {
		t.Fatalf("forward compile: %v", err)
	}
	revSteps := goldenSteps()
	for i, j := 0, len(revSteps)-1; i < j; i, j = i+1, j-1 {
		revSteps[i], revSteps[j] = revSteps[j], revSteps[i]
	}
	rev, err := Compile(&Definition{Version: goldenVersion, EntryNode: goldenEntry, Steps: revSteps}, goldenRegistry(t))
	if err != nil {
		t.Fatalf("reversed assembly compile: %v", err)
	}
	if !reflect.DeepEqual(fwd, rev) {
		t.Fatal("compiled IR differs between assembly orders")
	}

	// 变更注册顺序：调整类别顺序并逆序注册 handler。
	reg := NewRegistry()
	for _, id := range goldenOperations {
		if err := reg.RegisterOperation(id); err != nil {
			t.Fatalf("register operation: %v", err)
		}
	}
	for _, id := range goldenSchemas {
		if err := reg.RegisterSchema(id); err != nil {
			t.Fatalf("register schema: %v", err)
		}
	}
	for _, id := range goldenPredicates {
		if err := reg.RegisterPredicate(id); err != nil {
			t.Fatalf("register predicate: %v", err)
		}
	}
	for _, id := range goldenCodecs {
		if err := reg.RegisterCodec(id); err != nil {
			t.Fatalf("register codec: %v", err)
		}
	}
	for i := len(goldenHandlers) - 1; i >= 0; i-- {
		h := goldenHandlers[i]
		if err := reg.RegisterHandler(h.id, h.runner); err != nil {
			t.Fatalf("register handler %q: %v", h.id, err)
		}
	}
	revReg, err := Compile(goldenDefinition(), reg)
	if err != nil {
		t.Fatalf("reversed registry compile: %v", err)
	}
	if !reflect.DeepEqual(fwd, revReg) {
		t.Fatal("compiled IR differs between registration orders")
	}

	// 同一 ready 轮内的字典序 tie-break 与 assembly 顺序无关：
	// 两个零依赖步骤 s1/s2 无论以何种顺序输入，s1 的 ordinal 恒更小。
	mk := func(order ...string) *Definition {
		var steps []Step
		for _, id := range order {
			s, err := NewLocalStep(goldenHeader(id, goldenEntry), goldenIO(),
				LocalSpec{Handler: "engine.entry.parse"})
			if err != nil {
				panic(err)
			}
			steps = append(steps, s)
		}
		return &Definition{Version: goldenVersion, EntryNode: goldenEntry, Steps: steps}
	}
	a, err := Compile(mk("tie.s1", "tie.s2"), goldenRegistry(t))
	if err != nil {
		t.Fatalf("tie compile: %v", err)
	}
	b, err := Compile(mk("tie.s2", "tie.s1"), goldenRegistry(t))
	if err != nil {
		t.Fatalf("tie compile reversed: %v", err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatal("tie-break ordinals differ between assembly orders")
	}
	if a.Steps[0].Header.ID != "tie.s1" || a.Steps[0].Header.Ordinal != 0 ||
		a.Steps[1].Header.ID != "tie.s2" || a.Steps[1].Header.Ordinal != 1 {
		t.Fatalf("tie-break ordinal wrong: [%d %s, %d %s]",
			a.Steps[0].Header.Ordinal, a.Steps[0].Header.ID, a.Steps[1].Header.Ordinal, a.Steps[1].Header.ID)
	}
}
