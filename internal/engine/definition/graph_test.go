package definition

import (
	"errors"
	"slices"
	"testing"
)

// 本文件覆盖图不变量全分支（compiler 主责的四类拒绝中的图部分：循环/不可达/
// 缺依赖）+ 归一化。
// compiler 主责的版本绑定与 registry 完备性分支分别在下面的版本行与
// matrix_test.go 的路由测试中覆盖。

func mustLocal(h Header, io IO, handler HandlerID) Step {
	s, err := NewLocalStep(h, io, LocalSpec{Handler: handler})
	if err != nil {
		panic(err)
	}
	return s
}

func defWith(steps ...Step) *Definition {
	return &Definition{Version: goldenVersion, EntryNode: goldenEntry, Steps: steps}
}

// TestGraphRejects 逐分支验证图不变量拒绝，错误信息含具体位置（步骤 ID）。
func TestGraphRejects(t *testing.T) {
	orphan := mustLocal(goldenHeader("island.solo", "island"), goldenIO(), "engine.entry.parse")
	ghostDep, err := NewLocalStep(goldenHeader("entry.ghost", "entry", "ghost"),
		goldenIO(), LocalSpec{Handler: "engine.entry.parse"})
	if err != nil {
		t.Fatalf("ghost dep step: %v", err)
	}
	dupParse := mustLocal(goldenHeader("entry.parse", "entry"), goldenIO(), "engine.entry.parse")
	rootA := mustLocal(goldenHeader("fan.a", "fan"), goldenIO(), "engine.entry.parse")
	depB := mustLocal(goldenHeader("entry.b", "entry", "fan.a"), goldenIO(), "engine.entry.parse")
	// 绕过 constructor 的原始结构体：版本不绑定、自引用、零值三行
	//（constructor 已拦同类问题，这里验证 compiler 二次防线同样拒绝）。
	unbound := LocalStep{
		Header:  Header{ID: "entry.u", NodeID: "entry", DefinitionVersion: "wf-v2"},
		IO:      goldenIO(),
		Handler: "engine.entry.parse",
	}
	selfDep := LocalStep{
		Header:  Header{ID: "entry.self", NodeID: "entry", Dependencies: []StepID{"entry.self"}, DefinitionVersion: goldenVersion},
		IO:      goldenIO(),
		Handler: "engine.entry.parse",
	}
	cycA := mustLocal(goldenHeader("cyc.a", "entry", "cyc.b"), goldenIO(), "engine.entry.parse")
	cycB := mustLocal(goldenHeader("cyc.b", "entry", "cyc.a"), goldenIO(), "engine.entry.parse")
	rows := []struct {
		name  string
		steps []Step
		entry string
		want  string
	}{
		{"cycle", []Step{cycA, cycB}, goldenEntry, "dependency cycle among steps [cyc.a cyc.b]"},
		{"unreachable orphan", append(goldenSteps(), orphan), goldenEntry, "unreachable steps [island.solo]"},
		{"missing dependency", append(goldenSteps(), ghostDep), goldenEntry, `dependency "ghost" not found`},

		{"duplicate step id", append(goldenSteps(), dupParse), goldenEntry, `duplicate step id "entry.parse"`},
		{"entry node without steps", goldenSteps(), "nowhere", `entry node "nowhere" has no steps`},
		{"entry node without roots", []Step{rootA, depB}, goldenEntry, "no dependency-free step"},
		{"unbound definition version", []Step{unbound}, goldenEntry, `definitionVersion "wf-v2" != definition "wf-v1" (unbound definition version)`},
		{"self dependency", []Step{selfDep}, goldenEntry, "references the step itself"},
		{"zero-value step", []Step{LocalStep{}}, goldenEntry, "step: id required"},
		{"nil step", []Step{nil}, goldenEntry, "nil step"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			def := &Definition{Version: goldenVersion, EntryNode: NodeID(row.entry), Steps: row.steps}
			_, err := Compile(def, goldenRegistry(t))
			wantErr(t, err, row.want)
			// 结构性拒绝一律分类为 INVARIANT_VIOLATION。
			var ce *Error
			if !errors.As(err, &ce) {
				t.Fatalf("compile error is not *definition.Error: %T", err)
			}
			if ce.Class != FailureInvariantViolation {
				t.Fatalf("class = %s, want INVARIANT_VIOLATION", ce.Class)
			}
		})
	}

	t.Run("nil definition and registry", func(t *testing.T) {
		if _, err := Compile(nil, goldenRegistry(t)); err == nil {
			t.Fatal("nil definition accepted")
		}
		if _, err := Compile(goldenDefinition(), nil); err == nil {
			t.Fatal("nil registry accepted")
		}
		if _, err := Compile(&Definition{Version: goldenVersion, EntryNode: goldenEntry}, goldenRegistry(t)); err == nil {
			t.Fatal("empty steps accepted")
		}
	})
}

// TestCompileNormalization：依赖去重排序、predicate 排序、
// 空集合归一化为 nil——即使输入是绕过 constructor 的原始结构体。
func TestCompileNormalization(t *testing.T) {
	root := mustLocal(goldenHeader("entry.root", "entry"), goldenIO(), "engine.entry.parse")
	a := mustLocal(goldenHeader("entry.a", "entry", "entry.root"), goldenIO(), "engine.entry.parse")
	z := mustLocal(goldenHeader("entry.z", "entry", "entry.root"), goldenIO(), "engine.entry.parse")
	merge := LocalStep{
		Header: Header{
			ID: "entry.merge", NodeID: "entry", DefinitionVersion: goldenVersion,
			Dependencies: []StepID{"entry.z", "entry.a", "entry.z"}, // 乱序 + 重复
		},
		IO: IO{
			InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
			Postconditions: []PredicateRef{ // 乱序 + 同 ID 否定在前
				{ID: "pred.b"}, {ID: "pred.a", Negated: true}, {ID: "pred.a"},
			},
		},
		Handler: "engine.entry.parse",
	}
	reg := goldenRegistry(t)
	for _, p := range []PredicateID{"pred.a", "pred.b"} {
		if err := reg.RegisterPredicate(p); err != nil {
			t.Fatalf("register predicate %q: %v", p, err)
		}
	}
	cd, err := Compile(defWith(root, a, z, merge), reg)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	byID := map[StepID]CompiledStep{}
	for _, cs := range cd.Steps {
		byID[cs.Header.ID] = cs
	}
	m := byID["entry.merge"]
	if want := []StepID{"entry.a", "entry.z"}; !slices.Equal(m.Header.Dependencies, want) {
		t.Fatalf("dependencies not deduped+sorted: %v", m.Header.Dependencies)
	}
	post := m.IO.Postconditions
	if len(post) != 3 || post[0].ID != "pred.a" || post[0].Negated ||
		post[1].ID != "pred.a" || !post[1].Negated || post[2].ID != "pred.b" {
		t.Fatalf("postconditions not sorted (id, non-negated first): %+v", post)
	}
	if root := byID["entry.root"]; root.Header.Dependencies != nil || root.IO.Preconditions != nil {
		t.Fatalf("empty collections must normalize to nil: %+v", root)
	}
}
