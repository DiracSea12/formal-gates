// digest_acceptance_test.go 对 testkit/workflow 的十步骤、六变体协议图
// 覆盖两条 digest 判据：
//
//  1. 分离：仅"实现侧"（registry 实例/槽位描述）变化，DefinitionDigest 不变；
//  2. 敏感性：定义语义逐项变异（依赖/policy/reason/schema/handler/join 语义），
//     每类变异 DefinitionDigest 必变。
//
// DefinitionDigest 的唯一输入是 canonical 制品字节，而制品字节是
// 定义 IR 的纯函数；registry 只是激活门控，不进入字节。
package acceptance_test

import (
	"bytes"
	"testing"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

// TestAcceptanceDefinitionDigestSeparatedFromImplementationSide：handler ID
// 与定义语义完全相同、仅实现侧不同的 registry 变体，编译产物的制品字节与
// DefinitionDigest 逐字节不变。
func TestAcceptanceDefinitionDigestSeparatedFromImplementationSide(t *testing.T) {
	t.Parallel()
	_, canonicalBytes, canonicalDigest := compileWorkflow(t, testWorkflow.Workflow(), workflowRegistry(t))
	if canonicalDigest != testWorkflow.WorkflowDefinitionDigest {
		t.Fatalf("canonical digest = %s, want fixture identity %s", canonicalDigest, testWorkflow.WorkflowDefinitionDigest)
	}

	// 变体一：同一批 HandlerID/封闭 ID 在另一个独立 registry 实例中再注册一次
	// （实例相互独立，"同 ID 二次注册"只发生在跨实例维度——实现绑定侧换了个
	// 实例，定义语义未动）。
	_, instanceBytes, instanceDigest := compileWorkflow(t, testWorkflow.Workflow(), workflowRegistry(t))

	// 变体二：registry 槽位描述差异——追加五类"已注册但定义未引用"的条目
	// （含一个定义未引用的 handler），
	// 模拟实现集扩充/codec 侧内容差异：这些实现侧描述不进定义。
	aug := workflowRegistry(t)
	for _, reg := range []struct {
		name string
		fn   func() error
	}{
		{"handler", func() error { return aug.RegisterHandler("engine.impl.extra", definition.RunnerEngineLocal) }},
		{"codec", func() error { return aug.RegisterCodec("codec.impl.extra") }},
		{"predicate", func() error { return aug.RegisterPredicate("pred.impl.extra") }},
		{"schema", func() error { return aug.RegisterSchema("schema.impl.extra") }},
		{"operation", func() error { return aug.RegisterOperation("op.impl.extra") }},
	} {
		if err := reg.fn(); err != nil {
			t.Fatalf("register extra %s: %v", reg.name, err)
		}
	}
	_, augBytes, augDigest := compileWorkflow(t, testWorkflow.Workflow(), aug)

	for _, row := range []struct {
		name   string
		data   []byte
		digest string
	}{
		{"independent registry instance", instanceBytes, instanceDigest},
		{"registry slot description differences", augBytes, augDigest},
	} {
		if !bytes.Equal(row.data, canonicalBytes) {
			t.Errorf("%s: artifact bytes differ from canonical", row.name)
		}
		if row.digest != canonicalDigest {
			t.Errorf("%s: DefinitionDigest = %s, want unchanged %s", row.name, row.digest, canonicalDigest)
		}
	}
}

// TestAcceptanceDefinitionDigestSensitiveToDefinitionMutations：对
// testWorkflow.Workflow() 逐类施加"仍合法"的语义变异（变异后必须编译成功，
// 否则用例夹具自身有缺陷），每类变异后 DefinitionDigest 必变，且各类变异
// 之间互不碰撞（不同语义维度进入不同制品字段）。
func TestAcceptanceDefinitionDigestSensitiveToDefinitionMutations(t *testing.T) {
	t.Parallel()
	reg := augmentedRegistry(t)
	_, canonicalBytes, canonicalDigest := compileWorkflow(t, testWorkflow.Workflow(), reg)
	if canonicalDigest != testWorkflow.WorkflowDefinitionDigest {
		t.Fatalf("canonical digest = %s, want fixture identity %s (extra unused registrations must not shift bytes)", canonicalDigest, testWorkflow.WorkflowDefinitionDigest)
	}

	// renameStep 改变步骤身份并同步下游依赖，图仍合法。
	renameStep := func(d *definition.Definition) {
		ji := stepIndex(t, d, "fan.join")
		editStepHeader(d, ji, func(h *definition.Header) { h.ID = "fan.join.alt" })
		ci := stepIndex(t, d, "report.cost")
		cost := d.Steps[ci].(definition.LocalStep)
		for i := range cost.Header.Dependencies {
			if string(cost.Header.Dependencies[i]) == "fan.join" {
				cost.Header.Dependencies[i] = "fan.join.alt"
			}
		}
		d.Steps[ci] = cost
	}

	rows := []struct {
		name   string
		mutate func(d *definition.Definition)
	}{
		{"dependency", func(d *definition.Definition) {
			// report.cost 增加对 review.worker 的依赖，图仍可达且无环。
			i := stepIndex(t, d, "report.cost")
			s := d.Steps[i].(definition.LocalStep)
			s.Header.Dependencies = append(s.Header.Dependencies, "review.worker")
			d.Steps[i] = s
		}},
		{"remove reachable dependency", func(d *definition.Definition) {
			// fan.join 仍依赖 fan.slice，删除另一条依赖不破坏可达性。
			i := stepIndex(t, d, "fan.join")
			if !dropDep(d, i, "fan.transport") {
				t.Fatal("dependency not found")
			}
		}},
		{"retry policy", func(d *definition.Definition) {
			i := stepIndex(t, d, "report.cost")
			s := d.Steps[i].(definition.LocalStep)
			s.Retry = &definition.RetryPolicy{MaxAttempts: 3}
			d.Steps[i] = s
		}},
		{"agent reason", func(d *definition.Definition) {
			i := stepIndex(t, d, "review.worker")
			s := d.Steps[i].(definition.AgentStep)
			s.Reason = definition.ReasonSemanticJudgment
			s.ReviewSeries = ""
			d.Steps[i] = s
		}},
		{"agent review series", func(d *definition.Definition) {
			i := stepIndex(t, d, "review.worker")
			s := d.Steps[i].(definition.AgentStep)
			s.ReviewSeries = definition.ReviewSeriesUnaffiliated
			d.Steps[i] = s
		}},
		{"schema id", func(d *definition.Definition) {
			i := stepIndex(t, d, "fan.transport")
			s := d.Steps[i].(definition.HostActionStep)
			s.Schema = "schema.candidate.review-range.alt"
			d.Steps[i] = s
		}},
		{"handler id", func(d *definition.Definition) {
			i := stepIndex(t, d, "entry.parse")
			s := d.Steps[i].(definition.LocalStep)
			s.Handler = "engine.entry.parse.alt"
			d.Steps[i] = s
		}},
		{"step identity", renameStep},
	}

	seen := map[string]string{canonicalDigest: "canonical"}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			def := testWorkflow.Workflow()
			row.mutate(def)
			_, data, digest := compileWorkflow(t, def, reg)
			if bytes.Equal(data, canonicalBytes) {
				t.Fatalf("mutation %q left artifact bytes unchanged", row.name)
			}
			if digest == canonicalDigest {
				t.Fatalf("mutation %q left DefinitionDigest unchanged (%s)", row.name, digest)
			}
			if prev, dup := seen[digest]; dup {
				t.Fatalf("mutations %q and %q collide on digest %s", prev, row.name, digest)
			}
			seen[digest] = row.name
		})
	}
}
