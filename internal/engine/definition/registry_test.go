package definition

import (
	"testing"
)

// registry 三类拒绝（缺失/重复/kind mismatch）+ 合法解析。跨类复用同一 ID
// 在注册期拒绝（单一命名空间），槽位错用在解析期报 kind 不匹配。
func TestRegistryRegister(t *testing.T) {
	t.Run("empty id", func(t *testing.T) {
		reg := NewRegistry()
		wantErr(t, reg.RegisterHandler("", RunnerEngineLocal), "empty id")
		wantErr(t, reg.RegisterPredicate(""), "empty id")
		wantErr(t, reg.RegisterCodec(""), "empty id")
		wantErr(t, reg.RegisterSchema(""), "empty id")
		wantErr(t, reg.RegisterOperation(""), "empty id")
	})
	t.Run("duplicate same kind", func(t *testing.T) {
		reg := NewRegistry()
		if err := reg.RegisterHandler("engine.dup", RunnerEngineLocal); err != nil {
			t.Fatalf("first register: %v", err)
		}
		wantErr(t, reg.RegisterHandler("engine.dup", RunnerHostAdapter), `duplicate id "engine.dup"`)
	})
	t.Run("duplicate cross kind", func(t *testing.T) {
		// 跨类复用同一 ID 同样是注册期重复：单一命名空间不按 kind 分桶。
		reg := NewRegistry()
		if err := reg.RegisterHandler("engine.cross", RunnerEngineLocal); err != nil {
			t.Fatalf("first register: %v", err)
		}
		for _, row := range []struct {
			reg func() error
		}{
			{func() error { return reg.RegisterPredicate("engine.cross") }},
			{func() error { return reg.RegisterCodec("engine.cross") }},
			{func() error { return reg.RegisterSchema("engine.cross") }},
			{func() error { return reg.RegisterOperation("engine.cross") }},
		} {
			wantErr(t, row.reg(), `duplicate id "engine.cross"`)
		}
	})
	t.Run("invalid handler runner", func(t *testing.T) {
		reg := NewRegistry()
		wantErr(t, reg.RegisterHandler("engine.bad", RunnerKind("")), "invalid runner kind")
		wantErr(t, reg.RegisterHandler("engine.bad", RunnerKind("CONTROL")), "invalid runner kind")
	})
}

func TestRegistryResolve(t *testing.T) {
	t.Run("happy per kind", func(t *testing.T) {
		reg := NewRegistry()
		for _, row := range []struct {
			id     HandlerID
			runner RunnerKind
		}{
			{"engine.local.h", RunnerEngineLocal},
			{"engine.host.h", RunnerHostAdapter},
			{"engine.agent.h", RunnerAgentWorker},
		} {
			if err := reg.RegisterHandler(row.id, row.runner); err != nil {
				t.Fatalf("register handler: %v", err)
			}
			got, err := reg.ResolveHandler(row.id)
			if err != nil {
				t.Fatalf("resolve %q: %v", row.id, err)
			}
			if got != row.runner {
				t.Fatalf("resolve %q = runner %q, want %q", row.id, got, row.runner)
			}
		}
		if err := reg.RegisterPredicate("pred.x"); err != nil {
			t.Fatalf("register predicate: %v", err)
		}
		if _, err := reg.resolve("pred.x", KindPredicate); err != nil {
			t.Fatalf("resolve predicate: %v", err)
		}
	})
	t.Run("missing id", func(t *testing.T) {
		reg := NewRegistry()
		_, err := reg.ResolveHandler("engine.ghost")
		wantErr(t, err, `handler "engine.ghost" not found (closed world)`)
		_, err = reg.resolve("pred.ghost", KindPredicate)
		wantErr(t, err, "not found (closed world)")
		_, err = reg.resolve("codec.ghost", KindCodec)
		wantErr(t, err, "not found (closed world)")
		_, err = reg.resolve("schema.ghost", KindSchema)
		wantErr(t, err, "not found (closed world)")
		_, err = reg.resolve("op.ghost", KindOperation)
		wantErr(t, err, "not found (closed world)")
	})
	t.Run("kind mismatch", func(t *testing.T) {
		// 单一命名空间的收益：handler ID 填进 predicate 槽报 kind 不匹配，
		// 而不是含糊的 not found。
		reg := NewRegistry()
		if err := reg.RegisterHandler("engine.x", RunnerEngineLocal); err != nil {
			t.Fatalf("register: %v", err)
		}
		_, err := reg.resolve("engine.x", KindPredicate)
		wantErr(t, err, `id "engine.x" registered as handler, want predicate`)
		_, err = reg.resolve("engine.x", KindCodec)
		wantErr(t, err, "registered as handler, want codec")
		_, err = reg.resolve("engine.x", KindSchema)
		wantErr(t, err, "registered as handler, want schema")
		_, err = reg.resolve("engine.x", KindOperation)
		wantErr(t, err, "registered as handler, want operation")
	})
}
