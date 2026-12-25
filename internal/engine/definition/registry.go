package definition

import (
	"fmt"
)

// 封闭 registry（ADR-001 决策 3/9）：五类 registry ID（HandlerID/PredicateID/
// CodecID/SchemaID/OperationID）共用单一 ID 命名空间。单一
// 命名空间的收益：把 handler ID 填进 predicate 槽不是含糊的
// not found，而是立即暴露为 kind 不匹配，错误更早更准。
//
// 条目不携带函数/闭包：编译只做 ID 解析（存在、唯一、kind 匹配），实现绑定
// 由运行时持有；compiled IR 里 likewise 只有稳定 ID 引用。
//
// ID 按 domain.family.name 命名，如 engine.entry.registered、schema.workspace。

// EntryKind 是 registry 条目的槽位种类。同一原始 ID 只能注册为其中一种；
// 跨槽位复用同一 ID 在注册期被拒（duplicate），槽位错用在解析期被拒
// （kind mismatch）。
type EntryKind string

const (
	KindHandler   EntryKind = "handler"
	KindPredicate EntryKind = "predicate"
	KindCodec     EntryKind = "codec"
	KindSchema    EntryKind = "schema"
	KindOperation EntryKind = "operation"
)

// entry 是单条注册。runner 仅对 handler 条目有意义：编译期用于 handler
// runner 与变体派生 runner 的匹配（跨 runner 换绑拒绝）。
type entry struct {
	kind   EntryKind
	runner RunnerKind
}

// Registry 是封闭 registry：NewRegistry 后逐条注册，重复 ID 在注册期拒绝。
// "executable definition 只有在同一候选包 registry 能完整、唯一解析其全部
// ID 时才能激活"（锁步激活）由 Compile 对每条引用逐一解析实现。
type Registry struct {
	entries map[string]entry
}

// NewRegistry 返回空 registry。
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]entry)}
}

func (r *Registry) register(id string, e entry) error {
	if id == "" {
		return fmt.Errorf("registry: empty id")
	}
	if _, dup := r.entries[id]; dup {
		// 同 ID 二次注册（无论同 kind 还是跨 kind 复用同一 ID）一律注册期
		// 拒绝：重复检测在注册期而非编译期。
		return fmt.Errorf("registry: duplicate id %q", id)
	}
	r.entries[id] = e
	return nil
}

// lookup 是唯一直读入口，供本包解析路径复用。
func (r *Registry) lookup(id string) (entry, bool) {
	e, ok := r.entries[id]
	return e, ok
}

// resolve 是解析核心：要求存在、唯一（注册期已保证不重复）、kind 匹配。
// 返回值 runner 仅对 handler 条目非零。
func (r *Registry) resolve(id string, want EntryKind) (RunnerKind, error) {
	e, ok := r.lookup(id)
	if !ok {
		return "", fmt.Errorf("registry: %s %q not found (closed world)", want, id)
	}
	if e.kind != want {
		return "", fmt.Errorf("registry: id %q registered as %s, want %s", id, e.kind, want)
	}
	return e.runner, nil
}

// runnerValid 报告 runner 是否属于三值封闭 RunnerKind 集合。
func runnerValid(r RunnerKind) bool {
	switch r {
	case RunnerEngineLocal,
		RunnerHostAdapter, RunnerAgentWorker:
		return true
	}
	return false
}

// RegisterHandler 注册可恢复执行合同。runner 必填且必须是合法 RunnerKind：
// handler 条目携带 runner 供编译期与变体派生 runner 匹配。
func (r *Registry) RegisterHandler(id HandlerID, runner RunnerKind) error {
	if !runnerValid(runner) {
		return fmt.Errorf("registry: handler %q: invalid runner kind %q", id, runner)
	}
	return r.register(string(id), entry{kind: KindHandler, runner: runner})
}

// RegisterPredicate 注册可执行 pre/postcondition predicate。
func (r *Registry) RegisterPredicate(id PredicateID) error {
	return r.register(string(id), entry{kind: KindPredicate})
}

// RegisterCodec 注册 typed input/output codec。
func (r *Registry) RegisterCodec(id CodecID) error {
	return r.register(string(id), entry{kind: KindCodec})
}

// RegisterSchema 注册 typed schema（如 HostAction 的请求 schema）。
func (r *Registry) RegisterSchema(id SchemaID) error {
	return r.register(string(id), entry{kind: KindSchema})
}

// RegisterOperation 注册定义可引用的 host adapter operation。它不是自由 shell
// 通道：只有注册过的 operation 才能被
// HostActionStep 引用。
func (r *Registry) RegisterOperation(id OperationID) error {
	return r.register(string(id), entry{kind: KindOperation})
}

// ResolveHandler 解析 handler ID，返回注册时声明的 runner。
func (r *Registry) ResolveHandler(id HandlerID) (RunnerKind, error) {
	return r.resolve(string(id), KindHandler)
}
