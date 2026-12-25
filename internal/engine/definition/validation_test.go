package definition

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 本文件覆盖非法定义拒绝的 compiler 层（enforcement matrix，
// ）与 MISSING_ENGINE_ADAPTER 双路由：
//
// | 非法定义                     | compiler 层拦截                          |
// | 不可达/循环                  | 图校验主责（graph_test.go）             |
// | 无类型 I/O                   | 二次防线（本文件：codec 必填）           |
// | 自然语言-only pre/postcond.  | 结构性消除 + 二次防线（空 predicate ID） |
// | AGENT/HOST 缺合法 reason     | 二次防线（本文件）                       |
// | 未绑定 definition version    | compiler 主责（graph_test.go 版本行）   |
// | registry ID 不完备           | compiler 主责（本文件路由测试）         |
//
// 二次防线行全部用绕过 constructor 的原始结构体构造：正常 authoring API 下
// 这些非法状态不可构造，compiler 对零值/非法枚举一律拒绝。

// TestAgentReviewSeriesVocabularyAcceptsTheClosedSet：三值封闭词汇逐值通过
// compiler 校验（raw 结构体直通 validate 层的正控）。
func TestAgentReviewSeriesVocabularyAcceptsTheClosedSet(t *testing.T) {
	io := goldenIO()
	io.Postconditions = []PredicateRef{{ID: "pred.review.post"}}
	steps := make([]Step, 0, 3)
	previous := ""
	for i, mark := range []ReviewSeriesAction{
		ReviewSeriesProductReview, ReviewSeriesStartReadiness, ReviewSeriesUnaffiliated,
	} {
		id := StepID("entry.s" + string(rune('1'+i)))
		header := rawHeader(string(id))
		if previous != "" {
			header.Dependencies = []StepID{StepID(previous)}
		}
		steps = append(steps, AgentStep{
			Header: header, IO: io, Handler: "engine.review.worker.v2",
			Reason: ReasonIndependentReview, ReviewSeries: mark, Timeout: time.Minute,
		})
		previous = string(id)
	}
	if _, err := Compile(defWith(steps...), goldenRegistry(t)); err != nil {
		t.Fatalf("each closed-set series mark must validate: %v", err)
	}
}

func rawHeader(id string) Header {
	return Header{ID: StepID(id), NodeID: goldenEntry, DefinitionVersion: goldenVersion}
}

// TestCompilerSecondLineRejects：constructor 主拦项的 compiled IR 二次防线。
func TestCompilerSecondLineRejects(t *testing.T) {
	rows := []struct {
		name  string
		steps []Step
		want  string
	}{
		{"untyped IO: no input codec", []Step{LocalStep{
			Header: rawHeader("entry.s"), IO: IO{OutputCodec: "codec.any.out"},
			Handler: "engine.entry.parse"}}, "input codec id required (untyped IO)"},
		{"untyped IO: no output codec", []Step{LocalStep{
			Header: rawHeader("entry.s"), IO: IO{InputCodec: "codec.any.in"},
			Handler: "engine.entry.parse"}}, "output codec id required (untyped IO)"},
		{"predicate ref without id", []Step{LocalStep{
			Header: rawHeader("entry.s"),
			IO: IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
				Preconditions: []PredicateRef{{ID: ""}}},
			Handler: "engine.entry.parse"}}, "precondition predicate id required"},
		{"local without handler", []Step{LocalStep{
			Header: rawHeader("entry.s"), IO: goldenIO()}}, "local step \"entry.s\": handler id required"},
		{"local negative timeout", []Step{LocalStep{
			Header: rawHeader("entry.s"), IO: goldenIO(), Handler: "engine.entry.parse", Timeout: -time.Second}},
			"timeout must be >= 0"},
		{"local invalid retry", []Step{LocalStep{
			Header: rawHeader("entry.s"), IO: goldenIO(), Handler: "engine.entry.parse",
			Retry: &RetryPolicy{MaxAttempts: 0, Backoff: -time.Second}}},
			"retry maxAttempts must be >= 1"},

		{"host without boundary", []Step{HostActionStep{
			Header: rawHeader("entry.s"), IO: goldenIO(), Handler: "engine.fan.transport",
			Operation: "op.fan.transport", Timeout: time.Second}},
			"hostBoundaryReason required"},
		{"host without operation", []Step{HostActionStep{
			Header: rawHeader("entry.s"), IO: goldenIO(), Handler: "engine.fan.transport",
			Boundary: BoundaryExternalCapability, Timeout: time.Second}},
			"registered operation id required"},
		{"agent without reason", []Step{AgentStep{
			Header: rawHeader("entry.s"), IO: goldenIO(), Handler: "engine.review.worker.v2",
			Timeout: time.Second}},
			"nonProgrammableReason required"},
		{"agent negative timeout", []Step{AgentStep{
			Header: rawHeader("entry.s"), IO: goldenIO(), Handler: "engine.review.worker.v2",
			Reason: ReasonSemanticJudgment, Timeout: -time.Second}},
			"timeout must be >= 0"},
		// worker result 合同的二次防线：绕过 constructor 的原始结构体缺
		// postconditions 必须拒绝。
		{"agent without postconditions", []Step{AgentStep{
			Header: rawHeader("entry.s"), IO: goldenIO(), Handler: "engine.review.worker.v2",
			Reason: ReasonSemanticJudgment, Timeout: time.Second}},
			"postcondition predicate reference required (worker result contract)"},
		// 审查系列归属的二次防线：独立审查步必须显式声明系列归属，且系
		// 列标记只随独立审查理由携带（constructor 主拦项复核；IO 携
		// postcondition 使拒绝落在系列归属规则上）。
		{"agent independent review without series mark", []Step{AgentStep{
			Header: rawHeader("entry.s"),
			IO: IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
				Postconditions: []PredicateRef{{ID: "pred.review.post"}}},
			Handler: "engine.review.worker.v2",
			Reason:  ReasonIndependentReview, Timeout: time.Second}},
			"must declare its review series"},
		{"agent series mark on a non-review reason", []Step{AgentStep{
			Header: rawHeader("entry.s"),
			IO: IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
				Postconditions: []PredicateRef{{ID: "pred.review.post"}}},
			Handler: "engine.review.worker.v2",
			Reason:  ReasonCreativeImplementation, ReviewSeries: ReviewSeriesProductReview, Timeout: time.Second}},
			"requires the INDEPENDENT_REVIEW reason"},
		{"agent series mark outside the closed set", []Step{AgentStep{
			Header: rawHeader("entry.s"),
			IO: IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
				Postconditions: []PredicateRef{{ID: "pred.review.post"}}},
			Handler: "engine.review.worker.v2",
			Reason:  ReasonIndependentReview, ReviewSeries: "qa-review", Timeout: time.Second}},
			`review series "qa-review" invalid (closed set: product-review, start-readiness, unaffiliated)`},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			_, err := Compile(defWith(row.steps...), goldenRegistry(t))
			wantErr(t, err, row.want)
			var ce *Error
			if !errors.As(err, &ce) || ce.Class != FailureInvariantViolation {
				t.Fatalf("second-line reject must classify INVARIANT_VIOLATION: %v", err)
			}
		})
	}
}

// TestMissingEngineAdapterRouting：同一未完整实现的定义（operation 未注册）
// 在两种模式下的路由——正常 compile 以 BLOCKED_BUG 拒绝签发；diagnostic-only
// 可加载并输出诊断，产物带 marker（不得进入 executable plan）。
func TestMissingEngineAdapterRouting(t *testing.T) {
	reg := goldenRegistry(t, "op.fan.transport") // 故意不注册该 operation

	cd, err := Compile(goldenDefinition(), reg)
	if cd != nil {
		t.Fatal("normal compile must not issue an artifact for incomplete definitions")
	}
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("compile error is not *definition.Error: %T", err)
	}
	if ce.Class != FailureBlockedBug {
		t.Fatalf("class = %s, want BLOCKED_BUG", ce.Class)
	}
	if !strings.Contains(err.Error(), "MISSING_ENGINE_ADAPTER") {
		t.Fatalf("error must name the MISSING_ENGINE_ADAPTER marker: %q", err.Error())
	}
	// 正常模式的拒绝消息必须携带 diagnostic compile 提示。
	if !strings.Contains(err.Error(), "use diagnostic compile") {
		t.Fatalf("normal-mode BLOCKED_BUG error must carry the diagnostic-compile hint: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "not registered (closed world)") {
		t.Fatalf("normal-mode BLOCKED_BUG error must keep the closed-world wording: %q", err.Error())
	}

	dr, err := CompileDiagnostic(goldenDefinition(), reg)
	if err != nil {
		t.Fatalf("diagnostic compile must load incomplete definitions: %v", err)
	}
	if !dr.Definition.MissingEngineAdapter {
		t.Fatal("diagnostic artifact must carry the MISSING_ENGINE_ADAPTER marker")
	}
	want := Diagnostic{Step: "fan.transport", Ref: "op.fan.transport", Want: KindOperation}
	if len(dr.Diagnostics) != 1 || dr.Diagnostics[0] != want {
		t.Fatalf("diagnostics = %+v, want [%+v]", dr.Diagnostics, want)
	}

	// 多处未注册：每条引用逐一记为诊断（缺失 handler + operation）。
	reg2 := goldenRegistry(t, "op.fan.transport", "engine.fan.transport")
	dr2, err := CompileDiagnostic(goldenDefinition(), reg2)
	if err != nil {
		t.Fatalf("diagnostic compile: %v", err)
	}
	if len(dr2.Diagnostics) != 2 {
		t.Fatalf("diagnostics = %+v, want 2 entries", dr2.Diagnostics)
	}

	// 完整 registry：正常与 diagnostic 产物一致且无 marker。
	full := goldenRegistry(t)
	cdFull, err := Compile(goldenDefinition(), full)
	if err != nil {
		t.Fatalf("full compile: %v", err)
	}
	drFull, err := CompileDiagnostic(goldenDefinition(), full)
	if err != nil {
		t.Fatalf("full diagnostic compile: %v", err)
	}
	if cdFull.MissingEngineAdapter || drFull.Definition.MissingEngineAdapter || len(drFull.Diagnostics) != 0 {
		t.Fatalf("fully registered definitions must not carry markers: %+v", drFull)
	}
	if !reflect.DeepEqual(cdFull, drFull.Definition) {
		t.Fatal("diagnostic compile of a complete definition must equal normal compile")
	}
}

// TestKindAndRunnerMismatchBothModes：ID 存在但槽位错用（kind 不匹配）或
// handler 错绑执行边界（runner 不匹配）是定义错误而非"未实现"，两种模式下
// 都硬拒绝，不得降级为 MISSING_ENGINE_ADAPTER 诊断。
func TestKindAndRunnerMismatchBothModes(t *testing.T) {
	for _, row := range []struct {
		name string
		def  func() *Definition
		reg  func(t *testing.T) *Registry
		want string
	}{
		{"kind mismatch", goldenDefinition, func(t *testing.T) *Registry {
			reg := goldenRegistry(t, "op.fan.transport")
			if err := reg.RegisterSchema("op.fan.transport"); err != nil {
				t.Fatalf("register schema: %v", err)
			}
			return reg
		}, `id "op.fan.transport" registered as schema, want operation`},
		{"runner mismatch", goldenDefinition, func(t *testing.T) *Registry {
			reg := goldenRegistry(t, "engine.review.worker.v2")
			if err := reg.RegisterHandler("engine.review.worker.v2", RunnerEngineLocal); err != nil {
				t.Fatalf("register handler: %v", err)
			}
			return reg
		}, `handler "engine.review.worker.v2" runner ENGINE_LOCAL != variant runner AGENT_WORKER`},

		{"predicate kind mismatch", func() *Definition {
			def := goldenDefinition()
			for i, step := range def.Steps {
				if agent, ok := step.(AgentStep); ok {
					agent.IO.Postconditions = []PredicateRef{{ID: "engine.fan.slice"}}
					def.Steps[i] = agent
				}
			}
			return def
		}, func(t *testing.T) *Registry { return goldenRegistry(t) }, "registered as handler, want predicate"},
		{"host runner mismatch", func() *Definition {
			def := goldenDefinition()
			for i, step := range def.Steps {
				if host, ok := step.(HostActionStep); ok {
					host.Handler = "h.wrong.runner"
					def.Steps[i] = host
				}
			}
			return def
		}, func(t *testing.T) *Registry {
			reg := goldenRegistry(t)
			if err := reg.RegisterHandler("h.wrong.runner", RunnerEngineLocal); err != nil {
				t.Fatal(err)
			}
			return reg
		}, "runner ENGINE_LOCAL != variant runner HOST_ADAPTER"},
	} {
		t.Run(row.name, func(t *testing.T) {
			def := row.def()
			_, err := Compile(def, row.reg(t))
			wantErr(t, err, row.want)
			var ce *Error
			if !errors.As(err, &ce) || ce.Class != FailureInvariantViolation {
				t.Fatalf("normal compile mismatch must classify INVARIANT_VIOLATION: %v", err)
			}
			_, err = CompileDiagnostic(def, row.reg(t))
			wantErr(t, err, row.want)
			if !errors.As(err, &ce) || ce.Class != FailureInvariantViolation {
				t.Fatalf("diagnostic compile mismatch must classify INVARIANT_VIOLATION: %v", err)
			}
		})
	}
}
