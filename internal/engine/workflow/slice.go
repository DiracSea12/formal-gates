// slice.go 处理主运行的分片认领、child 启动携带的继承事实与回执资格。
package workflow

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// SliceChildBinding 是 child run 状态上的继承事实：分片身份（master run 与
// 分片名）加上继承结论绑定的需求 revision。产品审/技术审的整体结论来源就
// 是 MasterRunID——child 沿用 master 的整体产品/技术审选择与已有结论，不自行增加 series。
// InheritedIntake 保存创建时完整材料确认，不随后续 ParentChange 替换。
type SliceChildBinding struct {
	PlanID              string                      `json:"planId,omitempty"`
	ProjectionID        string                      `json:"projectionId,omitempty"`
	MasterRunID         string                      `json:"masterRunId"`
	SliceID             string                      `json:"sliceId"`
	RequirementRevision string                      `json:"requirementRevision"`
	InheritedIntake     *IntakeConfirmationReceipt  `json:"inheritedIntake,omitempty"`
	Coverage            *CoverageInventory          `json:"coverage,omitempty"`
	ParentChange        *ParentRequirementAuthority `json:"parentChange,omitempty"`
	ParentReset         *ResetAuthority             `json:"parentReset,omitempty"`
	ParentReviewPending bool                        `json:"parentReviewPending,omitempty"`
	ParentAbort         *AbortAuthority             `json:"parentAbort,omitempty"`
}

// SliceRunStart binds the child's origin and topology at initialization.
// FlowSelection supplies initialization without Config.Settings; a named
// configuration supplies its own current selection.
type SliceRunStart struct {
	Binding       SliceChildBinding
	Plan          *developmentplan.GranularityReview
	Topology      TopologyBinding
	FlowSelection *FlowSelection
}

// SliceReceipt binds the frozen checkpoint to its canonical content digest.
type SliceReceipt struct {
	Configuration *AppliedConfiguration      `json:"configuration,omitempty"`
	Continuation  *NodeContinuationAuthority `json:"continuation,omitempty"`
	Receipt       SliceTerminalReceipt       `json:"receipt"`
	Digest        string                     `json:"digest"`
}

type NodeContinuationAuthority struct {
	Decision RecordedDecision        `json:"decision"`
	Preview  NodeContinuationPreview `json:"preview"`
	Event    EventRecord             `json:"event"`
}

func (s *State) nodeContinuationAuthority() *NodeContinuationAuthority {
	d, ok := s.userNodeContinuationDecision()
	if !ok || d.Decision == nil {
		return nil
	}
	return &NodeContinuationAuthority{Decision: *d.Decision, Preview: *d.Preview, Event: s.Events[d.Decision.EventID]}
}

// Reopening retains the frozen checkpoint as evidence and resumes the same
// child work owner. The caller has accepted its user's exact work authority.
func (s *State) reopenSliceCheckpoint() error {
	if s.Phase != PhaseSliceReady {
		return nil
	}
	if s.SliceChild == nil || s.SliceReceipt == nil || s.SliceReceipt.verify() != nil {
		return validationError("重开片内工作需要原 checkpoint 证据")
	}
	s.SliceReceiptHistory = append(s.SliceReceiptHistory, *s.SliceReceipt)
	s.SliceReceipt = nil
	return s.TransitionPhase(PhaseDevelopmentParallel)
}

// SliceTerminalReceipt carries the successful child evidence needed by its
// master. It contains final results rather than a second copy of run state.
// Empty SelectedQA and ApprovedCases explicitly mean ordinary QA was not selected.
type SliceTerminalReceipt struct {
	ConfigurationRevision     uint64                                        `json:"configurationRevision,omitempty"`
	OriginRequirementRevision string                                        `json:"originRequirementRevision,omitempty"`
	ParentRequirement         *ParentRequirementAuthority                   `json:"parentRequirement,omitempty"`
	ParentReset               *ResetAuthority                               `json:"parentReset,omitempty"`
	Status                    RunPhase                                      `json:"status"`
	ChildRunID                string                                        `json:"childRunId"`
	SliceID                   string                                        `json:"sliceId"`
	MasterRunID               string                                        `json:"masterRunId"`
	Envelope                  definition.RunEnvelope                        `json:"envelope"`
	Snapshot                  string                                        `json:"snapshot"`
	Tree                      string                                        `json:"tree"`
	Digest                    string                                        `json:"digest"`
	RequirementRevision       string                                        `json:"requirementRevision"`
	Topology                  TopologyBinding                               `json:"topology"`
	RouteConfirmed            bool                                          `json:"routeConfirmed"`
	SelectedGates             []string                                      `json:"selectedGates"`
	FlowSelection             *FlowSelection                                `json:"flowSelection,omitempty"`
	Validation                SliceValidationReceipt                        `json:"validation"`
	DevelopmentChecks         map[string][]developmentplan.DevelopmentCheck `json:"developmentChecks,omitempty"`
	SelectedQA                []qa.ReviewKind                               `json:"selectedQA"`
	ApprovedCases             map[qa.ReviewKind]qa.AcceptanceManifest       `json:"approvedCases"`
	Cost                      *RunCost                                      `json:"cost"`
	OwnerTranscript           string                                        `json:"ownerTranscript,omitempty"`
	OwnerStartedAt            string                                        `json:"ownerStartedAt,omitempty"`
	OwnerEndedAt              string                                        `json:"ownerEndedAt,omitempty"`
	Abort                     *AbortAuthority                               `json:"abort,omitempty"`
	ResetRequestID            string                                        `json:"resetRequestId,omitempty"`
	LastEvent                 *SliceEventIdentity                           `json:"lastEvent,omitempty"`
	LastRequest               *SliceRequestIdentity                         `json:"lastRequest,omitempty"`
}

type SliceValidationReceipt struct {
	WaveID              string                  `json:"waveId"`
	Status              string                  `json:"status"`
	RequirementRevision string                  `json:"requirementRevision"`
	Generation          uint64                  `json:"generation"`
	RouteDigest         string                  `json:"routeDigest"`
	ExpectedDigest      string                  `json:"expectedDigest"`
	Candidate           qa.ValidationCandidate  `json:"candidate"`
	Scope               qa.ScopeMode            `json:"scope"`
	Results             []SliceValidationResult `json:"results"`
	// The child's problems delivered without repair travel with its evidence so
	// the master's delivery guarantee and lists include them.
	Deferred []ProblemDisposition `json:"deferred,omitempty"`
	Waived   []ProblemDisposition `json:"waived,omitempty"`
}

type SliceValidationResult struct {
	Target ValidationTarget `json:"target"`
	Result WorkerResult     `json:"result"`
}

type SliceEventIdentity struct {
	EventID   string `json:"eventId"`
	RequestID string `json:"requestId,omitempty"`
	Digest    string `json:"digest"`
	Revision  uint64 `json:"revision"`
}

type SliceRequestIdentity struct {
	RequestID      string `json:"requestId"`
	EventID        string `json:"eventId"`
	RequestDigest  string `json:"requestDigest"`
	DecisionDigest string `json:"decisionDigest"`
	Revision       uint64 `json:"revision"`
}

// CanonicalDigest uses the protocol's canonical wire digest, independently of
// sidecar whitespace. The Git tree identity remains the native content digest.
func (r SliceTerminalReceipt) CanonicalDigest() string { return digestOfCanonical(r) }

// requestDigest preserves the canonical event identity of external requests.
// Engine-generated requests are owned by PendingAsks; their offer excludes the
// settlement flag, so deciding or retiring an Ask does not change its evidence.
func (s *State) requestDigest(requestID string) string {
	if event, external := s.Events[requestID]; external {
		return event.Digest
	}
	ask := s.PendingAsks[requestID]
	ask.Resolved = false
	return digestOfCanonical(ask)
}

// sliceValidationReceipt is the child's validation evidence for its master: the
// wave's targets with their results and the problems delivered without repair.
// The master runs the complete checks again, so its own judgment of their
// failures stands instead of the child's.
func (s *State) sliceValidationReceipt(wave *ValidationWave) SliceValidationReceipt {
	exceptions := s.ValidationExceptions()
	receipt := SliceValidationReceipt{
		WaveID:              wave.ID,
		Status:              wave.Status,
		RequirementRevision: wave.RequirementRevision,
		Generation:          wave.Generation,
		RouteDigest:         wave.RouteDigest,
		ExpectedDigest:      wave.ExpectedDigest,
		Candidate:           wave.Candidate,
		Scope:               wave.Scope,
		Results:             []SliceValidationResult{},
		Deferred: slices.DeleteFunc(exceptions.Deferred, func(problem ProblemDisposition) bool {
			target := wave.Targets[problem.Target]
			return target != nil && target.Kind == validationTargetCheck
		}),
		Waived: exceptions.Waived,
	}
	for _, key := range sortedTargetKeys(wave) {
		target := wave.Targets[key]
		receipt.Results = append(receipt.Results, SliceValidationResult{Target: *target, Result: s.Results[target.ResultAction]})
	}
	return receipt
}

// CheckpointSlice commits successful child evidence, phase, owner cost and its
// closed interval together. Native observation and measurement belong to application;
// this transaction rechecks the existing validation/promotion admission owner.
func (e *Evaluation) CheckpointSlice(snapshot, tree string, owner *OwnerCost, endedAt string) error {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	if state.SliceChild == nil {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "slice checkpoint requires a slice child run"}
	}
	if state.SliceReceipt != nil {
		if state.SliceReceipt.Receipt.Snapshot == snapshot && state.SliceReceipt.Receipt.Tree == tree {
			return nil
		}
		return &RejectedError{Code: CodeReceiptConflict, Detail: "slice checkpoint is already frozen at a different native identity"}
	}
	if err := state.errWriteBarrier("slice checkpoint"); err != nil {
		return err
	}
	if state.Phase == PhaseTerminal || state.abortRequested() || state.pendingControl(e.cfg.Definition) || state.nativeDebt() || !state.DeliveryComplete(e.cfg.Definition) {
		return &RejectedError{Code: CodeEventNotCurrent, Detail: "slice checkpoint requires the concluded validation pipeline without an abort decision"}
	}
	if snapshot == "" || snapshot != state.PromotedSnapshot || tree == "" || tree != state.PromotedDigest {
		return &RejectedError{Code: CodeReceiptConflict, Detail: "slice checkpoint native snapshot/tree differs from the verified promotion"}
	}
	if state.OwnerTranscript != "" {
		if _, err := time.Parse(time.RFC3339Nano, endedAt); err != nil || owner == nil {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "slice checkpoint requires its measured owner cost and closed interval"}
		}
		state.costLedger().recordOwnerCumulative(*owner)
	} else if owner != nil {
		if endedAt != "" || !owner.Unmeasured() {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "slice checkpoint has no measured owner binding"}
		}
		state.costLedger().recordOwnerCumulative(*owner)
	} else if endedAt != "" {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "slice checkpoint has no owner binding to measure"}
	}
	r := e.baseSliceReceipt(state, PhaseSliceReady, endedAt)
	r.Snapshot, r.Tree, r.Digest = snapshot, tree, tree
	if _, plan, _ := state.confirmedDevelopmentPlan(); plan != nil {
		r.DevelopmentChecks = map[string][]developmentplan.DevelopmentCheck{}
		for _, batch := range plan.Batches {
			r.DevelopmentChecks[batch.ID] = state.plannedDevelopmentChecks(plan, batch)
		}
	}
	r.Validation = state.sliceValidationReceipt(state.currentValidationWave())
	r.SelectedQA = []qa.ReviewKind{}
	r.ApprovedCases = map[qa.ReviewKind]qa.AcceptanceManifest{}
	if configuration := state.configurationAuthority(); configuration != nil {
		r.ConfigurationRevision = configuration.Revision
	}

	for id, event := range state.Events {
		if r.LastEvent == nil || event.Acceptance.Revision > r.LastEvent.Revision {
			r.LastEvent = &SliceEventIdentity{EventID: id, RequestID: event.Acceptance.RequestID, Digest: event.Digest, Revision: event.Acceptance.Revision}
		}
	}
	for _, decision := range state.Decisions {
		if _, local := state.Events[decision.EventID]; !local {
			continue
		}
		if r.LastRequest == nil || decision.Revision > r.LastRequest.Revision {
			r.LastRequest = &SliceRequestIdentity{RequestID: decision.RequestID, EventID: decision.EventID, RequestDigest: state.requestDigest(decision.RequestID), DecisionDigest: state.Events[decision.EventID].Digest, Revision: decision.Revision}
		}
	}
	frozen, err := freezeReceipt(r)
	if err != nil {
		return err
	}
	frozen.Continuation, frozen.Configuration = state.nodeContinuationAuthority(), state.configurationAuthority()
	state.SliceReceipt = frozen
	if err := state.TransitionPhase(PhaseSliceReady); err != nil {
		return err
	}
	_, err = e.commit(state, revision)
	return err
}

func (s *State) verifySliceReceipt() error {
	for childID, receipt := range s.SliceReceipts {
		if receipt.Receipt.ChildRunID != childID || receipt.Receipt.MasterRunID != s.RunID || receipt.verify() != nil {
			return &RejectedError{Code: CodeStateIntegrityInvalid, Detail: "accepted slice receipt differs from its frozen identity or digest"}
		}
	}
	if s.SliceReceipt == nil {
		if s.Phase == PhaseSliceReady {
			return &RejectedError{Code: CodeStateIntegrityInvalid, Detail: "SLICE_READY requires its frozen receipt"}
		}
		return nil
	}
	r := s.SliceReceipt.Receipt
	if s.SliceChild == nil || (r.Status != PhaseSliceReady && r.Status != sliceStatusAborted) ||
		r.ChildRunID != s.RunID || r.MasterRunID != s.SliceChild.MasterRunID || r.SliceID != s.SliceChild.SliceID ||
		r.Status == PhaseSliceReady && (r.Snapshot != s.PromotedSnapshot || r.Tree != s.PromotedDigest || r.Digest != r.Tree) ||
		s.SliceReceipt.Digest != r.CanonicalDigest() {
		return &RejectedError{Code: CodeStateIntegrityInvalid, Detail: "slice receipt does not match its frozen child identity and digest"}
	}
	return nil
}

// verify checks the frozen receipt's own bindings. Current master eligibility
// is separate: a legal requirement or topology decision may supersede evidence.
// Gate results retain their original identities, including repair/carry evidence;
// the child loader and checkpoint own whether the final obligations concluded.
func (r SliceReceipt) verify() error {
	v := r.Receipt
	route := State{RouteConfirmed: v.RouteConfirmed, SelectedGates: v.SelectedGates, Topology: &v.Topology, FlowSelection: v.FlowSelection}
	identityComplete := v.ChildRunID != "" && v.MasterRunID != "" && v.SliceID != "" && v.RequirementRevision != ""
	checkpointCurrent := v.Status == PhaseSliceReady && v.Snapshot != "" && v.Tree != "" && v.Digest == v.Tree && v.Validation.Status == validationComplete && v.Validation.Candidate.Digest == v.Tree && v.Validation.RequirementRevision == v.RequirementRevision && v.Validation.RouteDigest == route.validationRouteDigest(route.RouteConfirmed)
	abortProven := v.Status == sliceStatusAborted && v.Abort != nil && v.Abort.Event.Digest != "" && v.Abort.Decision.RequestID != ""
	if r.Digest != v.CanonicalDigest() || !identityComplete || !checkpointCurrent && !abortProven {
		return &RejectedError{Code: CodeReceiptConflict, Detail: "slice receipt has inconsistent frozen bindings"}
	}
	return nil
}

// AcceptSliceReceipt is the sole master acceptance transaction. Its receipt map
// owns deduplication for cases and both cost contributions; no caller supplies
// increments. Discovery supplies the frozen evidence of a loader-validated child.
func (e *Evaluation) AcceptSliceReceipt(receipt SliceReceipt) error {
	revision, state := e.before.Revision, e.before.State
	if state == nil {
		return &RejectedError{Code: CodeNotInitialized, Detail: "engine state does not exist"}
	}
	if err := receipt.verify(); err != nil {
		return err
	}
	r := receipt.Receipt
	accepted, exists := state.SliceReceipts[r.ChildRunID]
	if exists && accepted.Configuration != nil && (receipt.Configuration == nil || accepted.Configuration.Revision > receipt.Configuration.Revision) {
		receipt.Configuration = accepted.Configuration
	}
	if exists && accepted.Continuation != nil && (receipt.Continuation == nil || accepted.Continuation.Decision.Revision >= receipt.Continuation.Decision.Revision) {
		receipt.Continuation = accepted.Continuation
	}
	if exists && accepted.Digest == receipt.Digest {
		return nil
	}
	if exists && accepted.Receipt.Status == sliceStatusAborted && r.Status == PhaseSliceReady {
		return nil
	}
	if exists && accepted.Receipt.Status == r.Status && state.SliceReceiptQualified(accepted) {
		return &RejectedError{Code: CodeReceiptConflict, Detail: "slice receipt differs within the same effective qualification"}
	}
	if err := state.errWriteBarrier("slice receipt acceptance"); err != nil && r.Status != sliceStatusAborted {
		return err
	}
	if (!state.SliceReceiptCurrent(receipt) && !state.abortedSliceMember(receipt)) || r.Envelope != e.cfg.Envelope {
		return &RejectedError{Code: CodeReceiptConflict, Detail: "slice receipt does not match the active master's exact claim, requirement, topology or version"}
	}
	if state.SliceReceipts == nil {
		state.SliceReceipts = map[string]SliceReceipt{}
	}
	if exists {
		state.SliceReceiptHistory = append(state.SliceReceiptHistory, accepted)
	}
	state.SliceReceipts[r.ChildRunID] = receipt
	ledger := state.costLedger()
	ledger.mergeDispatches(r.ChildRunID, r.Cost)
	var previous, next *OwnerCost
	if exists && accepted.Receipt.Cost != nil {
		previous = accepted.Receipt.Cost.Owner
	}
	if r.Cost != nil {
		next = r.Cost.Owner
	}
	ledger.replaceChildOwner(previous, next)
	if r.Status == sliceStatusAborted && state.SliceChildren[r.SliceID] == r.ChildRunID && !state.abortRequested() && r.Abort.Requirement == nil {
		id := abortedSliceRequest(receipt)
		state.PendingAsks[id] = PendingAsk{RequestID: id, Control: ControlAbort, Options: []AskOption{AbortOption()}}
	}
	_, err := e.commit(state, revision)
	return err
}

// sliceReceipt finds an accepted receipt, also one a later delivery replaced.
func (s *State) sliceReceipt(digest string) (SliceReceipt, bool) {
	for _, receipt := range slices.AppendSeq(slices.Clone(s.SliceReceiptHistory), maps.Values(s.SliceReceipts)) {
		if receipt.Digest == digest {
			return receipt, true
		}
	}
	return SliceReceipt{}, false
}

func abortedSliceRequest(receipt SliceReceipt) string {
	return "slice-aborted:" + receipt.Receipt.ChildRunID + ":" + receipt.Digest
}

// AbortedSlice returns the slice whose abort raised the request.
func (s *State) AbortedSlice(request string) string {
	for _, receipt := range s.SliceReceipts {
		if abortedSliceRequest(receipt) == request {
			return receipt.Receipt.SliceID
		}
	}
	return ""
}

func (s *State) abortedSliceMember(receipt SliceReceipt) bool {
	r := receipt.Receipt
	if r.Status != sliceStatusAborted || r.MasterRunID != s.RunID || s.Phase == PhaseTerminal {
		return false
	}
	for creation := s.ChildCreation; creation != nil; creation = creation.Previous {
		for _, child := range creation.Children {
			if child.RunID == r.ChildRunID && child.SliceID == r.SliceID && digestOfCanonical(creation.Topology) == digestOfCanonical(r.Topology) {
				return true
			}
		}
	}
	return false
}

// SliceReceiptQualified derives evidence qualification from the current claim,
// requirement and reset authority. Terminal readback uses the same bindings
// after the active write window has closed.
func (s *State) SliceReceiptQualified(receipt SliceReceipt) bool {
	r := receipt.Receipt
	if receipt.Configuration != nil && r.ConfigurationRevision < receipt.Configuration.Revision {
		return false
	}
	if authority := receipt.Continuation; authority != nil && (authority.Decision.Continuation.changesExecutionEpoch(authority.Preview.To) || authority.Preview.To.Kind == "route") {
		if r.LastRequest == nil || r.LastRequest.Revision < authority.Decision.Revision {
			return false
		}
		if r.LastRequest.Revision == authority.Decision.Revision && (r.LastRequest.RequestID != authority.Decision.RequestID || r.LastRequest.DecisionDigest != authority.Event.Digest) {
			return false
		}
	}
	if authority := receipt.Continuation; authority != nil && authority.Preview.To.Kind == "abort" && r.Status != sliceStatusAborted {
		return false
	}
	if !s.mergeMaster() {
		return false
	}
	claimCurrent := r.MasterRunID == s.RunID && slices.Contains(s.Topology.Slices, r.SliceID) && s.SliceChildren[r.SliceID] == r.ChildRunID
	carried := s.childReceiptCarried(receipt)
	requirementCurrent := r.RequirementRevision == s.RequirementRevision() || carried || r.Status == sliceStatusAborted
	topologyCurrent := digestOfCanonical(r.Topology) == digestOfCanonical(*s.Topology) || carried
	resetCurrent := r.Status == sliceStatusAborted || s.SliceResetAuthorities[r.ChildRunID].Decision.RequestID == r.ResetRequestID
	return claimCurrent && requirementCurrent && topologyCurrent && resetCurrent
}

// SliceReceiptCurrent admits activity only while the qualified receipt's master
// has no terminal, abort or requirement barrier.
func (s *State) SliceReceiptCurrent(receipt SliceReceipt) bool {
	return s.Phase != PhaseTerminal && !s.abortRequested() && s.errWriteBarrier("slice receipt acceptance") == nil && s.SliceReceiptQualified(receipt)
}

func (s *State) sliceReceiptProgress() (ready, expected int) {
	if !s.mergeMaster() {
		return 0, 0
	}
	for _, sliceID := range s.Topology.Slices {
		if receipt, accepted := s.SliceReceipts[s.SliceChildren[sliceID]]; accepted && receipt.Receipt.Status == PhaseSliceReady && receipt.Receipt.SliceID == sliceID && s.SliceReceiptCurrent(receipt) {
			ready++
		}
	}
	return ready, len(s.Topology.Slices)
}

// splitACOwners 校验 split 拓扑决定的验收条件责任映射并归一为
// map[AC-ID]owner：AC 宇宙＝当前确认需求冻结投影的验收条件（引擎内 REQ/AC
// 事实的唯一权威是 REQUIREMENT 观察冻结的需求文档）；每条 AC 恰一个主责
// owner；owner ∈ Slices ∪ {master-merge}。Slices 逐项唯一（认领键）与
// ACOwners 重复声明都在此可区分拒绝。
func (s *State) splitACOwners(decision *developmentplan.TopologyDecision) (map[string]string, error) {
	if s.Validation == nil || s.Validation.RequirementRevision != s.RequirementRevision() {
		return nil, fmt.Errorf("split binding requires the acceptance-condition universe of the confirmed requirement; submit the REQUIREMENT operator observation at revision %q first", s.RequirementRevision())
	}
	points, _ := requirement.ProjectPoints(s.Validation.Document)
	return developmentplan.SplitACOwners(decision, points)
}

// mergeRouteGates 是 split 绑定同事务锁定的合并验证顺序：
// merge-qa 在前、merge-gate 在后。
func mergeRouteGates() []string {
	return []string{settings.MergeQAID, settings.MergeGateID}
}

// copyTopology 深拷贝拓扑绑定（继承落账用）。
func copyTopology(binding TopologyBinding) TopologyBinding {
	copied := binding
	copied.Slices = slices.Clone(binding.Slices)
	copied.ACOwners = maps.Clone(binding.ACOwners)
	return copied
}

// inheritedReviewPass 报告 child 的整体审查结论是否经继承事实等价满足：
// 该系列已选，继承结论绑定的需求 revision 仍在确认账本内（含义不变的再确认按 carry
// 语义续用），且该系列无重走义务。与 master 侧 effectivePass 的判据同构
// （改动接纳判据本身，不建第二套判定路径）。
func (s *State) inheritedReviewPass(series review.Series) bool {
	return s.FlowNodeEnabled(string(series.Action)) && !s.SliceChild.ParentReviewPending && !series.FreshOwed && s.confirmedRequirementRevision(s.SliceChild.RequirementRevision)
}

// FreezeAbortedSlice replaces a success checkpoint with the abort authority only
// after registered cleanup is proven. Its frozen value survives state deletion
// in the ordinary terminal summary and is discovered through the same claim.
func (e *Evaluation) FreezeAbortedSlice(endedAt string) error {
	revision, s := e.before.Revision, e.before.State
	if s == nil || s.SliceChild == nil {
		return nil
	}
	d, ok := s.AbortDecision()
	record, recorded := s.AbortEvent()
	if !ok || !recorded || s.Phase != PhaseTerminal || !s.ResourcesCleaned() {
		return validationError("aborted slice receipt requires terminal cleanup and exact authority")
	}
	if s.SliceReceipt != nil && s.SliceReceipt.Receipt.Status == sliceStatusAborted {
		return nil
	}
	r := e.baseSliceReceipt(s, sliceStatusAborted, endedAt)
	r.Snapshot, r.Tree, r.Digest = s.AcceptedNativeSnapshot(), s.PromotedDigest, s.PromotedDigest
	r.Abort = &AbortAuthority{Decision: d, Event: record}
	r.LastEvent = &SliceEventIdentity{EventID: d.EventID, RequestID: d.RequestID, Digest: record.Digest, Revision: record.Acceptance.Revision}
	r.LastRequest = &SliceRequestIdentity{RequestID: d.RequestID, EventID: d.EventID, RequestDigest: s.requestDigest(d.RequestID), DecisionDigest: record.Digest, Revision: d.Revision}
	if s.SliceChild.ParentAbort != nil {
		r.Abort = s.SliceChild.ParentAbort
		r.LastRequest.RequestDigest = r.Abort.RequestDigest
	}
	frozen, err := freezeReceipt(r)
	if err != nil {
		return err
	}
	s.SliceReceipt = frozen
	_, err = e.commit(s, revision)
	return err
}

func (e *Engine) baseSliceReceipt(s *State, status RunPhase, endedAt string) SliceTerminalReceipt {
	return SliceTerminalReceipt{OriginRequirementRevision: s.SliceChild.RequirementRevision, ParentRequirement: s.SliceChild.ParentChange, ParentReset: s.SliceChild.ParentReset, Status: status, ChildRunID: s.RunID, SliceID: s.SliceChild.SliceID, MasterRunID: s.SliceChild.MasterRunID, Envelope: e.cfg.Envelope, RequirementRevision: s.RequirementRevision(), Topology: copyTopology(*s.Topology), RouteConfirmed: s.RouteConfirmed, SelectedGates: slices.Clone(s.SelectedGates), FlowSelection: s.FlowSelection, Cost: s.Cost, ResetRequestID: s.resetRequestID(), OwnerTranscript: s.OwnerTranscript, OwnerStartedAt: s.OwnerStartedAt, OwnerEndedAt: endedAt}
}

// freezeReceipt detaches the receipt's evidence from mutable state projections.
func freezeReceipt(receipt SliceTerminalReceipt) (*SliceReceipt, error) {
	data, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	var frozen SliceTerminalReceipt
	if err := json.Unmarshal(data, &frozen); err != nil {
		return nil, err
	}
	return &SliceReceipt{Receipt: frozen, Digest: frozen.CanonicalDigest()}, nil
}
