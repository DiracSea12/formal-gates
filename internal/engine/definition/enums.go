package definition

// 封闭枚举。除注明外，零值一律非法：必填枚举缺失由 constructor 拒绝
// （Go 无编译器穷举的 sum type，constructor error 是可达的最强拦截层）。

// DecisionAuthority 是执行责任的第一维：谁拥有
// 该步输出的判断权。由步骤变体派生物化，作者没有填写入口。
type DecisionAuthority string

const (
	AuthorityEngine DecisionAuthority = "ENGINE"
	AuthorityAgent  DecisionAuthority = "AGENT"
)

// RunnerKind 是执行责任的第二维（§5.3）：该步在哪里、以何种可靠性边界执行。
// HOST 只表示外部能力/执行位置，不拥有流程决定权。
type RunnerKind string

const (
	RunnerEngineLocal RunnerKind = "ENGINE_LOCAL"
	RunnerHostAdapter RunnerKind = "HOST_ADAPTER"
	RunnerAgentWorker RunnerKind = "AGENT_WORKER"
)

// NonProgrammableReason 是 AGENT 步骤的封闭理由枚举（§5.4）。
// 零值与任何其他字符串（包括"实现麻烦"）一律非法。
type NonProgrammableReason string

// ReviewSeriesAction 是 AGENT 步骤声明的审查系列归属标记（封闭三值，
// INDEPENDENT_REVIEW 步必填）。两条开发前系列的词汇与 review 内核的
// Action 持久化值相同，由协议层测试核对。其余独立审查不进入这两条审查账本。
type ReviewSeriesAction string

const (
	// ReviewSeriesProductReview 断言本步骤是产品审系列的审查派发。
	ReviewSeriesProductReview ReviewSeriesAction = "product-review"
	// ReviewSeriesStartReadiness 断言本步骤是技术审（开工就绪）系列的
	// 审查派发。
	ReviewSeriesStartReadiness ReviewSeriesAction = "start-readiness"
	// ReviewSeriesUnaffiliated 断言本步骤是独立审查派发但不属于任何一条
	// 开发前审查系列。
	ReviewSeriesUnaffiliated ReviewSeriesAction = "unaffiliated"
)

// Valid 报告 r 是否属于三值封闭集合（两条开发前系列或非开发前系列）；
// 词汇判定的单一归属点，constructor 与 compiler 校验共用。
func (r ReviewSeriesAction) Valid() bool {
	return r == ReviewSeriesProductReview || r == ReviewSeriesStartReadiness || r == ReviewSeriesUnaffiliated
}

const (
	// ReasonSemanticJudgment：证据含义、影响范围、冲突意图等无法由确定性
	// 规则完备判断。
	ReasonSemanticJudgment NonProgrammableReason = "SEMANTIC_JUDGMENT"
	// ReasonCreativeImplementation：在已确认范围内设计或编辑代码、测试、文档。
	ReasonCreativeImplementation NonProgrammableReason = "CREATIVE_IMPLEMENTATION"
	// ReasonIndependentReview：需要新鲜、隔离的产品/技术/QA/门审判断。
	ReasonIndependentReview NonProgrammableReason = "INDEPENDENT_REVIEW"
)

// Valid 报告 r 是否属于三值封闭集合。
func (r NonProgrammableReason) Valid() bool {
	return r == ReasonSemanticJudgment || r == ReasonCreativeImplementation || r == ReasonIndependentReview
}

// HostBoundaryReason 是可执行 HOST_ADAPTER 步骤的封闭边界枚举（§5.6）。
// MISSING_ENGINE_ADAPTER 刻意不在其中：它是 diagnostic-only definition
// marker，不是 runner reason。
type HostBoundaryReason string

const (
	BoundaryExternalCapability HostBoundaryReason = "EXTERNAL_CAPABILITY_BOUNDARY"
	BoundaryUserIOTransport    HostBoundaryReason = "USER_IO_TRANSPORT"
	BoundaryAgentDispatchAPI   HostBoundaryReason = "AGENT_DISPATCH_API"
)

// Valid 报告 r 是否属于三值封闭集合。
func (r HostBoundaryReason) Valid() bool {
	return r == BoundaryExternalCapability || r == BoundaryUserIOTransport || r == BoundaryAgentDispatchAPI
}

// FailureClass 是固定失败分类（§5.8）：引擎失败不得静默或动态降级给代理/LLM。
type FailureClass string

const (
	FailureTransientEngine    FailureClass = "TRANSIENT_ENGINE_ERROR"
	FailureBusinessReject     FailureClass = "BUSINESS_REJECT"
	FailureUserActionRequired FailureClass = "USER_ACTION_REQUIRED"
	FailureSideEffectUnknown  FailureClass = "SIDE_EFFECT_UNKNOWN"
	FailureInvariantViolation FailureClass = "INVARIANT_VIOLATION"
	FailureBlockedBug         FailureClass = "BLOCKED_BUG"
	FailureAgentRecoverable   FailureClass = "AGENT_RECOVERABLE_SEMANTIC_ERROR"
)

// FailureClasses returns the closed worker failure classification values.
func FailureClasses() []FailureClass {
	return []FailureClass{FailureTransientEngine, FailureBusinessReject, FailureUserActionRequired, FailureSideEffectUnknown, FailureInvariantViolation, FailureBlockedBug, FailureAgentRecoverable}
}

// Valid reports membership in the closed worker failure classification set.
func (f FailureClass) Valid() bool {
	for _, known := range FailureClasses() {
		if f == known {
			return true
		}
	}
	return false
}
