package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/settings"
)

// Config binds the workflow definition and its business evaluation inputs.
// Native execution and cost observations arrive as values from the application.
type Config struct {
	FlowSelection        *FlowSelection
	Settings             *settings.Effective
	RequirementGuarantee *GuaranteeActivation
	VCSName              string
	NativeHandle         vcs.WorkspaceHandle
	NativeRoot           string
	Definition           *definition.CompiledDefinition
	Registry             *definition.Registry
	Capacity             int
	Envelope             definition.RunEnvelope
	InternalSteps        map[definition.HandlerID]InternalStep
}

// Engine evaluates the workflow definition and the current run facts.
type Engine struct {
	cfg              Config
	observation      *Observation
	sourceFacts      Facts
	definitionDigest string
	// Configuration samples are local to an operation, like observation.
	configuration *configurationEvaluation
	requiredFact  FactRequest
}

// New validates the workflow configuration and binds the definition.
func New(cfg Config) (*Engine, error) {
	if cfg.Definition == nil {
		return nil, fmt.Errorf("protocol: config Definition is required")
	}
	if cfg.Registry == nil {
		return nil, fmt.Errorf("protocol: config Registry is required")
	}
	if cfg.Capacity < 0 {
		return nil, fmt.Errorf("protocol: config Capacity %d invalid", cfg.Capacity)
	}
	if err := settings.ValidateFlowSelection(cfg.FlowSelection); err != nil {
		return nil, err
	}
	if err := ValidateDefinitionConditions(cfg.Definition); err != nil {
		return nil, err
	}
	bindings, err := bindInternalSteps(cfg.Definition, cfg.Registry, cfg.InternalSteps)
	if err != nil {
		return nil, err
	}
	cfg.InternalSteps = bindings
	definitionBytes, err := definition.Encode(cfg.Definition)
	if err != nil {
		return nil, err
	}
	return &Engine{cfg: cfg, definitionDigest: definition.Digest(definitionBytes)}, nil
}

// Evaluation owns a snapshot for one operation. Any changed state is proposed
// as a candidate for the application to commit.
type Evaluation struct {
	*Engine
	before       Snapshot
	candidate    *Commit
	messageClaim string
}

type Commit struct {
	ExpectedRevision uint64
	State            *State
}

func (e *Engine) Begin(before Snapshot, input Observation) *Evaluation {
	local := e.observing(input)
	if before.State != nil {
		local.assessConfigurationRead(before.State)
	}
	return &Evaluation{Engine: local, before: before}
}

func (e *Evaluation) Candidate() *Commit {
	if e.requiredFact.Kind != 0 {
		return nil
	}
	return e.candidate
}

func (e *Evaluation) RequiredFact() FactRequest {
	return e.requiredFact
}

func EncodeState(state *State) ([]byte, error) {
	return canonicalJSON(state)
}

func (e *Engine) DecodeState(data []byte) (*State, error) {
	var state State
	if err := state.UnmarshalJSON(data); err != nil {
		return nil, fmt.Errorf("protocol: decode engine state: %w", err)
	}
	if err := e.ValidateState(&state); err != nil {
		return nil, err
	}
	return &state, nil
}

// ValidateState verifies decoded authority and restores its derived dispositions.
func (e *Engine) ValidateState(state *State) error {
	if state == nil {
		return fmt.Errorf("protocol: engine state is missing")
	}
	if err := e.validateDefinitionBindings(state); err != nil {
		return err
	}
	// 加载边界与提交边界共用同一完整性校验：篡改的审查账本或越门的
	// phase 在读取侧即可区分拒绝。
	if err := verifyReviewIntegrity(state); err != nil {
		return err
	}
	if err := state.verifyValidationRoundLimits(e.cfg.Definition); err != nil {
		return &RejectedError{Code: CodeStateIntegrityInvalid, Detail: err.Error()}
	}
	if err := state.verifySliceReceipt(); err != nil {
		return err
	}
	// 额度投影同一加载边界重算比对：持久投影与事实重算不一致（篡改投影或
	// 改写 basis 事实）＝BLOCKED_BUG，拒绝读取。
	if err := e.verifyGuardBudget(state); err != nil {
		return err
	}
	return nil
}

func ValidateRunInitialization(view *PlanningState, provider string) error {
	if view == nil {
		return fmt.Errorf("protocol: init: nil view")
	}
	if provider == "" {
		return fmt.Errorf("protocol: init: provider binding is required")
	}
	return nil
}

// InitWithMetadata 落盘初始权威状态（revision 1），在同一次写入绑定
// provider、run 身份、受理确认与初始 snapshot。provider 必须非空；
// 后续事件与回执按该身份精确配对。已存在状态时拒绝且零变化。
// sliceStart 非 nil 时，child 继承事实与拓扑一并落账。
func (e *Evaluation) InitWithMetadata(view *PlanningState, provider string, runID string, confirmation *IntakeConfirmationReceipt, baseSnapshot, initialSnapshot string, sliceStart *SliceRunStart) error {
	if err := ValidateRunInitialization(view, provider); err != nil {
		return err
	}
	if e.before.State != nil {
		return &RejectedError{Code: CodeAlreadyInitialized, Detail: "engine state already exists"}
	}
	state := NewState(*view)
	if e.cfg.FlowSelection != nil {
		state.FlowSelection = &FlowSelection{Disabled: slices.Clone(e.cfg.FlowSelection.Disabled)}
	}
	state.RunProvider = provider
	state.StartedAt = e.observation.At.UTC().Format(time.RFC3339Nano)
	configuration := settings.DefaultConfiguration()
	configuration.FlowSelection = state.FlowSelection
	if e.cfg.Settings != nil {
		// The selected suite becomes the initial applied snapshot; the run keeps
		// only its binding name and frozen global values.
		frozen := *e.cfg.Settings
		configuration = frozen.Configuration
		frozen.Configuration, frozen.ConfigurationSource = settings.Configuration{}, ""
		state.Settings = &frozen
	}
	preview := &NodeContinuationPreview{To: BusinessNode{ID: "configuration", Kind: "configuration"}, StateRevision: 1}
	state.AppliedConfigurations = []AppliedConfiguration{{Revision: 1, Configuration: settings.CloneConfiguration(configuration), Preview: preview, Effect: &NodeContinuationDecision{Reason: "Initial bound configuration"}}}
	state.RunID = runID
	state.ReviewSeries = review.NewSetWithLimits(configuration.RoundLimit("product-review"), configuration.RoundLimit("tech-review"), 1)
	state.BaseSnapshot = baseSnapshot
	state.InitialSnapshot = initialSnapshot
	state.NativeRoot = e.cfg.NativeRoot
	state.VCSName = e.cfg.VCSName
	state.NativeHandle = e.cfg.NativeHandle
	state.IntakeConfirmationReceipt = confirmation
	state.RequirementGuarantee = e.cfg.RequirementGuarantee
	if sliceStart != nil {
		if err := settings.ValidateFlowSelection(sliceStart.FlowSelection); err != nil {
			return err
		}
		state.FlowSelection = nil
		if sliceStart.FlowSelection != nil {
			state.FlowSelection = &FlowSelection{Disabled: slices.Clone(sliceStart.FlowSelection.Disabled)}
		}
		binding := sliceStart.Binding
		state.SliceChild = &binding
		state.RouteConfirmed = sliceStart.Plan != nil
		if sliceStart.Plan != nil {
			state.acceptDevelopmentPlan(sliceStart.Plan, "")
		}
		topology := copyTopology(sliceStart.Topology)
		state.Topology = &topology
		if e.cfg.Settings == nil {
			state.AppliedConfigurations[0].Configuration.FlowSelection = state.FlowSelection
		}
	}
	if len(state.AppliedConfigurations) != 0 {
		entry := &state.AppliedConfigurations[0]
		entry.Preview.RequirementRevision = state.RequirementRevision()
		entry.Preview.FromPhase = state.Phase
		entry.Preview.Digest = entry.Preview.CanonicalDigest()
		entry.Effect.PreviewDigest = entry.Preview.Digest
		entry.Effect.AppliedRevision = 1
		gates, err := e.configurationGates(state)
		if err != nil {
			return err
		}
		state.selectConfiguration(entry.Configuration, gates)
		entry.SelectedGates = slices.Clone(state.SelectedGates)
	}
	_, err := e.commit(state, 0)
	return err
}

// RecordIntakeReceipt persists the first-drive receipt exactly once.  A
// matching existing receipt is idempotent; a different receipt is rejected so
// a run can never acquire a second or altered intake confirmation.
func (e *Evaluation) RecordIntakeReceipt(receipt IntakeReceipt) (uint64, error) {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return 0, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	if state.IntakeReceipt != nil {
		if !sameIntakeReceipt(*state.IntakeReceipt, receipt) {
			return 0, &RejectedError{Code: CodeDuplicateEventMismatch, Detail: "intake receipt already recorded with different digest"}
		}
		return revision, nil
	}
	if state.IntakeConfirmationReceipt == nil || !sameIntakeConfirmation(*state.IntakeConfirmationReceipt, receipt.Confirmation) {
		return 0, &RejectedError{Code: CodeEventSchemaInvalid, Detail: "intake receipt does not match start confirmation"}
	}
	receipt.Revision = revision + 1
	state.IntakeReceipt = &receipt
	return e.commit(state, revision)
}

func sameIntakeConfirmation(a, b IntakeConfirmationReceipt) bool {
	return a.Source == b.Source && a.Authority == b.Authority && a.Transport == b.Transport &&
		a.RequirementSource == b.RequirementSource && a.SolutionSource == b.SolutionSource &&
		a.RequirementRevision == b.RequirementRevision && a.SolutionRevision == b.SolutionRevision &&
		a.SolutionDigest == b.SolutionDigest && slices.Equal(a.Artifacts, b.Artifacts)
}

func sameIntakeReceipt(a, b IntakeReceipt) bool {
	return a.IntakeDigest == b.IntakeDigest && sameIntakeConfirmation(a.Confirmation, b.Confirmation)
}

// commit prepares the state and all business consequences for one submission.
func (e *Evaluation) commit(state *State, expectedRevision uint64) (uint64, error) {
	revision, _, err := e.commitEffects(state, expectedRevision, nil, nil)
	return revision, err
}

// commitEffects runs the common epilogue and records any event receipt in the
// same candidate as its state changes.
func (e *Evaluation) commitEffects(state *State, expectedRevision uint64, event *EventRecord, decisions []DecidePayload) (uint64, []string, error) {
	input := *e.observation
	if _, err := e.admitObservedFacts(state, expectedRevision+1); err != nil {
		return 0, nil, err
	}
	refill, err := e.transactionEpilogue(state, expectedRevision+1, input, event, decisions)
	if err != nil {
		return 0, nil, err
	}
	state.retireTaskMessages()
	if err := e.refreshGuardBudget(state); err != nil {
		return 0, nil, err
	}
	rebindValidationAsks(state, expectedRevision+1, e.cfg.Definition)
	if err := state.advanceReviewPhases(); err != nil {
		return 0, nil, err
	}
	if err := verifyReviewIntegrity(state); err != nil {
		return 0, nil, err
	}
	if err := state.verifySliceReceipt(); err != nil {
		return 0, nil, err
	}
	if event != nil {
		if ask, ok := state.PendingAsks[event.Acceptance.RequestID]; ok && event.Acceptance.Kind == string(KindRequestControl) && ask.Control == ControlReset {
			preview := e.resetPreview(state, ask.Reset)
			ask.Reset = &preview
			state.PendingAsks[ask.RequestID] = ask
		}
		event.Acceptance.Refill = append(event.Acceptance.Refill, refill...)
		state.Events[event.Acceptance.EventID] = *event
	}
	e.candidate = &Commit{ExpectedRevision: expectedRevision, State: state}
	return expectedRevision + 1, refill, nil
}

// releaseUpstreamVoidIfReleasable 是上游失效解除的唯一触发点：上游重新
// PASS（effectivePass＝绑确认账本内 revision、无重走义务）且再无已确认
// 阻塞的任何事务都在此解除下游 UpstreamVoid——纠正路径与新鲜轮完成同
// 覆盖。下游自身的新鲜轮义务保持独立：上游恢复只解除依赖失效，不能
// 清偿下游重走。屏障在位时不做业务解除。无需重走的下游按其当前账本
// 重投影，frontier 步随同一事务经 settle 补齐
// （§7.3.3 可逆——载体步的完成闩单调，重投影只影响账本结论）。
func (e *Engine) releaseUpstreamVoidIfReleasable(state *State) error {
	downstream := state.ReviewSeries.StartReadiness
	if !downstream.UpstreamVoid || state.requirementChangePending() {
		return nil
	}
	upstream := state.ReviewSeries.ProductReview
	if !state.effectivePass(upstream) || review.HasConfirmedBlocking(upstream) {
		return nil
	}
	review.ReleaseUpstreamVoid(&state.ReviewSeries)
	return state.settleFrontierSteps(e.cfg.Definition, e.cfg.InternalSteps)
}

// transactionEpilogue 是事务收尾单点：一切携业务后果的提交在落账前经此
// 一次判定＋一次扫描——屏障在位时不收尾（挂起事实保持持有）；屏障不在
// 位时先清算挂起的 intent，再推进后续工作、执行挂起的失效路由，按定下的
// 内容结算 frontier，最后做挂起配对扫描与容量补位。返回补位签发的 action ID。
func (e *Engine) transactionEpilogue(state *State, nextRevision uint64, input Observation, event *EventRecord, decisions []DecidePayload) ([]string, error) {
	state.dropUnclaimedNativeCommands(nextRevision)
	for _, intent := range state.PendingHostActions {
		if intent.Terminate == nil {
			continue
		}
		_, execution, err := state.Execution(intent.Terminate.Execution)
		if err != nil {
			return nil, err
		}
		if execution.Stopped() {
			state.retireNative(intent, "FULFILLED", digestOfCanonical(execution.Observed), nil, nextRevision)
		}
	}
	requirementConfirmed := false
	if len(state.RequirementRevisions) > 1 {
		entry := state.RequirementRevisions[len(state.RequirementRevisions)-1]
		requirementConfirmed = entry.StateRevision == nextRevision
		if requirementConfirmed && len(entry.Children) > 0 {
			return nil, e.adoptDevelopmentPlan(state, decisions, false)
		}
	}
	if state.abortRequested() {
		_, err := e.advanceAbort(state, nextRevision)
		return nil, err
	}
	if state.resetPending() {
		_, err := e.advanceReset(state, nextRevision)
		return nil, err
	}
	if state.requirementChangePending() {
		if requirementConfirmed {
			if err := e.adoptDevelopmentPlan(state, decisions, false); err != nil {
				return nil, err
			}
		}
		state.routingReleasedCapacity = false
		if event != nil {
			if d := state.Decisions[event.Acceptance.RequestID]; d.Control == ControlRequestRequirementChange && d.Revision == nextRevision {
				state.appendRecovery(RecoveryRecord{
					Detail:   fmt.Sprintf("the quarantine ledger stays held: another requirement change ask is still pending after %s", d.RequestID),
					Revision: nextRevision,
				})
			}
		}
		return nil, nil
	}
	if err := e.applyHeldEffects(state, nextRevision); err != nil {
		return nil, err
	}
	refills := e.replayQuarantinedResults(state, nextRevision, input)
	if e.requiredFact.Kind != 0 {
		return nil, errFactRequired
	}
	if _, err := e.reconcileConfiguration(state, nextRevision); err != nil {
		return refills, err
	}
	if _, err := e.advanceNodeContinuation(state, nextRevision); err != nil {
		return refills, err
	}
	if err := e.adoptDevelopmentPlan(state, decisions, true); err != nil {
		return refills, err
	}
	if _, err := e.advanceValidation(state, nextRevision); err != nil {
		return refills, err
	}
	if err := e.retireReplannedDevelopment(state); err != nil {
		return refills, err
	}
	if _, err := e.stopControlledWorkers(state, "superseded-work", "Worker responsibility superseded: ", nextRevision, false); err != nil {
		return refills, err
	}
	e.reconcileReviewAsks(state)
	heldRouted := e.executeHeldFailureRoutes(state, nextRevision)
	heldSettled, err := e.settleHeldFrontier(state)
	if err != nil {
		return refills, err
	}
	paired, pairedRefills := e.pairSuspendedResults(state, nextRevision, input)
	if e.requiredFact.Kind != 0 {
		return nil, errFactRequired
	}
	refills = append(refills, pairedRefills...)
	if err := e.advanceExecutions(state, nextRevision, input); err != nil {
		return refills, err
	}
	if err := e.advanceRecoveries(state, nextRevision); err != nil {
		return refills, err
	}
	// 容量补位只在收尾真正做了改变派发面的工作时执行：观察类事务（回执
	// 落账等）不得自动签发——否则调用方持有的 Plan（Plan→Submit→
	// IssueFromPlan 驱动形态）会被收尾失效。业务工作＝挂起路由/清算/配
	// 对，或本事务释放容量、固定 host 执行范围使已有容量可用于待执行任务。
	// 结果完成的补位由 completeResult 执行，决定的 frontier 结算经
	// settleHeldFrontier 在同一收尾完成。
	releasedCapacity := state.routingReleasedCapacity
	state.routingReleasedCapacity = false
	if !heldRouted && !heldSettled && paired == 0 && !releasedCapacity {
		return refills, nil
	}
	issued, err := e.refill(state, nextRevision, input)
	if err != nil {
		if errors.Is(err, errFactRequired) {
			return nil, err
		}
		if event != nil && event.Acceptance.Kind == string(KindDecide) && event.Acceptance.Status == "ACCEPTED" {
			return refills, err
		}
		// 补位失败不否决已合法的落账：留痕后由下一次提交重试。
		state.RecoveryRecords = append(state.RecoveryRecords, RecoveryRecord{
			Detail: fmt.Sprintf("capacity refill deferred after an internal error: %v", err), Revision: nextRevision,
		})
		return refills, nil
	}
	return append(refills, issued...), nil
}

// executeHeldFailureRoutes 执行屏障期挂起的 FAILED 回执失败路由（按既定
// 规则：暂存删除、瞬态重试记账、terminalize、intent 清算、路由留痕）。
func (e *Engine) executeHeldFailureRoutes(state *State, nextRevision uint64) bool {
	if len(state.HeldFailureRoutes) == 0 {
		return false
	}
	held := append([]string(nil), state.HeldFailureRoutes...)
	slices.Sort(held)
	state.HeldFailureRoutes = nil
	for _, actionID := range held {

		if receipts, ok := state.HostActionFailures[actionID]; ok && len(receipts) > 0 {
			state.applyFailedHostActionRouting(actionID, receipts[len(receipts)-1], nextRevision)
		}
	}
	return true
}

// executeHeldSettles applies completed effects and settles their frontier when
// nothing between them changes the content.
func (e *Engine) executeHeldSettles(state *State, nextRevision uint64) (bool, error) {
	if err := e.applyHeldEffects(state, nextRevision); err != nil {
		return false, err
	}
	return e.settleHeldFrontier(state)
}

// applyHeldEffects applies completed effects at the transaction boundary, after
// any requirement barrier has been resolved. It runs before anything derives
// content or signs work, so a recorded receipt and the facts it registers are
// read together.
func (e *Engine) applyHeldEffects(state *State, nextRevision uint64) error {
	for _, actionID := range state.HeldHostSettles {
		intent, ok := state.HostIntent(actionID)
		if !ok {
			return validationError("held effect has no original intent")
		}
		applicable := state.nativeEffectApplicable(intent, e.cfg.Definition)
		if err := e.applyNativeReceipt(state, intent, state.HostActionReceipts[actionID]); err != nil {
			return err
		}
		if intent.Adapter == nil || nativeOperation(intent.Adapter.Operation) {
			state.retireNative(intent, "FULFILLED", state.HostActionReceipts[actionID].Digest, nil, nextRevision)
		}
		if applicable && intent.Adapter != nil && nativeOperation(intent.Adapter.Operation) {
			for _, old := range state.PendingHostActions {
				if old.ActionID == intent.ActionID {
					continue
				}
				if receipt, ok := state.HostActionReceipts[old.ActionID]; ok && receipt.Status == HostActionStatusUnknown {
					continue
				}
				if state.nativeReplacementAuthorized(old, intent, e.cfg.Definition) {
					state.retireNative(old, "SUPERSEDED", state.HostActionReceipts[actionID].Digest, nil, nextRevision)
				}
			}
		}
		delete(state.PendingHostActions, actionID)
		state.FrontierSettleHeld = true
	}
	state.HeldHostSettles = nil
	return nil
}

// settleHeldFrontier completes the frontier steps that the settled content of
// this transaction satisfies.
func (e *Engine) settleHeldFrontier(state *State) (bool, error) {
	if !state.FrontierSettleHeld {
		return false, nil
	}
	state.FrontierSettleHeld = false
	if err := state.settleFrontierSteps(e.cfg.Definition, e.cfg.InternalSteps); err != nil {
		return false, err
	}
	return true, nil
}

// Snapshot 是一次 Load 的只读结果。
type Snapshot struct {
	Revision uint64
	State    *State
	compiled *definition.CompiledDefinition
}

// Snapshot binds the run definition used to evaluate control freshness.
func (e *Engine) Snapshot(revision uint64, state *State) Snapshot {
	return Snapshot{Revision: revision, State: state, compiled: e.cfg.Definition}
}

// decisionView derives all outstanding work before dependency selection and
// capacity admission. Review identities come from the series issuance ledger;
// live dispatches retain their actual task identity, including replacement tasks.
func (s *State) decisionView(compiled *definition.CompiledDefinition) PlanningState {
	view := s.PlanningState
	view.Tasks = s.taskStatuses()
	view.OperatorFacts = slices.Clone(view.OperatorFacts)
	for _, result := range s.PendingReviewVerifications() {
		view.OperatorFacts = append(view.OperatorFacts, Fact{Source: SourceReceipt, Key: result.ActionID, Value: "Independently verify the original review result and each finding before admission"})
	}
	for _, finding := range s.PendingReviewCorrections() {
		view.OperatorFacts = append(view.OperatorFacts, Fact{Source: SourceReceipt, Key: finding.Digest, Value: "Revise the confirmed requirement for the adopted finding"})
	}
	if s.planNoteOwed() {
		view.OperatorFacts = append(view.OperatorFacts, Fact{Source: SourceReceipt, Key: "development-plan-note", Value: "Answer whether the user's note asks for changes to the development plan"})
	}
	view.Suspended = s.businessSuspended(compiled)
	for _, attempt := range s.ActiveAttempts() {
		execution, exists := attempt.CurrentExecution()
		if exists && execution.RetiredReason == "" && execution.Observed != nil && (execution.Observed.Kind.Unavailable() || execution.Observed.Kind == ExecutionStartFailed) {
			view.OperatorFacts = append(view.OperatorFacts, Fact{Source: SourceReceipt, Key: execution.ID, Value: execution.Observed.Reason})
		}
	}
	for _, work := range s.workDisputes(compiled) {
		view.OperatorFacts = append(view.OperatorFacts, Fact{Source: SourceReceipt, Key: work.ActionID, Value: "Judge why this work did not get finished"})
	}
	if !s.abortRequested() {
		view.OperatorFacts = append(view.OperatorFacts, s.keptBlocks(compiled)...)
	}
	slices.SortFunc(view.OperatorFacts, func(a, b Fact) int { return strings.Compare(a.Key, b.Key) })
	view.ControlRequests = nil
	for id, ask := range s.PendingAsks {
		if s.PendingAskCurrent(ask, compiled) {
			view.ControlRequests = append(view.ControlRequests, id)
		}
	}
	slices.Sort(view.ControlRequests)
	view.RequiredTasks = map[definition.StepID][]RequiredTask{}
	for _, key := range s.requiredWorkTasks() {
		view.RequiredTasks[key.Step] = append(view.RequiredTasks[key.Step], RequiredTask{Task: key})
	}
	carriers := map[review.Action][]definition.CompiledStep{}
	for _, step := range compiled.Steps {
		payload, ok := step.Payload.(definition.CompiledAgentStep)
		if !ok || !s.reviewSeriesBooked(review.Action(payload.ReviewSeries)) {
			continue
		}
		mark := review.Action(payload.ReviewSeries)
		view.RequiredTasks[step.Header.ID] = nil
		if !s.FlowNodeEnabled(string(mark)) {
			continue
		}
		carriers[mark] = append(carriers[mark], step)
	}
	coveredSteps := func(mark review.Action) []definition.StepID {
		steps := make([]definition.StepID, 0, len(carriers[mark]))
		for _, step := range carriers[mark] {
			steps = append(steps, step.Header.ID)
		}
		return steps
	}
	live := map[review.Action]bool{}
	s.eachSeriesLiveDispatch(func(id string, mark review.Action) {
		if len(carriers[mark]) == 0 {
			return
		}
		attempt, _ := s.AttemptForAction(id)
		key := attempt.Task
		view.RequiredTasks[key.Step] = append(view.RequiredTasks[key.Step], RequiredTask{Task: key, Covers: coveredSteps(mark)})
		live[mark] = true
	})
	for mark, steps := range carriers {
		key := TaskKey{Node: steps[0].Header.NodeID, Step: steps[0].Header.ID}
		series, _ := s.ReviewSeries.Series(mark)
		for _, result := range s.PendingReviewVerifications() {
			if result.Review.Action == mark {
				key := result.Execution.Task
				view.RequiredTasks[key.Step] = append(view.RequiredTasks[key.Step], RequiredTask{Task: key, BlockedBy: WaitDependencies, Covers: coveredSteps(mark)})
				live[mark] = true
			}
		}
		if live[mark] || s.effectivePass(series) {
			continue
		}
		if round := series.Issued + 1; round > 1 {
			key.Scope = strconv.Itoa(round)
		}
		if boundary := s.resetRequestID(); boundary != "" {
			key.Scope = "reset:" + boundary + ":" + strconv.Itoa(series.Issued+1)
		}
		var blockedBy WaitReason
		if !s.reviewRoundOwed(mark) {
			blockedBy = WaitDependencies
		} else if series.RemainingCapacity() == 0 {
			blockedBy = WaitCapacity
		}
		view.RequiredTasks[key.Step] = append(view.RequiredTasks[key.Step], RequiredTask{
			Task: key, BlockedBy: blockedBy, Covers: coveredSteps(mark),
		})
	}
	// All obligations must be present before testing dependencies. Multiple
	// carriers share one series obligation; use its first eligible carrier in
	// compiled order, or keep it waiting on the first carrier's dependencies.
	for _, mark := range []review.Action{review.ProductReview, review.StartReadiness} {
		steps := carriers[mark]
		if len(steps) == 0 || live[mark] || len(view.RequiredTasks[steps[0].Header.ID]) == 0 {
			continue
		}
		for _, step := range steps {
			eligible := true
			for _, dep := range step.Header.Dependencies {
				if !view.StepSatisfied(dep, compiled) {
					eligible = false
					break
				}
			}
			if !eligible {
				continue
			}
			task := view.RequiredTasks[steps[0].Header.ID][0]
			view.RequiredTasks[steps[0].Header.ID] = nil
			task.Task.Node, task.Task.Step = step.Header.NodeID, step.Header.ID
			view.RequiredTasks[step.Header.ID] = []RequiredTask{task}
			break
		}
	}
	s.projectValidationTasks(&view, compiled)
	validationTasks := map[definition.StepID][]RequiredTask{}
	for _, step := range compiled.Steps {
		if validationHandler(step) != "" {
			validationTasks[step.Header.ID] = slices.Clone(view.RequiredTasks[step.Header.ID])
		}
	}
	s.projectRetryTasks(&view, compiled)
	executable := s.ExecutableHostActions(compiled)
	s.projectValidationBoundary(&view, compiled, executable)
	s.projectResourceBoundary(&view, compiled, validationTasks, executable)
	// Replacement waits for its original execution, independently of capacity.
	for id, obsolete := range s.ObsoleteActions {
		if _, _, live := s.workerActionTarget(id); !live {
			continue
		}
		replacement, _ := s.requirementWorkReplacement(obsolete.Task)
		if replacement == obsolete.Task {
			continue
		}
		tasks := view.RequiredTasks[replacement.Step]
		for i := range tasks {
			if tasks[i].Task == replacement {
				tasks[i].BlockedBy = WaitTasksInFlight
			}
		}
	}
	s.projectFlowSelection(&view, compiled)
	return view
}

func (e *Engine) decide(state *State, nodes []ExecutionNodeState) (*Plan, error) {
	view := state.decisionView(e.cfg.Definition)
	if len(state.AppliedConfigurations) != 0 {
		projected := *state
		projected.FlowSelection = state.AppliedConfiguration().FlowSelection
		projected.projectFlowSelection(&view, e.cfg.Definition)
	}
	plan, err := Decide(&view, e.facts(), e.cfg.Definition)
	if err == nil {
		// A run ends only after the native work it started has ended.
		if plan.Next.Kind == KindComplete && state.nonCleanupNativeDebt() {
			plan.Next = NextResult{Kind: KindWait, Wait: &WaitPayload{Reason: WaitTasksInFlight}}
		}
		state.abortPlan(plan, e.cfg.Definition)
		err = e.holdUnavailableConfiguration(state, plan, nodes)
	}
	if err == nil {
		// Bind facts sampled by the availability projection into the final plan.
		plan.ObservationDigest, err = e.facts().Digest()
	}
	return plan, err
}

// Plan returns the deterministic next boundary for the current state without
// writing.  Façades use it for read-only `next`/`status` projections and for
// validating a plan before issuing work.
func (e *Evaluation) Plan() (*Plan, uint64, error) {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return nil, 0, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	plan, err := e.decide(state, nil)
	if err != nil {
		return nil, revision, err
	}
	return plan, revision, nil
}

// Projection binds the next boundary and requirement work to one validated
// snapshot, so every field describes the same durable revision.
type Projection struct {
	Snapshot        Snapshot
	Parent          Snapshot
	Plan            *Plan
	RequirementWork []RequirementWork
	ExecutionNodes  []ExecutionNodeState
	FlowProgress    FlowProgress
	PlanProposal    *PlanProposal
	PlanRevision    *PlanRevision
	PlanNotice      *PlanNotice
}

// Project derives read-only views from the validated snapshot.
func (e *Evaluation) Project() (Projection, error) {
	e.requiredFact.SnapshotUnchanged = true
	snapshot := e.before
	if snapshot.State == nil {
		return Projection{}, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	configuration, err := e.projectionConfiguration(snapshot.State)
	if err != nil {
		return Projection{}, err
	}
	gates, parents, err := e.configurationContext(snapshot.State, &configuration)
	if err != nil {
		return Projection{}, err
	}
	var parent Snapshot
	if len(parents) != 0 {
		parent = parents[0]
	} else if snapshot.State.SliceChild != nil {
		parent, err = e.readParent(snapshot.State.SliceChild.MasterRunID)
		if err != nil {
			return Projection{}, err
		}
	}
	running, err := e.runningWorkerTasks(snapshot.State)
	if err != nil {
		return Projection{}, err
	}
	nodes := e.executionNodeStatesForRunning(snapshot.State, configuration, running, gates, parents)
	plan, err := e.decide(snapshot.State, nodes)
	if err != nil {
		return Projection{}, err
	}
	projection := Projection{Snapshot: snapshot, Parent: parent, Plan: plan, RequirementWork: snapshot.State.RequirementWork(e.cfg.Definition), ExecutionNodes: nodes, FlowProgress: snapshot.State.flowProgress(e.cfg.Definition, running)}
	if pipelineEnabled(e.cfg.Definition) {
		projection.PlanProposal, projection.PlanRevision, projection.PlanNotice = snapshot.State.planProposal(), snapshot.State.planRevision(), snapshot.State.planNotice()
	}
	return projection, nil
}

func (s *State) settlesBeforeAdvancing() bool {
	return s.FrontierSettleHeld && !s.abortRequested() && !s.requirementChangePending()
}

// DriveStep prepares one local advancement or exposes the next external boundary.
func (e *Evaluation) DriveStep() (plan *Plan, admission Admission, budgetWaiting bool, err error) {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return nil, Admission{}, false, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	if state.settlesBeforeAdvancing() {
		_, err := e.commit(state, revision)
		return nil, Admission{}, false, err
	}

	e.requiredFact.SnapshotUnchanged = true
	configured, err := e.reconcileConfiguration(state, revision+1)
	if err != nil {
		return nil, Admission{}, false, err
	}
	e.requiredFact.SnapshotUnchanged = false
	attached, err := e.admitObservedFacts(state, revision+1)
	if err != nil {
		return nil, Admission{}, false, err
	}
	advanced, err := e.advanceValidation(state, revision+1)
	if err != nil {
		return nil, Admission{}, false, err
	}
	completed := len(state.Completed)
	if err := state.settleFrontierSteps(e.cfg.Definition, e.cfg.InternalSteps); err != nil {
		return nil, Admission{}, false, err
	}
	if configured || attached || advanced || len(state.Completed) != completed || e.reconcileReviewAsks(state) {
		_, err := e.commit(state, revision)
		return nil, Admission{}, false, err
	}
	plan, err = e.decide(state, nil)
	if err != nil || plan.Next.Kind != KindReady {
		return plan, Admission{}, false, err
	}
	return plan, Admission{Capacity: e.dispatchCapacity(state)}, state.hasPendingBudgetAsk(), nil
}

// IssueFromPlan 落账一次 Ready 签发：actionID 派生复用 SelectIssued，
// 随后在同一事务里登记 expected 任务、当前 Attempt 与 pendingActions，
// 任务经 State.TransitionTask 推进 QUEUED→ISSUED（复用
// runtime 任务状态机校验）。撞上已存在的 actionID 或任务已有当前
// Attempt 时 DUPLICATE_ACTION 拒绝且零变化。签出集为空且 Expected 无
// 新增条目时零状态变化、不经提交（原样返回当前 revision）；retainExpected
// 有增量属状态变化，照常提交。
func (e *Evaluation) IssueFromPlan(plan *Plan, adm Admission) (IssuedSet, uint64, error) {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return nil, 0, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	// 修订屏障：未决的需求变化 Ask 期间冻结新的业务任务签发，
	// 以可区分错误拒绝直接签发调用；Drive 经此同步受阻。
	if err := state.errWriteBarrier("new task issuance"); err != nil {
		return nil, 0, err
	}
	e.requiredFact.SnapshotUnchanged = true
	configured, err := e.reconcileConfiguration(state, revision+1)
	if err != nil {
		return nil, 0, err
	}
	e.requiredFact.SnapshotUnchanged = false
	if _, err := e.admitObservedFacts(state, revision+1); err != nil {
		return nil, revision, err
	}
	identity, err := e.validatePlan(state, plan)
	if err != nil {
		return nil, 0, err
	}
	expectedCount := len(state.Expected)
	issued, err := e.issue(state, plan, identity, adm, revision+1)
	if err != nil {
		return nil, 0, err
	}
	// 零状态变化不经提交：容量裁剪后签出集为空且 Expected 未新增时，
	// 提交只会空转 revision；retainExpected 有增量属状态变化，照常提交。
	if len(issued) == 0 && len(state.Expected) == expectedCount && !configured {
		return issued, revision, nil
	}
	commitRevision, err := e.commit(state, revision)
	if err != nil {
		return nil, 0, err
	}
	return issued, commitRevision, nil
}

// validatePlan rebuilds the canonical decision for the current authoritative
// state and compares the full plan identity before any task ledger mutation.
// The plan binds the complete operation observation used by Decide.
func (e *Engine) validatePlan(state *State, plan *Plan) (PlanIdentity, error) {
	if plan == nil {
		return PlanIdentity{}, fmt.Errorf("protocol: issue: nil plan")
	}
	want, err := e.decide(state, nil)
	if err != nil {
		return PlanIdentity{}, fmt.Errorf("protocol: issue: decide current state: %w", err)
	}
	gotIdentity, err := identityOfPlan(plan)
	if err != nil {
		return PlanIdentity{}, fmt.Errorf("protocol: issue: candidate plan identity: %w", err)
	}
	wantIdentity, err := identityOfPlan(want)
	if err != nil {
		return PlanIdentity{}, fmt.Errorf("protocol: issue: current plan identity: %w", err)
	}
	if gotIdentity != wantIdentity {
		return PlanIdentity{}, &RejectedError{
			Code: CodePlanBindingMismatch,
			Detail: fmt.Sprintf("candidate plan identity %+v does not match current identity %+v",
				gotIdentity, wantIdentity),
		}
	}
	return gotIdentity, nil
}

func identityOfPlan(plan *Plan) (PlanIdentity, error) {
	digest, err := plan.Digest()
	if err != nil {
		return PlanIdentity{}, err
	}
	return PlanIdentity{
		PlanDigest: digest, DefinitionDigest: plan.DefinitionDigest,
		StateDigest: plan.StateDigest, ObservationDigest: plan.ObservationDigest,
	}, nil
}

// reviewSeriesOf 返回编译定义中步骤声明的审查系列身份（未标记为零值）：
// 签发点据此把系列身份落进 PendingAction（签发时事实，不从定义即时推导）。
func (e *Engine) reviewSeriesOf(stepID definition.StepID) review.Action {
	return reviewSeriesOf(e.cfg.Definition, stepID)
}

func reviewSeriesOf(cd *definition.CompiledDefinition, stepID definition.StepID) review.Action {
	for _, step := range cd.Steps {
		if step.Header.ID != stepID {
			continue
		}
		if payload, ok := step.Payload.(definition.CompiledAgentStep); ok {
			return review.Action(payload.ReviewSeries)
		}
		return ""
	}
	return ""
}

// reviewSeriesBooked 报告声明身份是否落在账本系列上（封闭两值）：声明了
// 未入账标记（unaffiliated）的派发不进系列轮计数。
func (s *State) reviewSeriesBooked(mark review.Action) bool {
	_, ok := s.ReviewSeries.Series(mark)
	return ok
}

// retryMaxAttempts is the business attempt limit for agent steps and the
// compiled step's declared policy otherwise; steps without one return zero.
func (e *Engine) retryMaxAttempts(stepID definition.StepID) int {
	for _, step := range e.cfg.Definition.Steps {
		if step.Header.ID != stepID {
			continue
		}
		switch payload := step.Payload.(type) {
		case definition.CompiledLocalStep:
			if payload.Retry != nil {
				return payload.Retry.MaxAttempts
			}
		case definition.CompiledAgentStep:
			// Business attempts follow the one program-wide limit; the
			// retry declared on agent steps is kept only as part of the
			// published definition identity that existing runs bind.
			return definition.BusinessAttemptLimit
		}
		return 0
	}
	return 0
}

// eachSeriesLiveDispatch projects live review obligations from their original
// signed attempts. Scheduling progress never changes a physical execution.
func (s *State) eachSeriesLiveDispatch(visit func(actionID string, mark review.Action)) {
	for _, task := range s.Tasks {
		attempt, exists := s.Attempts[task.AttemptID]
		if exists && attempt.ReviewSeries != "" && s.liveDispatch(attempt.ActionID) {
			visit(attempt.ActionID, attempt.ReviewSeries)
		}
	}
}

func (s *State) liveDispatch(actionID string) bool {
	attempt, exists := s.AttemptForAction(actionID)
	if !exists || s.Tasks[attempt.Task].AttemptID != attempt.ID {
		return false
	}
	return !attempt.Ended || attempt.AwaitingResult
}

// issueInto persists the capacity-selected Ready set without changing its
// membership or task identities. Extra review authorization binds here to the
// selected action, and issuance advances the series' round ledger atomically.
// The dispatch-budget guard runs at this funnel before the
// duplicate/transition checks and every ledger write (it only reads the
// ledgers), so a refusal leaves zero state change.
func (e *Engine) issueInto(s *State, issued IssuedSet, nextRevision uint64, snapshot string, plan PlanIdentity) (IssuedSet, error) {
	if err := e.guardIssuanceGate(s)(issued); err != nil {
		return nil, err
	}
	cd := e.cfg.Definition
	previous := s.EndedAttempts()
	for i := range issued {
		if prior, ok := previous[issued[i].Task]; ok {
			if s.stoppedWork(prior) != nil {
				return nil, fmt.Errorf("%s waits for a judgment of why it stopped", issued[i].Task)
			}
			issued[i].ActionID = fmt.Sprintf("%s:attempt:%d", issued[i].ActionID, nextRevision)
		}
	}

	for _, action := range issued {
		if _, exists := s.PendingActions()[action.ActionID]; exists {
			return nil, &RejectedError{Code: CodeDuplicateAction, Detail: fmt.Sprintf("action %q already issued", action.ActionID)}
		}
		if _, exists := s.ActiveAttempts()[action.Task]; exists {
			return nil, &RejectedError{Code: CodeDuplicateAction, Detail: fmt.Sprintf("task %s already has a current attempt", action.Task.String())}
		}
		if err := s.TransitionTask(action.Task, TaskIssued); err != nil {
			return nil, &RejectedError{Code: CodeIllegalTransition, Detail: fmt.Sprintf("issue %s: %v", action.Task.String(), err)}
		}
	}
	for _, action := range issued {
		choice := s.EffectiveExecutionChoice(s.ExecutionNode(action.Task, cd))
		attempt := Attempt{
			IssuedAction: action,
			ID:           "att:" + action.Task.String() + ":" + strconv.FormatUint(nextRevision, 10),
			Bindings: AttemptBindings{
				Task: action.Task, Snapshot: snapshot, Responsibility: choice.Provider, Model: &choice.Model, ReasoningEffort: &choice.ReasoningEffort, Options: choice.Clone().Options,
			},
			Plan: plan,
		}
		attempt.MaxAttempts = e.retryMaxAttempts(action.Step)
		attempt.ReviewSeries = e.reviewSeriesOf(action.Step)
		s.storeAttempt(attempt, false)
		s.DispatchIssueRevisions[action.ActionID] = nextRevision

		if !s.expectedContains(action.Task) {
			s.Expected = append(s.Expected, action.Task)
		}
		if mark := e.reviewSeriesOf(action.Step); s.reviewSeriesBooked(mark) && previous[action.Task].ID == "" {
			series, _ := s.ReviewSeries.Series(mark)
			if series.LimitedRounds() >= series.AutomaticLimit {
				inFlight := map[string]bool{}
				s.eachSeriesLiveDispatch(func(id string, liveSeries review.Action) {
					if liveSeries == mark {
						inFlight[id] = true
					}
				})
				updated, err := review.BindDispatch(s.ReviewSeries, s.RunID, mark, action.ActionID, inFlight)
				if err != nil {
					return nil, err
				}
				s.ReviewSeries = updated
			}
			s.ReviewSeries = review.IssueRound(s.ReviewSeries, mark)
			s.ReviewSeries = review.AdmitRound(s.ReviewSeries, mark, action.ActionID, nextRevision)
		}
		s.restoreRetryBinding(action, previous[action.Task])
	}
	return issued, nil
}

func (e *Engine) issue(state *State, plan *Plan, identity PlanIdentity, admission Admission, nextRevision uint64) (IssuedSet, error) {
	if state.Settings != nil {
		admission.Capacity = min(admission.Capacity, e.dispatchCapacity(state))
	}
	issued, err := e.selectIssued(state, plan, admission)
	if err != nil {
		return nil, fmt.Errorf("protocol: issue: %w", err)
	}
	snapshot, err := e.sourceFacts.Digest()
	if err != nil {
		return nil, err
	}
	state.retainExpected(plan.Next.Ready)
	issued, err = e.issueInto(state, issued, nextRevision, snapshot, identity)
	if err != nil {
		return nil, err
	}
	for _, action := range issued {
		e.bindBusinessAttempt(state, action.Task)
	}
	return issued, nil
}

// reviewRoundOwed derives fresh-review work from the existing conclusion and
// redo obligation. A failed review awaits finding disposition; remaining
// capacity or an extra authorization does not itself request another review.
func (s *State) reviewRoundOwed(mark review.Action) bool {
	if !s.FlowNodeEnabled(string(mark)) {
		return false
	}
	series, ok := s.ReviewSeries.Series(mark)
	if !ok || s.effectivePass(series) {
		return false
	}
	if mark == review.StartReadiness && (!s.preDevelopmentReviewSatisfied(review.ProductReview) || series.UpstreamVoid) {
		return false
	}
	if series.Effective.RequirementRevision == s.RequirementRevision() && review.HasConfirmedBlocking(series) {
		return false
	}
	return series.FreshOwed || series.Effective.Status == "PENDING"
}

// retainExpected keeps the complete Ready frontier in the durable task ledger,
// even when admission only signs the first capacity-sized prefix. Unissued
// tasks have no Attempt or pending action until a later refill.
func (s *State) retainExpected(ready *ReadyPayload) {
	if ready == nil {
		return
	}
	for _, task := range ready.Tasks {
		if !s.expectedContains(task.Task) {
			s.Expected = append(s.Expected, task.Task)
		}
	}
}

// RecordedEvent reads the accepted event ledger without opening a write window.
// A missing event still needs Submit's current admission and commit checks.
func (e *Evaluation) RecordedEvent(ev Event) (Acceptance, bool, error) {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return Acceptance{}, false, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	ev, err := ev.executionReadEvent(state, revision)
	if err != nil {
		return Acceptance{}, false, err
	}
	record, seen := state.Events[string(ev.ID)]
	if !seen {
		return Acceptance{}, false, nil
	}
	acceptance, err := record.Replay(ev)
	return acceptance, true, err
}

// Replay verifies one immutable accepted record, including terminal fallback.
func (record EventRecord) Replay(ev Event) (Acceptance, error) {
	if err := ev.Validate(); err != nil {
		return Acceptance{}, err
	}
	digest, err := ev.Digest()
	if err != nil {
		return Acceptance{}, err
	}
	constituent := record.RequestDigest != "" && record.RequestDigest == digest
	if record.Acceptance.EventID != string(ev.ID) || record.Digest != digest && !constituent {
		return Acceptance{}, &RejectedError{Code: CodeDuplicateEventMismatch, Detail: fmt.Sprintf("event %q replayed with different payload digest (recorded %s, submitted %s)", ev.ID, record.Digest, digest)}
	}
	return record.Acceptance, nil
}

// Submission carries the validated event across the application confirmation
// boundary. A recorded submission returns its original acceptance directly.
type Submission struct {
	evaluation *Evaluation
	event      Event
	digest     string
	required   bool
}

func (s Submission) RequiresAdmission() bool {
	return s.digest != ""
}

// PrepareSubmission identifies replay before applying any new observations or
// requesting confirmation for a protected control.
func (e *Evaluation) PrepareSubmission(ev Event) (Submission, Acceptance, error) {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return Submission{}, Acceptance{}, &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	ev, err := ev.executionReadEvent(state, revision)
	if err != nil {
		return Submission{}, Acceptance{}, err
	}
	digest, err := ev.Digest()
	if err != nil {
		return Submission{}, Acceptance{}, err
	}
	if record, seen := state.Events[string(ev.ID)]; seen {
		acceptance, err := record.Replay(ev)
		return Submission{}, acceptance, err
	}
	if _, err := e.admitObservedFacts(state, revision+1); err != nil {
		return Submission{}, Acceptance{}, err
	}
	return Submission{evaluation: e, event: ev, digest: digest, required: state.UserControlRequired(ev)}, Acceptance{}, nil
}

// AdmitSubmission applies the prepared original event. userConfirmed states
// that the user confirmed it, which a protected control requires.
func (e *Evaluation) AdmitSubmission(prepared Submission, userConfirmed bool) (Acceptance, error) {
	if prepared.evaluation != e || !prepared.RequiresAdmission() {
		return Acceptance{}, &RejectedError{Code: CodeEventSchemaInvalid, Detail: "submission has no new prepared event"}
	}
	if prepared.required && !userConfirmed {
		return Acceptance{}, &RejectedError{Code: CodeEventSchemaInvalid, Detail: "USER_CONTROL_REQUIRED: submit the original candidate through MCP confirm_control or confirm_conversation for the current host's native user confirmation window, or use an interactive terminal; ordinary host permission cannot replace this decision"}
	}
	ev, digest := prepared.event, prepared.digest
	revision, state := e.before.Revision, e.before.State
	input := *e.observation
	if state.Phase == PhaseTerminal {
		return Acceptance{}, &RejectedError{Code: CodeEventNotCurrent, Detail: "terminal run accepts only recorded event replay"}
	}
	if state.Phase == PhasePreparing {
		if ev.Kind == KindRequestControl && ev.Request.Control != ControlAbort && ev.Request.Control != ControlContinueNode || ev.Kind == KindOperatorObservation {
			return Acceptance{}, &RejectedError{Code: CodeEventNotCurrent, Detail: "preparing child has no business control authority"}
		}
	}
	nextRevision := revision + 1
	if slices.ContainsFunc(ev.ControlDecisions(), func(d DecidePayload) bool {
		ask := state.PendingAsks[string(d.Request)]
		return ask.RoundGrant != nil || ask.Validation != nil && ask.Validation.Kind == "REPAIR"
	}) {
		if _, err := e.reconcileConfiguration(state, nextRevision); err != nil {
			return Acceptance{}, err
		}
		e.reconcileReviewGrantAsks(state)
		state.reconcileValidationRemedyAsks(nextRevision, e.cfg.Definition)
	}
	acceptance, mutated, wrote, reject := e.admit(ev, digest, state, revision, nextRevision, input)
	if reject != nil {
		return Acceptance{}, reject
	}
	if !wrote {
		// A payload duplicate under a new event ID also binds that ID and digest.
		acceptance.Revision = nextRevision
		mutated = state
	}
	record := EventRecord{Digest: digest, Acceptance: acceptance}
	if ev.Request != nil && len(ev.Request.Additional) != 0 {
		request := *ev.Request
		request.Additional = nil
		original := ev
		original.Request = &request
		requestDigest, err := original.Digest()
		if err != nil {
			return Acceptance{}, err
		}
		record.RequestDigest = requestDigest
	}
	if ev.originalRequestDigest != "" {
		record.RequestDigest = ev.originalRequestDigest
	}
	if _, _, err := e.commitEffects(mutated, revision, &record, ev.ControlDecisions()); err != nil {
		return Acceptance{}, err
	}
	return record.Acceptance, nil
}

// admit 按事件 kind 做接纳校验并落账变更，返回接纳回执。nextRevision
// 是本事务将要提交到的 revision（CAS 保证其精确性），freshness token
// 与 Attempt ID 都以它派生。
func (e *Engine) admit(ev Event, digest string, state *State, revision, nextRevision uint64, input Observation) (Acceptance, *State, bool, error) {
	// 修订屏障的处置表是唯一屏障检查点：观察类照常、
	// WORKER_RESULT 持久隔离、其余决定拒绝。表外不存在第二套屏障逻辑。
	if state.requirementChangePending() {
		switch err := state.admitInCurrentState(ev, false); {
		case err == nil:
			// 照常接纳，落入常规分支。
		case errors.Is(err, errRequirementResultQuarantined):
			if perr := state.checkProvider(ev.Result.Provider, state.actionProvider(ev.Result.ActionID)); perr != nil {
				return Acceptance{}, nil, false, perr
			}
			return e.quarantineWorkerResult(state, ev, nextRevision)
		default:
			return Acceptance{}, nil, false, err
		}
	}
	if state.abortRequested() && (ev.Kind == KindRequestControl || ev.Kind == KindDecide || ev.Kind == KindOperatorObservation) {
		cleanupRecovery := false
		if ev.Kind == KindDecide {
			ask := state.PendingAsks[string(ev.Decide.Request)]
			cleanupRecovery = ask.Control == ControlValidation && state.cleanupRetryRequest(ask.Validation) && (ev.Decide.Choice == "approve" || ev.Decide.Choice == "decline")
		}
		if !cleanupRecovery {
			return Acceptance{}, nil, false, validationError("run abort has stopped business controls")
		}
	}
	switch ev.Kind {
	case KindRequestControl:
		acceptance, updated, wrote, err := e.admitRequestControl(ev, state, revision, nextRevision)
		if err == nil && ev.Request.Adoption != nil && (ev.Request.Control == ControlContinueNode || ev.Request.Control == ControlAbort || ev.Request.Control == ControlReviewFindingDecision || ev.Request.AdoptsQAArtifactRepair()) {
			ask := updated.PendingAsks[acceptance.RequestID]
			token := freshnessToken(revision, RequestID(ask.RequestID))
			userInput := ev.Request.Adoption.UserInput
			reason := ev.Request.Adoption.Reason
			if userInput != nil && len(ev.Request.Additional) == 0 {
				reason = userInput.Text
			}
			decision := ev
			decision.Kind, decision.Request = KindDecide, nil
			decision.Decide = &DecidePayload{Request: RequestID(ask.RequestID), Token: token, Choice: "abort", UserInput: userInput, Additional: ev.Request.Additional}
			switch ev.Request.Control {
			case ControlContinueNode:
				decision.Decide.Choice = "approve"
				decision.Decide.Continuation = &NodeContinuationDecision{PreviewDigest: ask.Continuation.Digest, FreshnessToken: token, Work: ask.Continuation.Work, Reason: reason}
			case ControlReviewFindingDecision:
				decision.Decide.Choice, decision.Decide.Review = ev.Request.Options[0].ID, ev.Request.Review
			case ControlValidation:
				if input.Confirmation != "USER_INTERACTION" {
					return Acceptance{}, nil, false, validationError("QA material repair needs direct approval of its original bound preview")
				}
				ask.Validation.StateRevision = revision
				decision.Decide.Choice = "approve"
				decision.Decide.Validation = &ValidationDecision{Digest: ask.Validation.Digest, StateRevision: revision, Reason: reason}
			}
			if err := decision.Validate(); err != nil {
				return Acceptance{}, nil, false, err
			}
			accepted, updated, wrote, err := e.admitDecide(decision, digest, updated, revision, nextRevision, input)
			accepted.Kind = string(ev.Kind)
			return accepted, updated, wrote, err
		}
		if err != nil || ev.Request.Adoption == nil {
			return acceptance, updated, wrote, err
		}
		ask := updated.PendingAsks[acceptance.RequestID]
		for id, pending := range updated.PendingAsks {
			if id != ask.RequestID && pending.Control == ControlRequestRequirementChange && !pending.Resolved && pending.BaseRevision == ask.BaseRevision && pending.BaseGeneration == ask.BaseGeneration {
				pending.Resolved = true
				updated.PendingAsks[id] = pending
			}
		}
		reason := ev.Request.Adoption.Reason
		if reply := ev.Request.Adoption.UserInput; reply != nil && len(ev.Request.Additional) == 0 {
			reason = reply.Text
		}
		payload := ask.Package.Decision(ask.BaseRevision, reason)
		decision := Event{ID: ev.ID, Kind: KindDecide, Decide: &DecidePayload{
			Request: RequestID(ask.RequestID), Token: freshnessToken(revision, RequestID(ask.RequestID)),
			Choice: requirementProceedOption, Requirement: &payload, UserInput: ev.Request.Adoption.UserInput, Additional: ev.Request.Additional,
		}, requirementDocument: ev.requirementDocument}
		if err := decision.Validate(); err != nil {
			return Acceptance{}, nil, false, err
		}
		accepted, updated, wrote, err := e.admitDecide(decision, digest, updated, revision, nextRevision, input)
		accepted.Kind = string(ev.Kind)
		return accepted, updated, wrote, err
	case KindDecide:
		return e.admitDecide(ev, digest, state, revision, nextRevision, input)
	case KindWorkerResult:
		return e.admitWorkerResult(ev, state, revision, nextRevision, input)
	case KindOperatorObservation:
		return e.admitOperatorObservation(ev, state, nextRevision)
	case KindHostActionReceipt:
		return e.admitHostActionReceipt(ev, digest, state, revision, nextRevision)
	case KindExecutionObservation:
		return e.admitExecutionObservation(ev, state, nextRevision, input.At)
	}
	return Acceptance{}, nil, false, &RejectedError{Code: CodeUnknownEventKind, Detail: fmt.Sprintf("event kind %q unhandled", ev.Kind)}
}

// admitRequestControl admits a user or host request for a workflow control.
func (e *Engine) admitRequestControl(ev Event, state *State, revision, nextRevision uint64) (Acceptance, *State, bool, error) {
	if ev.Request.Control == ControlRecovery {
		if ev.Request.Handoff == nil {
			return Acceptance{}, nil, false, &RejectedError{Code: CodeEventSchemaInvalid, Detail: "control is not supported as a public request: " + string(ev.Request.Control)}
		}
		requestID, err := e.admitDevelopmentHandoff(state, ev.Request.Handoff, nextRevision)
		if err != nil {
			return Acceptance{}, nil, false, err
		}
		return Acceptance{
			EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED",
			Revision: nextRevision, RequestID: requestID, ActionID: ev.Request.Handoff.ActionID,
			FreshnessToken: freshnessToken(nextRevision, RequestID(requestID)),
		}, state, true, nil
	}
	if ev.Request.Request != "" {
		return e.bindRequirementPackage(state, ev, revision, nextRevision)
	}
	if ev.Request.Control == ControlRequestRequirementChange {
		for id, pending := range state.PendingAsks {
			if pending.Control == ControlRequestRequirementChange && state.PendingAskCurrent(pending, e.cfg.Definition) {
				return Acceptance{}, nil, false, validationError(RequirementRevisionPending(id))
			}
		}
	}
	// 两阶段主动控制第一段：受限 REQUEST_* 只创建
	// pending Ask——request ID（即事件 ID）、控制类型与选项集落账，
	// 不执行任何控制。同 requestID 的 Ask 已存在时拒绝（正常路径
	// 不可能：创建即入台账，重放已在台账层短路）。
	requestID := string(ev.ID)
	if _, exists := state.PendingAsks[requestID]; exists {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("pending ask %q already exists", requestID)}
	}
	if state.SliceChild != nil && ev.Request.Control == ControlRequestRequirementChange {
		return Acceptance{}, nil, false, validationError("slice requirements are owned by master " + state.SliceChild.MasterRunID)
	}
	ask := PendingAsk{
		RequestID: requestID, Control: ev.Request.Control, Options: ev.Request.Options, Package: ev.Request.Package,
	}
	if ev.Request.Control == ControlRequestRequirementChange {
		if ev.Request.Package != nil {
			if err := state.validateRequirementRedoScope(*ev.Request.Package); err != nil {
				return Acceptance{}, nil, false, err
			}
			if err := e.validateRequirementWork(state, ev.Request.Package.WorkDecisions, true); err != nil {
				return Acceptance{}, nil, false, err
			}
		}
		// Ask 落账创建时的权威基线：任何后续确认都使本 Ask 过期
		//（DECIDE 三方相等校验）。
		ask.BaseRevision = state.RequirementRevision()
		ask.BaseGeneration = state.requirementGeneration()
	}
	if ev.Request.Control == ControlReset {
		// Bind local scope at commit, after transaction effects; retain the
		// application's exact material registration and child observations.
		ask.Reset = ev.resetPreview
		ask.Options = []AskOption{{ID: "proceed", Label: "重置流程"}, {ID: "decline", Label: "保留当前流程"}}
	}
	if ev.Request.Control == ControlContinueNode {
		preview, err := e.nodeContinuationPreview(state, ev.Request.Continuation.Target, revision)
		if err != nil {
			return Acceptance{}, nil, false, err
		}
		ask.Continuation = &preview
		ask.Options = []AskOption{{ID: "approve", Label: "从所选节点继续"}, {ID: "decline", Label: "保留当前流程"}}
		if preview.To.Unavailable != "" {
			ask.Options = []AskOption{{ID: "decline", Label: preview.To.Unavailable}}
		}
	}
	if ev.Request.Control == ControlValidation {
		value, err := e.acceptValidationRequest(state, ev.Request.Validation, nextRevision)
		if err != nil {
			return Acceptance{}, nil, false, err
		}
		ask.Validation = value
		_, ask.Options = state.validationOffer(*value)
	}
	if ev.Request.Control == ControlSelectRoute {
		if _, err := e.routeRequestDue(state, true); err != nil {
			return Acceptance{}, nil, false, err
		}
		if err := validateRouteGateCandidates(ev.Request.RouteGates); err != nil {
			return Acceptance{}, nil, false, err
		}
		if current, err := e.routeGatesCurrent(state, ev.Request.RouteGates); err != nil {
			return Acceptance{}, nil, false, err
		} else if !current {
			return Acceptance{}, nil, false, validationError("initial route requires the current complete gate catalogue")
		}
		for _, gate := range ev.Request.RouteGates {
			if gate == settings.BlackboxQAID || gate == settings.WhiteboxQAID {
				return Acceptance{}, nil, false, &RejectedError{
					Code:   CodeReviewDecisionRejected,
					Detail: fmt.Sprintf("slice route candidates cannot carry the built-in QA mode %q; ordinary QA is not selected or executed per slice", gate),
				}
			}
		}
		ask.RouteGates = slices.Clone(ev.Request.RouteGates)
		ask.BaseGeneration = state.requirementGeneration()
	}
	state.PendingAsks[requestID] = ask
	token := freshnessToken(nextRevision, RequestID(requestID))
	return Acceptance{
		EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED",
		Revision: nextRevision, RequestID: requestID, FreshnessToken: token,
	}, state, true, nil

}

// admitDecide admits a decision on a pending Ask.
func (e *Engine) admitDecide(ev Event, digest string, state *State, revision, nextRevision uint64, input Observation) (Acceptance, *State, bool, error) {
	if len(ev.Decide.Additional) == 0 {
		return e.admitSingleDecide(ev, digest, state, revision, nextRevision, input)
	}
	decisions := append([]DecidePayload{*ev.Decide}, ev.Decide.Additional...)
	// Settle decisions against their displayed facts before a revision changes
	// the requirement generation; dispatch still waits for the complete response.
	slices.SortStableFunc(decisions, func(a, b DecidePayload) int {
		priority := func(d DecidePayload) int {
			if state.PendingAsks[string(d.Request)].Control == ControlRequestRequirementChange {
				return 1
			}
			return 0
		}
		return priority(a) - priority(b)
	})
	var accepted Acceptance
	for _, decision := range decisions {
		decision.Additional = nil
		item := ev
		item.Decide = &decision
		current, _, _, err := e.admitSingleDecide(item, digest, state, revision, nextRevision, input)
		if err != nil {
			return Acceptance{}, nil, false, err
		}
		if decision.Request == ev.Decide.Request {
			accepted = current
		}
	}
	return accepted, state, true, nil
}

func (e *Engine) admitSingleDecide(ev Event, digest string, state *State, revision, nextRevision uint64, input Observation) (Acceptance, *State, bool, error) {
	// Decision processing owns its mutable projection; the caller's event
	// must stay byte-exact for digest replay.
	data, err := json.Marshal(ev.Decide)
	if err != nil {
		return Acceptance{}, nil, false, err
	}
	var decision DecidePayload
	if err := json.Unmarshal(data, &decision); err != nil {
		return Acceptance{}, nil, false, err
	}
	ev.Decide = &decision
	// 两阶段第二段：request 存在、未决、token 为当前值、选项在
	// 落账选项集内。token 绑定 (当前 revision, requestID)：任何后续
	// 提交都会使旧 token 失效——STALE_FRESHNESS 拒绝且零状态变化。
	requestID := string(ev.Decide.Request)
	if _, err := e.Snapshot(revision, state).Freshness(RequestID(requestID)); err != nil {
		return Acceptance{}, nil, false, err
	}
	ask := state.PendingAsks[requestID]
	if want := freshnessToken(revision, RequestID(requestID)); ev.Decide.Token != want {
		return Acceptance{}, nil, false, &RejectedError{
			Code:   CodeStaleFreshness,
			Detail: fmt.Sprintf("request %q freshness token superseded by a later commit (current revision %d); re-fetch and resubmit", requestID, revision),
		}
	}
	if !ask.hasOption(ev.Decide.Choice) {
		return Acceptance{}, nil, false, &RejectedError{
			Code:   CodeInvalidChoice,
			Detail: fmt.Sprintf("choice %q not in options of request %q", ev.Decide.Choice, requestID),
		}
	}
	// 审查类业务控制：选项合法后先校验 typed 载荷并执行账目变换
	//（授权轮、纠正、拓扑、路线），再落决定。任一拒绝发生在 state
	// 变更之前——零状态变化。
	if ask.Control == ControlReset || ev.Decide.Reset != nil {
		if err := e.acceptResetDecision(state, &ask, ev.Decide, ev.resetPreview); err != nil {
			return Acceptance{}, nil, false, err
		}
	}
	if ask.Control == ControlContinueNode || ev.Decide.Continuation != nil {
		if err := e.acceptNodeContinuation(state, ask, ev.Decide); err != nil {
			return Acceptance{}, nil, false, err
		}
	}
	if reviewControl(ask.Control) || ev.Decide.Review != nil {
		if err := e.admitReviewDecision(state, ask, requestID, ev.Decide, nextRevision); err != nil {
			return Acceptance{}, nil, false, err
		}
	}
	// 需求变化控制：同一两段形态，typed Requirement 载荷（或 decline）
	// 在落决定前执行确认登记与重走范围变换；非该控制携此载荷一律
	// schema 拒绝。
	if ask.Control == ControlRequestRequirementChange || ev.Decide.Requirement != nil {
		if err := e.admitRequirementDecision(state, ask, requestID, ev.Decide, nextRevision, ev.requirementDocument); err != nil {
			return Acceptance{}, nil, false, err
		}
	}
	if ask.Control == ControlValidation || ev.Decide.Validation != nil {
		if err := e.acceptValidationDecision(state, ask, ev.Decide, nextRevision); err != nil {
			return Acceptance{}, nil, false, err
		}
	}
	ask.Resolved = true
	state.PendingAsks[requestID] = ask
	state.Decisions[requestID] = RecordedDecision{
		UserInput: ev.Decide.UserInput,
		RequestID: requestID, Control: ask.Control, Choice: ev.Decide.Choice,
		EventID: string(ev.ID), Revision: nextRevision, Validation: ev.Decide.Validation, Review: ev.Decide.Review, Reset: ev.Decide.Reset, Continuation: ev.Decide.Continuation,
	}
	if ask.Control == ControlContinueNode && ev.Decide.Choice == "approve" {
		for id, pending := range state.PendingAsks {
			if id != requestID && pending.Control == ControlContinueNode && !pending.Resolved {
				pending.Resolved = true
				state.PendingAsks[id] = pending
			}
		}
	}
	// Keep the request record after settlement so its request ID,
	// options, and resolved state remain independently inspectable. Decisions
	// remains the immutable decision history and also rejects later submissions.
	state.FrontierSettleHeld = true
	return Acceptance{
		EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED",
		Revision: nextRevision, RequestID: requestID,
		Confirmation: input.Confirmation,
	}, state, true, nil

}

func (e *Engine) admitWorkerResult(ev Event, state *State, revision, nextRevision uint64, input Observation) (Acceptance, *State, bool, error) {
	// Verify the issued provider before shared result admission and settlement.
	if err := state.checkProvider(ev.Result.Provider, state.actionProvider(ev.Result.ActionID)); err != nil {
		return Acceptance{}, nil, false, err
	}
	acceptance, wrote, err := e.admitWorkerResultRecord(state, ev.Result.ActionID, ev.Result, string(ev.ID), "", revision, nextRevision, input)
	if err != nil {
		return Acceptance{}, nil, false, err
	}
	if !wrote {
		return acceptance, nil, false, nil
	}
	// 挂起结果的配对属事务收尾单点（admit）；结果先到与回执先到
	// 共用该路径，完整审查随后等待独立 Operator 接纳。
	return acceptance, state, true, nil

}

// admitOperatorObservation admits an operator observation such as validation or review evidence.
func (e *Engine) admitOperatorObservation(ev Event, state *State, nextRevision uint64) (Acceptance, *State, bool, error) {
	if ev.Observation.Review != nil {
		status, err := e.acceptReviewVerification(state, ev.Observation, nextRevision)
		if err == nil && status != "DUPLICATE" {
			state.OperatorObservations = append(state.OperatorObservations, OperatorObservation{Subject: ev.Observation.Subject, Review: ev.Observation.Review, EventID: string(ev.ID), Revision: nextRevision})
		}
		if err != nil {
			return Acceptance{}, nil, false, err
		}
		return Acceptance{EventID: string(ev.ID), Kind: string(ev.Kind), Status: status, Revision: nextRevision, ActionID: ev.Observation.Subject}, state, true, nil
	}
	var err error
	switch ev.Observation.Validation.Kind {
	case "REQUIREMENT":
		err = e.acceptRequirementObservation(state, ev.Observation.Validation)
	default:
		err = e.acceptValidationObservation(state, ev.Observation, nextRevision)
	}
	if err != nil {
		return Acceptance{}, nil, false, err
	}
	return Acceptance{EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED", Revision: nextRevision}, state, true, nil
}

// admitHostActionReceipt admits the receipt of a host action.
func (e *Engine) admitHostActionReceipt(ev Event, digest string, state *State, revision, nextRevision uint64) (Acceptance, *State, bool, error) {
	// HostAction 回执接纳：provider 精确比对；已清账的
	// 回执按 payload digest 幂等/冲突；回执必须与 pending intent 的
	// operation 与参数 digest 精确一致；接纳即清账 intent。
	if err := state.checkHostActionProvider(ev.HostAction.ActionID, ev.HostAction.Provider); err != nil {
		return Acceptance{}, nil, false, err
	}
	actionID := ev.HostAction.ActionID
	payloadDigest := digestOfCanonical(ev.HostAction.wire())
	for _, failed := range state.HostActionFailures[actionID] {
		if failed.Digest == payloadDigest {
			return Acceptance{
				EventID: string(ev.ID), Kind: string(ev.Kind), Status: "DUPLICATE",
				Revision: revision, ActionID: actionID,
			}, nil, false, nil
		}
	}

	if original, known := state.HostIntent(actionID); known && original.Adapter != nil && nativeOperation(original.Adapter.Operation) && len(state.HostActionFailures[actionID]) != 0 && (ev.HostAction.Status == HostActionStatusFailed || ev.HostAction.Status == HostActionStatusUnknown) {
		return Acceptance{}, nil, false, &RejectedError{Code: CodeReceiptConflict, Detail: fmt.Sprintf("native call %q already has its failure fact", actionID)}
	}
	if reconciled, ok := state.ReconciledEffects[actionID]; ok && reconciled.UnknownReceipt != nil && reconciled.UnknownReceipt.Digest == payloadDigest {
		return Acceptance{EventID: string(ev.ID), Kind: string(ev.Kind), Status: "DUPLICATE", Revision: revision, ActionID: actionID}, nil, false, nil
	}
	if existing, seen := state.HostActionReceipts[actionID]; seen {
		if existing.Digest == payloadDigest {
			return Acceptance{EventID: string(ev.ID), Kind: string(ev.Kind), Status: "DUPLICATE", Revision: revision, ActionID: actionID}, nil, false, nil
		}
		if existing.Status != HostActionStatusUnknown || ev.HostAction.Status != HostActionStatusExecuted {
			return Acceptance{}, nil, false, &RejectedError{Code: CodeReceiptConflict, Detail: fmt.Sprintf("action %q host action receipt conflicts with recorded completion", actionID)}
		}
	}
	intent, exists := state.HostIntent(actionID)
	_, pending := state.PendingHostActions[actionID]
	if !exists {
		return Acceptance{}, nil, false, &RejectedError{
			Code:   CodeUnknownAction,
			Detail: fmt.Sprintf("host action receipt references unknown or settled intent %q", actionID),
		}
	}
	if intent.Operation != ev.HostAction.Operation || intent.PayloadDigest != ev.HostAction.PayloadDigest {
		return Acceptance{}, nil, false, &RejectedError{
			Code: CodeIntentMismatch,
			Detail: fmt.Sprintf("receipt for %q does not match pending intent (operation %q vs %q, payload %s vs %s)",
				actionID, ev.HostAction.Operation, intent.Operation, ev.HostAction.PayloadDigest, intent.PayloadDigest),
		}
	}
	if intent.Correlation != "" && intent.Correlation != ev.HostAction.Correlation {
		return Acceptance{}, nil, false, &RejectedError{
			Code:   CodeIntentMismatch,
			Detail: fmt.Sprintf("receipt for %q does not match pending intent correlation %q vs %q", actionID, ev.HostAction.Correlation, intent.Correlation),
		}
	}
	if err := e.validateHostActionEvidence(intent, ev.HostAction); err != nil {
		return Acceptance{}, nil, false, err
	}
	receipt := HostActionReceipt{
		ActionID: actionID, Operation: ev.HostAction.Operation, Step: intent.Step, AdapterOperation: ev.HostAction.AdapterOperation,
		Provider: ev.HostAction.Provider, Correlation: ev.HostAction.Correlation,
		PayloadDigest: ev.HostAction.PayloadDigest, Status: ev.HostAction.Status,
		FailureClass: ev.HostAction.FailureClass, Reason: ev.HostAction.Reason,
		AdapterEvidence: ev.HostAction.AdapterEvidence, Digest: payloadDigest,
	}
	if ev.HostAction.Status == HostActionStatusFailed {
		state.HostActionFailures[actionID] = append(state.HostActionFailures[actionID], receipt)
		if !pending {
			return Acceptance{EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED", Revision: nextRevision, ActionID: actionID}, state, true, nil
		}
		// 回执是观察事实照常落账；失败路由与 intent 清算是业务后果
		//——屏障期挂起至解除事务统一执行。
		if state.holdFailureRoute(actionID, "host action", nextRevision) {
			return Acceptance{
				EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED", Revision: nextRevision,
				ActionID: actionID,
			}, state, true, nil
		}
		route := state.applyFailedHostActionRouting(actionID, receipt, nextRevision)
		return Acceptance{
			EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED", Revision: nextRevision,
			ActionID: actionID, FailureClass: string(route.Class), RecoveryAction: string(route.Action),
		}, state, true, nil
	}
	if ev.HostAction.Status == HostActionStatusExecuted && intent.Adapter != nil {
		if err := validateResourceReceipt(intent, receipt); err != nil {
			return Acceptance{}, nil, false, err
		}
	}
	if ev.HostAction.Status == HostActionStatusExecuted && intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" {
		if _, _, err := validateCandidateReceipt(state.NativeVCS(), intent, receipt); err != nil {
			return Acceptance{}, nil, false, err
		}
	}
	if previous, ok := state.HostActionReceipts[actionID]; ok && previous.Status == HostActionStatusUnknown && receipt.Status == HostActionStatusExecuted {
		effect := state.ReconciledEffects[actionID]
		if effect.Status != "SUPERSEDED" && effect.Status != "WITHDRAWN" {
			effect = ReconciledEffect{ActionID: actionID, Operation: intent.Operation, AdapterOperation: receipt.AdapterOperation, ObservationDigest: receipt.Digest, Status: "FULFILLED", Revision: nextRevision, UnknownReceipt: &previous}
		}
		if effect.UnknownReceipt == nil {
			effect.UnknownReceipt = &previous
		}
		state.ReconciledEffects[actionID] = effect
	}
	state.HostActionReceipts[actionID] = receipt
	// The executed receipt proves a recovery execution; business failures are
	// counted by result acceptance, while other finite policies count execution.

	if ev.HostAction.Status == HostActionStatusUnknown {
		state.RecoveryRecords = append(state.RecoveryRecords, RecoveryRecord{
			ActionID: actionID, Class: definition.FailureSideEffectUnknown,
			Action: RecoveryReconcile, Detail: "host action receipt is UNKNOWN; reconcile external facts before retrying",
			Revision: nextRevision,
		})
		return Acceptance{EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED", Revision: nextRevision, ActionID: actionID, RecoveryAction: string(RecoveryReconcile)}, state, true, nil
	}
	// Completed effects settle at the transaction boundary, including while
	// held behind a requirement barrier.
	if !slices.Contains(state.HeldHostSettles, actionID) {
		state.HeldHostSettles = append(state.HeldHostSettles, actionID)
	}
	if state.requirementChangePending() {
		state.RecoveryRecords = append(state.RecoveryRecords, RecoveryRecord{
			ActionID: actionID,
			Detail:   "executed host action receipt recorded; its intent settlement and frontier settle are held while the requirement change barrier holds",
			Revision: nextRevision,
		})
	}

	return Acceptance{
		EventID: string(ev.ID), Kind: string(ev.Kind), Status: "ACCEPTED",
		Revision: nextRevision, ActionID: actionID,
	}, state, true, nil

}

// completeResult 在 result（或配对的暂存 result）接纳后处理对应 expected
// 项。PASS 完成 step 并补位；失败先按 failure-class 路由。引擎瞬态和
// UNKNOWN/用户动作路径保留当前 Attempt，不把 engine 故障伪装成 agent。
// resultPayloadDigest 是 worker result 的结果级摘要定义（唯一计算点）：
// canonical 编码涵盖 action 身份、provider、outcome、载荷摘要、失败类与
// 审查证据，不含事件 ID——同一载荷换事件 ID 仍按它判幂等/冲突。
func resultPayloadDigest(payload *WorkerResultPayload) string {
	return digestOfCanonical(payload)
}

// workerResultRecord preserves the same payload and digest for admission,
// staging, and archival.
func workerResultRecord(payload *WorkerResultPayload) WorkerResult {
	return WorkerResult{WorkerResultPayload: *payload, Digest: resultPayloadDigest(payload)}
}

// workerResultPayloadOf 从台账记录还原接纳核心的载荷形态（隔离重放路径）。
func workerResultPayloadOf(record WorkerResult) *WorkerResultPayload {
	return &record.WorkerResultPayload
}

func (result *WorkerResultPayload) fromTermination(end *ExecutionObservation) bool {
	return result.Outcome == OutcomeRuntimeError && end != nil && result.PayloadDigest == digestOfCanonical(end)
}

// admitWorkerResultRecord owns exact execution qualification, semantic replay,
// staging, and settlement for both normal submissions and recovered evidence.
func (e *Engine) admitWorkerResultRecord(state *State, actionID string, result *WorkerResultPayload, eventID, requestID string, revision, nextRevision uint64, input Observation) (Acceptance, bool, error) {
	payloadDigest := resultPayloadDigest(result)
	attempt, execution, err := state.workerResultExecution(result)
	if err != nil {
		return Acceptance{}, false, err
	}
	existing, accepted := state.Results[actionID]
	current, hasCurrent := state.CurrentAttempt(attempt.Task)
	// A submitted semantic interruption follows its unfinished task generation
	// across business retries. Native termination evidence belongs to one execution.
	end := execution.Termination()
	fromTermination := result.fromTermination(end)
	retryFeedback := result.FailureClass == definition.FailureAgentRecoverable && !fromTermination && current.Generation == attempt.Generation
	if accepted && existing.Digest == payloadDigest ||
		state.RejectedResults[actionID].Payload.Digest == payloadDigest && hasCurrent &&
			(current.ID == attempt.ID || retryFeedback) && state.endedWorkCurrent(current, e.cfg.Definition) {
		return Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: "DUPLICATE", Revision: revision, ActionID: actionID}, false, nil
	}
	obsolete, obsoleteAction := state.ObsoleteActions[actionID]
	latest, _ := current.CurrentExecution()
	historical := obsoleteAction || !hasCurrent || current.ID != attempt.ID || latest.ID != execution.ID || execution.RetiredReason != "" || execution.InheritedReviewContext
	if !obsoleteAction && slices.ContainsFunc(state.RecoverableResults[actionID], func(prior WorkerResult) bool {
		return prior.Digest == payloadDigest
	}) {
		return Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: "DUPLICATE", Revision: revision, ActionID: actionID}, false, nil
	}
	nativeFailure := !historical && fromTermination
	if !historical && !nativeFailure && execution.Parent == "" && execution.TurnRetry != nil {
		turn := state.resultTurn(execution.TurnRetry)
		if turn == "" || result.TurnID != turn {
			wrote := state.archiveObsoleteResult(workerResultRecord(result))
			return Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: "OBSOLETE_RESULT", Revision: nextRevision, ActionID: actionID}, wrote, nil
		}
	}
	if nativeFailure {
		if result.SourceResult != execution.SourceResult {
			return Acceptance{}, false, &RejectedError{Code: CodeReceiptConflict, Detail: fmt.Sprintf("action %q native failure differs from its issued predecessor", actionID)}
		}
		if slices.ContainsFunc(state.RecoverableResults[actionID], func(prior WorkerResult) bool {
			return prior.Execution == result.Execution && prior.PayloadDigest == result.PayloadDigest
		}) {
			return Acceptance{}, false, &RejectedError{Code: CodeReceiptConflict, Detail: fmt.Sprintf("action %q native failure replayed with different bytes", actionID)}
		}
	}
	// An accepted result still governs replay from its own writer after settlement.
	if accepted && !nativeFailure && (existing.Execution == result.Execution || !historical) {
		if result.SourceResult != existing.Digest || !state.developmentOpen(actionID, e.cfg.Definition) {
			return Acceptance{}, false, &RejectedError{
				Code:   CodeReceiptConflict,
				Detail: fmt.Sprintf("action %q worker result replayed with different bytes (recorded %s, submitted %s)", actionID, existing.Digest, payloadDigest),
			}
		}
	}
	if obsoleteAction {
		conflicting := false
		for _, archived := range state.ObsoleteResults[actionID] {
			if archived.Execution != result.Execution {
				continue
			}
			if archived.Digest == payloadDigest {
				return Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: "OBSOLETE_RESULT", Revision: revision, ActionID: actionID}, false, nil
			}
			conflicting = true
		}
		if conflicting {
			return Acceptance{}, false, &RejectedError{Code: CodeReceiptConflict, Detail: fmt.Sprintf("obsolete action %q worker result replayed with different bytes", actionID)}
		}
		// 过期账保留原始证据供追溯：记录形态与接纳路径同源（含审查证据）。
		state.archiveObsoleteResult(workerResultRecord(result))
		state.RecoveryRecords = append(state.RecoveryRecords, RecoveryRecord{ActionID: actionID, Task: obsolete.Task, AttemptID: obsolete.AttemptID, Class: result.FailureClass, Action: RecoveryOperator, Detail: "late result belongs to an obsolete Attempt", Revision: nextRevision})
		return Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: "OBSOLETE_RESULT", Revision: nextRevision, ActionID: actionID}, true, nil
	}
	if historical {
		wrote := state.archiveObsoleteResult(workerResultRecord(result))
		if wrote {
			revision = nextRevision
		}
		return Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: "OBSOLETE_EXECUTION", Revision: revision, ActionID: actionID}, wrote, nil
	}
	mark := attempt.ReviewSeries
	if result.Review != nil && result.Review.Action != mark {
		return Acceptance{}, false, &RejectedError{
			Code: CodeReviewEvidenceRejected,
			Detail: fmt.Sprintf("dispatch %q was issued for the %q review series; its evidence declares %s (review evidence is only admissible from a dispatch issued for the same series)",
				actionID, mark, result.Review.Action),
		}
	}
	if result.Review != nil {
		if err := state.reviewAdmission(result.Review, actionID, state.DispatchIssueRevisions[actionID]); err != nil {
			return Acceptance{}, false, err
		}
	}
	if execution.Reference.Provider == "" || end == nil && !state.executionProgressResult(*result) {
		return state.stageWorkerResult(workerResultRecord(result), eventID, revision, nextRevision, false, "STAGED")
	}
	if state.validationDispatchBlocked(actionID) || state.abortRequested() {
		return state.stageWorkerResult(workerResultRecord(result), eventID, revision, nextRevision, false, "STAGED")
	}
	if attempt.Ended {
		if !attempt.AwaitingResult {
			return Acceptance{}, false, &RejectedError{Code: CodeStaleAttempt, Detail: "completed attempt has no unfinished result duty"}
		}
		if e.dispatchCostHeld(state, actionID) {
			return state.stageWorkerResult(workerResultRecord(result), eventID, revision, nextRevision, false, StatusCostPending)
		}
		attempt.AwaitingResult = false
		state.storeAttempt(attempt, false)
		state.recordLateResult(actionID, attempt.Task, eventID, nextRevision)
	}
	// 重走态的 floor 判定与按声明终止只在标记的系列上执行——系列身份
	// 的唯一权威是签发标记（见上方的一致性判定）。
	if mark != "" {
		if series, ok := state.ReviewSeries.Series(mark); ok && series.FreshOwed && state.DispatchIssueRevisions[actionID] < series.FreshFloor {
			return e.terminateSupersededDispatch(state, actionID, mark, workerResultRecord(result), eventID, requestID, nextRevision)
		}
	}
	record := workerResultRecord(result)
	// Missing submissions close their business attempt without waiting for metering.
	missingSubmission := record.InvalidReason != "" && record.Outcome == OutcomeRuntimeError
	if !missingSubmission && !state.executionProgressResult(*result) && e.dispatchCostHeld(state, actionID) {
		return state.stageWorkerResult(record, eventID, revision, nextRevision, false, StatusCostPending)
	}

	refill, err := e.completeResult(state, record, nextRevision, input)
	if err != nil {
		return Acceptance{}, false, err
	}
	acceptance := Acceptance{
		EventID: eventID, Kind: string(KindWorkerResult), Status: "ACCEPTED",
		Revision: nextRevision, ActionID: actionID, Refill: refill,
	}
	if rejected, ok := state.RejectedResults[actionID]; ok {
		acceptance.Status = rejected.Status
	}
	if _, obsolete := state.ObsoleteActions[actionID]; obsolete && len(state.ObsoleteResults[actionID]) > 0 {
		acceptance.Status = "OBSOLETE_RESULT"
	}
	if class := record.FailureClass; class != "" {
		recoveryAction := RouteFailure(class).Action
		if len(state.RecoveryRecords) > 0 {
			last := state.RecoveryRecords[len(state.RecoveryRecords)-1]
			if last.ActionID == actionID && last.Revision == nextRevision {
				recoveryAction = last.Action
			}
		}
		acceptance.FailureClass = string(class)
		acceptance.RecoveryAction = string(recoveryAction)
	}
	return acceptance, true, nil
}

// Staging preserves delivered evidence until its receipt and execution
// authorization both allow the common result acceptance path to run.
// status is the acceptance boundary the result is held at (STAGED for a
// missing/unknown receipt; COST_PENDING while the metering source is pending).
func (s *State) stageWorkerResult(record WorkerResult, eventID string, revision, nextRevision uint64, reconcile bool, status string) (Acceptance, bool, error) {
	key := resultExecutionKey(record)
	if staged, exists := s.StagedResults[key]; exists {
		if staged.Digest == record.Digest {
			return Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: "DUPLICATE", Revision: revision, ActionID: record.ActionID}, false, nil
		}
		return Acceptance{}, false, &RejectedError{Code: CodeReceiptConflict, Detail: fmt.Sprintf("action %q already has a different staged worker result", record.ActionID)}
	}
	s.StagedResults[key] = record
	acceptance := Acceptance{EventID: eventID, Kind: string(KindWorkerResult), Status: status, Revision: nextRevision, ActionID: record.ActionID}
	if reconcile {
		acceptance.RecoveryAction = string(RecoveryReconcile)
	}
	return acceptance, true, nil
}

// terminateSupersededDispatch retains stale evidence and closes its task.
// The transaction's normal refill issues any outstanding fresh-review work.
func (e *Engine) terminateSupersededDispatch(state *State, actionID string, mark review.Action, record WorkerResult, eventID, requestID string, nextRevision uint64) (Acceptance, bool, error) {
	if err := state.retireReviewDispatch(actionID, mark, requestID, nextRevision); err != nil {
		return Acceptance{}, false, err
	}
	state.archiveObsoleteResult(record)
	return Acceptance{
		EventID: eventID, Kind: string(KindWorkerResult), Status: "OBSOLETE_DISPATCH",
		Revision: nextRevision, ActionID: actionID,
	}, true, nil
}

// pairSuspendedResults admits staged exact-execution results through the common
// result owner after original registration and termination are known. A sequence
// gate keeps evidence staged until it opens; rejected admission restores its
// original transaction snapshot.
func (e *Engine) pairSuspendedResults(state *State, nextRevision uint64, input Observation) (int, []string) {
	if len(state.StagedResults) == 0 {
		return 0, nil
	}
	paired := 0
	var refills []string
	// 一次配对可能开门（产品审结论重新 PASS）使同批另一条挂起条目变为
	// 可配——迭代到不动点，两种完成顺序终态等价。
	for {
		ids := make([]string, 0, len(state.StagedResults))
		for key, staged := range state.StagedResults {
			actionID := staged.ActionID
			_, execution, err := state.Execution(staged.Execution)
			if err != nil || execution.Reference.Provider == "" || execution.Termination() == nil && !state.executionProgressResult(staged.WorkerResultPayload) {
				continue
			}

			if state.validationDispatchBlocked(actionID) {
				continue
			}
			// 计量来源仍 PENDING 的暂存结果保持挂起：lifecycle stop 证据落定
			// 的下一事务在同一配对路径补齐。
			if !state.executionProgressResult(staged.WorkerResultPayload) && e.dispatchCostHeld(state, actionID) {
				continue
			}
			ids = append(ids, key)
		}
		slices.Sort(ids)
		progressed := false
		for _, key := range ids {
			actionID := state.StagedResults[key].ActionID
			snapshot, cloneErr := cloneState(state)
			if cloneErr != nil {
				continue
			}
			payload := workerResultPayloadOf(state.StagedResults[key])
			pairAcceptance, _, err := e.admitWorkerResultRecord(state, actionID, payload, "pair:"+actionID, "", nextRevision, nextRevision, input)
			if err != nil {
				*state = *snapshot
				if errors.Is(err, errFactRequired) {
					return paired, refills
				}
				if isSequenceGate(err) {
					// 顺序门未开：回执已在账，暂存保留、配对挂起——开门迁
					// 移（含本批更早条目开门后的下一轮迭代）自动补配对。
					state.RecoveryRecords = append(state.RecoveryRecords, RecoveryRecord{
						ActionID: actionID,
						Detail:   "the staged result stays pending until the product-review conclusion re-passes",
						Revision: nextRevision,
					})
				} else {
					// 其余接纳失败同样不作废：暂存保留、配对挂起，每次尝试
					// 都留痕（重试不静默）——账本变化后的下一次收尾再试，
					// 派发的新结果照常经对账路径入账。
					state.RecoveryRecords = append(state.RecoveryRecords, RecoveryRecord{
						ActionID: actionID,
						Detail:   fmt.Sprintf("the staged result stays suspended; the pairing attempt failed: %v", err),
						Revision: nextRevision,
					})
				}
				continue
			}
			delete(state.StagedResults, key)
			paired++
			progressed = true
			refills = append(refills, pairAcceptance.Refill...)
		}
		if !progressed {
			return paired, refills
		}
	}
}

// prepareResult executes the issued step's result predicate through the review
// and validation content owners. Failure-only transport results keep their
// declared recovery domain; the predicate does not require a PASS conclusion.
func (e *Engine) prepareResult(state *State, record WorkerResult, key TaskKey, nextRevision uint64) (*Validation, error) {
	for _, step := range e.cfg.Definition.Steps {
		if step.Header.ID != key.Step {
			continue
		}
		for _, ref := range step.IO.Postconditions {
			if ref.ID != reviewResultPredicate {
				continue
			}
			if e.businessTask(key) && record.Outcome == OutcomeRuntimeError && (record.FailureClass == definition.FailureTransientEngine || record.FailureClass == definition.FailureAgentRecoverable) {
				if record.Validation == nil {
					return nil, nil
				}
				if state.validationRole(key, e.cfg.Definition) != definition.HandlerQAExecution || !record.Validation.Checkpoint || record.Validation.Execution == nil {
					return nil, validationError("runtime progress requires a QA execution checkpoint")
				}
				next, err := e.prepareValidationResult(state, record, nextRevision)
				if err != nil {
					return nil, validationReject(err)
				}
				return next, nil
			}
			if record.Outcome == OutcomePass && state.reviewSeriesBooked(review.Action(step.Payload.(definition.CompiledAgentStep).ReviewSeries)) && record.Review == nil {
				return nil, &RejectedError{Code: CodeReviewEvidenceRejected, Detail: "signed review duty requires review evidence"}
			}
			if record.Review != nil {
				if err := e.prepareReviewResult(state, record); err != nil {
					return nil, err
				}
			}
			if record.FailureClass == "" && state.validationRole(key, e.cfg.Definition) != "" {
				next, err := e.prepareValidationResult(state, record, nextRevision)
				if err != nil {
					return nil, validationReject(err)
				}
				return next, nil
			}
			return nil, nil
		}
	}
	return nil, &RejectedError{Code: CodeGuardBlockedBug, Detail: fmt.Sprintf("step %s has no implemented result predicate", key.Step)}
}

func (e *Engine) completeResult(state *State, record WorkerResult, nextRevision uint64, input Observation) ([]string, error) {
	if !state.validationDispatchCurrent(record.ActionID, e.cfg.Definition) {
		return nil, e.retireSupersededValidationResult(state, record)
	}
	pending := state.PendingActions()[record.ActionID]
	key := pending.Task
	if record.InvalidReason != "" {
		status := "REJECTED_INVALID_RESULT"
		if record.Outcome == OutcomeRuntimeError {
			status = "REJECTED_INCOMPLETE_RESULT"
		}
		return nil, state.endInvalidAttempt(record.ActionID, status, &RejectedError{Detail: record.InvalidReason}, record, nextRevision)
	}
	class := record.FailureClass
	preparedValidation, err := e.prepareResult(state, record, key, nextRevision)
	if err != nil {
		if e.requiredFact.Kind != 0 {
			return nil, errFactRequired
		}
		if rejected, ok := err.(*RejectedError); ok && (rejected.Code == CodeReviewEvidenceRejected || rejected.Code == CodeValidationEvidenceRejected) {
			return nil, state.endInvalidAttempt(record.ActionID, "REJECTED_INVALID_RESULT", rejected, record, nextRevision)
		}
		return nil, err
	}
	if preparedValidation != nil {
		state.Validation = preparedValidation
	}
	if e.businessTask(key) && record.Outcome == OutcomeRuntimeError && class == definition.FailureTransientEngine {
		return nil, state.endInvalidAttempt(record.ActionID, OutcomeRuntimeError, &RejectedError{Detail: "worker reported runtime error"}, record, nextRevision)
	}
	if class == "" && state.validationRole(key, e.cfg.Definition) != "" {
		if record.Validation != nil && record.Validation.Checkpoint {
			state.RecoverableResults[record.ActionID] = append(state.RecoverableResults[record.ActionID], record)
			return nil, nil
		}
		if role := state.validationRole(key, e.cfg.Definition); role == definition.HandlerDevelopmentBatch || role == definition.HandlerRepair && record.Validation.Development != nil || record.Validation != nil && record.Validation.Status == "CONTINUE" {
			if previous, ok := state.Results[record.ActionID]; ok {
				state.RecoverableResults[record.ActionID] = append(state.RecoverableResults[record.ActionID], previous)
			}
			state.Results[record.ActionID] = record
			return nil, nil
		}
	}
	if class != "" {
		route := RouteFailure(class)
		if route.Action == RecoveryAgent && e.businessTask(key) {
			_, execution, _ := state.Execution(record.Execution)
			end := execution.Termination()
			prior := state.Results[record.ActionID]
			if end != nil && end.Cause == ExecutionCompleted && prior.Execution == record.Execution && state.developmentUnfinished(prior) {
				route.Action = RecoveryWait
			} else {
				reason := record.InterruptionReason
				if reason == "" {
					reason = "worker reported business execution failure: " + string(class)
				}
				return nil, state.endInvalidAttempt(record.ActionID, OutcomeRuntimeError, &RejectedError{Detail: reason}, record, nextRevision)
			}
		}
		recovery := RecoveryRecord{ActionID: record.ActionID, Task: key, AttemptID: pending.AttemptID, Class: class, Action: route.Action, Detail: route.ActionDetail(), InterruptionReason: record.InterruptionReason, BlockingFact: record.BlockingFact, Revision: nextRevision}
		state.recordExecutionRecovery(recovery, record.Execution)
		if route.Action != RecoveryFail {
			state.RecoverableResults[record.ActionID] = append(state.RecoverableResults[record.ActionID], record)
			return nil, nil
		}
	}

	if record.Review != nil {
		if attempt, ok := state.ActiveAttempts()[key]; ok {
			attempt.AwaitingResult = false
			state.storeAttempt(attempt, true)
		}
	}
	if err := state.terminalizeTask(key); err != nil {
		return nil, err
	}
	if previous, ok := state.Results[record.ActionID]; ok && previous.Validation != nil && previous.Validation.Status == "CONTINUE" {
		state.RecoverableResults[record.ActionID] = append(state.RecoverableResults[record.ActionID], previous)
	}
	state.Results[record.ActionID] = record
	if record.Review == nil {
		state.releaseAttempt(key, true)
	}
	if record.Outcome != OutcomePass {
		// FAIL 路由经终态化释放了容量：收尾补位据此执行（PASS 的补位在本
		// 函数尾部完成路径）。
		state.routingReleasedCapacity = true
		return nil, nil
	}
	return e.completePass(state, key, nextRevision, input)
}

func (e *Engine) completePass(state *State, task TaskKey, nextRevision uint64, input Observation) ([]string, error) {
	if state.validationRole(task, e.cfg.Definition) == "" && state.passResultCompletesStep(task.Step, e.reviewSeriesOf) {
		if err := state.CompleteStep(task.Step, e.cfg.Definition); err != nil {
			return nil, fmt.Errorf("protocol: complete step %s: %w", task.Step, err)
		}
	}
	if err := state.settleFrontierSteps(e.cfg.Definition, e.cfg.InternalSteps); err != nil {
		return nil, err
	}
	return e.refill(state, nextRevision, input)
}

// applyFailedHostActionRouting 执行一条 FAILED host action 回执的失败路由：
// 原生 FAILED 保留原状态；其它 adapter 按既有恢复契约对账。
// 立即接纳与屏障解除的统一执行共用本函数。
func (s *State) applyFailedHostActionRouting(actionID string, receipt HostActionReceipt, nextRevision uint64) FailureRoute {
	route := RouteFailure(receipt.FailureClass)
	s.appendRecovery(RecoveryRecord{
		ActionID: actionID, Class: route.Class, Action: route.Action,
		Detail: route.ActionDetail(), Revision: nextRevision,
	})
	if route.Action == RecoveryFail {
		intent := s.PendingHostActions[actionID]
		if intent.Adapter == nil || !nativeOperation(intent.Adapter.Operation) {
			delete(s.PendingHostActions, actionID)
		}
	}
	return route
}

// terminalizeTask uses the legal terminal edge and releases task bookkeeping.
// Result admission, replacement and termination share this completion boundary.
func (s *State) terminalizeTask(key TaskKey) error {
	if s.TaskStatusOf(key) != TaskTerminal {
		if err := s.TransitionTask(key, TaskTerminal); err != nil {
			return &RejectedError{Code: CodeIllegalTransition, Detail: fmt.Sprintf("complete %s: %v", key.String(), err)}
		}
	}
	s.removeTaskBookkeeping(key)
	return nil
}

// refill 按 「submit 接纳事件后立即继续 Decide/SelectIssued」：对推进后
// 的视图重新决策，Ready 计划经 SelectIssued 按容量裁剪后落账（复用与
// IssueFromPlan 完全相同的签发语义）。修订屏障期间静默扣发：
// 触发本函数的回执/结果/决定事件本身合法且必须接纳，被冻结的只是"从中
// 继续签发新任务"这一步——屏障解除后的下一次提交会补进。
func (e *Engine) refill(state *State, nextRevision uint64, input Observation) ([]string, error) {
	if state.abortRequested() {
		return nil, nil
	}
	if state.requirementChangePending() {
		return nil, nil
	}
	if _, err := e.reconcileConfiguration(state, nextRevision); err != nil {
		return nil, err
	}
	if _, err := e.advanceValidation(state, nextRevision); err != nil {
		return nil, err
	}
	if err := e.releaseUpstreamVoidIfReleasable(state); err != nil {
		return nil, err
	}
	e.reconcileReviewAsks(state)
	plan, err := e.decide(state, nil)
	if err != nil {
		return nil, fmt.Errorf("protocol: refill decide: %w", err)
	}
	if plan.Next.Kind != KindReady {
		return nil, nil
	}
	identity, err := identityOfPlan(plan)
	if err != nil {
		return nil, fmt.Errorf("protocol: refill plan identity: %w", err)
	}
	issued, err := e.issue(state, plan, identity, Admission{Capacity: e.dispatchCapacity(state)}, nextRevision)
	if err != nil {
		var rejected *RejectedError
		if errors.As(err, &rejected) && rejected.Code == CodeGuardAllowanceBlocked {
			// 派发预算边界＝零签发，不是错误：触发本函数的回执/结果/决定事件
			// 本身合法且必须接纳（Ask 已由 advanceValidation 落账，随本事务提
			// 交）——与修订屏障的静默扣发同一形状。账目错位（BLOCKED_BUG）
			// 仍否决提交。
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, action := range issued {
		ids = append(ids, action.ActionID)
	}
	return ids, nil
}

// schemaForOperation resolves the operation and its schema only from the
// compiled canonical definition. Runtime configuration cannot add a second
// operation/schema authority for the same definition digest.
func (e *Engine) schemaForOperation(operation definition.OperationID) (definition.SchemaID, error) {
	var schema definition.SchemaID
	for _, step := range e.cfg.Definition.Steps {
		payload, ok := step.Payload.(definition.CompiledHostActionStep)
		if !ok || payload.Operation != operation {
			continue
		}
		if schema != "" && schema != payload.Schema {
			return "", &RejectedError{Code: CodeOperationSchemaInvalid, Detail: fmt.Sprintf("operation %q is bound to multiple schema IDs in the canonical definition", operation)}
		}
		schema = payload.Schema
	}
	if schema == "" {
		return "", &RejectedError{
			Code:   CodeOperationNotRegistered,
			Detail: fmt.Sprintf("operation %q is not registered by the canonical definition; refusing to persist intent (host executes nothing)", operation),
		}
	}
	return schema, nil
}

// normalizeHostActionParams keeps the wire object shape used by the typed
// adapter contract. Strings, arrays, and other free command forms are rejected
// before any state is loaded or changed.
func normalizeHostActionParams(params any) (map[string]any, error) {
	if params == nil {
		return map[string]any{}, nil
	}
	data, err := json.Marshal(params)
	var object map[string]any
	if err == nil {
		err = json.Unmarshal(data, &object)
	}
	if err != nil || object == nil {
		return nil, &RejectedError{Code: CodeFreeCommandForm, Detail: fmt.Sprintf("host action params must be a structured object, got %T", params)}
	}
	return object, nil
}

func (e *Engine) validateHostActionEvidence(intent HostActionIntent, receipt *HostActionReceiptPayload) error {
	switch intent.Operation {
	case HostActionExecuteAdapterOperation:
		if intent.Adapter == nil || receipt.AdapterEvidence == nil {
			return &RejectedError{Code: CodeIntentMismatch, Detail: "adapter receipt does not match the typed adapter intent"}
		}
		if receipt.AdapterOperation != intent.Adapter.Operation {
			return &RejectedError{Code: CodeIntentMismatch, Detail: fmt.Sprintf("adapter receipt operation %q does not match intent %q", receipt.AdapterOperation, intent.Adapter.Operation)}
		}
		schema, err := e.schemaForOperation(intent.Adapter.Operation)
		if err != nil {
			return err
		}
		if intent.Adapter.Schema != schema {
			return &RejectedError{Code: CodeIntentMismatch, Detail: fmt.Sprintf("adapter intent schema %q does not match canonical schema %q", intent.Adapter.Schema, schema)}
		}
		if _, err := decodeAdapterPayload(schema, true, receipt.AdapterEvidence.Values); err != nil {
			return err
		}
	default:
		return &RejectedError{Code: CodeIntentMismatch, Detail: fmt.Sprintf("pending host action operation %q is invalid", intent.Operation)}
	}
	return nil
}

func decodeAdapterPayload(schema definition.SchemaID, evidence bool, value map[string]any) (any, error) {
	label := "adapter parameters"
	if evidence {
		label = "adapter evidence"
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, &RejectedError{Code: CodeOperationSchemaInvalid, Detail: fmt.Sprintf("%s cannot be encoded for schema %q: %v", label, schema, err)}
	}
	decode := func(target any) error {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		return dec.Decode(target)
	}
	var target any
	switch schema {
	case definition.SchemaID("schema.workspace"):
		if !evidence {
			target = &WorkspaceParameters{}
		} else {
			target = &WorkspaceEvidence{}
		}
	case definition.SchemaID("schema.check"):
		if !evidence {
			target = &CheckParameters{}
		} else {
			target = &CheckEvidence{}
		}
	case definition.SchemaID("schema.cleanup"):
		if !evidence {
			target = &CleanupParameters{}
		} else {
			target = &WorkspaceCleanupReceipt{}
		}
	case definition.SchemaID("schema.candidate.review-range"):
		if !evidence {
			target = &CandidateParameters{}
		} else {
			target = &CandidateEvidence{}
		}

	default:
		return nil, &RejectedError{Code: CodeOperationSchemaInvalid, Detail: fmt.Sprintf("%s has no typed implementation for canonical schema %q", label, schema)}
	}
	if decodeErr := decode(target); decodeErr != nil {
		return nil, &RejectedError{Code: CodeOperationSchemaInvalid, Detail: fmt.Sprintf("%s does not match canonical schema %q: %v", label, schema, decodeErr)}
	}
	return target, nil
}

// digestOfCanonical 返回任意 wire 值 canonical 字节的 SHA-256 摘要
// （payload 级幂等判定输入；与事件级 digest 分开——重发允许换事件 ID，
// 不允许换回执字节）。
func digestOfCanonical(v any) string {
	data, err := canonicalJSON(v)
	if err != nil {
		return ""
	}
	return definition.Digest(data)
}

// checkProvider checks the identity supplied by the event against its owner.
func (s *State) checkProvider(observed, expected string) error {
	if observed == "" || observed != expected {
		return &RejectedError{
			Code:   CodeProviderMismatch,
			Detail: fmt.Sprintf("provider %q != original binding %q (no default downgrade)", observed, expected),
		}
	}
	return nil
}

// Freshness returns a pending request's token from this snapshot alone.
// Recovery requires its original current execution; plan holds affect display
// and replacement, without revoking that execution's decision token.
func (s Snapshot) Freshness(request RequestID) (string, error) {
	if s.State == nil {
		return "", &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	ask, exists := s.State.PendingAsks[string(request)]
	if !exists {
		if _, decided := s.State.Decisions[string(request)]; decided {
			return "", &RejectedError{Code: CodeRequestResolved, Detail: fmt.Sprintf("request %q already decided", request)}
		}
		return "", &RejectedError{Code: CodeUnknownRequest, Detail: fmt.Sprintf("request %q does not exist", request)}
	}
	if ask.Resolved {
		return "", &RejectedError{Code: CodeRequestResolved, Detail: fmt.Sprintf("request %q already decided", request)}
	}
	if ask.Control == ControlRecovery && (ask.Execution == nil || !s.State.executionCurrent(*ask.Execution)) {
		return "", &RejectedError{Code: CodeEventNotCurrent, Detail: "recovery request no longer owns the original execution"}
	}
	if ask.Control == ControlValidation && !s.State.PendingAskCurrent(ask, s.compiled) {
		return "", &RejectedError{Code: CodeEventNotCurrent, Detail: "validation request no longer owns the current obligation"}
	}
	if (ask.Control == ControlReviewFindingDecision || ask.Control == ControlRequestRequirementChange) && !s.State.PendingAskCurrent(ask, s.compiled) {
		return "", &RejectedError{Code: CodeEventNotCurrent, Detail: "review request no longer owns the current obligation"}
	}
	return freshnessToken(s.Revision, request), nil
}

// hasOption 报告选项是否在落账选项集内。
func (a PendingAsk) hasOption(id AskOptionID) bool {
	for _, option := range a.Options {
		if option.ID == id {
			return true
		}
	}
	return false
}

// expectedContains 报告任务是否在 expected 清单内。
func (s *State) expectedContains(key TaskKey) bool {
	for _, expected := range s.Expected {
		if expected == key {
			return true
		}
	}
	return false
}

// removeTaskBookkeeping 在任务到达 TERMINAL 时收回 expected 条目、
// pendingAction 与当前 Attempt；决策视图的 TERMINAL 状态保留。
func (s *State) removeTaskBookkeeping(key TaskKey) {
	kept := s.Expected[:0]
	for _, expected := range s.Expected {
		if expected != key {
			kept = append(kept, expected)
		}
	}
	s.Expected = kept
	if attempt, ok := s.CurrentAttempt(key); ok {
		s.storeAttempt(attempt, true)
	}
}

// prepareAdapterIntent owns the typed operation/schema checks and durable
// identity for both explicit HostActions and controller-required candidates.
func (e *Engine) prepareAdapterIntent(state *State, nextRevision uint64, operation definition.OperationID, params any, correlation string, parents ...*State) (HostActionIntent, error) {
	schema, err := e.schemaForOperation(operation)
	if err != nil {
		return HostActionIntent{}, err
	}
	normalized, err := normalizeHostActionParams(params)
	if err != nil {
		return HostActionIntent{}, err
	}
	decoded, err := decodeAdapterPayload(schema, false, normalized)
	if err != nil {
		return HostActionIntent{}, err
	}
	if nativeOperation(operation) {
		if state.requirementChangePending() && !(state.resetPending() && operation == "op.cleanup") {
			return HostActionIntent{}, validationError("native signing is frozen by requirement control")
		}
		switch operation {
		case "op.check":
			p := *decoded.(*CheckParameters)
			if !containsCheck(state.readyChecks(p, e.cfg.Definition), p) {
				return HostActionIntent{}, validationError("check parameters differ from approved execution inputs")
			}
			correlation = "check:" + digestOfCanonical(p)
		case "op.candidate":
			p := *decoded.(*CandidateParameters)
			if p.Stage == "PROMOTION" {
				if err := state.validateCurrentPromotion(p, e.cfg.Definition); err != nil {
					return HostActionIntent{}, err
				}
			} else {
				expected, ready, err := state.currentCandidateParameters(e.cfg.Definition)
				if err != nil || !ready || digestOfCanonical(p) != digestOfCanonical(expected) {
					return HostActionIntent{}, validationError("candidate parameters differ from current effect inputs")
				}
			}
			correlation = candidateCorrelation(p)
		case "op.workspace":
			p := *decoded.(*WorkspaceParameters)
			if !state.workspaceParametersCurrent(p, e.cfg.Definition, nil) {
				return HostActionIntent{}, validationError("workspace parameters differ from current registered inputs")
			}
			r := p.Resource
			r.Identity, r.Status = "", ""
			// Each unit prepares the shared development workspace as its own
			// responsibility; a replacement supersedes its redone unit's.
			var unit *TaskKey
			if r.Role == "development" {
				unit = p.Task
			}
			correlation = "workspace:" + digestOfCanonical(struct {
				Resource NativeResource
				Unit     *TaskKey `json:",omitempty"`
			}{r, unit})
		case "op.cleanup":
			p := *decoded.(*CleanupParameters)
			if !state.cleanupAuthorized(p, e.cfg.Definition, parents) || !state.cleanupParametersCurrent(p) {
				return HostActionIntent{}, validationError("cleanup parameters differ from its exact eligible resources")
			}
			targets := slices.Clone(p.Resources)
			for i := range targets {
				targets[i].Role, targets[i].Source, targets[i].Identity, targets[i].Status = "", "", "", ""
			}
			slices.SortFunc(targets, func(a, b NativeResource) int { return strings.Compare(a.ID, b.ID) })
			correlation = "cleanup:" + digestOfCanonical(targets)
		}
		if err := state.admitNativeSigning(HostActionIntent{Correlation: correlation}); err != nil {
			return HostActionIntent{}, err
		}
	}
	step := state.nextHostActionStep(e.cfg.Definition, operation)
	if operation == "op.workspace" {
		if decoded.(*WorkspaceParameters).Resource.Role == "child-target" {
			step = "children.workspace"
		} else {
			step = "workspace.materialize"
		}
	}
	if step == "" && nativeOperation(operation) {
		for _, compiled := range e.cfg.Definition.Steps {
			if owner, ok := compiled.Payload.(definition.CompiledHostActionStep); ok && owner.Operation == operation {
				step = compiled.Header.ID
				break
			}
		}
	}
	adapter := &AdapterHostAction{Operation: operation, Schema: schema, Params: normalized}
	first := fmt.Sprintf("hact:%s:%d", HostActionExecuteAdapterOperation, nextRevision)
	action := first
	for ordinal := 2; ; ordinal++ {
		if _, issued := state.HostIntent(action); !issued {
			break
		}
		action = fmt.Sprintf("%s:%d", first, ordinal)
	}
	return HostActionIntent{ActionID: action, Operation: HostActionExecuteAdapterOperation, Step: step, Adapter: adapter, PayloadDigest: digestOfCanonical(adapter), Correlation: strings.TrimSpace(correlation), Revision: nextRevision}, nil
}

func (e *Engine) dispatchCapacity(state *State) int {
	slots := e.cfg.Capacity
	for _, attempt := range state.ActiveAttempts() {
		if attempt.holdsDispatchCapacity() {
			slots--
		}
	}
	return max(0, slots)
}

func (e *Engine) qaDispatchCapacity(state *State) int {
	slots := state.Settings.Values.QACapacity
	for _, attempt := range state.ActiveAttempts() {
		if attempt.holdsDispatchCapacity() && qaRole(state.validationRole(attempt.Task, e.cfg.Definition)) {
			slots--
		}
	}
	return max(0, slots)
}

// selectIssued applies the configured QA admission limit to the canonical ready
// order. Shared development workspaces admit one writer in each signed set.
// Other independent work still fills available total capacity.
func (e *Engine) selectIssued(state *State, plan *Plan, admission Admission) (IssuedSet, error) {
	if plan.Next.Ready == nil {
		return SelectIssued(plan, admission)
	}
	slots := 0
	if state.Settings != nil {
		slots = e.qaDispatchCapacity(state)
	}
	selected := *plan
	ready := *plan.Next.Ready
	ready.Tasks = nil
	workspaces := map[string]bool{}
	for _, task := range plan.Next.Ready.Tasks {
		workspace := state.taskResource(task.Task, e.cfg.Definition)
		if workspace.Role == "development" && workspaces[workspace.ID] {
			continue
		}
		if state.Settings != nil && qaRole(state.validationRole(task.Task, e.cfg.Definition)) {
			if slots <= 0 {
				continue
			}
			slots--
		}
		ready.Tasks = append(ready.Tasks, task)
		if workspace.Role == "development" {
			workspaces[workspace.ID] = true
		}
	}
	selected.Next.Ready = &ready
	return SelectIssued(&selected, admission)
}

func (s *State) recordLateResult(action string, task TaskKey, eventID string, revision uint64) {
	record := RecoveryRecord{ActionID: action, Task: task, Detail: "late result reconciled against the terminal task", Revision: revision}
	if held := s.Events[eventID].Acceptance; held.Kind == string(KindWorkerResult) && held.Status == "QUARANTINED" {
		requests := s.requirementReleaseRequests(held.Revision)
		switch {
		case len(requests) == 1:
			record.RequestID = requests[0]
			record.Detail += " by requirement decision " + record.RequestID
		case len(requests) > 1:
			record.Detail += " by the grouped requirement decisions " + strings.Join(requests, ", ")
		}
	}
	s.appendRecovery(record)
}

func (s *State) businessSuspended(compiled *definition.CompiledDefinition) bool {
	if !s.parentReviewReady() || s.requirementChangePending() || s.abortRequested() {
		return true
	}
	switch s.Phase {
	case PhaseFinalizingCleanup:
		if s.pendingControl(compiled) {
			return true
		}
	case PhaseSliceReady, PhasePreparing:
		return true
	}
	return pipelineEnabled(compiled) && s.PreDevelopmentReviewsSatisfied() && !s.validationRequirementCurrent()
}

func (s *State) holdFailureRoute(action, kind string, revision uint64) bool {
	if !s.requirementChangePending() {
		return false
	}
	if !slices.Contains(s.HeldFailureRoutes, action) {
		s.HeldFailureRoutes = append(s.HeldFailureRoutes, action)
	}
	s.appendRecovery(RecoveryRecord{ActionID: action, Detail: "failed " + kind + " receipt recorded; its failure routing is held while the requirement change barrier holds", Revision: revision})
	return true
}
