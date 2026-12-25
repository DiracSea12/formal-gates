package definition

import (
	"time"
)

// CompiledDefinition IR（ADR-001 决策 4/5）：编译输出
// 是具体结构——公共头（compiler 物化段）+ 共享 IO 段 + 封闭变体 payload。
// IR 不含函数、闭包、内存地址、绝对路径或无序 map：执行引用一律是封闭
// registry 中的稳定 ID。

// StepKind 是编译产物的三值封闭步骤种类，由 authoring 变体类型派生。
// 与 authority/runner 一样不存在作者填写入口。
type StepKind string

const (
	KindLocal      StepKind = "LOCAL"
	KindHostAction StepKind = "HOST_ACTION"
	KindAgent      StepKind = "AGENT"
)

// CompiledHeader 是所有变体相同的公共头（制品中物化段）。ordinal 由 compiler
// 按确定性拓扑序派生，authoring API 不暴露该字段；authority/runner 由变体
// 派生物化；definitionVersion 恒等于 definition 信封版本（一致绑定）。
type CompiledHeader struct {
	ID                StepID
	NodeID            NodeID
	Ordinal           int
	Kind              StepKind
	DefinitionVersion DefinitionVersion
	Dependencies      []StepID          // 编译期去重排序
	Authority         DecisionAuthority // 变体派生物化
	Runner            RunnerKind        // 变体派生物化
}

// payload 封闭编译产物的变体集合。
type payload interface{ payloadSeal() }

// CompiledLocalStep 是 local 变体 payload：handler 必填；timeout 可选
// （0 表示不设超时）；retry 可选（nil 表示不重试）。
type CompiledLocalStep struct {
	Handler HandlerID
	Timeout time.Duration
	Retry   *RetryPolicy
}

// CompiledHostActionStep 是 host_action 变体 payload：边界枚举与注册的
// operation 引用必填；宿主只执行已签发参数并回 receipt。
type CompiledHostActionStep struct {
	Handler   HandlerID
	Boundary  HostBoundaryReason
	Operation OperationID
	Schema    SchemaID
	Timeout   time.Duration
}

// CompiledAgentStep 是 agent 变体 payload：三值封闭理由枚举必填；
// worker result 合同由共享 IO 段的 postcondition predicate 承载。
// ReviewSeries 在 INDEPENDENT_REVIEW 时必填，其余理由不携带；签发层读取该身份。
type CompiledAgentStep struct {
	Handler      HandlerID
	Reason       NonProgrammableReason
	ReviewSeries ReviewSeriesAction
	Timeout      time.Duration
}

// payloadSeal 实现集在每个变体上一行：外部包不能新增 compiled 变体。
func (CompiledLocalStep) payloadSeal()      {}
func (CompiledHostActionStep) payloadSeal() {}
func (CompiledAgentStep) payloadSeal()      {}

// CompiledStep 是单个编译后步骤：公共头 + 共享 IO 段 + 变体 payload。
type CompiledStep struct {
	Header  CompiledHeader
	IO      IO
	Payload payload
}

// CompiledDefinition 是编译输出。Steps 按 (nodeID, ordinal, id) 稳定排序：
// 输出顺序是编译产物性质的函数，与输入 assembly 顺序无关。
//
// MissingEngineAdapter 是 diagnostic-only marker：
// 仅 CompileDiagnostic 可产出 true（registry 存在未注册 ID）。携带该 marker
// 的定义不得进入 executable plan、不得签发 Ready/HostAction；正常 Compile
// 从不签发它——未完整实现的定义以 BLOCKED_BUG 拒绝。
type CompiledDefinition struct {
	Version              DefinitionVersion
	EntryNode            NodeID
	MissingEngineAdapter bool
	Steps                []CompiledStep
}

// RequiresIndependentReview reports the execution role declared by the compiled step.
func (d *CompiledDefinition) RequiresIndependentReview(id StepID) bool {
	for _, step := range d.Steps {
		if step.Header.ID == id {
			agent, ok := step.Payload.(CompiledAgentStep)
			return ok && agent.Reason == ReasonIndependentReview
		}
	}
	return false
}
