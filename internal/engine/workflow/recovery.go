package workflow

import (
	"fmt"
	"strconv"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
)

// RecoveryAction 是 engine 对已知失败或中断事实作出的封闭处置。它是
// 纯协议决定，不代表宿主已经执行了对应动作；真正的宿主动作仍须经过
// HostAction intent/receipt 协议。
type RecoveryAction string

const (
	RecoveryRetryEffect RecoveryAction = "RETRY_EFFECT"
	RecoveryAsk         RecoveryAction = "ASK"
	RecoveryReconcile   RecoveryAction = "RECONCILE"
	RecoveryWait        RecoveryAction = "WAIT"
	RecoveryFail        RecoveryAction = "FAIL"
	RecoveryOperator    RecoveryAction = "OPERATOR"
	RecoveryAgent       RecoveryAction = "AGENT"
)

// FailureRoute 是 failure-class 到 engine 处置边的机械映射。特别地，
// engine/adapter 故障只落在 engine 的恢复边，不会隐式变成 AGENT。
type FailureRoute struct {
	Class  definition.FailureClass
	Action RecoveryAction
}

// RouteFailure 返回封闭 failure-class 的唯一基础路由。
func RouteFailure(class definition.FailureClass) FailureRoute {
	switch class {
	case definition.FailureTransientEngine:
		return FailureRoute{Class: class, Action: RecoveryRetryEffect}
	case definition.FailureBusinessReject:
		return FailureRoute{Class: class, Action: RecoveryFail}
	case definition.FailureUserActionRequired:
		return FailureRoute{Class: class, Action: RecoveryAsk}
	case definition.FailureSideEffectUnknown:
		return FailureRoute{Class: class, Action: RecoveryReconcile}
	case definition.FailureInvariantViolation, definition.FailureBlockedBug:
		return FailureRoute{Class: class, Action: RecoveryFail}
	case definition.FailureAgentRecoverable:
		return FailureRoute{Class: class, Action: RecoveryAgent}
	default:
		return FailureRoute{Class: class, Action: RecoveryOperator}
	}
}

// RecoveryPlan carries the original recovery request identity. ASK exposes it
// for user decisions; automatic recovery uses it for its native host effect.
type RecoveryPlan struct {
	Class     definition.FailureClass
	Action    RecoveryAction
	RequestID string
	Options   []AskOption
	Detail    string
}

func (r FailureRoute) ActionDetail() string {
	if r.Action == RecoveryAgent {
		return "only explicit AGENT_RECOVERABLE_SEMANTIC_ERROR permits the agent edge"
	}
	if r.Class == definition.FailureInvariantViolation || r.Class == definition.FailureBlockedBug {
		return fmt.Sprintf("failure class %s is terminal; run diagnose and rebuild the definition before another execution", r.Class)
	}
	return fmt.Sprintf("failure class %s routes to %s", r.Class, r.Action)
}

// recordObsoleteAction preserves the issued execution until its stop is observed.
func (s *State) recordObsoleteAction(pending PendingAction, attempt Attempt, replacedBy, reason string) {
	obsolete := s.ObsoleteActions[pending.ActionID]
	obsolete.ActionID, obsolete.Task = pending.ActionID, pending.Task
	if pending.AttemptID != "" {
		obsolete.AttemptID = pending.AttemptID
	}
	if attempt.ActionID == pending.ActionID {
		obsolete.AttemptID = attempt.ID
	}
	if replacedBy != "" {
		obsolete.ReplacedBy = replacedBy
	}
	if obsolete.Reason == "" {
		obsolete.Reason = reason
	}
	s.ObsoleteActions[pending.ActionID] = obsolete
}

// retireAction removes an execution from current acceptance indexes while
// retaining its issued identity and received evidence.
func (s *State) retireAction(actionID, replacedBy, reason string) (PendingAction, bool) {
	pending, attempt, ok := s.workerActionTarget(actionID)
	if !ok {
		if _, obsolete := s.ObsoleteActions[actionID]; obsolete {
			return PendingAction{}, false
		}
		attempt, ok = s.AttemptForAction(actionID)
		if !ok {
			return PendingAction{}, false
		}
		pending = PendingAction{ActionID: actionID, Task: attempt.Task, Step: string(attempt.Step), AttemptID: attempt.ID}
	}
	if pending.AttemptID == "" && attempt.ActionID == actionID {
		pending.AttemptID = attempt.ID
	}
	s.releaseAttempt(pending.Task, false)
	s.discardStagedResults(actionID)
	if attempt.ID != "" && attempt.ExecutionStopped() {
		for i := range attempt.Executions {
			if attempt.Executions[i].RetiredReason == "" {
				attempt.Executions[i].RetiredReason = reason
			}
		}
		s.Attempts[attempt.ID] = attempt
	}
	s.recordObsoleteAction(pending, attempt, replacedBy, reason)
	if ended, awaiting := s.EndedAttempts()[pending.Task]; awaiting && ended.ActionID == actionID && ended.AwaitingResult {
		s.releaseAttempt(pending.Task, true)
	}
	return pending, true
}

// installReplacement installs a new Attempt for the same logical task. The
// task status remains the status of the current task projection; recovery
// replaces the execution instance, so it must not manufacture an illegal
// TERMINAL -> ISSUED runtime transition.
func (s *State) installReplacement(pending PendingAction, nextRevision uint64, bindings AttemptBindings, plan PlanIdentity, attempts, maxAttempts int) (Attempt, error) {
	if pending.Task == (TaskKey{}) {
		return Attempt{}, fmt.Errorf("protocol: replacement task is empty")
	}
	if _, exists := s.ActiveAttempts()[pending.Task]; exists {
		return Attempt{}, &RejectedError{Code: CodeDuplicateAction, Detail: fmt.Sprintf("task %s already has a current attempt", pending.Task.String())}
	}
	if !s.expectedContains(pending.Task) {
		s.Expected = append(s.Expected, pending.Task)
	}
	actionID := "retry:" + pending.ActionID + ":" + strconv.FormatUint(nextRevision, 10)
	attempt := Attempt{
		IssuedAction:     IssuedAction{ActionID: actionID, Task: pending.Task, Step: definition.StepID(pending.Step)},
		ID:               "att:" + pending.Task.String() + ":" + strconv.FormatUint(nextRevision, 10),
		Bindings:         bindings,
		ReviewSeries:     pending.ReviewSeries,
		Plan:             plan,
		BusinessFailures: attempts,
		MaxAttempts:      maxAttempts,
	}
	// 与 issueInto 同源的签发代数落账：重签发即新派发，floor 比对以它
	// 为准（终态清理不删）。
	s.DispatchIssueRevisions[actionID] = nextRevision
	s.storeAttempt(attempt, false)

	// 换新继承承载被换新旧派发的原授权槽：旧派发已退位不在途，其槽即干净
	// 的背书者身份；多槽时不抢别的干净槽。旧派发未绑定（容量自洽的签出不
	// 绑槽）时换新保持未绑定——换新不过闸，放行承诺随任务代际延续。
	if pending.ReviewSeries != "" {
		s.ReviewSeries = review.BindReplacementDispatch(s.ReviewSeries, s.RunID, pending.ReviewSeries, pending.ActionID, actionID)
	}
	return attempt, nil
}

// recoveryRequestID names the recovery Ask for an action at one revision.
func recoveryRequestID(action string, revision uint64) string {
	return "recover:" + action + ":" + strconv.FormatUint(revision, 10)
}

func (s *State) recordExecutionRecovery(record RecoveryRecord, ref ExecutionRef) {
	if record.Action == RecoveryAsk {
		if pending, ok := s.pendingAttemptRecovery(record.ActionID, ref.AttemptID); ok {
			record.RequestID = pending.RequestID
		} else {
			record.RequestID = recoveryRequestID(record.ActionID, record.Revision)
			s.PendingAsks[record.RequestID] = PendingAsk{RequestID: record.RequestID, Control: ControlRecovery, Execution: &ref,
				Options: []AskOption{{ID: "fresh", Label: "开始新执行", Default: true}, AbortOption()}}
		}
	}
	s.appendRecovery(record)
}

// HostActionObservation carries the native prefix of an effect being withdrawn.
type HostActionObservation struct {
	Promotion *PromotionObservation `json:"promotion,omitempty"`
	Resource  *ResourceObservation  `json:"resource,omitempty"`
}

func (o HostActionObservation) digest() string {
	if o.Promotion != nil && o.Resource == nil {
		return o.Promotion.Digest()
	}
	return digestOfCanonical(o)
}

// NativeWithdrawal specifies the observation needed before settling a native effect.
type NativeWithdrawal struct {
	Promotion              *PromotionParameters
	RequiresUnclaimedCheck bool
}

func (s *State) NativeWithdrawal(intent HostActionIntent, cd *definition.CompiledDefinition) (*NativeWithdrawal, error) {
	if intent.Adapter == nil || !nativeOperation(intent.Adapter.Operation) || intent.Adapter.Operation == "op.cleanup" {
		return nil, nil
	}
	_, hasReceipt := s.HostActionReceipts[intent.ActionID]
	withdrawal := NativeWithdrawal{RequiresUnclaimedCheck: !hasReceipt && intent.Adapter.Operation == "op.check" && !s.checkInputsCurrent(intent, cd, nil)}
	reset := s.resetPending()
	control := reset || s.abortRequested() || s.NodeContinuationWithdraws(intent)
	if !control && intent.Step == "children.workspace" && intent.Adapter.Operation == "op.workspace" {
		params, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
		if err != nil {
			return nil, err
		}
		control = s.ReplacedChildTarget(params.Resource.ID)
	}
	if !control && !withdrawal.RequiresUnclaimedCheck {
		return nil, nil
	}
	if err := s.errWriteBarrier("native effect withdrawal"); err != nil && !reset {
		return nil, err
	}
	if intent.Adapter.Operation == "op.candidate" {
		params, err := candidateParameters(intent)
		if err != nil {
			return nil, err
		}
		withdrawal.Promotion = params.Promotion
	}
	return &withdrawal, nil
}

// WithdrawNativeEffect settles an authorized withdrawal from its exact native
// prefix. Completed operations are admitted through their typed EXECUTED receipt.
func (e *Evaluation) WithdrawNativeEffect(actionID string, observation HostActionObservation) error {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	if _, settled := state.ReconciledEffects[actionID]; settled {
		return nil
	}
	intent, pending := state.PendingHostActions[actionID]
	if !pending || intent.Adapter == nil {
		return &RejectedError{Code: CodeUnknownAction, Detail: fmt.Sprintf("pending native effect %q does not exist", actionID)}
	}

	withdrawal, err := state.NativeWithdrawal(intent, e.cfg.Definition)
	if err != nil {
		return err
	}
	if withdrawal == nil {
		return validationError("native effect withdrawal lacks original control authority")
	}
	digest := observation.digest()
	if withdrawal.Promotion == nil {
		if observation.Resource == nil || observation.Promotion != nil || withdrawal.RequiresUnclaimedCheck != observation.Resource.CheckUnclaimed {
			return validationError("native effect withdrawal requires its original resource observation")
		}
		if err := state.validateResourceObservation(intent, *observation.Resource); err != nil {
			return err
		}
		status := "WITHDRAWN"
		if withdrawal.RequiresUnclaimedCheck {
			status = "SUPERSEDED"
		}
		state.retireNative(intent, status, digest, &observation, revision+1)
	} else {
		prefix := observation.Promotion
		if prefix == nil || observation.Resource != nil || prefix.Head == "" || prefix.Tree == "" || prefix.IndexTree == "" && prefix.PendingFingerprint == "" || !prefix.Clean && !prefix.StagedOnly {
			return validationError("promotion withdrawal requires the original intent and exact native observation")
		}
		chain, err := state.PromotionChain(intent)
		if err != nil {
			return err
		}
		for _, original := range chain {
			state.retireNative(original, "WITHDRAWN", digest, &observation, revision+1)
		}
	}

	_, err = e.commit(state, revision)
	return err
}

func (s *State) appendRecovery(record RecoveryRecord) {
	s.RecoveryRecords = append(s.RecoveryRecords, record)
}
