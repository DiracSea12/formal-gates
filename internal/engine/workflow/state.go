// Package workflow 是 engine 的提交协议内核。
//
// 根据应用层提供的快照与事实计算工作流状态：
//
//   - 状态模型：engine 权威状态投影落账 expected 任务清单
//     （TaskKey）、每 TaskKey 的当前 Attempt（标识 + 签发绑定）、
//     Attempt 的原材料与有序 Execution、pending Ask、已提交决定与事件。
//     决策视图从唯一 Task 状态派生，复用 PlanningState 的完成规则。
//   - typed request/event/action：封闭 kind 集合 + constructor（参照
//     authoring 形态，非法形态不可构造）；提交路径逐事件校验未知 kind、
//     payload schema、当前节点归属（事件绑定的任务不在 expected 集即
//     非当前节点，可区分拒绝）。
//   - 幂等 submit：事件台账按 eventID 记录 payload digest 与 acceptance；
//     同 ID 同 digest 重放返回稳定 acceptance（不重复签发、revision 不再
//     +1）；同 ID 不同 digest 硬拒绝且零状态变化。
//   - freshness 校验：freshness token 确定性绑定 (当前 revision, requestID)；
//     任何新提交使旧 token 失效（STALE_FRESHNESS 拒绝、零状态变化），
//     当前 token 放行。
//   - 两阶段主动控制：受限 REQUEST_* 事件先创建 pending Ask（request ID
//     与选项集落账），用户以 request ID + 当前 freshness token submit 决定；
//     封闭 kind 集合中不存在自由 USER_* 直写。
//
// 原生执行观察、worker result、用户决定、lifecycle 与 HostAction receipt
// 共用本包的接纳、失败路由和事务收尾。恢复与终止消费原 attempt 和外部
// effect 事实。不支持的主动控制在候选生成前拒绝。应用层将候选交给
// 持久存储核对信封、摘要、CAS 与原件指纹。

package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/settings"
)

// RejectedError 是提交协议的全部可区分拒绝。Code 是封闭拒绝码，调用方
// 按码机械分类（与 persistence 的 typed error 并存：本包的业务拒绝用
// 本类型，持久化层的拒绝原样上抛）。
type RejectedError struct {
	Code            string
	Detail          string
	ActualError     string
	DeferralImpact  string
	SuggestedChange string
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Detail)
}

// 封闭拒绝码。
const (
	// CodeUnknownEventKind：事件 kind 不在封闭集合（含一切自由 USER_* 直写）。
	CodeUnknownEventKind = "UNKNOWN_EVENT_KIND"
	// CodeEventSchemaInvalid：payload 不合 schema 或 tagged union 不变量破坏。
	CodeEventSchemaInvalid = "EVENT_SCHEMA_INVALID"
	// CodeDuplicateEventMismatch：同 eventID 不同 payload digest——硬拒绝。
	CodeDuplicateEventMismatch = "DUPLICATE_EVENT_DIGEST_MISMATCH"
	// CodeStaleFreshness：freshness token 已被后续提交取代。
	CodeStaleFreshness = "STALE_FRESHNESS"
	// CodeUnknownRequest：决定的 requestID 不存在。
	CodeUnknownRequest = "UNKNOWN_REQUEST"
	// CodeRequestResolved：request 已有决定，不得二次决定。
	CodeRequestResolved = "REQUEST_ALREADY_RESOLVED"
	// CodeInvalidChoice：决定选项不在 pending Ask 落账的选项集内。
	CodeInvalidChoice = "INVALID_CHOICE"
	// CodeEventNotCurrent：事件绑定的任务不在 expected 集（非当前节点）。
	CodeEventNotCurrent = "EVENT_NOT_CURRENT"
	// CodeStaleAttempt：事件携带的 attempt 不是该任务当前 Attempt。
	CodeStaleAttempt = "STALE_ATTEMPT"
	// CodeIllegalTransition：任务进度违反 runtime 任务状态机。
	CodeIllegalTransition = "ILLEGAL_TASK_TRANSITION"
	// CodeDuplicateAction：签发落账撞上已存在的 actionID。
	CodeDuplicateAction = "DUPLICATE_ACTION"
	// CodeAlreadyInitialized：run 状态已存在，不得重复初始化。
	CodeAlreadyInitialized = "ALREADY_INITIALIZED"
	// CodeNotInitialized：run 状态尚不存在。
	CodeNotInitialized = "NOT_INITIALIZED"
	// CodeProviderMismatch：事件/回执的 provider 身份与 run 绑定不同
	// （含空 provider）——硬拒绝，不降级 default。
	CodeProviderMismatch = "PROVIDER_MISMATCH"
	// CodeUnknownAction：回执/结果引用的 actionID 不存在（从未签发或
	// 已完结收回）。
	CodeUnknownAction = "UNKNOWN_ACTION"
	// CodeReceiptConflict：同一 actionID 出现字节不同的回执/结果——硬拒绝。
	CodeReceiptConflict = "RECEIPT_CONFLICT"
	// CodeOperationNotRegistered：EXECUTE_ADAPTER_OPERATION 引用了
	// definition registry 未注册的 operation——宿主零执行。
	CodeOperationNotRegistered = "OPERATION_NOT_REGISTERED"
	// CodeOperationSchemaInvalid：adapter operation 缺少运行时 schema，或
	// 参数/receipt evidence 含未声明字段、缺必填字段或类型不匹配。
	CodeOperationSchemaInvalid = "OPERATION_SCHEMA_INVALID"
	// CodeFreeCommandForm：HostAction 以自由命令形态表达（空 operation
	// 或非结构化参数）——封闭 typed union 之外不存在 shell 通道。
	CodeFreeCommandForm = "FREE_COMMAND_FORM"
	// CodeIntentMismatch：HostAction 回执与 pending intent 的 operation
	// 或参数 digest 不一致。
	CodeIntentMismatch = "INTENT_MISMATCH"
	// CodePlanBindingMismatch：待签发 plan 不是当前 state、observation 与
	// definition 确定性导出的 canonical plan。
	CodePlanBindingMismatch = "PLAN_BINDING_MISMATCH"
	// CodeReviewEvidenceRejected：WORKER_RESULT 携带的审查证据无法接纳
	//（双审顺序越序、重复结果摘要、越过自动上限无授权或 Operator 核实
	// 不全）——拒绝整个事件、零状态变化。
	CodeReviewEvidenceRejected = "REVIEW_EVIDENCE_REJECTED"
	// CodeReviewDecisionRejected：审查类业务控制的 DECIDE 无法执行（CAS
	// 冲突、越序、拓扑重复绑定等账目约束）——零状态变化。
	CodeReviewDecisionRejected = "REVIEW_DECISION_REJECTED"
	// CodeStateIntegrityInvalid：加载/提交边界发现 state 与账本不一致
	//（篡改的审查账本投影、伪造的需求 revision 账本或越门的 run phase）。
	CodeStateIntegrityInvalid = "STATE_INTEGRITY_INVALID"
	// CodeRequirementDecisionRejected：REQUEST_REQUIREMENT_CHANGE 的 DECIDE
	// 无法执行（CAS 基线过期、发现项绑定缺失、P1 源缺重走范围等账目
	// 约束）——零状态变化。
	CodeRequirementDecisionRejected = "REQUIREMENT_DECISION_REJECTED"
	// CodeRequirementAskExpired：需求变化 Ask 落账的权威基线 revision 已被
	// 后续确认取代——Ask 过期，零状态变化，须在新基线上重建 Ask。
	CodeRequirementAskExpired = "REQUIREMENT_ASK_EXPIRED"
	// CodeReviewSequenceGate：start-readiness 证据到达时产品审结论尚未
	// 就绪（双审顺序门未开）。对结果提交是可区分拒绝；对回执配对是
	// "暂不可配"信号——回执照常落账，配对挂起至产品审结论重新 PASS 的
	// 事务自动补齐。
	CodeReviewSequenceGate = "REVIEW_SEQUENCE_GATE"
	// CodeChangeBarrierActive：存在未决的需求变化 Ask（修订屏障 Phase A），
	// 新的业务任务签发被拒绝；既有 Ask、回执与结果类事件不受阻。
	CodeChangeBarrierActive = "CHANGE_BARRIER_ACTIVE"
	// CodeGuardAllowanceBlocked：候选派发在 guard 额度包络之外（无授权 basis
	// source 或该 TaskKey 的有限 retry 已耗尽）——零签发；额度扩张只经既有
	// typed Ask 通道（新有效义务/经确认新计划/一次性 attempt 追加）。
	CodeGuardAllowanceBlocked = "GUARD_ALLOWANCE_BLOCKED"
	// CodeGuardBlockedBug：签发额度账目与权威事实无法对齐（重算 digest 与持
	// 久投影不一致、已签发事实无来源、或将要超发而账本未记）——以
	// BLOCKED_BUG 终止该次签发，零派发。
	CodeGuardBlockedBug = "BLOCKED_BUG"
)

// AttemptBindings 是判断中断能否安全续接的权威绑定投影。task、外部
// snapshot 与执行责任任一变化，都不能复用原 Attempt。
// model 或 reasoningEffort 缺字段时读取 run 冻结值；显式空值使用原生默认。
type AttemptBindings struct {
	Task            TaskKey           `json:"task"`
	Snapshot        string            `json:"snapshot"`
	Responsibility  string            `json:"responsibility"`
	Model           *string           `json:"model,omitempty"`
	ReasoningEffort *string           `json:"reasoningEffort,omitempty"`
	Options         map[string]string `json:"options,omitempty"`
}

func (b AttemptBindings) Equal(other AttemptBindings) bool {
	return b.Task == other.Task && b.Snapshot == other.Snapshot && b.Responsibility == other.Responsibility && equalPointer(b.Model, other.Model) && equalPointer(b.ReasoningEffort, other.ReasoningEffort) && (ExecutionChoice{Options: b.Options}).Equal(ExecutionChoice{Options: other.Options})
}

func equalPointer[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// PlanIdentity 记录授权一次签发的 canonical 决策身份。分量摘要用于定位
// 过期或伪造输入，PlanDigest 绑定完整 frontier 与 NextResult。
type PlanIdentity struct {
	PlanDigest        string `json:"planDigest"`
	DefinitionDigest  string `json:"definitionDigest"`
	StateDigest       string `json:"stateDigest"`
	ObservationDigest string `json:"observationDigest"`
}

// Attempt owns one issued business obligation, its immutable identity and
// all physical executions. Task owns its scheduling status and current pointer.
type Attempt struct {
	ReviewSeries   review.Action    `json:"reviewSeries,omitempty"`
	Generation     uint64           `json:"generation"`
	Ended          bool             `json:"ended,omitempty"`
	Executions     []Execution      `json:"executions,omitempty"`
	Material       *WorkerMaterial  `json:"material,omitempty"`
	Choice         *ExecutionChoice `json:"choice,omitempty"`
	Business       bool             `json:"business,omitempty"`
	AwaitingResult bool             `json:"awaitingResult,omitempty"`
	PreviousAction string           `json:"previousAction,omitempty"`
	Work           *WorkBinding     `json:"work,omitempty"`
	IssuedAction
	ID       string          `json:"id"`
	Bindings AttemptBindings `json:"bindings"`
	Plan     PlanIdentity    `json:"plan"`
	// BusinessFailures counts accepted business failures in this generation.
	// MaxAttempts is the compiled business limit plus any accepted extension.
	BusinessFailures int `json:"businessFailures,omitempty"`
	MaxAttempts      int `json:"maxAttempts,omitempty"`
}

// PendingAction is the issued-work projection of one current Attempt.
type PendingAction struct {
	ActionID     string        `json:"actionId"`
	Task         TaskKey       `json:"task"`
	Step         string        `json:"step"`
	AttemptID    string        `json:"attemptId"`
	ReviewSeries review.Action `json:"reviewSeries,omitempty"`
}

// PendingAsk 是外部受限 REQUEST_* 事件或引擎义务创建的请求：request
// ID、控制类型与完整 offer 落账。freshness token 不静态存储——它确定性绑定
// (当前 revision, requestID)，随 Freshness/Submit 即时求值，因此任何
// 后续提交都自然使旧 token 失效。决定后仍保留 PendingAsks 条目并置
// Resolved=true；已失去绑定事实的自动授权 Ask 也退休为 Resolved。
// 用户决定另保留在 Decisions 中，不允许二次决定。
type PendingAsk struct {
	Execution      *ExecutionRef              `json:"execution,omitempty"`
	Handoff        *DevelopmentHandoffRequest `json:"handoff,omitempty"`
	Continuation   *NodeContinuationPreview   `json:"continuation,omitempty"`
	Reset          *ResetPreview              `json:"reset,omitempty"`
	ResetRequestID string                     `json:"resetRequestId,omitempty"`
	Validation     *ValidationRequest         `json:"validation,omitempty"`
	RequestID      string                     `json:"requestId"`
	Control        ControlKind                `json:"control"`
	Options        []AskOption                `json:"options"`
	// Package 是携包控制（当前仅需求变化）在 Ask 上持久化的 typed 决定
	// 包：用户确认边界落账于此，DECIDE 载荷必须与之逐字段相等。
	Package *RequirementDecisionPackage `json:"package,omitempty"`
	// RouteGates 是 SELECT_ROUTE Ask 创建时声明的候选门全集（请求方钉
	// 住、引擎落账，门目录发现仍在协议层外）：用户所见与所批一致的确认
	// 边界落账于此，DECIDE 载荷的候选表必须与之集合相等（顺序无关）。
	RouteGates []string `json:"routeGates,omitempty"`
	// RoundGrant is the immutable offer for an engine-generated review Ask.
	// The pending request owns it until decided or its bound facts are superseded.
	RoundGrant *ReviewGrantRequest `json:"roundGrant,omitempty"`
	// BaseRevision 是需求变化 Ask 创建时的权威基线 revision（引擎落账，
	// 不随请求载荷）：DECIDE 必须三方相等——载荷基线＝Ask 基线＝当前权
	// 威。任何后续确认都使 Ask 过期（可区分拒绝、零状态、须重建）。
	BaseRevision string `json:"baseRevision,omitempty"`
	// BaseGeneration binds the Ask to a confirmation occurrence, even when the
	// same requirement content is confirmed again. It is immutable for this Ask.
	BaseGeneration uint64 `json:"baseGeneration,omitempty"`
	Resolved       bool   `json:"resolved"`
}

// RecordedDecision preserves the user decision and its typed action.
type RecordedDecision struct {
	UserInput    *ControlUserInput         `json:"userInput,omitempty"`
	Continuation *NodeContinuationDecision `json:"continuation,omitempty"`
	Reset        *ResetDecision            `json:"reset,omitempty"`
	Review       *ReviewDecisionPayload    `json:"review,omitempty"`
	Validation   *ValidationDecision       `json:"validation,omitempty"`
	RequestID    string                    `json:"requestId"`
	Control      ControlKind               `json:"control"`
	Choice       AskOptionID               `json:"choice"`
	EventID      string                    `json:"eventId"`
	Revision     uint64                    `json:"revision"`
}

// EventRecord 是事件台账的单条记录：accepted 事件的 payload digest 与
// acceptance 快照。幂等重放按 eventID 命中后原样返回 acceptance。
type EventRecord struct {
	// RequestDigest binds the original constituent control to its complete
	// accepted response, so replay never asks again.
	RequestDigest string     `json:"requestDigest,omitempty"`
	Digest        string     `json:"digest"`
	Acceptance    Acceptance `json:"acceptance"`
}

// WorkerResult 是落账和暂存共用的 typed worker result。Review 保留原始审查内容；独立 Operator observation
// 接纳后才进入 review 内核，原内容参与结果的幂等/冲突判定。
type WorkerResult struct {
	WorkerResultPayload
	Digest string `json:"digest"`
}

// WorkerResultHistory retains distinct dispatch evidence in array wire form.
type WorkerResultHistory []WorkerResult

// WorkerSubmission returns the original decoded payload for an exact native
// submission, so replay cannot reinterpret it against a later business context.
func (s *State) WorkerSubmission(ref ExecutionRef, payloadDigest, sourceResult string) (WorkerResult, bool) {
	attempt, _, err := s.Execution(ref)
	if err != nil {
		return WorkerResult{}, false
	}
	matches := func(result WorkerResult) bool {
		return result.Execution == ref && result.PayloadDigest == payloadDigest && result.SourceResult == sourceResult
	}
	for _, result := range []WorkerResult{s.Results[attempt.ActionID], s.StagedResults[ref.ExecutionID], s.RejectedResults[attempt.ActionID].Payload} {
		if matches(result) {
			return result, true
		}
	}
	for _, history := range []WorkerResultHistory{s.RecoverableResults[attempt.ActionID], s.ObsoleteResults[attempt.ActionID]} {
		for _, result := range history {
			if matches(result) {
				return result, true
			}
		}
	}
	return WorkerResult{}, false
}

// archiveObsoleteResult adds a previously unseen obsolete result. Ordering by
// digest makes archival independent of arrival order and map iteration.
func (s *State) archiveObsoleteResult(result WorkerResult) bool {
	history := s.ObsoleteResults[result.ActionID]
	for _, existing := range history {
		if existing.Digest == result.Digest {
			return false
		}
	}
	history = append(history, result)
	slices.SortFunc(history, func(a, b WorkerResult) int { return strings.Compare(a.Digest, b.Digest) })
	s.ObsoleteResults[result.ActionID] = history
	return true
}

// ObsoleteAction 保留被替换 Attempt 的 action/attempt 关联，使迟到结果
// 可被明确报告为 OBSOLETE_RESULT，而不是被误报成未知 action。
type ObsoleteAction struct {
	ActionID   string  `json:"actionId"`
	Task       TaskKey `json:"task"`
	AttemptID  string  `json:"attemptId"`
	ReplacedBy string  `json:"replacedBy"`
	Reason     string  `json:"reason"`
	// Superseded keeps the edits this writer left in a shared workspace.
	Superseded *SupersededEdits `json:"superseded,omitempty"`
}

// RecoveryRecord retains the recovery route and its original interruption evidence.
// It does not establish completion of a host effect or user authorization.
// Actionable controls live in PendingAsks; these records are diagnostics.
type RecoveryRecord struct {
	Handoff bool `json:"handoff,omitempty"`
	// InterruptionReason is the host/worker's exact cause evidence and
	// BlockingFact its structured cause; Detail is the engine's routing
	// explanation. An empty cause remains unknown.
	InterruptionReason string                  `json:"interruptionReason,omitempty"`
	BlockingFact       string                  `json:"blockingFact,omitempty"`
	ActionID           string                  `json:"actionId"`
	Task               TaskKey                 `json:"task,omitempty"`
	AttemptID          string                  `json:"attemptId"`
	Class              definition.FailureClass `json:"class,omitempty"`
	Action             RecoveryAction          `json:"action"`
	RequestID          string                  `json:"requestId,omitempty"`
	Detail             string                  `json:"detail"`
	Revision           uint64                  `json:"revision"`
}

// ReconciledEffect retains the disposition of a settled host responsibility.
// Its original intent admits late evidence without reopening that responsibility.
type ReconciledEffect struct {
	Intent            *HostActionIntent      `json:"intent,omitempty"`
	Promotion         *PromotionObservation  `json:"promotion,omitempty"`
	Resource          *ResourceObservation   `json:"resource,omitempty"`
	UnknownReceipt    *HostActionReceipt     `json:"unknownReceipt,omitempty"`
	ActionID          string                 `json:"actionId"`
	Operation         HostActionOperation    `json:"operation"`
	AdapterOperation  definition.OperationID `json:"adapterOperation,omitempty"`
	ObservationDigest string                 `json:"observationDigest"`
	Status            string                 `json:"status"`
	Revision          uint64                 `json:"revision"`
}

// OperatorObservation retains verification bound to the original result.
type OperatorObservation struct {
	Review  *ReviewVerificationObservation `json:"review,omitempty"`
	Subject string                         `json:"subject"`
	// The state wire contract encodes null for typed observations.
	Facts    *struct{} `json:"facts"`
	EventID  string    `json:"eventId"`
	Revision uint64    `json:"revision"`
}

// HostActionOperation 是 HostAction 的封闭操作集合。Adapter operation 是
// EXECUTE_ADAPTER_OPERATION 变体内的 definition registry 引用，不与这三个
// 协议操作混为一个自由字符串。
type HostActionOperation string

const (
	HostActionTerminateAgent          HostActionOperation = "TERMINATE_AGENT"
	HostActionExecuteAdapterOperation HostActionOperation = "EXECUTE_ADAPTER_OPERATION"
	HostActionExecuteNativeCommand    HostActionOperation = "EXECUTE_NATIVE_COMMAND"
)

func (o HostActionOperation) Valid() bool {
	switch o {
	case HostActionTerminateAgent, HostActionExecuteAdapterOperation, HostActionExecuteNativeCommand:
		return true
	}
	return false
}

// AgentHostAction binds a stop request to its exact issued execution.
type AgentHostAction struct {
	Execution ExecutionRef `json:"execution"`
	Reason    string       `json:"reason,omitempty"`
}

// AdapterHostAction 是 EXECUTE_ADAPTER_OPERATION 的唯一 payload。Schema
// 来自 compiled canonical definition；Params 仍以 JSON 对象持久化，但只
// 能通过该 schema 对应的固定 typed adapter contract。
type AdapterHostAction struct {
	Operation definition.OperationID `json:"operation"`
	Schema    definition.SchemaID    `json:"schema"`
	Params    map[string]any         `json:"params"`
}

// HostActionIntent 是先持久化再执行的 tagged union pending intent（draft
// §9.1）。除 Operation 对应的一个 payload 外其余必须为空；PayloadDigest
// 绑定整个变体 payload，receipt 必须精确回传。
type HostActionIntent struct {
	ActionID      string                 `json:"actionId"`
	Operation     HostActionOperation    `json:"operation"`
	Step          definition.StepID      `json:"step,omitempty"`
	Terminate     *AgentHostAction       `json:"terminate,omitempty"`
	Adapter       *AdapterHostAction     `json:"adapter,omitempty"`
	NativeCommand *NativeCommand         `json:"nativeCommand,omitempty"`
	Delivery      *NativeCommandDelivery `json:"delivery,omitempty"`
	PayloadDigest string                 `json:"payloadDigest"`
	Correlation   string                 `json:"correlation,omitempty"`
	Revision      uint64                 `json:"revision"`
}

// AdapterEvidence 是 adapter operation receipt 的结构化证据对象。与参数
// 相同，它必须通过 canonical schema 对应的 typed contract 后才能持久化。
type AdapterEvidence struct {
	Values map[string]any `json:"values"`
}

// HostActionReceipt preserves an original operation receipt. Native acceptance
// and unknown outcomes retain the pending responsibility until its effect ends.
type HostActionReceipt struct {
	ActionID         string                  `json:"actionId"`
	Operation        HostActionOperation     `json:"operation"`
	Step             definition.StepID       `json:"step,omitempty"`
	AdapterOperation definition.OperationID  `json:"adapterOperation,omitempty"`
	Provider         string                  `json:"provider"`
	Correlation      string                  `json:"correlation"`
	PayloadDigest    string                  `json:"payloadDigest"`
	Status           string                  `json:"status"`
	StopDelivery     uint64                  `json:"stopDelivery,omitempty"`
	FailureClass     definition.FailureClass `json:"failureClass,omitempty"`
	AdapterEvidence  *AdapterEvidence        `json:"adapterEvidence,omitempty"`
	Digest           string                  `json:"digest"`
	Reason           string                  `json:"reason,omitempty"`
	Source           string                  `json:"source,omitempty"`
	NativeDelivery   *NativeCommandDelivery  `json:"nativeDelivery,omitempty"`
}

// State 是 engine 权威状态投影。内嵌 PlanningState 复用决策视图的全部
// 派生与校验；协议台账是其上的增量。TaskKey owns
// its text codec, and encoding/json deterministically orders map keys, so the
// persistent representation stays on the domain model without a parallel
// wire projection.
type State struct {
	FlowSelection *FlowSelection         `json:"flowSelection,omitempty"`
	TaskMessages  map[string]TaskMessage `json:"taskMessages,omitempty"`
	Settings      *settings.Effective    `json:"settings,omitempty"`
	// AppliedConfigurations is the ordered applied-value history of the
	// configuration bound by Settings.ConfigurationName.
	AppliedConfigurations []AppliedConfiguration       `json:"appliedConfigurations,omitempty"`
	StartedAt             string                       `json:"startedAt,omitempty"`
	RequirementGuarantee  *GuaranteeActivation         `json:"requirementGuarantee,omitempty"`
	VCSName               string                       `json:"vcsName,omitempty"`
	NativeHandle          vcs.WorkspaceHandle          `json:"nativeHandle,omitempty"`
	NativeRoot            string                       `json:"nativeRoot,omitempty"`
	NativeResources       map[string]NativeResource    `json:"nativeResources,omitempty"`
	WorkspaceWrites       map[string][]WorkspaceWriter `json:"workspaceWrites,omitempty"`
	// BaseSnapshot 是经原生 VCS provider 校验过的不可变基线身份（启动时
	// verify＋ancestor-or-equal）。
	BaseSnapshot string `json:"baseSnapshot,omitempty"`
	// InitialSnapshot is the immutable native HEAD accepted at Start.
	// It owns the first development source and target identity before a promotion.
	InitialSnapshot string `json:"initialSnapshot,omitempty"`
	// PromotedSnapshot 是已绑定晋升的候选快照身份（与 PromotedDigest 同
	// 事务写入）；终态边界在两者绑定前保持等待。
	PromotedSnapshot string `json:"promotedSnapshot,omitempty"`
	// PromotedDigest 是晋升绑定的内容身份（原生树摘要）：与当前 wave 已
	// 验证最终候选的 digest 相等才构成收口事实——晋升证明的是「这份已验
	// 证内容」，不是任意一个原生身份。
	PromotedDigest     string                     `json:"promotedDigest,omitempty"`
	CandidatePromotion *CandidatePromotionReceipt `json:"candidatePromotion,omitempty"`
	// QAWorktree projects the active blackbox design role. NativeResources owns
	// the native registration and cleanup obligation after the projection clears.
	QAWorktree       string                    `json:"qaWorktree,omitempty"`
	Validation       *Validation               `json:"validation,omitempty"`
	DispatchBindings map[string]WorkBinding    `json:"dispatchBindings,omitempty"`
	RejectedResults  map[string]RejectedResult `json:"rejectedResults,omitempty"`
	PlanningState
	Tasks map[TaskKey]Task `json:"tasks"`
	// Run metadata is owned by the engine façade but persisted with the same
	// authoritative state document so a read never needs a second workflow
	// writer.  Confirmation is captured at start; IntakeReceipt is populated by
	// the first drive and is intentionally not a second confirmation event.
	RunID                     string                     `json:"runId,omitempty"`
	IntakeConfirmationReceipt *IntakeConfirmationReceipt `json:"intakeConfirmationReceipt,omitempty"`
	IntakeReceipt             *IntakeReceipt             `json:"intakeReceipt,omitempty"`
	Expected                  []TaskKey                  `json:"expected"`
	Attempts                  map[string]Attempt         `json:"attempts"`

	PendingAsks map[string]PendingAsk       `json:"pendingAsks"`
	Decisions   map[string]RecordedDecision `json:"decisions"`
	Events      map[string]EventRecord      `json:"events"`

	// RunProvider identifies the admitted controller. Worker execution belongs
	// to its original Attempt bindings, independently of the controller host.
	RunProvider string `json:"runProvider"`
	// DispatchIssueRevisions 按 actionID 落账每个派发的签发代数（签发
	// 路径唯一写两处：issueInto/installReplacement；终态清理不删——
	// 签发事实是持久事实，任务 terminal 后的重走 floor 校验仍读它）。
	DispatchIssueRevisions map[string]uint64 `json:"dispatchIssueRevisions"`
	// HeldFailureRoutes 记录屏障期内到达的 FAILED 回执（spawn 与 host
	// action）的 actionID：回执本身是观察事实已照常落账，其失败路由
	//（暂存删除、重试记账、terminalize、intent 清算）挂起至此，屏障解
	// 除事务的收尾单点按既定规则统一执行。
	HeldFailureRoutes []string `json:"heldFailureRoutes,omitempty"`
	// HeldHostSettles holds completed host action IDs until transaction settlement.
	// Their receipts are durable facts; a requirement barrier defers settlement.
	HeldHostSettles []string `json:"heldHostSettles,omitempty"`
	// FrontierSettleHeld 标记决定/回执的 frontier settle 待事务收尾执行；
	// 屏障在位时继续持有。
	FrontierSettleHeld bool `json:"frontierSettleHeld,omitempty"`
	// routingReleasedCapacity 是当前提交事务的瞬态补位标记（不入账）：
	// 失败路由/终态化释放容量，或 host 固定执行范围使等待任务可派。
	// 事务收尾单点读取即复位。
	routingReleasedCapacity bool
	// StagedResults retains original semantic payloads by ExecutionID until
	// their native and business facts permit common admission.
	StagedResults map[string]WorkerResult `json:"stagedResults"`
	// QuarantinedResults 是修订屏障（Phase A）期间的持久隔离账
	//（eventID → result）：接纳回执为 QUARANTINED、不推进不入 Results；
	// 需求决定落账的同一事务内原子重分类（正常重放或按 revision 作废），
	// 进程重启不丢失。
	QuarantinedResults map[string]WorkerResult `json:"quarantinedResults"`
	// Results 按 actionID 落账已接纳的 worker result。
	Results map[string]WorkerResult `json:"results"`
	// RecoverableResults 按 actionID 保留可恢复失败结果及同一开发派发中
	// 被替代的编辑结果。历史 payload 作为原始证据保留，并用于幂等识别。
	RecoverableResults map[string][]WorkerResult `json:"recoverableResults"`
	// WorkRulings are the judgments of work that did not get finished, oldest first.
	WorkRulings []WorkRuling `json:"workRulings,omitempty"`
	// OperatorObservations 有序入账主代理核实事实（绑定来源对账项）。
	OperatorObservations []OperatorObservation `json:"operatorObservations"`
	// PendingHostActions 是先持久化再执行的 HostAction intent。
	PendingHostActions map[string]HostActionIntent `json:"pendingHostActions"`
	// HostActionReceipts retains each original operation's receipt by actionID.
	HostActionReceipts map[string]HostActionReceipt `json:"hostActionReceipts"`
	// HostActionFailures 保留未清账 intent 的 FAILED receipt 历史。
	HostActionFailures   map[string][]HostActionReceipt `json:"hostActionFailures"`
	ObsoleteActions      map[string]ObsoleteAction      `json:"obsoleteActions"`
	ObsoleteResults      map[string]WorkerResultHistory `json:"obsoleteResults"`
	ConfigurationFailure *ConfigurationReadProblem      `json:"configurationFailure,omitempty"`
	RecoveryRecords      []RecoveryRecord               `json:"recoveryRecords"`
	ReconciledEffects    map[string]ReconciledEffect    `json:"reconciledEffects"`
	// ReviewSeries 是本 run 的开发前审查账本（product-review 与
	// start-readiness 两条 series）：raw candidate 只作证据，effective
	// status 由账本确定性投影。run phase 的推进条件从它重算。
	ReviewSeries review.Set `json:"reviewSeries"`
	// RequirementRevisions stores local confirmations and their DeltaDigest
	// bindings. Its first INTAKE entry preserves the original receipt; current
	// requirement authority is read through RequirementRevision.
	RequirementRevisions []ConfirmedRevision `json:"requirementRevisions"`
	// Topology 是 start-readiness PASS 后唯一绑定的拆分拓扑决定（总需求
	// §8.1.1 绑定点：确认后不得重切）。child run 落账的是从 master 继承的
	// 拓扑副本（同样不可重切）。nil 表示尚未确认。
	Topology     *TopologyBinding `json:"topology,omitempty"`
	AcceptedPlan *AcceptedPlan    `json:"acceptedPlan,omitempty"`
	SettledPlan  *SettledPlan     `json:"settledPlan,omitempty"`
	// RouteConfirmed records the accepted gate selection independently from its
	// retained obligations during requirement reconfirmation.
	RouteConfirmed bool     `json:"routeConfirmed,omitempty"`
	SelectedGates  []string `json:"selectedGates,omitempty"`
	// SliceChild 是 child run 的继承事实（master run、分片名与继承结论绑定
	// 的需求 revision）；nil＝普通 run。产品审/技术审经它等价满足，child 不
	// 自行增加审查轮次。
	SliceChild    *SliceChildBinding `json:"sliceChild,omitempty"`
	ChildCreation *ChildCreation     `json:"childCreation,omitempty"`
	// SliceReceipt is the immutable successful child checkpoint. Its sidecar
	// is evidence only; phase, cost and the owner endpoint commit with this value.
	SliceReceipt *SliceReceipt `json:"sliceReceipt,omitempty"`
	// SliceChildren is the complete released membership; preparation is owned
	// by ChildCreation and cannot authorize a child.
	SliceChildren map[string]string `json:"sliceChildren,omitempty"`
	// SliceReceipts is the master's immutable accepted child evidence, keyed by
	// child run. Receipt insertion, its cases payload and cost contribution share
	// one transaction; historical evidence survives requirement/topology changes.
	SliceResetAuthorities map[string]ResetAuthority `json:"sliceResetAuthorities,omitempty"`
	SliceReceiptHistory   []SliceReceipt            `json:"sliceReceiptHistory,omitempty"`
	SliceReceipts         map[string]SliceReceipt   `json:"sliceReceipts,omitempty"`
	// Guard 是从签发/结果账本派生的额度投影（requestAllowance/retryAllowance/
	// totalAllowance/budgetBasisDigest＋used 事实与 token cap 面）。事实源是账本
	// 本身，本投影只在提交点重derive写入，加载边界重算比对；受理前的 run（包络
	// 未就位）为 nil。
	Guard *GuardBudget `json:"guard,omitempty"`
	// Cost 是本 run 的 cost 权威投影（dispatch 逐条＋run 合计；owner 项缺源时
	// 缺席）。cost 只由引擎事务写入。
	Cost *RunCost `json:"cost,omitempty"`
	// TokenCapMaxTokens 是项目级 token cap 配置的引擎持久化（nil＝未配置/不可
	// 用；只统计 engine 派发用量，不含 owner 终态报告）。受理 bootstrap 一次写
	// 入，run 期间不可变。
	TokenCapMaxTokens *int64 `json:"tokenCapMaxTokens,omitempty"`
	// Owner 投影是主代理（owner）计量的持久绑定、启动时点与启动基线（REQ-012
	// AC-050）：来源稳定时由 application 在 bootstrap 一次写入（OwnerStartedAt 是
	// 区间事实的本方端点，终态重扫与终态摘要消费它）；缺源不承诺 owner 计量
	//（AC-051 零数字）。收口差值只作报告（Cost.Owner），不参与 in-flight guard；
	// child 的闭合端点和计量原值随 SliceReceipt 同事务冻结。
	OwnerTranscript string              `json:"ownerTranscript,omitempty"`
	OwnerSession    string              `json:"ownerSession,omitempty"`
	OwnerProvider   string              `json:"ownerProvider,omitempty"`
	OwnerStartedAt  string              `json:"ownerStartedAt,omitempty"`
	OwnerBaseline   *OwnerUsageBaseline `json:"ownerBaseline,omitempty"`
	OwnerOverlapped bool                `json:"ownerOverlapped,omitempty"`
}

// TopologyBinding is the confirmed workspace projection of the unit contract.
// Note retains the optional comment; child ownership is validated at binding.
type TopologyBinding struct {
	Decision   string            `json:"decision"`
	Note       string            `json:"note,omitempty"`
	SplitCount int               `json:"splitCount,omitempty"`
	Slices     []string          `json:"slices,omitempty"`
	Parallel   string            `json:"parallel,omitempty"`
	ACOwners   map[string]string `json:"acOwners,omitempty"`
}

// ConfirmedRevision 是需求 revision 权威账本的单条确认事实。Revision 是
// 确认后的需求 revision；BaseRevision 是它所基于的上一确认 revision
// （INTAKE 初始账目为空）；DeltaDigest 绑定程序按原确认材料生成的穷尽 review-delta 指纹；
// Source/Classification/DecidedScope 记录用户声明的来源、含义分类与勾选的
// 重走范围；RequestID 绑定授权它的 Ask；StateRevision 是登记落账时的 state
// 代数（单调，防篡改链的一环）。
type ConfirmedRevision struct {
	Intake         *IntakeConfirmationReceipt `json:"intake,omitempty"`
	Coverage       *CoverageInventory         `json:"coverage,omitempty"`
	Revision       string                     `json:"revision"`
	DeltaDigest    string                     `json:"deltaDigest,omitempty"`
	BaseRevision   string                     `json:"baseRevision,omitempty"`
	Source         string                     `json:"source"`
	Classification string                     `json:"classification"`
	DecidedScope   []string                   `json:"decidedScope,omitempty"`
	WorkDecisions  []RequirementWorkDecision  `json:"workDecisions,omitempty"`
	Children       []ChildRequirementDecision `json:"children,omitempty"`
	Impact         *RequirementImpact         `json:"impact,omitempty"`
	ResetRequestID string                     `json:"resetRequestId,omitempty"`
	RequestID      string                     `json:"requestId,omitempty"`
	// Reason 是用户决定的理由原文（随确认落账持久化）：carry 留痕据此
	// 携理由（§7.2 第 4 项 携原 revision、证据和理由）。
	Reason        string `json:"reason,omitempty"`
	StateRevision uint64 `json:"stateRevision"`
}

// IntakeMaterial is the normalized confirmed text carried by a worker payload.
type IntakeMaterial struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

// IntakeArtifact is one canonical requirement/solution artifact binding.
type IntakeArtifact struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	// Referenced marks material discovered in the requirement rather than selected explicitly.
	Referenced bool `json:"referenced,omitempty"`
}

// IntakeAuthority identifies the stable driver that owns the confirmation.
// It is a closed value so a candidate cannot accept a receipt made by an
// unrelated writer.
type IntakeAuthority string

const (
	IntakeAuthorityStableDriver IntakeAuthority = "stable-driver"
)

// IntakeTransport identifies the fixed launcher transport used to deliver the
// confirmation receipt.  A candidate accepts only this documented transport.
type IntakeTransport string

const (
	IntakeTransportStableLauncher IntakeTransport = "stable-launcher"
)

// IntakeConfirmationReceipt is the typed material confirmation supplied by the
// host. File verification and canonical digesting belong to the application before
// admission. The initial receipt remains separate from later confirmed revisions.
type IntakeConfirmationReceipt struct {
	IntakeID            string             `json:"intakeID,omitempty"`
	Coverage            *CoverageInventory `json:"coverage,omitempty"`
	Source              string             `json:"source"`
	Authority           IntakeAuthority    `json:"authority"`
	Transport           IntakeTransport    `json:"transport"`
	RequirementSource   string             `json:"requirementSource"`
	RequirementRevision string             `json:"requirementRevision"`
	Artifacts           []IntakeArtifact   `json:"artifacts"`
	// SolutionSource is the selected solution path; empty selects RequirementSource.
	SolutionSource   string `json:"solutionSource,omitempty"`
	SolutionRevision string `json:"solutionRevision"`
	SolutionDigest   string `json:"solutionDigest"`
	// VCS and BaseSnapshot are the version control and the user's named
	// baseline of the run; an empty baseline is the revision current at start.
	VCS          string `json:"vcs,omitempty"`
	BaseSnapshot string `json:"baseSnapshot,omitempty"`
	Digest       string `json:"digest,omitempty"`
	// ClarificationDigest binds completed requirement clarification to all intake materials.
	ClarificationDigest string `json:"clarificationDigest,omitempty"`
	// Confirmation records the source: "conversation" for conversational
	// startup, empty for a host-policy form response, or "host-permission" for a host
	// tool-call permission gate. The material digest excludes this provenance.
	Confirmation string `json:"confirmation,omitempty"`
}

// IntakeReceipt is the first-drive durable projection of the exact
// IntakeConfirmationReceipt and its canonical digest.
type IntakeReceipt struct {
	Confirmation IntakeConfirmationReceipt `json:"confirmation"`
	IntakeDigest string                    `json:"intakeDigest"`
	Revision     uint64                    `json:"revision"`
}

// NewState 构造空台账的初始状态；决策视图经 NewPlanningState 校验，
// 任务视图 map 补齐非 nil（决策内核对缺省键按 QUEUED 解释，这里补齐
// 容器供台账与测试直接落笔）。
func NewState(view PlanningState) *State {
	state := &State{PlanningState: view}
	state.Tasks = map[TaskKey]Task{}
	for key, status := range view.Tasks {
		state.Tasks[key] = Task{Status: status, Generation: 1}
	}
	state.PlanningState.Tasks = nil
	state.normalizeCollections()
	return state
}

// UnmarshalJSON keeps decoding on the domain structure and performs only the
// invariant normalization needed by mutation paths. It deliberately does not
// project maps through duplicate wire structs.
func (s *State) UnmarshalJSON(data []byte) error {
	type stateJSON State
	var decoded stateJSON
	reader := json.NewDecoder(bytes.NewReader(data))
	reader.DisallowUnknownFields()
	if err := reader.Decode(&decoded); err != nil {
		return fmt.Errorf("protocol: decode state: %w", err)
	}
	*s = State(decoded)
	s.normalizeCollections()
	return nil
}

func (s *State) normalizeCollections() {
	if s.DispatchBindings == nil {
		s.DispatchBindings = map[string]WorkBinding{}
	}
	if s.RejectedResults == nil {
		s.RejectedResults = map[string]RejectedResult{}
	}
	if s.Completed == nil {
		s.Completed = []definition.StepID{}
	}
	if s.Tasks == nil {
		s.Tasks = map[TaskKey]Task{}
	}
	if s.Expected == nil {
		s.Expected = []TaskKey{}
	}
	if s.Attempts == nil {
		s.Attempts = map[string]Attempt{}
	}
	if s.DispatchIssueRevisions == nil {
		s.DispatchIssueRevisions = map[string]uint64{}
	}
	if s.PendingAsks == nil {
		s.PendingAsks = map[string]PendingAsk{}
	}
	if s.Decisions == nil {
		s.Decisions = map[string]RecordedDecision{}
	}
	if s.Events == nil {
		s.Events = map[string]EventRecord{}
	}
	if s.StagedResults == nil {
		s.StagedResults = map[string]WorkerResult{}
	}
	if s.QuarantinedResults == nil {
		s.QuarantinedResults = map[string]WorkerResult{}
	}
	if s.Results == nil {
		s.Results = map[string]WorkerResult{}
	}
	if s.RecoverableResults == nil {
		s.RecoverableResults = map[string][]WorkerResult{}
	}
	if s.OperatorObservations == nil {
		s.OperatorObservations = []OperatorObservation{}
	}
	if s.PendingHostActions == nil {
		s.PendingHostActions = map[string]HostActionIntent{}
	}
	if s.HostActionReceipts == nil {
		s.HostActionReceipts = map[string]HostActionReceipt{}
	}
	if s.HostActionFailures == nil {
		s.HostActionFailures = map[string][]HostActionReceipt{}
	}
	if s.ObsoleteActions == nil {
		s.ObsoleteActions = map[string]ObsoleteAction{}
	}
	if s.ObsoleteResults == nil {
		s.ObsoleteResults = map[string]WorkerResultHistory{}
	}
	if s.RecoveryRecords == nil {
		s.RecoveryRecords = []RecoveryRecord{}
	}
	if s.ReconciledEffects == nil {
		s.ReconciledEffects = map[string]ReconciledEffect{}
	}
	// 两条 series 均无动作绑定的格式使用初始账本；只有一条绑定的部分
	// 投影由加载/提交边界的 review.Validate 拒绝。
	if s.ReviewSeries.ProductReview.Action == "" && s.ReviewSeries.StartReadiness.Action == "" {
		configuration := s.AppliedConfiguration()
		s.ReviewSeries = review.NewSetWithLimits(configuration.RoundLimit("product-review"), configuration.RoundLimit("tech-review"), 0)
	}
	// An empty local ledger is seeded from this run's original intake receipt.
	if len(s.RequirementRevisions) == 0 && s.IntakeReceipt != nil {
		s.RequirementRevisions = []ConfirmedRevision{{
			Revision:       s.IntakeReceipt.Confirmation.RequirementRevision,
			Source:         RequirementSourceIntake,
			Classification: RequirementClassificationIntake,
			StateRevision:  s.IntakeReceipt.Revision,
		}}
	}
	// Guard 投影支持缺省 TokenCapStatus，归一为 UNAVAILABLE；
	// 无配置 run 的 cap 面恒为 UNAVAILABLE。
	if s.Guard != nil && s.Guard.TokenCapStatus == "" {
		s.Guard.TokenCapStatus = TokenCapUnavailable
	}
}

func (s *State) NativeVCS() string {
	if s.VCSName == "" {
		return "git"
	}
	return s.VCSName
}
