package contracttests

import (
	"bytes"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

// canonical encoder 拒绝 diagnostic-only marker 定义，并接受
// 完整注册的契约夹具与三种步骤类型的协议测试图。
func TestEncodeAcceptsRegisteredGraphsAndRejectsDiagnosticDefinitions(t *testing.T) {
	res, err := definition.CompileDiagnostic(fxDefinition(t), fxRegistryWithout(t, "h.s.review"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Definition.MissingEngineAdapter {
		t.Fatal("fixture must carry the marker for this case")
	}
	_, err = definition.Encode(res.Definition)
	wantErrContaining(t, err, "MISSING_ENGINE_ADAPTER")

	if _, err := definition.Encode(fxCompile(t, fxDefinition(t), fxRegistry(t))); err != nil {
		t.Fatalf("fully registered contract fixture must encode: %v", err)
	}
	cd, err := definition.Compile(testWorkflow.Workflow(), testWorkflow.Registry())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := definition.Encode(cd); err != nil {
		t.Fatalf("fully registered protocol test graph must encode: %v", err)
	}
}

// 用例：DefinitionDigest 只绑定定义语义——registry 是解析环境而非制品内容：
// 同一定义在含额外未引用注册的 registry 下编译，制品字节与 digest 完全不变
// （definition/package digest 分离的制品级基础：包内容变化不进入定义身份）。
func TestDefinitionDigestIgnoresRegistryContents(t *testing.T) {
	def := fxDefinition(t)
	lean := fxCompile(t, def, fxRegistry(t))
	rich := fxCompile(t, def, fxRegistryExtra(t))
	leanBytes, err := definition.Encode(lean)
	if err != nil {
		t.Fatal(err)
	}
	richBytes, err := definition.Encode(rich)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(leanBytes, richBytes) {
		t.Fatal("artifact bytes must not depend on registry contents beyond resolution")
	}
	if definition.Digest(leanBytes) != definition.Digest(richBytes) {
		t.Fatal("definition digest must not depend on registry contents")
	}
}

// 用例：digest 语义敏感性——改变依赖边、timeout、retry、
// handler/codec/predicate/schema/operation ID、reason 任一项，
// definition digest 必变（ADR-001 验收 6）。
func TestDefinitionDigestSensitiveToSemanticMutations(t *testing.T) {
	reg := fxRegistryExtra(t)
	base := fxCompile(t, fxDefinition(t), reg)
	baseBytes, err := definition.Encode(base)
	if err != nil {
		t.Fatal(err)
	}
	baseDigest := definition.Digest(baseBytes)

	rows := []struct {
		name string
		step func(t *testing.T) definition.Step
	}{
		{"dependency edge", func(t *testing.T) definition.Step {
			cost := fxCost(t)
			cost.Header.Dependencies = []definition.StepID{"s.dispatch"}
			return cost
		}},
		{"timeout", func(t *testing.T) definition.Step {
			io := fxIO()
			io.Postconditions = []definition.PredicateRef{{ID: "pred.done"}}
			return mkAgentStep(t, fxHeader("s.review", "n1", "s.parse"), io,
				definition.AgentSpec{Handler: "h.s.review", Reason: definition.ReasonSemanticJudgment, Timeout: 90 * time.Second})
		}},
		{"retry policy", func(t *testing.T) definition.Step {
			cost := fxCost(t)
			cost.Retry = &definition.RetryPolicy{MaxAttempts: 4, Backoff: time.Second}
			return cost
		}},
		{"handler id", func(t *testing.T) definition.Step {
			return mkLocalStep(t, fxHeader("s.parse", "n0"), fxIO(),
				definition.LocalSpec{Handler: "h.alt"})
		}},
		{"codec id", func(t *testing.T) definition.Step {
			return mkLocalStep(t, fxHeader("s.parse", "n0"),
				definition.IO{InputCodec: "c.in", OutputCodec: "c.alt"},
				definition.LocalSpec{Handler: "h.s.parse"})
		}},
		{"predicate id", func(t *testing.T) definition.Step {
			io := fxIO()
			io.Postconditions = []definition.PredicateRef{{ID: "pred.alt"}}
			return mkAgentStep(t, fxHeader("s.review", "n1", "s.parse"), io,
				definition.AgentSpec{Handler: "h.s.review", Reason: definition.ReasonSemanticJudgment, Timeout: time.Minute})
		}},
		{"schema id", func(t *testing.T) definition.Step {
			dispatch := fxDispatch(t)
			dispatch.Schema = "schema.alt"
			return dispatch
		}},
		{"non-programmable reason", func(t *testing.T) definition.Step {
			io := fxIO()
			io.Postconditions = []definition.PredicateRef{{ID: "pred.done"}}
			return mkAgentStep(t, fxHeader("s.review", "n1", "s.parse"), io,
				definition.AgentSpec{Handler: "h.s.review", Reason: definition.ReasonCreativeImplementation, Timeout: time.Minute})
		}},
		{"operation id", func(t *testing.T) definition.Step {
			dispatch := fxDispatch(t)
			dispatch.Operation = "op.alt"
			return dispatch
		}},
	}
	for _, row := range rows {
		steps := withStep(fxAllSteps(t), stepID(row.step(t)), row.step(t))
		cd := fxCompile(t, fxDefinition(t, steps...), reg)
		data, err := definition.Encode(cd)
		if err != nil {
			t.Fatalf("%s: encode: %v", row.name, err)
		}
		if bytes.Equal(data, baseBytes) {
			t.Errorf("%s: mutation left artifact bytes unchanged", row.name)
		}
		if definition.Digest(data) == baseDigest {
			t.Errorf("%s: definition digest must change", row.name)
		}
	}
}

// 用例：复杂度止损——新增一个普通业务节点（新 handler/codec，仅注册表追加）
// 走完 compile → encode → decode 全链路，不触碰 compiler core；ordinal 按
// 拓扑性质自动落位。
func TestCompilerAcceptsNewBusinessNodeWithoutCoreChange(t *testing.T) {
	extra := mkLocalStep(t, fxHeader("s.extra", "n3", "s.cost"), fxIO(),
		definition.LocalSpec{Handler: "h.newbiz"})
	steps := append(fxAllSteps(t), extra)

	cd := fxCompile(t, fxDefinition(t, steps...), fxRegistryExtra(t))
	cs := findStep(t, cd, "s.extra")
	if cs.Header.Kind != definition.KindLocal || cs.Header.Ordinal != 4 {
		t.Fatalf("new node = {kind %s ordinal %d}, want {LOCAL 4 (topology-derived)}", cs.Header.Kind, cs.Header.Ordinal)
	}
	if cs.Header.Authority != definition.AuthorityEngine || cs.Header.Runner != definition.RunnerEngineLocal {
		t.Fatalf("new node derived dims = %s/%s", cs.Header.Authority, cs.Header.Runner)
	}
	data, err := definition.Encode(cd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := definition.Decode(data); err != nil {
		t.Fatalf("extended definition must round-trip: %v", err)
	}
}

// 用例：删除被依赖的步骤或版本绑定时，compiler 必须拒绝（ADR-001 验收 9）。
func TestCompilerRejectsStructuralMutationDeletions(t *testing.T) {
	reg := fxRegistry(t)
	rows := []struct {
		name   string
		steps  func(t *testing.T) []definition.Step
		substr string
	}{
		{"step table drops dependency", func(t *testing.T) []definition.Step {
			return withoutStep(fxAllSteps(t), "s.dispatch")
		}, "not found"},
		{"step loses version binding", func(t *testing.T) []definition.Step {
			h := fxHeader("s.parse", "n0")
			h.DefinitionVersion = "9"
			parse := mkLocalStep(t, h, fxIO(), definition.LocalSpec{Handler: "h.s.parse"})
			return withStep(fxAllSteps(t), "s.parse", parse)
		}, "unbound definition version"},
	}
	for _, row := range rows {
		_, err := definition.Compile(fxDefinition(t, row.steps(t)...), reg)
		if err == nil {
			t.Errorf("%s: compiler must reject this mutation, got nil", row.name)
			continue
		}
		wantCompileErr(t, err, definition.FailureInvariantViolation, row.substr)
	}
}
