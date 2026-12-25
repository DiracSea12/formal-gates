// requirement.go 是用户需求变化（总需求 §6.3.2、§7.1、§7.2）在提交协议层
// 的嫁接点：REQUEST_REQUIREMENT_CHANGE 先建立屏障，准备好的完整包
// 经新鲜 token 绑定到同一 Ask，再由用户确认、确认 revision 账本的登记与完整性校验、修订屏障
// 的单一处置表与持久隔离账及其原子重分类。含义分类与重走范
// 围由用户在 Ask 包中逐项确认，引擎只做机械接纳与机械执行——不自动扩大
// 失效范围，也不把 P2/P3 修订自行升级。所有写入经 Engine 的事务紧随其后
// 原子完成，本文件只做校验与 state 变换、不做 I/O。
package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

// 需求修订来源与含义分类的封闭词汇（持久化契约的一部分）。INTAKE 是账本
// 初始账目专用值，不出现在决定包中。
const (
	// RequirementSourceIntake 标记受理回执回填的初始账目。
	RequirementSourceIntake = "INTAKE"
	RequirementSourceReset  = "RESET"
	// RequirementSourceUserInitiated 是用户主动发起的需求变化。
	RequirementSourceUserInitiated = "USER_INITIATED"
	// RequirementSourceReviewFindingP2 是产品审/技术审确认的 P2/P3 处置
	// 驱动的修订（默认 meaning-preserved，用户保留升级权）。
	RequirementSourceReviewFindingP2 = "REVIEW_FINDING_P2"
	// RequirementSourceReviewFindingP1 是产品审/技术审确认的 P0/P1 导致的
	// 修订（必须 meaning-changed 并重走对应审查 series）。
	RequirementSourceReviewFindingP1 = "REVIEW_FINDING_P1"

	// RequirementClassificationIntake 标记初始账目。
	RequirementClassificationIntake = "INTAKE"
	// RequirementClassificationPreserved 保留产品含义，材料改动清单不触发重做。
	RequirementClassificationPreserved = "PRESERVED"
	// RequirementClassificationChanged：含义变化。两类分类的重走 scope
	// 计算与机械执行完全一致，差别只在默认语义与 P1 源硬规则。
	RequirementClassificationChanged = "CHANGED"

	// requirement 决定 choice id 的封闭两值（与 REVIEW_ROUND_GRANT 的
	// grant/decline 同理的固定项锚定）：abort 放弃变更（不得携载荷），
	// proceed 确认变更包（必携 typed 载荷）。
	requirementProceedOption = "proceed"
	requirementAbortOption   = "abort"
)

// RequirementRevisionOptions offers the user both answers to a requirement revision.
func RequirementRevisionOptions() []AskOption {
	return []AskOption{{ID: requirementProceedOption, Label: "确认修订后的需求"}, {ID: requirementAbortOption, Label: "保留当前需求"}}
}

// RequirementRevisionPending directs the controller to the requirement revision already open.
func RequirementRevisionPending(requestID string) string {
	return "需求修订已有待办 " + requestID + "，请用 drive 处理它交回的对应工作项"
}

// requirementScopeItems 是 DecidedScope 的封闭重走项集合（固定顺序，前两
// 项即 review.Action 的持久化值）。
var requirementScopeItems = []string{
	string(review.ProductReview),
	string(review.StartReadiness),
	"topology",
	"route",
}

// validRequirementSource 报告来源是否属于决定包可用的封闭来源集合。
func validRequirementSource(source string) bool {
	switch source {
	case RequirementSourceUserInitiated, RequirementSourceReviewFindingP2, RequirementSourceReviewFindingP1, RequirementSourceReset:
		return true
	}
	return false
}

// validRequirementClassification 报告分类是否属于决定包可用的封闭两值。
func validRequirementClassification(classification string) bool {
	return classification == RequirementClassificationPreserved || classification == RequirementClassificationChanged
}

// ---- 事件 schema（无状态形状校验，由 Event.Validate 调用） ----

// validateRequirementPackage 校验变更包的形状：候选 revision、delta 指纹
// 与影响预览指纹非空；来源与分类封闭；发现项驱动的来源必携 finding
// digest，用户主动发起必空。来源↔分类↔真实裁决的对照与账目绑定在接纳
// 层执行。
func validateRequirementPackage(pkg *RequirementDecisionPackage) error {
	if strings.TrimSpace(pkg.CandidateRevision) == "" {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "requirement decision requires the candidate revision binding"}
	}
	if strings.TrimSpace(pkg.DeltaDigest) == "" {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "requirement decision requires the review-delta digest binding"}
	}
	if strings.TrimSpace(pkg.ImpactDigest) == "" {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "requirement decision requires the impact-preview digest binding"}
	}
	if !validRequirementSource(pkg.Source) {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("requirement decision source %q invalid (closed set: USER_INITIATED, REVIEW_FINDING_P2, REVIEW_FINDING_P1, RESET)", pkg.Source)}
	}
	if !validRequirementClassification(pkg.Classification) {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("requirement decision classification %q invalid (closed set: PRESERVED, CHANGED)", pkg.Classification)}
	}
	findingBound := len(pkg.FindingDigests) != 0
	if pkg.Source == RequirementSourceUserInitiated && findingBound {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "a user-initiated requirement decision cannot bind a review finding digest"}
	}
	if pkg.Source != RequirementSourceUserInitiated && pkg.Source != RequirementSourceReset && !findingBound && pkg.PlanChanged == nil {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "a finding-driven requirement decision must bind its finding digest"}
	}
	if pkg.Intake != nil && (pkg.Intake.RequirementRevision != strings.TrimPrefix(pkg.CandidateRevision, "sha256:") || pkg.Intake.Digest == "") {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "requirement package material does not bind its candidate revision"}
	}
	return validateWorkDecisionShape(pkg.WorkDecisions)
}

// validateRequirementDecisionPayload validates the original package and base;
// the user's note is optional. Equal requirement text needs an intake for stateful material
// comparison, except reset or explicit plan reconfirmation.
func validateRequirementDecisionPayload(payload *RequirementDecisionPayload) error {
	if strings.TrimSpace(payload.BaseRevision) == "" {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "requirement decision requires the base revision it is decided against"}
	}
	replan := planReconfirmation(payload.Source, payload.Classification, requirementRedoScope(payload.RequirementDecisionPackage))
	if payload.CandidateRevision == payload.BaseRevision && payload.Source != RequirementSourceReset && !replan && payload.Intake == nil {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "requirement decision candidate revision must differ from its base"}
	}
	pkg := payload.RequirementDecisionPackage
	return validateRequirementPackage(&pkg)
}

// ---- 权威 revision 读取与修订屏障 ----

// RequirementRevision reads the latest local confirmation. A child's initial
// authority is its inherited binding; its intake remains the original receipt.
func (s *State) RequirementRevision() string {
	if n := len(s.RequirementRevisions); n > 0 && (s.SliceChild == nil || n > 1) {
		return s.RequirementRevisions[n-1].Revision
	}
	return s.initialRequirementRevision()
}

func (s *State) initialRequirementRevision() string {
	if s.SliceChild != nil {
		return s.SliceChild.RequirementRevision
	}
	if s.IntakeConfirmationReceipt == nil {
		return ""
	}
	return s.IntakeConfirmationReceipt.RequirementRevision
}

// CurrentIntakeConfirmation reads the latest local material confirmation,
// then the creation binding for a child or the initial intake for a top-level run.
// The initial intake remains the immutable start confirmation.
func (s *State) CurrentIntakeConfirmation() *IntakeConfirmationReceipt {
	for i := len(s.RequirementRevisions) - 1; i >= 0; i-- {
		if receipt := s.RequirementRevisions[i].Intake; receipt != nil {
			return receipt
		}
	}
	return s.initialIntakeConfirmation()
}

func (s *State) initialIntakeConfirmation() *IntakeConfirmationReceipt {
	if s.SliceChild != nil && s.SliceChild.InheritedIntake != nil {
		return s.SliceChild.InheritedIntake
	}
	return s.IntakeConfirmationReceipt
}

// intakeConfirmationForWork reads the exact confirmation epoch retained by
// signed work. A retry's issue time cannot select a newer confirmation.
func (s *State) intakeConfirmationForWork(b WorkBinding) *IntakeConfirmationReceipt {
	var issued uint64
	for action, binding := range s.DispatchBindings {
		if binding == b && s.DispatchIssueRevisions[action] > issued {
			issued = s.DispatchIssueRevisions[action]
		}
	}
	if issued == 0 {
		return nil
	}
	if b.Generation == 0 && b.RequirementRevision == s.initialRequirementRevision() {
		return s.initialIntakeConfirmation()
	}
	for _, entry := range s.RequirementRevisions {
		if entry.StateRevision == b.Generation && entry.Revision == b.RequirementRevision && entry.StateRevision < issued {
			return entry.Intake
		}
	}
	for id, decision := range s.Decisions {
		if decision.Continuation == nil || decision.Continuation.AppliedRevision != b.Generation || s.PendingAsks[id].Continuation.RequirementRevision != b.RequirementRevision {
			continue
		}
		confirmation := s.initialIntakeConfirmation()
		for _, entry := range s.RequirementRevisions {
			if entry.StateRevision <= b.Generation && entry.Intake != nil {
				confirmation = entry.Intake
			}
		}
		return confirmation
	}
	return nil
}

// requirementRevisionAt keeps historical work bound to its local issue time.
func (s *State) requirementRevisionAt(stateRevision uint64) string {
	revision := s.initialRequirementRevision()
	for i, entry := range s.RequirementRevisions {
		if (s.SliceChild == nil || i > 0) && entry.StateRevision <= stateRevision {
			revision = entry.Revision
		}
	}
	return revision
}

func (s *State) requirementGeneration() uint64 {
	// Initial intake registration records the authorization already supplied at Start.
	var generation uint64
	for _, entry := range s.RequirementRevisions {
		if entry.Source != RequirementSourceIntake && entry.StateRevision > generation {
			generation = entry.StateRevision
		}
	}
	for id, decision := range s.Decisions {
		if decision.Continuation != nil && decision.Continuation.AppliedRevision > generation && decision.Continuation.changesExecutionEpoch(s.PendingAsks[id].Continuation.To) {
			generation = decision.Continuation.AppliedRevision
		}
	}
	return generation
}

// bindRequirementPackage updates only the pending Ask. The barrier remains
// active; no revision, carry decision or task disposition is executed here.
func (e *Engine) bindRequirementPackage(state *State, ev Event, revision, nextRevision uint64) (Acceptance, *State, bool, error) {
	requestID := string(ev.Request.Request)
	ask, exists := state.PendingAsks[requestID]
	if !exists || ask.Control != ControlRequestRequirementChange {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeUnknownRequest, Detail: "requirement package update must name an existing requirement Ask"}
	}
	if _, err := e.Snapshot(revision, state).Freshness(ev.Request.Request); err != nil {
		return Acceptance{}, nil, false, err
	}
	if ev.Request.Token != freshnessToken(revision, ev.Request.Request) {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeStaleFreshness, Detail: "requirement package update token is stale"}
	}
	if err := state.validateRequirementRedoScope(*ev.Request.Package); err != nil {
		return Acceptance{}, nil, false, err
	}
	if err := e.validateRequirementWork(state, ev.Request.Package.WorkDecisions, true); err != nil {
		return Acceptance{}, nil, false, err
	}
	ask.Package = ev.Request.Package
	state.PendingAsks[requestID] = ask
	return Acceptance{EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED", Revision: nextRevision,
		RequestID: requestID, FreshnessToken: freshnessToken(nextRevision, ev.Request.Request)}, state, true, nil
}

// requirementChangePending 报告修订屏障是否在位：存在未决的
// REQUEST_REQUIREMENT_CHANGE Ask。
func (s *State) requirementChangePending() bool {
	if s.abortRequested() {
		return false
	}
	if s.SliceChild != nil && s.SliceChild.ParentChange != nil && s.SliceChild.ParentChange.Pending {
		return true
	}
	if s.resetPending() {
		return true
	}
	for _, ask := range s.PendingAsks {
		if ask.Control == ControlRequestRequirementChange && s.PendingAskCurrent(ask, nil) {
			return true
		}
	}
	return false
}

// revisionUnprepared reports a pending requirement revision whose package is
// still to be written, so the findings it carries out may change.
func (s *State) revisionUnprepared() bool {
	for _, ask := range s.PendingAsks {
		if ask.Control == ControlRequestRequirementChange && ask.Package == nil && s.PendingAskCurrent(ask, nil) {
			return true
		}
	}
	return false
}

// errWriteBarrier 是权威写入口共用的屏障闸判定（FA 单一判定函数）：屏
// 障在位时返回可区分拒绝，不在位返回 nil。一切 API 头部闸（签发、恢复、
// 对账、host intent）与提交路径的挂起判定共用 requirementChangePending
// 这一个事实源。
func (s *State) errWriteBarrier(entry string) error {
	if !s.requirementChangePending() {
		return nil
	}
	return &RejectedError{
		Code:   CodeChangeBarrierActive,
		Detail: fmt.Sprintf("%s is frozen while a requirement change ask is pending", entry),
	}
}

// requirementChangeSourcePrefix 标识重走失效的授权来源（后接 requestID）。
const requirementChangeSourcePrefix = "requirement-change:"

// ---- 修订屏障的单一处置表 ----

// errRequirementResultQuarantined 是处置表对 WORKER_RESULT 的哨兵：区别于 nil（照常
// 接纳）与拒绝错误，表示进入持久隔离账。
var errRequirementResultQuarantined = errors.New("requirement result quarantined")

// admitInCurrentState 是修订屏障在位时的单一处置表：一切 admit 分支与
// HostAction intent 落账都经它，不存在表外的屏障检查。
//
//	照常接纳：观察类（lifecycle/task-progress/operator observation）、在途
//	          回执（spawn/HostAction，可到 terminal）、Ask 创建（惰性，其
//	          DECIDE 另经表）、修订尚无修订包时的审查意见改判、需求变化
//	          自身的 REQUEST/DECIDE、RESET/ABORT。
//	持久隔离：WORKER_RESULT（在途计算结果，屏障解除边界上原子重分类）。
//	拒绝    ：其余一切 DECIDE（拓扑/路线/审查决定/grant/恢复）、其余意见改判与新的
//	          HostAction intent（停止新的权威写入）。
//
// hostActionIntent=true 表示 Submit 之外的 HostAction intent 落账路径
// （Event 为零值）。
func (s *State) admitInCurrentState(ev Event, hostActionIntent bool) error {
	if hostActionIntent {
		return &RejectedError{
			Code:   CodeChangeBarrierActive,
			Detail: "host action intents are frozen while a requirement change ask is pending",
		}
	}
	switch ev.Kind {
	case KindOperatorObservation, KindExecutionObservation, KindHostActionReceipt:
		return nil
	case KindRequestControl:
		if ev.Request.Control != ControlReviewFindingDecision || s.revisionUnprepared() {
			return nil
		}
		return &RejectedError{
			Code:   CodeChangeBarrierActive,
			Detail: "the pending revision already has its package; findings keep their disposition until it is decided",
		}
	case KindDecide:
		if ask, ok := s.PendingAsks[string(ev.Decide.Request)]; ok {
			switch ask.Control {
			case ControlRequestRequirementChange, ControlReset, ControlAbort:
				return nil
			}
			return &RejectedError{
				Code:   CodeChangeBarrierActive,
				Detail: fmt.Sprintf("deciding %s is frozen while a requirement change ask is pending", ask.Control),
			}
		}
		return &RejectedError{
			Code:   CodeChangeBarrierActive,
			Detail: fmt.Sprintf("decide on request %q is frozen while a requirement change ask is pending", ev.Decide.Request),
		}
	case KindWorkerResult:
		return errRequirementResultQuarantined
	}
	return &RejectedError{
		Code:   CodeChangeBarrierActive,
		Detail: fmt.Sprintf("event kind %s is frozen while a requirement change ask is pending", ev.Kind),
	}
}

// quarantineWorkerResult 把屏障期的 worker result 原子落入持久隔离账
// （按 eventID，事件同时进台账防重放）：不推进、不入 Results，接纳回执
// Status=QUARANTINED。摘要与正常接纳路径同源（resultPayloadDigest，不含
// 事件 ID）——重分类与事后重发都按结果级身份判幂等/冲突。重分类发生在
// 需求决定落账的同一事务内（replayQuarantinedResults），进程重启不丢失。
func (e *Engine) quarantineWorkerResult(state *State, ev Event, nextRevision uint64) (Acceptance, *State, bool, error) {
	if _, _, err := state.workerResultExecution(ev.Result); err != nil {
		return Acceptance{}, nil, false, err
	}
	state.QuarantinedResults[string(ev.ID)] = workerResultRecord(ev.Result)
	return Acceptance{
		EventID: string(ev.ID), Kind: string(ev.Kind), Status: "QUARANTINED",
		Revision: nextRevision, ActionID: ev.Result.ActionID,
	}, state, true, nil
}

// requirementReleaseRequests identifies the latest requirement decisions after
// the result was held. A compound decision releases its requests atomically.
func (s *State) requirementReleaseRequests(heldRevision uint64) []string {
	var requests []string
	var latest uint64
	for _, decision := range s.Decisions {
		if decision.Control != ControlRequestRequirementChange || decision.Revision <= heldRevision || decision.Revision < latest {
			continue
		}
		if decision.Revision > latest {
			requests = requests[:0]
			latest = decision.Revision
		}
		requests = append(requests, decision.RequestID)
	}
	slices.Sort(requests)
	return requests
}

// replayQuarantinedResults 在需求决定的屏障解除（最后一个未决 Ask 解决）
// 的同一事务内逐条原子重分类隔离账（§7.2 第 4 项的恢复侧）：每条记录经与
// Submit 完全相同的接纳核心重放——未勾选 series 的审查证据按 carry 语义
// 携原 revision 接纳并留痕；顺序门未开的记录回暂存挂起（回执已在账，
// 开门迁移点补配对）；其余失败经快照恢复只落该条的 obsolete＋留痕（零
// 半套账目），其余记录照常继续。重放按 eventID 排序保持确定性，原接纳
// 核心实际产生的补位签发由事务收尾合并返回。
func (e *Engine) replayQuarantinedResults(state *State, nextRevision uint64, input Observation) []string {
	if len(state.QuarantinedResults) == 0 {
		return nil
	}
	var refills []string
	var confirmed ConfirmedRevision
	if len(state.RequirementRevisions) > 1 {
		confirmed = state.RequirementRevisions[len(state.RequirementRevisions)-1]
	}
	eventIDs := make([]string, 0, len(state.QuarantinedResults))
	for eventID := range state.QuarantinedResults {
		eventIDs = append(eventIDs, eventID)
	}
	slices.Sort(eventIDs)
	for _, eventID := range eventIDs {
		record := state.QuarantinedResults[eventID]
		delete(state.QuarantinedResults, eventID)
		snapshot, cloneErr := cloneState(state)
		var acceptance Acceptance
		var admitErr error
		if cloneErr == nil {
			acceptance, _, admitErr = e.admitWorkerResultRecord(state, record.ActionID, workerResultPayloadOf(record), eventID, confirmed.RequestID, nextRevision, nextRevision, input)
		}
		if cloneErr != nil || admitErr != nil {
			if snapshot != nil {
				*state = *snapshot
			}
			if errors.Is(admitErr, errFactRequired) {
				return refills
			}
			if isSequenceGate(admitErr) {
				// 顺序门未开：回暂存挂起（回执已在账），开门迁移点补配对
				//——不作废。
				state.StagedResults[resultExecutionKey(record)] = record
				state.appendRecovery(RecoveryRecord{
					ActionID: record.ActionID,
					Detail:   "quarantined result returned to staging; pairing stays suspended until the product-review conclusion re-passes",
					Revision: nextRevision,
				})
				continue
			}
			state.archiveObsoleteResult(record)
			state.appendRecovery(RecoveryRecord{
				ActionID: record.ActionID,
				Detail:   fmt.Sprintf("quarantined result could not be readmitted after the requirement barrier lifted: %v", errors.Join(cloneErr, admitErr)),
				Revision: nextRevision,
			})
			continue
		}
		refills = append(refills, acceptance.Refill...)
		if acceptance.Status == "ACCEPTED" && confirmed.RequestID != "" && record.Review != nil && record.Review.RequirementRevision != state.RequirementRevision() {
			// carry 留痕携原 revision 与用户理由（理由落在确认账目条目上，
			// 放弃路径无账目即不携）。
			state.appendRecovery(RecoveryRecord{
				ActionID: record.ActionID,
				Detail: fmt.Sprintf("carried by requirement decision %s (%s): %s evidence bound to confirmed revision %q admitted unchanged",
					confirmed.RequestID, confirmed.Reason, record.Review.Action, record.Review.RequirementRevision),
				Revision: nextRevision,
			})
		}
	}
	return refills
}

// cloneState 深拷贝整个 state（重放的逐条原子性：单条失败恢复到该条重放
// 之前的完整快照）。state 本身就是 JSON 权威编码，往返即深拷贝；错误视
// 为不可重放。
func cloneState(state *State) (*State, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	out := &State{}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, err
	}
	out.routingReleasedCapacity = state.routingReleasedCapacity
	out.OperatorFacts = slices.Clone(state.OperatorFacts)
	out.ControlRequests = slices.Clone(state.ControlRequests)
	out.Suspended = state.Suspended
	out.RequiredTasks = maps.Clone(state.RequiredTasks)
	for step, tasks := range out.RequiredTasks {
		out.RequiredTasks[step] = slices.Clone(tasks)
	}

	return out, nil
}

// retireReviewDispatch withdraws the superseded review and preserves its live
// execution for exact termination. FreshOwed owns its new review obligation.
func (s *State) retireReviewDispatch(actionID string, mark review.Action, requestID string, nextRevision uint64) error {
	detail := fmt.Sprintf("the %s-series dispatch was superseded by the redo declared in requirement decision %s", mark, requestID)
	s.archiveDispatchResults(actionID)
	if pending, attempt, live := s.workerActionTarget(actionID); live {
		s.recordObsoleteAction(pending, attempt, "", detail)
		s.appendRecovery(RecoveryRecord{
			ActionID: actionID, Task: pending.Task, AttemptID: pending.AttemptID,
			Action: RecoveryReconcile, RequestID: requestID, Detail: detail, Revision: nextRevision,
		})
		return nil
	}
	if retired, exists := s.ObsoleteActions[actionID]; exists {
		if ended, owed := s.EndedAttempts()[retired.Task]; owed && ended.ActionID == actionID {
			s.releaseAttempt(retired.Task, true)
			return s.terminalizeTask(retired.Task)
		}
		return nil
	}
	pending, known := s.retireAction(actionID, "", detail)
	if !known {
		return &RejectedError{Code: CodeUnknownAction, Detail: fmt.Sprintf("review dispatch %q is unknown", actionID)}
	}
	if err := s.terminalizeTask(pending.Task); err != nil {
		return err
	}
	s.appendRecovery(RecoveryRecord{
		ActionID: actionID, Task: pending.Task, AttemptID: pending.AttemptID,
		Action: RecoveryReconcile, RequestID: requestID, Detail: detail, Revision: nextRevision,
	})
	return nil
}

// ---- 决定的账目变换（DECIDE 接纳路径） ----

// admitRequirementDecision 在选项合法后执行需求变化控制的账目变换。
// choice id 封闭为 proceed/abort（固定项锚定）：abort 不得携载荷——放弃
// 即不登记；proceed 必携 typed 载荷且与 Ask 落账的确认包逐字段相等（Ask
// 即用户确认边界，包外内容不存在）。基线三方相等：载荷基线＝Ask 落账基
// 线＝当前权威 revision，任何不等即 Ask 过期（可区分拒绝、零状态、须在
// 新基线上重建）。前置校验全部通过后，同一事务内：登记 ConfirmedRevision
// → 机械执行 scope（两类分类一致：勾选的 series stale＋fresh floor、拓
// 扑/路线解绑、重走范围内已标记系列身份的派发退位）与逐项 WorkDecisions
// （REDO 保留旧证据并登记新任务义务；CARRY 精确绑定续用工作）。
func (e *Engine) admitRequirementDecision(state *State, ask PendingAsk, requestID string, decide *DecidePayload, nextRevision uint64, document string) error {
	if ask.Control != ControlRequestRequirementChange {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("control %s does not take a requirement decision payload", ask.Control)}
	}
	switch choice := string(decide.Choice); choice {
	case requirementAbortOption:
		if decide.Requirement != nil {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "aborting a requirement change cannot carry a decision payload"}
		}
		return nil
	case requirementProceedOption:
		if decide.Requirement == nil {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "proceeding with a requirement change requires the typed requirement payload"}
		}
	default:
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("requirement change choice %q invalid (closed set: proceed, abort)", choice)}
	}
	payload := decide.Requirement
	if err := state.validateRequirementRedoScope(payload.RequirementDecisionPackage); err != nil {
		return err
	}
	reject := func(detail string) error {
		return &RejectedError{Code: CodeRequirementDecisionRejected, Detail: detail}
	}
	// DECIDE 载荷必须与 Ask 落账的确认包逐字段相等——同一 Ask 不可
	// 登记不同于用户所见所确认的变更内容。
	if ask.Package == nil {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "the requirement change ask does not carry the confirmed package"}
	}
	if !sameRequirementPackage(payload.RequirementDecisionPackage, *ask.Package) {
		return reject(fmt.Sprintf("the decide payload does not match the package confirmed on ask %s (conflict)", requestID))
	}
	if state.IntakeReceipt == nil {
		return reject("requirement change requires the recorded intake receipt (the run has not started)")
	}
	// 基线三方相等：Ask 创建时的权威基线、载荷 CAS 基线与当前权威必须
	// 是同一 revision——任何后续确认都使旧 Ask 过期。
	if current := state.RequirementRevision(); ask.BaseRevision == "" || ask.BaseRevision != current || payload.BaseRevision != ask.BaseRevision || ask.BaseGeneration != state.requirementGeneration() {
		return &RejectedError{
			Code: CodeRequirementAskExpired,
			Detail: fmt.Sprintf("the requirement change ask %s is expired: it was raised at base %q, the decide carries %q, the current authoritative revision is %q; rebuild the ask on the current base",
				requestID, ask.BaseRevision, payload.BaseRevision, current),
		}
	}
	parentConfirmed := state.SliceChild != nil && state.SliceChild.ParentChange != nil && state.SliceChild.ParentChange.Confirmation != nil && state.SliceChild.ParentChange.Confirmation.RequestID == requestID && state.SliceChild.ParentChange.Confirmation.Revision == payload.CandidateRevision
	if payload.CandidateRevision == payload.BaseRevision && !parentConfirmed && payload.Source != RequirementSourceReset && !planReconfirmation(payload.Source, payload.Classification, requirementRedoScope(payload.RequirementDecisionPackage)) && payload.PlanChanged == nil && !requirementMaterialsChanged(state.CurrentIntakeConfirmation(), payload.Intake) {
		return reject("requirement confirmation must change its complete confirmed materials")
	}
	// 来源必须绑用户的 finding 处置（§7.1 的引擎强制）：
	//   - 未裁决（raw）的 finding 不能驱动任何修订来源——先处置再发起。
	//   - REVIEW_FINDING_P1 ⇔ 有效裁决 CONFIRM/RESEVERITIZE 且有效严重度
	//     P0/P1，且必须 CHANGED、重走范围包含 finding 所在 series——确认
	//     P0/P1 的新鲜复审义务，用户不可选 PRESERVED。
	//   - REVIEW_FINDING_P2 ⇔ 有效裁决 CONFIRM/RESEVERITIZE 且有效严重度
	//     P2/P3；分类按实际语义影响选择，CHANGED 仍保留该 finding 来源。
	//   - USER_INITIATED 不绑 finding，两种分类皆可。
	if payload.Source == RequirementSourceReset && (ask.ResetRequestID == "" || payload.ResetRequestID != ask.ResetRequestID) {
		return reject("reset confirmation must bind the accepted reset request")
	}
	if payload.Source != RequirementSourceUserInitiated && payload.Source != RequirementSourceReset && !parentConfirmed {
		blockingBound := false
		for _, digest := range payload.RequirementDecisionPackage.FindingDigests {
			_, decision, severity, found := review.FindingDecision(state.ReviewSeries, digest)
			if !found {
				return reject(fmt.Sprintf("requirement decision binds finding digest %q that no recorded review evidence contains", digest))
			}
			if decision != "CONFIRM" && decision != "RESEVERITIZE" {
				return reject(fmt.Sprintf("an unadjudicated finding (effective decision %q) cannot drive a requirement change; adjudicate the disposition first", decision))
			}
			if severity != "P0" && severity != "P1" {
				continue
			}
			blockingBound = true
			if payload.Source != RequirementSourceReviewFindingP1 {
				return reject("REVIEW_FINDING_P2 cannot label a confirmed blocking finding; declare the REVIEW_FINDING_P1 source (the CHANGED upgrade stays available there)")
			}
			if payload.Classification != RequirementClassificationChanged {
				return reject("a REVIEW_FINDING_P1 requirement decision must be classified CHANGED (a confirmed P0/P1 requires the fresh re-review)")
			}
		}
		if payload.Source == RequirementSourceReviewFindingP1 && !blockingBound {
			return reject("REVIEW_FINDING_P1 requires at least one confirmed blocking finding")
		}
	}
	if err := e.validateRequirementWork(state, payload.WorkDecisions, false); err != nil {
		return err
	}
	if payload.Source == RequirementSourceReset {
		d := state.Decisions[payload.ResetRequestID]
		if d.Reset == nil || !d.Reset.Applied || d.Reset.Confirmed {
			return reject("reset confirmation has no pending applied authority")
		}
		d.Reset.Confirmed = true
		state.Decisions[d.RequestID] = d
	}
	// The plan answers the proposal the user decided, before this revision
	// replaces the review that made it.
	if err := e.settleProposedPlan(state); err != nil {
		return err
	}
	if payload.PlanChanged != nil {
		if err := state.settleRevisedPlan(*payload.PlanChanged, document); err != nil {
			return err
		}
	}
	if state.SettledPlan != nil && state.redoesPlanProposal(payload.RequirementDecisionPackage) {
		state.SettledPlan.SourceAction = ""
	}
	// 两类含义分类共用范围校验与执行；P1 来源另须满足其所属审查的重审约束。
	scope := requirementRedoScope(payload.RequirementDecisionPackage)
	// 登记确认事实（新权威 revision）。
	state.RequirementRevisions = append(state.RequirementRevisions, ConfirmedRevision{
		Intake:   payload.Intake,
		Coverage: payload.Coverage,
		Children: payload.Children, Impact: payload.Impact, ResetRequestID: payload.ResetRequestID,
		Revision:       payload.CandidateRevision,
		DeltaDigest:    payload.DeltaDigest,
		BaseRevision:   payload.BaseRevision,
		Source:         payload.Source,
		Classification: payload.Classification,
		DecidedScope:   scope,
		WorkDecisions:  slices.Clone(payload.WorkDecisions),
		RequestID:      requestID,
		Reason:         payload.Reason,
		StateRevision:  nextRevision,
	})
	if state.RequirementGuarantee != nil {
		state.RequirementGuarantee.RequirementRevision = payload.CandidateRevision
		if receipt := state.CurrentIntakeConfirmation(); receipt != nil {
			state.RequirementGuarantee.SolutionRevision = receipt.SolutionRevision
		}
		state.RequirementGuarantee.ManifestDigest = ""
	}
	// 每条重走的审查系列只接纳本次决定之后的派发。开发主运行从已采纳计划绑定
	// 拓扑与路线，无开发的运行按绑定配置恢复路线，原合并职责和子计划按修订范围处置。
	source := requirementChangeSourcePrefix + requestID
	for _, redo := range []struct {
		action review.Action
		redo   bool
	}{{review.ProductReview, payload.RedoProductReview}, {review.StartReadiness, payload.RedoStartReadiness}} {
		if !redo.redo {
			continue
		}
		state.ReviewSeries = review.StaleSeries(state.ReviewSeries, redo.action, source, nextRevision)
		// The user's own change starts new review rounds; finding-driven
		// revisions stay within the review's original round limit.
		if payload.Source == RequirementSourceUserInitiated {
			state.ReviewSeries = review.RestartRounds(state.ReviewSeries, redo.action, nextRevision)
		}
	}
	if payload.RedoTopology {
		if state.SliceChild == nil && state.AcceptedPlan != nil && state.FlowNodeEnabled("development") && !state.mergeMaster() {
			state.Topology = nil
		}
		state.RouteConfirmed = false
	}
	if payload.RedoRoute && (state.SliceChild != nil || state.requiresNewPlan(payload.RequirementDecisionPackage)) {
		// 已签发义务保留原门绑定，当前路线按已采纳计划和配置恢复。
		state.RouteConfirmed = false
	}
	// Issuance owns series identity. Select affected live dispatches from that
	// fact before archiving their results, including unvalidated quarantine data.
	inScope := func(action review.Action) bool {
		return (action == review.ProductReview && payload.RedoProductReview) ||
			(action == review.StartReadiness && payload.RedoStartReadiness)
	}
	marked := map[string]review.Action{}
	state.eachSeriesLiveDispatch(func(actionID string, mark review.Action) { marked[actionID] = mark })
	for _, attempt := range state.EndedAttempts() {
		if mark := e.reviewSeriesOf(attempt.Task.Step); inScope(mark) {
			marked[attempt.ActionID] = mark
		}
	}
	pendingIDs := make([]string, 0, len(marked))
	for actionID := range marked {
		pendingIDs = append(pendingIDs, actionID)
	}
	slices.Sort(pendingIDs)
	for _, actionID := range pendingIDs {
		mark := marked[actionID]
		if !inScope(mark) || state.DispatchIssueRevisions[actionID] >= nextRevision {
			continue
		}
		if err := state.retireReviewDispatch(actionID, mark, requestID, nextRevision); err != nil {
			return err
		}
	}
	if err := e.applyWorkAuthorization(state, state.RequirementRevisions[len(state.RequirementRevisions)-1], ""); err != nil {
		return err
	}
	if document != "" {
		observation := &OperatorObservationPayload{Subject: payload.CandidateRevision, Validation: &ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: payload.CandidateRevision, Document: document}}
		if err := e.acceptRequirementObservation(state, observation.Validation); err != nil {
			return err
		}
		state.carryCaseBindings()
	}
	return nil
}

// ---- 账本完整性（加载/提交边界） ----

// verifyRequirementLedger preserves the original intake entry and validates
// each later local confirmation's base, scope and increasing state revision.
// A child starts its local base chain at the inherited binding, while its
// intake entry still matches its own original receipt and local receipt revision.
func verifyRequirementLedger(state *State) error {
	if len(state.RequirementRevisions) == 0 {
		return nil
	}
	fail := func(format string, args ...any) error {
		return &RejectedError{Code: CodeStateIntegrityInvalid, Detail: fmt.Sprintf("requirement revision ledger: %s", fmt.Sprintf(format, args...))}
	}
	intake := state.RequirementRevisions[0]
	if intake.Source != RequirementSourceIntake || intake.Classification != RequirementClassificationIntake ||
		intake.BaseRevision != "" || intake.DeltaDigest != "" || len(intake.DecidedScope) != 0 || intake.RequestID != "" {
		return fail("the first entry is not the intake-seeded initial fact")
	}
	if state.IntakeReceipt == nil ||
		intake.Revision != state.IntakeReceipt.Confirmation.RequirementRevision ||
		intake.StateRevision != state.IntakeReceipt.Revision {
		return fail("the initial entry does not match the recorded intake receipt")
	}
	previousRevision := intake.Revision
	if state.SliceChild != nil {
		previousRevision = state.SliceChild.RequirementRevision
	}
	previousState := intake.StateRevision
	previousIntake := state.initialIntakeConfirmation()
	for index, entry := range state.RequirementRevisions[1:] {
		if entry.BaseRevision != previousRevision {
			return fail("entry %d base revision %q breaks the confirmation chain (previous %q)", index+2, entry.BaseRevision, previousRevision)
		}
		if entry.Revision == "" || entry.Revision == entry.BaseRevision && state.SliceChild == nil && entry.Source != RequirementSourceReset && !planReconfirmation(entry.Source, entry.Classification, entry.DecidedScope) && state.planAnswer(entry) == nil && !requirementMaterialsChanged(previousIntake, entry.Intake) || entry.DeltaDigest == "" || entry.RequestID == "" {
			return fail("entry %d is missing its revision, delta, or ask binding", index+2)
		}
		if !validRequirementSource(entry.Source) || !validRequirementClassification(entry.Classification) {
			return fail("entry %d carries a forged source or classification", index+2)
		}
		if entry.Source == RequirementSourceReviewFindingP1 && entry.Classification != RequirementClassificationChanged {
			return fail("entry %d declares a confirmed P0/P1 source with a preserved classification", index+2)
		}
		seenScope := make(map[string]bool, len(entry.DecidedScope))
		for _, item := range entry.DecidedScope {
			if !slices.Contains(requirementScopeItems, item) || seenScope[item] {
				return fail("entry %d scope item %q is outside the closed redo set or repeated", index+2, item)
			}
			seenScope[item] = true
		}
		if entry.StateRevision <= previousState {
			return fail("entry %d state revision is not strictly increasing", index+2)
		}
		previousRevision = entry.Revision
		previousState = entry.StateRevision
		if entry.Intake != nil {
			previousIntake = entry.Intake
		}
	}
	return nil
}

// GuaranteeActivation is the finite requirement activation envelope. Validation
// owns all approved cases and execution records; they are never duplicated here.
type GuaranteeActivation struct {
	ActivationSource    string `json:"activationSource"`
	RequirementRevision string `json:"requirementRevision"`
	SolutionRevision    string `json:"solutionRevision"`
	ManifestDigest      string `json:"manifestDigest"`
}

func NewGuaranteeActivation(revision, solution string, document requirement.FrozenRequirementProjection) *GuaranteeActivation {
	return &GuaranteeActivation{ActivationSource: "EXPLICIT_REQUIREMENT_CONFIRMATION", RequirementRevision: revision, SolutionRevision: solution, ManifestDigest: digestOfCanonical(document.Requirements)}
}
func (s *State) GuaranteeActive() bool {
	return s.RequirementGuarantee != nil && s.RequirementGuarantee.RequirementRevision == s.RequirementRevision() && s.RequirementGuarantee.ManifestDigest != "" && s.RouteConfirmed && !s.routeHasNoQAModes() && !s.ValidationNotGuaranteed()
}

func requirementRedoScope(pkg RequirementDecisionPackage) []string {
	var scope []string
	if pkg.RedoProductReview {
		scope = append(scope, string(review.ProductReview))
	}
	if pkg.RedoStartReadiness {
		scope = append(scope, string(review.StartReadiness))
	}
	if pkg.RedoTopology {
		scope = append(scope, "topology")
	}
	if pkg.RedoRoute {
		scope = append(scope, "route")
	}

	return scope
}

func (s *State) validateRequirementRedoScope(pkg RequirementDecisionPackage) error {
	if err := s.ValidateRequirementFindingScope(&pkg); err != nil {
		return err
	}
	if pkg.RedoProductReview && !s.FlowNodeEnabled(string(review.ProductReview)) {
		return validationError("requirement redo cannot enable disabled product-review")
	}
	if pkg.RedoStartReadiness && !s.FlowNodeEnabled(string(review.StartReadiness)) {
		return validationError("requirement redo cannot enable disabled start-readiness")
	}
	if pkg.Source == RequirementSourceReset {
		return nil
	}
	// Parent confirmations already carry the child's exact work and route
	// dispositions; the child applies that authority through the same handler.
	if s.SliceChild != nil && s.SliceChild.ParentChange != nil && s.SliceChild.ParentChange.Confirmation != nil && s.SliceChild.ParentChange.Confirmation.Revision == pkg.CandidateRevision {
		return nil
	}
	declared := requirementRedoScope(pkg)
	var missing []string
	for _, item := range s.RequiredRequirementRedo(pkg) {
		if !slices.Contains(declared, item) {
			missing = append(missing, item)
		}
	}
	if len(missing) != 0 {
		return &RejectedError{Code: CodeRequirementDecisionRejected, Detail: "this requirement revision must also redo " + strings.Join(missing, ", ") + "; prepare it again so the program includes every required item"}
	}
	return nil
}

func (s *State) advisoryRequirementPackage(pkg *RequirementDecisionPackage) bool {
	return pkg != nil && (pkg.Source == RequirementSourceReviewFindingP1 || pkg.Source == RequirementSourceReviewFindingP2) && slices.ContainsFunc(pkg.FindingDigests, func(digest string) bool {
		return review.AdvisoryOnlyFinding(s.ReviewSeries, digest)
	})
}

// ValidateRequirementFindingScope keeps record-only suggestions outside a
// finding-driven requirement revision.
func (s *State) ValidateRequirementFindingScope(pkg *RequirementDecisionPackage) error {
	if s.advisoryRequirementPackage(pkg) {
		return &RejectedError{Code: CodeRequirementDecisionRejected, Detail: "a review report with only P3 suggestions does not authorize a requirement revision"}
	}
	return nil
}

// RequiredRequirementRedo is the one redo rule shared by preparation and
// acceptance. A confirmed P0/P1 reruns its own review series. A changed meaning
// reruns the reviews still reading the previous one. A revision that needs a new
// plan refreshes an existing one: its technical review and generated plan, or
// the topology of a split master.
// A meaning-preserving revision keeps the confirmed route, topology and applicable passes.
func (s *State) RequiredRequirementRedo(pkg RequirementDecisionPackage) []string {
	required := map[string]bool{}
	for _, digest := range pkg.FindingDigests {
		if owner, found := review.BlockingAction(s.ReviewSeries, digest); found {
			required[string(owner)] = true
		}
	}
	_, proposed := s.readinessProposal()
	_, confirmed, _ := s.confirmedDevelopmentPlan()
	if s.requiresNewPlan(pkg) && (proposed != nil || confirmed != nil) {
		if s.mergeMaster() && (!pkg.RedoRoute || pkg.Classification == RequirementClassificationChanged) {
			required["topology"] = true
		} else {
			required["route"] = true
		}
		if s.FlowNodeEnabled(string(review.StartReadiness)) {
			required[string(review.StartReadiness)] = true
		}
	}
	if pkg.Classification == RequirementClassificationChanged {
		s.eachSeriesLiveDispatch(func(_ string, mark review.Action) { required[string(mark)] = true })
	}
	var items []string
	for _, item := range requirementScopeItems {
		if required[item] {
			items = append(items, item)
		}
	}
	return items
}

// requiresNewPlan reports a revision that has the plan proposed again: a changed
// meaning or an explicit plan redo with changes. A revision that carries out
// adopted findings together with its answer on the plan revises the plan itself;
// a confirmed P0/P1 still has it proposed again.
func (s *State) requiresNewPlan(pkg RequirementDecisionPackage) bool {
	if pkg.PlanChanged != nil && pkg.Source == RequirementSourceReviewFindingP2 && s.RequirementFindingsAdopted(&pkg) {
		return false
	}
	return pkg.Classification == RequirementClassificationChanged ||
		(pkg.RedoRoute || pkg.RedoTopology) && pkg.Impact != nil &&
			slices.ContainsFunc(pkg.Impact.ChangedItems, func(item string) bool { return strings.TrimSpace(item) != "" })
}

// redoesPlanProposal reports a revision after which the role proposing the plan
// runs again: the technical review, or without it the plan preparation.
func (s *State) redoesPlanProposal(pkg RequirementDecisionPackage) bool {
	if s.FlowNodeEnabled(string(review.StartReadiness)) {
		return pkg.RedoStartReadiness
	}
	return pkg.Source == RequirementSourceReset || (pkg.RedoRoute || pkg.RedoTopology) && s.requiresNewPlan(pkg)
}

func planReconfirmation(source, classification string, scope []string) bool {
	return source == RequirementSourceUserInitiated && classification == RequirementClassificationPreserved &&
		slices.Contains(scope, "route") && (len(scope) == 1 || len(scope) == 2 && slices.Contains(scope, string(review.StartReadiness)))
}

// requirementMaterialsChanged compares the confirmed file identities, not receipt metadata.
func requirementMaterialsChanged(base, candidate *IntakeConfirmationReceipt) bool {
	return base != nil && candidate != nil && (base.RequirementSource != candidate.RequirementSource || base.SolutionSource != candidate.SolutionSource || !slices.Equal(base.Artifacts, candidate.Artifacts))
}
