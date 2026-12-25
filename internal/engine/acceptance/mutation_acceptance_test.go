// mutation_acceptance_test.go 对 testkit/workflow 的七步骤、三变体协议图
// 覆盖两类拒绝性判据：
//
//  1. registry 完备性：缺失 ID、重复 ID、kind 不匹配三类全拒；只有完整解析
//     才产出 CompiledDefinition；
//  2. mutation tests：删除唯一依赖或解绑 definition version，compiler 必拒；
//     覆盖表驱动枚举与随机组合。
package acceptance_test

import (
	"errors"
	"math/rand"
	"testing"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

// TestAcceptanceRegistryCompleteness：registry 三类失败全拒；完整解析才产出
// CompiledDefinition。无 skip 的复刻注册表编译产物必须等于协议图的完整
// registry 编译身份，校验复刻与夹具注册表一致。
func TestAcceptanceRegistryCompleteness(t *testing.T) {
	t.Parallel()
	t.Run("complete resolution produces CompiledDefinition", func(t *testing.T) {
		cd, _, digest := compileWorkflow(t, testWorkflow.Workflow(), workflowRegistry(t))
		if cd.MissingEngineAdapter {
			t.Fatal("fully registered definition must not carry MISSING_ENGINE_ADAPTER")
		}
		if len(cd.Steps) != 7 {
			t.Fatalf("step count = %d, want 7", len(cd.Steps))
		}
		if digest != testWorkflow.WorkflowDefinitionDigest {
			t.Fatalf("fixture registry digest = %s, want fixture identity %s (fixture drifted from definition.Registry)", digest, testWorkflow.WorkflowDefinitionDigest)
		}
	})

	// 缺失 ID：从完整注册表移除一个注册（每类槽位各一行），正常 compile 必须
	// 以 BLOCKED_BUG 拒绝并点名 MISSING_ENGINE_ADAPTER（closed world）。
	t.Run("missing id rejected per kind", func(t *testing.T) {
		for _, row := range []struct {
			kind string
			skip string
		}{
			{"handler", "engine.fan.slice"},
			{"codec", "codec.any.in"},
			{"predicate", "pred.review.post"},
			{"schema", "schema.candidate.review-range"},
			{"operation", "op.fan.transport"},
		} {
			t.Run(row.kind, func(t *testing.T) {
				_, err := definition.Compile(testWorkflow.Workflow(), workflowRegistry(t, row.skip))
				wantErr(t, err, "MISSING_ENGINE_ADAPTER")
				wantErr(t, err, "not registered")
				var ce *definition.Error
				if !errors.As(err, &ce) || ce.Class != definition.FailureBlockedBug {
					t.Fatalf("missing registration must classify BLOCKED_BUG: %v", err)
				}
			})
		}
	})

	// 重复 ID：同 ID 二次注册（同 kind 与跨 kind）一律注册期拒绝。
	t.Run("duplicate id rejected at registration", func(t *testing.T) {
		reg := workflowRegistry(t)
		wantErr(t, reg.RegisterCodec("codec.any.in"), `duplicate id "codec.any.in"`)
		wantErr(t, reg.RegisterHandler("engine.entry.parse", definition.RunnerEngineLocal), `duplicate id "engine.entry.parse"`)
		wantErr(t, reg.RegisterPredicate("codec.any.in"), `duplicate id "codec.any.in"`)
	})

	// kind 不匹配：handler ID 放进 codec 槽（解析期报 kind 错用而非含糊的
	// not found）；对称地，codec ID 放进 predicate 槽同拒。
	t.Run("kind mismatch rejected (handler id in codec slot)", func(t *testing.T) {
		reg := workflowRegistry(t, "engine.entry.parse")
		if err := reg.RegisterCodec("engine.entry.parse"); err != nil {
			t.Fatalf("register codec: %v", err)
		}
		_, err := definition.Compile(testWorkflow.Workflow(), reg)
		wantErr(t, err, `id "engine.entry.parse" registered as codec, want handler`)
		var ce *definition.Error
		if !errors.As(err, &ce) || ce.Class != definition.FailureInvariantViolation {
			t.Fatalf("kind mismatch must classify INVARIANT_VIOLATION: %v", err)
		}

		reg2 := workflowRegistry(t, "codec.any.in")
		if err := reg2.RegisterPredicate("codec.any.in"); err != nil {
			t.Fatalf("register predicate: %v", err)
		}
		_, err = definition.Compile(testWorkflow.Workflow(), reg2)
		wantErr(t, err, `id "codec.any.in" registered as predicate, want codec`)
	})
}

// TestAcceptanceMutationEnumerationRejected：对步骤表的每类系统性破坏，compiler
// 必须拒绝（INVARIANT_VIOLATION），并命中对应的 distinguishing 分支文案。
func TestAcceptanceMutationEnumerationRejected(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name   string
		mutate func(d *definition.Definition)
		want   string
	}{
		{"delete all nonentry dependencies", func(d *definition.Definition) {
			// report.cost 删掉全部依赖：自身失去可满足的依赖路径，
			// 又不在入口节点，成为不可达步骤。
			i := stepIndex(t, d, "report.cost")
			if !dropDep(d, i, "fan.join") {
				t.Fatal("dependency not found")
			}
		}, "unreachable steps [report.cost]"},
		{"delete fan child dependency", func(d *definition.Definition) {
			// fan.slice 删对入口步骤的依赖：不在入口节点，成为不可达步骤。
			i := stepIndex(t, d, "fan.slice")
			if !dropDep(d, i, "entry.parse") {
				t.Fatal("dependency not found")
			}
		}, "unreachable steps [fan.slice]"},
		{"unbind definition version", func(d *definition.Definition) {
			i := stepIndex(t, d, "entry.parse")
			if !editStepHeader(d, i, func(h *definition.Header) { h.DefinitionVersion = "1" }) {
				t.Fatal("step not editable")
			}
		}, `(unbound definition version)`},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			def := testWorkflow.Workflow()
			row.mutate(def)
			_, err := definition.Compile(def, workflowRegistry(t))
			wantErr(t, err, row.want)
			var ce *definition.Error
			if !errors.As(err, &ce) || ce.Class != definition.FailureInvariantViolation {
				t.Fatalf("mutation must classify INVARIANT_VIOLATION: %v", err)
			}
		})
	}
}

// TestAcceptanceMutationFuzzRejected：对步骤表施加随机组合的破坏性变异，
// 每轮 compiler 必拒（INVARIANT_VIOLATION）。
//
// 菜单仅修改版本绑定或删除唯一依赖；任一操作都违反保留的图不变量，
// 其他菜单操作无法修复，因此任意非空组合必拒。种子固定，失败可复现。
func TestAcceptanceMutationFuzzRejected(t *testing.T) {
	t.Parallel()
	menu := []struct {
		name  string
		apply func(d *definition.Definition, rng *rand.Rand)
	}{
		{"unbind version", func(d *definition.Definition, rng *rand.Rand) {
			// 随机步骤的版本信封解绑（改写为任意其他值）。
			i := rng.Intn(len(d.Steps))
			if !editStepHeader(d, i, func(h *definition.Header) { h.DefinitionVersion = "fuzz-unbound" }) {
				t.Fatalf("step %d not editable", i)
			}
		}},
		{"drop sole nonentry dependency", func(d *definition.Definition, rng *rand.Rand) {
			// 未变异图中非入口步骤的唯一依赖，删除即破坏可达性。
			// 多依赖步骤不进入本菜单。
			type edge struct {
				step int
				dep  string
			}
			var edges []edge
			for i, s := range testWorkflow.Workflow().Steps {
				h, ok := stepHeader(s)
				if !ok {
					t.Fatalf("step %d has no header", i)
				}
				if h.NodeID != d.EntryNode && len(h.Dependencies) == 1 {
					edges = append(edges, edge{i, string(h.Dependencies[0])})
				}
			}
			if len(edges) == 0 {
				t.Fatal("no sole nonentry dependency to drop")
			}
			e := edges[rng.Intn(len(edges))]
			if !dropDep(d, e.step, e.dep) {
				t.Fatalf("drop dependency %q failed", e.dep)
			}
		}},
	}

	const rounds = 200
	rng := rand.New(rand.NewSource(20260822)) // 固定种子：轮次可复现
	for r := 0; r < rounds; r++ {
		def := testWorkflow.Workflow()
		n := 1 + rng.Intn(len(menu))
		pick := rng.Perm(len(menu))[:n]
		var applied []string
		for _, i := range pick {
			menu[i].apply(def, rng)
			applied = append(applied, menu[i].name)
		}
		_, err := definition.Compile(def, workflowRegistry(t))
		if err == nil {
			t.Fatalf("round %d: mutations %v were accepted by compiler", r, applied)
		}
		var ce *definition.Error
		if !errors.As(err, &ce) || ce.Class != definition.FailureInvariantViolation {
			t.Fatalf("round %d (%v): must classify INVARIANT_VIOLATION, got %v", r, applied, err)
		}
	}
}
