package definition

import "time"

// Step 是三种封闭步骤变体的接口。非导出方法 seal() 使外部包不能实现新变体；
// Authority/RunnerKind 是变体的派生物，经接口统一暴露但不可由作者提供。
type Step interface {
	seal()
	// Authority 返回该变体派生的判断权维度。
	authority() DecisionAuthority
	// RunnerKind 返回该变体派生的执行边界维度。
	runnerKind() RunnerKind
}

// Header 是所有变体共享的公共头（authoring 段）。compiled IR 中的公共头另含
// compiler 派生的 ordinal/kind 与物化的 authority/runner，均不在 authoring
// 入参中——assembly 顺序不得泄漏进制品。
type Header struct {
	ID                StepID
	NodeID            NodeID
	Dependencies      []StepID
	DefinitionVersion DefinitionVersion
}

// PredicateRef 只能引用封闭 registry 的 predicate ID；定义结构上不存在自然
// 语言 pre/postcondition 字段（拒绝条件中"自然语言-only pre/postcondition"
// 的结构性拦截）。
type PredicateRef struct {
	ID      PredicateID
	Negated bool
}

// IO 是共享 IO 段，由三个可执行变体嵌入。
type IO struct {
	InputCodec     CodecID
	OutputCodec    CodecID
	Preconditions  []PredicateRef
	Postconditions []PredicateRef
}

// RetryPolicy 是声明式机械重试策略（仅 TRANSIENT_ENGINE_ERROR 类失败适用，
// §5.8）。MaxAttempts >= 1；MaxAttempts == 1 表示不重试。
type RetryPolicy struct {
	MaxAttempts int
	Backoff     time.Duration
}

// BusinessAttemptLimit is the one program-wide number of business attempts an
// agent duty gets: rejected results and model execution failures consume it,
// external interruptions (network, host, process, platform start) do not.
const BusinessAttemptLimit = 3

// LocalStep 是纯内存、廉价、确定性的 engine 本地变换（§5.5）。
// 派生 ENGINE/ENGINE_LOCAL；无幂等/receipt/join/reason 字段。
type LocalStep struct {
	Header
	IO
	Handler HandlerID
	Timeout time.Duration // 可选；0 表示不设超时
	Retry   *RetryPolicy  // 可选
}

// HostActionStep 是经宿主 adapter 执行的程序化动作（§5.12：宿主只执行已签发
// 参数并回 receipt）。派生 ENGINE/HOST_ADAPTER；边界枚举与 operation 引用必填。
type HostActionStep struct {
	Header
	IO
	Handler   HandlerID
	Boundary  HostBoundaryReason
	Operation OperationID
	Schema    SchemaID
	Timeout   time.Duration // 0 表示不设超时，负值非法
}

// AgentStep 是不可程序化语义工作步骤（§5.4）。派生 AGENT/AGENT_WORKER；
// 三值封闭理由枚举与 postcondition predicate 引用（worker result 合同）必填。
// ReviewSeries 声明本步骤的审查系列归属（INDEPENDENT_REVIEW 步必填）：
// 签发层据此在派发时就知道其审查系列身份。
type AgentStep struct {
	Header
	IO
	Handler      HandlerID
	Reason       NonProgrammableReason
	ReviewSeries ReviewSeriesAction // INDEPENDENT_REVIEW 步必填：审查系列归属标记
	Timeout      time.Duration      // 0 表示不设超时，负值非法
}

// seal 实现集在每个变体上一行：外部包不能新增变体。
func (LocalStep) seal()      {}
func (HostActionStep) seal() {}
func (AgentStep) seal()      {}

// 派生物化：authority/runner 是每个变体类型的常量函数，作者无法影响。

func (LocalStep) authority() DecisionAuthority { return AuthorityEngine }
func (LocalStep) runnerKind() RunnerKind       { return RunnerEngineLocal }

func (HostActionStep) authority() DecisionAuthority { return AuthorityEngine }
func (HostActionStep) runnerKind() RunnerKind       { return RunnerHostAdapter }

func (AgentStep) authority() DecisionAuthority { return AuthorityAgent }
func (AgentStep) runnerKind() RunnerKind       { return RunnerAgentWorker }
