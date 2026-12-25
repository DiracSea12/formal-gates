// review.go 是开发前审查纯内核（internal/engine/review）在提交协议层的
// 嫁接点：原始审查结果保存、独立 Operator 核实接纳、审查类业务控制的
// DECIDE 账目变换、run phase 的门控推进与加载/提交边界的账本完整性
// 校验。持久化经 Engine 事务原子完成。
package workflow

import (
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

// 审查状态的持久化词汇（与 review 内核的封闭字符串同值）。
const (
	reviewStatusPass = OutcomePass

	grantOption   = "grant"
	declineOption = "decline"
)

// validReviewAction 报告动作是否属于开发前审查的封闭两值集合。
func validReviewAction(action review.Action) bool {
	return action == review.ProductReview || action == review.StartReadiness
}

// ---- 事件 schema（无状态形状校验，由 Event.Validate 调用） ----

// validateReviewDecisionPayload 强制决定载荷的小 tagged union：恰一个分
// 支非空，且该分支自身形状合法。控制↔分支配对与账目变换在接纳层对
// pending Ask 执行。
func validateReviewDecisionPayload(payload *ReviewDecisionPayload) error {
	set := 0
	for _, branch := range []bool{payload.RoundGrant != nil, payload.Correction != nil, payload.Route != nil} {
		if branch {
			set++
		}
	}
	if set != 1 {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("review decision payload must carry exactly one branch, got %d", set)}
	}
	switch {
	case payload.RoundGrant != nil:
		grant := payload.RoundGrant
		if !validReviewAction(grant.Action) {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("round grant action %q is not a pre-development review action", grant.Action)}
		}
	case payload.Route != nil:
		if err := validateRouteDecision(payload.Route); err != nil {
			return err
		}
	}
	return nil
}

func (s *State) topologyBinding(decision *developmentplan.TopologyDecision) (*TopologyBinding, error) {
	if err := validateTopologyDecision(decision); err != nil {
		return nil, err
	}
	binding := &TopologyBinding{Decision: decision.Decision, Note: strings.TrimSpace(decision.Note), SplitCount: decision.SplitCount, Slices: slices.Clone(decision.Slices), Parallel: strings.TrimSpace(decision.Parallel)}
	if decision.Decision == developmentplan.TopologySplit {
		owners, err := s.splitACOwners(decision)
		if err != nil {
			return nil, err
		}
		binding.ACOwners = owners
	}
	return binding, nil
}

func validateTopologyDecision(topology *developmentplan.TopologyDecision) error {
	if err := developmentplan.ValidateTopologyDecision(topology); err != nil {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: err.Error()}
	}
	return nil
}

// validateRouteGateCandidates 校验候选门全集的形状：非空、逐项非空、无重
// 复、不含保留合并验证。SELECT_ROUTE 请求声明的全集与路线决定的候选表共用本
// 定义点。
func validateRouteGateCandidates(gates []string) error {
	if len(gates) == 0 {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "SELECT_ROUTE requires the explicit candidate gate list"}
	}
	seen := make(map[string]bool, len(gates))
	for _, gate := range gates {
		if strings.TrimSpace(gate) == "" {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "route candidate gates cannot be empty"}
		}
		if seen[gate] {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("route candidate gate %q listed twice", gate)}
		}
		seen[gate] = true
		if gate != settings.BlackboxQAID && gate != settings.WhiteboxQAID && !settings.IsOrdinaryGateID(gate) {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("%s is reserved and is not a route candidate", gate)}
		}
	}
	return nil
}

// sameGateSet 报告两个候选门列表是否为同一集合（顺序无关）。两侧均已经
// 过 validateRouteGateCandidates（无重复），长度相等加逐项包含即集合相等。
func sameGateSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, gate := range a {
		if !slices.Contains(b, gate) {
			return false
		}
	}
	return true
}

// validateRouteDecision checks an explicit subset of the candidate gates.
func validateRouteDecision(route *developmentplan.RouteDecision) error {
	seen := make(map[string]bool, len(route.Selected))
	for _, gate := range route.Selected {
		if seen[gate] {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("route selects gate %q twice", gate)}
		}
		seen[gate] = true
		if !slices.Contains(route.Gates, gate) {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("route selects gate %q outside the explicit candidate list", gate)}
		}
	}

	// 片内计划以内联提案及其内容摘要绑定。
	if plan := route.DevelopmentPlan; plan != nil {
		if err := developmentplan.ValidateGranularity(plan.Proposal); err != nil {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: RejectPlanValidation(err).Error()}
		}
		if plan.Digest != developmentplan.ContractDigest(plan.Proposal) {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "the inline development plan digest must match its proposal"}
		}
	}
	return validateRouteGateCandidates(route.Gates)
}

// ---- 审查证据接纳（WORKER_RESULT 同事务） ----

// confirmedRevisionGeneration finds the latest work authorization bound to
// this confirmed content.
// Content may recur; execution freshness is checked separately against the
// dispatch's issuance generation, so reconfirmation cannot refresh old work.
func (s *State) confirmedRevisionGeneration(revision string) (uint64, bool) {
	entries := s.workAuthorizations()
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if (s.SliceChild == nil || i > 0) && entry.Revision == revision {
			return entry.StateRevision, true
		}
	}
	return 0, (s.SliceChild != nil || len(s.RequirementRevisions) == 0) && revision != "" && revision == s.initialRequirementRevision()
}

func (s *State) confirmedRequirementRevision(revision string) bool {
	_, confirmed := s.confirmedRevisionGeneration(revision)
	return confirmed
}

// effectivePass accepts a PASS at confirmed content only after any fresh-round
// obligation is discharged. Requirement confirmations either request redo or
// carry the existing conclusion; the content hash need not be unique in history.
// Slice children satisfy the same gate through their inherited binding
// (inheritedReviewPass)——child 不自跑审查轮。
func (s *State) effectivePass(series review.Series) bool {
	if s.SliceChild != nil {
		return s.inheritedReviewPass(series)
	}
	return s.reviewConcluded(series) && !s.reviewDispositionPending(series)
}

// reviewConcluded accepts a verified PASS at confirmed content whose
// fresh-round obligation is discharged; its findings may await disposition.
func (s *State) reviewConcluded(series review.Series) bool {
	// FreshOwed 在则该系列不算 PASS：重走义务未清偿时，即便投影被纠正
	// 刷成携已确认 revision 的 PASS，门也不开。
	return series.Effective.Status == reviewStatusPass && !series.FreshOwed && !s.reviewVerificationPending(series.Action) && s.confirmedRequirementRevision(series.Effective.RequirementRevision)
}

func reviewAdmissionError(code, problem, impact, remedy string) *RejectedError {
	return &RejectedError{Code: code, Detail: "问题：" + problem + "\n影响：" + impact + "\n建议改法：" + remedy, ActualError: problem, DeferralImpact: impact, SuggestedChange: remedy}
}

// reviewAdmission checks the signed dispatch, authorization, confirmed revision
// and redo floor before any worker content can consume an attempt. A carried
// dispatch keeps its original confirmed revision; a redo requires fresh input.
// The product-review sequence gate is temporary and can suspend result pairing.
func (s *State) reviewAdmission(evidence *ReviewResultEvidence, actionID string, issuedRevision uint64) error {
	// 派发身份唯一事实：证据的 DispatchID 必须就是提交结果的 actionID
	//（授权占用按真实派发判）。
	if evidence.DispatchID != actionID {
		return reviewAdmissionError(CodeReviewEvidenceRejected, "这份审查结果来自另一项任务。", "它不能作为本次审查的结论。", "让原审查任务提交自己的结果，不要复用另一任务的报告。")
	}
	series, _ := s.ReviewSeries.Series(evidence.Action)
	execution, issued := series.DispatchRounds[actionID]
	limit, known := review.LimitAt(series.LimitHistory, execution.Revision)
	authorizationMismatch := evidence.AuthorizationID != review.AuthorizationOfDispatch(series, actionID)
	implicitRoundUnavailable := evidence.AuthorizationID != "" || !known || series.LimitedRounds() >= limit
	if authorizationMismatch && implicitRoundUnavailable {
		return reviewAdmissionError(CodeReviewEvidenceRejected, "这份审查结果使用的轮次授权与原任务不一致。", "它不能占用本次审查轮次。", "沿原审查任务和授权重新提交结果。")
	}
	if !issued {
		return reviewAdmissionError(CodeReviewEvidenceRejected, "这份结果没有对应的已签发审查任务。", "程序无法将它接纳为一次正式审查。", "继续原流程，由程序签发审查任务后在该任务中完成审查。")
	}
	if series.FreshOwed {
		if evidence.RequirementRevision != s.RequirementRevision() {
			return reviewAdmissionError(CodeReviewEvidenceRejected, "审查正在重做，但这份报告使用的是另一版需求。", "报告不能证明当前需求已经通过审查。", "让当前审查任务读取最新确认的完整需求后重新审查并提交。")
		}
		if issuedRevision < series.FreshFloor {
			return reviewAdmissionError(CodeReviewEvidenceRejected, "这份报告来自决定重做审查之前的任务。", "旧任务的结果不能代替本次重做。", "继续重做后由程序签发的审查任务，保留旧报告供查阅。")
		}
	} else if generation, confirmed := s.confirmedRevisionGeneration(evidence.RequirementRevision); !confirmed {
		return reviewAdmissionError(CodeReviewEvidenceRejected, "这份报告审查的需求版本尚未确认。", "它不能证明已确认需求满足要求。", "使用原任务绑定的已确认完整需求重新审查，不要引用工作区中的未确认修订。")
	} else if generation < series.FreshFloor || issuedRevision < series.FreshFloor {
		// 重走系列的下界为最后一次重走确认代次；内容确认和派发签发
		// 都不得早于它。内容 hash 的重复确认不改变历史派发的签发代次。
		// floor 为零（从未重走）的系列两个比较恒假，carry 语义原样。
		return reviewAdmissionError(CodeReviewEvidenceRejected, "需求变化已要求重做审查，这份报告的材料或任务仍早于该决定。", "本次重做尚未完成，不能沿用旧结论。", "继续重做后签发的原审查任务，使用该任务绑定的完整需求重新审查。")
	}
	// §7.1.2 门槛：series 上存在当前 revision 下确认的 P0/P1 阻塞 finding
	// 时，同一 revision 不得再记新候选——对相同输入再采样一轮不能消除已
	// 确认的需求缺陷，必须先换到经确认变更的新 revision（或经纠正路径
	// dismiss/降级清除阻塞，该路径不受本门槛约束）。series 的 effective
	// 尚绑在旧 revision 时门槛自然关闭，新 revision 的新鲜轮自动放行。
	if series.Effective.RequirementRevision == evidence.RequirementRevision && review.HasConfirmedBlocking(series) {
		return reviewAdmissionError(CodeReviewEvidenceRejected, "这版需求仍有已经采纳的阻塞意见尚未落实。", "对同一版需求再审一次不能关闭该问题。", "先按已采纳意见修订并确认需求，再继续审查；若原意见不成立，沿其原处置入口处理。")
	}
	if evidence.Action == review.StartReadiness && !s.preDevelopmentReviewSatisfied(review.ProductReview) {
		return reviewAdmissionError(CodeReviewSequenceGate, "产品审尚未在已确认需求上通过，技术审的前置条件未满足。", "当前技术审结果暂不能接纳。", "先完成当前产品审及其意见处置，再沿原流程继续技术审。")
	}
	return nil
}

func (s *State) admitReviewEvidence(evidence *ReviewResultEvidence, verification review.OperatorVerification, actionID string, issuedRevision uint64) (review.Set, error) {
	if err := s.reviewAdmission(evidence, actionID, issuedRevision); err != nil {
		return review.Set{}, err
	}
	series, _ := s.ReviewSeries.Series(evidence.Action)
	updated, _, err := review.RecordCandidate(s.ReviewSeries, s.RunID, evidence.Action,
		review.Dispatch{
			ID:                  evidence.DispatchID,
			RequirementRevision: evidence.RequirementRevision,
			AuthorizationID:     evidence.AuthorizationID,
		},
		review.Result{Status: evidence.Status, Message: evidence.Message, Findings: evidence.Findings},
		verification)
	if err != nil {
		return review.Set{}, &RejectedError{Code: CodeReviewEvidenceRejected, Detail: err.Error()}
	}
	// 清点单一：重走义务只在满足 floor 的新鲜轮完成接纳时清偿（本分支
	// 已验绑当前权威 revision 且签发代数 ≥floor）。
	if series.FreshOwed {
		updated = review.DischargeFreshOwed(updated, evidence.Action)
	}
	return updated, nil
}

// isSequenceGate 报告错误是否为双审顺序门未开（区别于结构性不可纳）：
// 门未开是暂时态——回执配对挂起、开门迁移点补配对；其余拒绝照旧。
func isSequenceGate(err error) bool {
	var rejected *RejectedError
	return errors.As(err, &rejected) && rejected.Code == CodeReviewSequenceGate
}

// prepareReviewResult validates the complete worker content without mutating its
// review series. Dispatch admission remains separate from invalid result handling.
func (e *Engine) prepareReviewResult(state *State, result WorkerResult) error {
	evidence := result.Review
	if err := state.reviewAdmission(evidence, result.ActionID, state.DispatchIssueRevisions[result.ActionID]); err != nil {
		return err
	}
	if err := review.ValidateResult(evidence.Action, review.Result{Status: evidence.Status, Message: evidence.Message, Findings: evidence.Findings}); err != nil {
		return &RejectedError{Code: CodeReviewEvidenceRejected, Detail: err.Error()}
	}
	if pipelineEnabled(e.cfg.Definition) && evidence.Action == review.StartReadiness {
		if !state.FlowNodeEnabled("development") {
			if evidence.GranularityReview != nil {
				return &RejectedError{Code: CodeReviewEvidenceRejected, Detail: "a disabled development node does not prepare a development plan"}
			}
			return nil
		}
		draft, err := e.reviewPlanDraft(state, result)
		if err != nil {
			return err
		}
		if err := e.validatePreparedPlan(state, draft, evidence.GranularityReview, result.ActionID, result.UnresolvedReferences); err != nil {
			return &RejectedError{Code: CodeReviewEvidenceRejected, Detail: err.Error()}
		}
	}
	return nil
}

// ---- 审查类决定的账目变换（DECIDE 接纳路径） ----

// admitReviewDecision 在选项合法后执行审查类业务控制的账目变换：校验
// 控制↔分支配对与选项一致性，再做对应变换。任一拒绝都发生在 state 变
// 更之前（零状态变化）。授权者身份固定：DECIDE 本身就是用户决定，
// UserAuthorized 恒真，Source 形如 engine-decide:<requestID>。
func (e *Engine) admitReviewDecision(state *State, ask PendingAsk, requestID string, decide *DecidePayload, nextRevision uint64) error {
	payload := decide.Review
	if !reviewControl(ask.Control) {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("control %s does not take a review decision payload", ask.Control)}
	}
	branch := func() string {
		switch {
		case payload == nil:
			return ""
		case payload.RoundGrant != nil:
			return "roundGrant"
		case payload.Correction != nil:
			return "correction"
		case payload.Route != nil:
			return "route"
		}
		return ""
	}()
	// REVIEW_ROUND_GRANT 的 Ask 选项固定为 grant/decline：decline 不携
	// payload（拒绝授权也是有效决定），grant 必携 roundGrant 分支，其余
	// 审查控制的决定必携对应分支。
	if ask.Control == ControlReviewRoundGrant {
		if offer := ask.RoundGrant; offer != nil {
			if *offer != state.reviewGrantBinding(offer.Action) || !state.reviewRoundOwed(offer.Action) {
				return &RejectedError{Code: CodeReviewDecisionRejected, Detail: "the review authorization offer is no longer current"}
			}
			if payload != nil && payload.RoundGrant != nil && payload.RoundGrant.Action != offer.Action {
				return &RejectedError{Code: CodeReviewDecisionRejected, Detail: "the review grant action does not match its offer"}
			}
		}
		if decide.Choice == AskOptionID(declineOption) {
			if payload != nil {
				return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "declining a round grant cannot carry a review decision payload"}
			}
			return nil
		}
		if decide.Choice != AskOptionID(grantOption) {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("REVIEW_ROUND_GRANT choice %q invalid (closed set: grant, decline)", decide.Choice)}
		}
		if payload == nil || payload.RoundGrant == nil {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "granting a round grant requires the roundGrant decision branch"}
		}
	} else if branch == "" {
		return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("control %s requires its review decision payload branch", ask.Control)}
	}
	reviewReject := func(err error) error {
		return &RejectedError{Code: CodeReviewDecisionRejected, Detail: err.Error()}
	}
	switch ask.Control {
	case ControlReviewRoundGrant:
		grant := payload.RoundGrant
		// §7.3:5 授权政策由引擎强制：自动容量未耗尽时拒绝额外 slot——
		// "达到上限后……增加一个 slot"不是调用方自律。
		target, seriesKnown := state.ReviewSeries.Series(grant.Action)
		if !seriesKnown {
			return reviewReject(fmt.Errorf("review: unknown pre-development review action %q", grant.Action))
		}
		if target.LimitedRounds() < target.AutomaticLimit {
			return reviewReject(fmt.Errorf("review: %s automatic round capacity is not exhausted yet (completed %d of %d); a grant is premature",
				grant.Action, target.LimitedRounds(), target.AutomaticLimit))
		}
		updated, err := review.AppendAuthorization(state.ReviewSeries, state.RunID, grant.Action, grant.Reason)
		if err != nil {
			return reviewReject(err)
		}
		state.ReviewSeries = updated
		return nil
	case ControlReviewFindingDecision:
		if branch != "correction" {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "REVIEW_FINDING_DECISION takes the correction branch"}
		}
		correction := *payload.Correction
		if strings.HasPrefix(requestID, reviewFindingPrefix) {
			bound, current := state.ReviewFindingBinding(requestID)
			if !current || bound.Action != correction.Action || bound.ResultDigest != correction.ResultDigest || bound.FindingID != correction.FindingID || bound.DispatchID != correction.DispatchID {
				return reviewReject(fmt.Errorf("finding decision differs from its displayed automatic Ask"))
			}
		}
		decision, findingID, ok := parseDecisionChoice(decide.Choice)
		if !ok || strings.ToUpper(strings.TrimSpace(correction.Decision)) != decision || strings.TrimSpace(correction.FindingID) != findingID {
			return &RejectedError{
				Code:   CodeEventSchemaInvalid,
				Detail: fmt.Sprintf("correction payload (decision %q, finding %q) does not match the chosen option %q", correction.Decision, correction.FindingID, decide.Choice),
			}
		}
		// The development plan is decided by the recorded choice itself; the
		// review ledger holds only its own findings.
		if strings.HasPrefix(requestID, planAdoptionPrefix) {
			return nil
		}
		// 纠正的 stale 门按 series 当前结论绑定的需求 revision 判定（不按
		// 当前权威）：需求修订后续用的结论绑旧 revision，其 finding 的处置
		// 纠正仍须可行。绑定 revision 必须经确认账本成员判定（carry 有效）
		// ——账本外的结论不可作为纠正目标。候选==effective digest 的精确
		// 绑定与 CAS 由内核不变。
		targetSeries, seriesKnown := state.ReviewSeries.Series(correction.Action)
		if !seriesKnown {
			return reviewReject(fmt.Errorf("review: unknown pre-development review action %q", correction.Action))
		}
		boundRevision := targetSeries.Effective.RequirementRevision
		if !state.confirmedRequirementRevision(boundRevision) {
			return reviewReject(fmt.Errorf("correction target on %s is bound to requirement revision %q outside the confirmed ledger", correction.Action, boundRevision))
		}
		correction.UserAuthorized = true
		correction.Source = "engine-decide:" + requestID
		updated, err := review.ApplyCorrection(state.ReviewSeries, state.RunID, boundRevision, correction)
		if err != nil {
			return reviewReject(err)
		}
		state.ReviewSeries = updated
		return nil
	case ControlSelectRoute:
		if branch != "route" {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "SELECT_ROUTE takes the route branch"}
		}
		if decide.Choice != "approve" {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "SELECT_ROUTE requires approval of the explicit gate selection"}
		}
		if !state.RouteConfirmationDue(e.cfg.Definition) {
			return reviewReject(fmt.Errorf("the slice has no changed development plan awaiting confirmation"))
		}
		// 候选表必须与 Ask 钉住的全集集合相等（顺序无关）：少列或多列任一
		// 门，决定声称的候选表就不再是用户所见并批准的全集——可区分拒
		// 绝、零写，Ask 保持未决，修正后的决定仍可提交。
		if !sameGateSet(payload.Route.Gates, ask.RouteGates) {
			return reviewReject(fmt.Errorf("route candidate gates %v do not match the gate list pinned on ask %s (%v); the decide must repeat exactly the list the user approved", payload.Route.Gates, requestID, ask.RouteGates))
		}
		if current, err := e.routeGatesCurrent(state, ask.RouteGates); err != nil {
			return err
		} else if !current {
			return reviewReject(fmt.Errorf("route candidate gates changed; request a fresh route confirmation"))
		}
		// A child selects only ordinary gates; merge QA belongs to the master.
		route := payload.Route
		if _, err := e.reconcileConfiguration(state, nextRevision); err != nil {
			return err
		}
		if pipelineEnabled(e.cfg.Definition) {
			plan, err := e.changedChildPlan(state)
			if err != nil {
				return err
			}
			if plan == nil || route.DevelopmentPlan == nil || route.DevelopmentPlan.Digest != plan.Digest {
				return validationError("a slice child route must confirm its exact inline slice development plan")
			}
			if err := state.validatePlanRequirementCoverage(plan.Proposal, true); err != nil {
				return err
			}
			state.acceptDevelopmentPlan(plan.Proposal, "")
			return e.confirmConfiguredRoute(state)
		}
		before := state.validationRouteDigest(true)
		state.selectConfiguration(state.AppliedConfiguration(), ask.RouteGates)
		state.RouteConfirmed = true
		if before != state.validationRouteDigest(true) {
			e.rebindValidationRoute(state)
		}
		return nil
	}
	return &RejectedError{Code: CodeEventSchemaInvalid, Detail: fmt.Sprintf("control %s is not a review control", ask.Control)}
}

// parseDecisionChoice 把 REVIEW_FINDING_DECISION 的选项 id 解析为
// (决定, findingID)：形态 "<decision>" 或 "<decision>:<findingID>"（option
// id 由请求创建方逐 finding 枚举给出）。INVALIDATE_RESULT 是整轮决定，
// 不带 finding 后缀。
func parseDecisionChoice(choice AskOptionID) (decision, findingID string, ok bool) {
	head, tail, _ := strings.Cut(strings.TrimSpace(string(choice)), ":")
	head = strings.ToUpper(head)
	switch head {
	case "CONFIRM", "DISMISS", "DEFER", "RESEVERITIZE", "INVALIDATE_FINDING", "INVALIDATE_RESULT":
	default:
		return "", "", false
	}
	return head, strings.TrimSpace(tail), true
}

// ---- run phase 门控与账本一致性 ----

// advanceReviewPhases follows the static phase edges using selected reviews,
// current preparation and confirmed topology/route facts. Disabled reviews do
// not acquire a review result; missing preparation leaves START_READINESS open.
func (s *State) advanceReviewPhases() error {
	for {
		var target RunPhase
		switch s.Phase {
		case PhaseIntakeRegistered:
			if s.IntakeReceipt != nil {
				target = PhaseProductReview
			}
		case PhaseProductReview:
			if s.preDevelopmentReviewSatisfied(review.ProductReview) {
				target = PhaseTechnicalReview
			}
		case PhaseTechnicalReview:
			if s.preDevelopmentReviewSatisfied(review.StartReadiness) {
				target = PhaseStartReadiness
			}
		case PhaseStartReadiness:
			if s.readinessPreparationReady() {
				target = PhaseTopologyAndRoute
			}
		case PhaseTopologyAndRoute:
			// The route stays closed until selected reviews and preparation are
			// satisfied. A retained merge master waits for its children.
			if s.Topology != nil && s.RouteConfirmed && !s.mergeMaster() && s.PreDevelopmentReviewsSatisfied() && s.readinessPreparationReady() {
				target = PhaseDevelopmentParallel
			}
		}
		if target == "" {
			return nil
		}
		if err := s.TransitionPhase(target); err != nil {
			return err
		}
	}
}

// phaseLedgerFloor 重算账本能证明的最远主线 phase：每个门留下的 residue
// 都是持久事实（受理回执、节点选择、完成过的审查/准备、拓扑/路线确认决定）。
// effective 投影会随新的阻塞轮或需求修订重走合法回落，当前绑定会按用户
// 勾选的重走范围解除，但不会抹掉"该阶段曾经走完"的事实，因此 residue
// 不以当前 effective 或当前绑定为准。child 的审查阶段 residue 由继承事实
// 等价成立（不伪造审查轮账目）。
func (s *State) phaseLedgerFloor() int {
	floor := 0
	if s.IntakeReceipt != nil {
		floor = 1
	}
	inherited := s.SliceChild != nil
	if s.hasReviewRounds(review.ProductReview) || inherited || floor >= 1 && s.flowNodeWasDisabled(string(review.ProductReview)) {
		floor = 2
	}
	if floor >= 2 && s.flowNodeWasDisabled(string(review.StartReadiness)) {
		floor = 3
		if s.flowNodeWasDisabled("development") || s.stepCompleted("development.plan") || s.readinessPreparationReady() {
			floor = 4
		}
	}
	if s.hasReviewRounds(review.StartReadiness) || inherited {
		// start-readiness 的 TECHNICAL_REVIEW→START_READINESS→
		// TOPOLOGY_AND_ROUTE 两边同条件，residue 同源；且其候选接纳
		// 前置（双审顺序守卫）隐含接纳时 product-review 曾 effective PASS。
		floor = 4
	}
	if s.topologyRouteConfirmed() {
		floor = 5
	}
	return floor
}

// hasReviewRounds 报告 series 是否记录过审查候选（审查轮发生过；轮次是否
// 有效由账本完整性校验负责）。需求 revision 不参与判定：旧 revision 下的
// 审查轮同样是"该阶段曾经完成"的持久事实，修订重走不会把它抹掉。
func (s *State) hasReviewRounds(action review.Action) bool {
	series, ok := s.ReviewSeries.Series(action)
	if !ok {
		return false
	}
	return len(series.RawCandidates) > 0
}

// topologyRouteConfirmed retains the authority that permitted entry into development.
func (s *State) topologyRouteConfirmed() bool {
	return s.AcceptedPlan != nil || s.Topology != nil && (s.RouteConfirmed || s.flowNodeWasDisabled("development"))
}

// phaseRank 给主线前置段排序；DEVELOPMENT_PARALLEL 之后的 phase 排在
// 本阶段账本可证明的范围之外，TERMINAL 由终止闭包豁免（任意 phase 都
// 可直接进入 cleanup 终态）。
func phaseRank(phase RunPhase) int {
	switch phase {
	case PhasePreparing, PhaseIntakeRegistered:
		return 0
	case PhaseProductReview:
		return 1
	case PhaseTechnicalReview:
		return 2
	case PhaseStartReadiness:
		return 3
	case PhaseTopologyAndRoute:
		return 4
	case PhaseDevelopmentParallel:
		return 5
	case PhaseTerminal:
		return -1
	default:
		return 6
	}
}

// verifyPhaseAgainstLedgers 校验 phase 不超过持久账本证明的 floor；
// TERMINAL、有 receipt 的 SLICE_READY 和已开始清理的 FINALIZING_CLEANUP 豁免。
// phase 可以落后于 floor，后续提交仍按门控推进。
func (s *State) verifyPhaseAgainstLedgers() error {
	if s.Phase == PhaseTerminal {
		return nil
	}
	if s.Phase == PhaseSliceReady && s.SliceReceipt != nil {
		return nil
	}
	if s.Phase == PhaseFinalizingCleanup && s.cleanupStarted(false) {
		return nil
	}
	if phaseRank(s.Phase) > s.phaseLedgerFloor() {
		return &RejectedError{
			Code:   CodeStateIntegrityInvalid,
			Detail: fmt.Sprintf("run phase %s is beyond what the durable ledgers justify (floor rank %d); hand-dialing past a gate is rejected", s.Phase, s.phaseLedgerFloor()),
		}
	}
	return nil
}

// verifyReviewIntegrity 在加载/提交边界重算审查账本的全部投影与身份链、
// 需求 revision 账本的结构链并校验 phase 一致性：篡改的账本或越门的
// phase 在此可区分拒绝。
func verifyReviewIntegrity(state *State) error {
	if err := settings.ValidateFlowSelection(state.FlowSelection); err != nil {
		return &RejectedError{Code: CodeStateIntegrityInvalid, Detail: err.Error()}
	}
	if err := review.Validate(state.RunID, state.ReviewSeries); err != nil {
		return &RejectedError{Code: CodeStateIntegrityInvalid, Detail: fmt.Sprintf("review ledger: %v", err)}
	}
	if err := verifyRequirementLedger(state); err != nil {
		return err
	}
	// FreshFloor 只认确认账本：每条 series 的 floor 必须等于覆盖该 series
	// 的最后一次决定的 state 代数（无覆盖为零）——手改 floor 可检出。
	expectedFloor := func(action review.Action) uint64 {
		var floor uint64
		for _, entry := range state.workAuthorizations() {
			if reset, ok := state.resetDecision(); ok && reset.Reset.Applied && entry.StateRevision <= reset.Revision {
				continue
			}
			if entry.StateRevision > floor && slices.Contains(entry.DecidedScope, string(action)) {
				floor = entry.StateRevision
			}
		}
		return floor
	}
	// A redo is discharged only by a candidate from an execution authorized
	// at or after its confirmation generation. Exclusion changes capacity,
	// but does not erase the fact that this fresh execution completed.
	expectedOwed := func(action review.Action, series review.Series) bool {
		floor := expectedFloor(action)
		if floor == 0 {
			return false
		}
		for _, candidate := range series.RawCandidates {
			issued := state.DispatchIssueRevisions[candidate.DispatchID]
			generation, confirmed := state.confirmedRevisionGeneration(candidate.RequirementRevision)
			if confirmed && issued >= floor && generation >= floor {
				return false
			}
		}
		return true
	}
	product, readiness := state.ReviewSeries.ProductReview, state.ReviewSeries.StartReadiness
	if product.FreshFloor != expectedFloor(review.ProductReview) || readiness.FreshFloor != expectedFloor(review.StartReadiness) {
		return &RejectedError{
			Code:   CodeStateIntegrityInvalid,
			Detail: "review series fresh floors do not match the requirement confirmation ledger",
		}
	}
	if product.FreshOwed != expectedOwed(review.ProductReview, product) || readiness.FreshOwed != expectedOwed(review.StartReadiness, readiness) {
		return &RejectedError{
			Code:   CodeStateIntegrityInvalid,
			Detail: "review series fresh-round obligations do not match the requirement confirmation ledger",
		}
	}
	return state.verifyPhaseAgainstLedgers()
}

// ReviewVerificationObservation binds independent semantic judgments to the
// unchanged worker result. Finding judgments follow its original finding order.
type ReviewVerificationObservation struct {
	ResultDigest  string                      `json:"resultDigest"`
	Verification  review.OperatorVerification `json:"verification"`
	Findings      []ReviewFindingVerification `json:"findings"`
	InvalidReason string                      `json:"invalidReason,omitempty"`
}

type ReviewFindingVerification struct {
	Valid             bool   `json:"valid"`
	Reason            string `json:"reason"`
	Severity          string `json:"severity,omitempty"`
	SeverityRationale string `json:"severityRationale,omitempty"`
}

// PendingReviewVerifications are the unverified review results the controller
// has to judge now; an open requirement change suspends that work.
func (s *State) PendingReviewVerifications() []WorkerResult {
	if s.Phase == PhaseTerminal || s.requirementChangePending() || s.abortRequested() {
		return []WorkerResult{}
	}
	return s.unverifiedReviewResults()
}

// unverifiedReviewResults derives semantic duties from completed source
// results. The admitted candidate and existing rejection own their disposition.
func (s *State) unverifiedReviewResults() []WorkerResult {
	results := []WorkerResult{}
	for id, result := range s.Results {
		if result.Review == nil || result.Outcome != OutcomePass {
			continue
		}
		if _, retired := s.ObsoleteActions[id]; retired {
			continue
		}
		if _, execution, err := s.Execution(result.Execution); err != nil || execution.Termination() == nil {
			continue
		}
		series, ok := s.ReviewSeries.Series(result.Review.Action)
		if !ok || slices.ContainsFunc(series.RawCandidates, func(candidate review.RawCandidate) bool { return candidate.DispatchID == id }) {
			continue
		}
		generation, confirmed := s.confirmedRevisionGeneration(result.Review.RequirementRevision)
		if !confirmed || generation < series.FreshFloor || s.DispatchIssueRevisions[id] < series.FreshFloor {
			continue
		}
		results = append(results, result)
	}
	slices.SortFunc(results, func(a, b WorkerResult) int { return strings.Compare(a.ActionID, b.ActionID) })
	return results
}

// reviewVerificationPending reports a completed result that may still replace
// the review's current conclusion.
func (s *State) reviewVerificationPending(action review.Action) bool {
	return slices.ContainsFunc(s.unverifiedReviewResults(), func(result WorkerResult) bool { return result.Review.Action == action })
}

func (judgment ReviewVerificationObservation) ValidateResult(result WorkerResult) error {
	if judgment.ResultDigest != result.Digest {
		return &RejectedError{Code: CodeReviewEvidenceRejected, Detail: "review verification differs from the original result digest"}
	}
	if strings.TrimSpace(judgment.InvalidReason) != "" {
		if len(judgment.Findings) != 0 {
			return &RejectedError{Code: CodeReviewEvidenceRejected, Detail: "invalid review result cannot contain finding judgments"}
		}
		return nil
	}
	if strings.TrimSpace(judgment.Verification.Evidence) == "" {
		return &RejectedError{Code: CodeReviewEvidenceRejected, Detail: "independent review verification requires original evidence"}
	}
	if len(judgment.Findings) != len(result.Review.Findings) {
		return &RejectedError{Code: CodeReviewEvidenceRejected, Detail: fmt.Sprintf("findings: got %d judgments for %d original findings", len(judgment.Findings), len(result.Review.Findings))}
	}
	return nil
}

func (e *Engine) acceptReviewVerification(s *State, observation *OperatorObservationPayload, nextRevision uint64) (string, error) {
	for _, accepted := range s.OperatorObservations {
		if accepted.Subject == observation.Subject && accepted.Review != nil {
			if digestOfCanonical(accepted.Review) == digestOfCanonical(observation.Review) {
				return "DUPLICATE", nil
			}
			return "", &RejectedError{Code: CodeReceiptConflict, Detail: "independent verification already disposed this original result; use the finding correction contract"}
		}
	}
	index := slices.IndexFunc(s.PendingReviewVerifications(), func(result WorkerResult) bool { return result.ActionID == observation.Subject })
	if index < 0 {
		return "", &RejectedError{Code: CodeEventNotCurrent, Detail: "review verification has no current completed source result"}
	}
	result := s.Results[observation.Subject]
	judgment := observation.Review
	if err := judgment.ValidateResult(result); err != nil {
		return "", err
	}
	if strings.TrimSpace(judgment.InvalidReason) != "" {
		rejection := &RejectedError{Detail: judgment.InvalidReason}
		return "REJECTED_INVALID_RESULT", s.endInvalidAttempt(result.ActionID, "REJECTED_INVALID_RESULT", rejection, result, nextRevision)
	}
	evidence := *result.Review
	verification := judgment.Verification
	for i, verified := range judgment.Findings {
		verification.Evidence += fmt.Sprintf("\nfinding %d valid=%t: %s", i+1, verified.Valid, verified.Reason)
		if verified.Severity != "" {
			verification.Evidence += fmt.Sprintf("\nindependent severity suggestion %s: %s", verified.Severity, verified.SeverityRationale)
		}
	}
	updated, err := s.admitReviewEvidence(&evidence, verification, result.ActionID, s.DispatchIssueRevisions[result.ActionID])
	if err != nil {
		return "", err
	}
	s.ReviewSeries = updated
	s.releaseAttempt(result.Execution.Task, true)
	if err := s.settleFrontierSteps(e.cfg.Definition, e.cfg.InternalSteps); err != nil {
		return "", err
	}
	s.routingReleasedCapacity = true
	return "ACCEPTED", nil
}

// ReviewFindingRevised derives remedy completion from its confirmed requirement
// delta. Finding corrections replace the disposition, not that confirmation.
func (s *State) ReviewFindingRevised(finding review.Finding) bool {
	for _, entry := range s.RequirementRevisions {
		ask := s.PendingAsks[entry.RequestID]
		if ask.Package != nil && slices.Contains(ask.Package.FindingDigests, finding.Digest) {
			return true
		}
	}
	return false
}

func (s *State) reviewDispositionPending(series review.Series) bool {
	for candidate, finding := range series.CurrentDispositionFindings() {
		disposition, _, _ := review.EffectiveFindingDecision(series, candidate.ResultDigest, finding)
		if disposition == "" || (disposition == "CONFIRM" || disposition == "RESEVERITIZE") && !s.ReviewFindingRevised(finding) {
			return true
		}
	}
	return false
}

// PendingAskCurrent projects unresolved controls whose required input is ready.
// Development confirmations use the same preparation fact as their admission;
// a held recovery waits for its plan unit's confirmation.
func (s *State) PendingAskCurrent(ask PendingAsk, compiled *definition.CompiledDefinition) bool {
	if ask.Resolved {
		return false
	}
	switch ask.Control {
	case ControlSelectRoute:
		return ask.BaseGeneration == s.requirementGeneration() && s.RouteConfirmationDue(compiled)
	case ControlRecovery:
		return ask.Execution != nil && s.executionCurrent(*ask.Execution) && !s.recoveryHeld(ask.Execution.Task)
	case ControlValidation:
		return s.validationRequestCurrent(ask, compiled)
	case ControlReviewFindingDecision:
		if strings.HasPrefix(ask.RequestID, reviewFindingPrefix) {
			_, current := s.ReviewFindingBinding(ask.RequestID)
			return current
		}
	case ControlRequestRequirementChange:
		if ask.Package == nil && strings.HasPrefix(ask.RequestID, reviewRevisionPrefix) {
			return s.revisionOwed()
		}
		return !s.advisoryRequirementPackage(ask.Package)
	}
	return true
}

// reconcileReviewAsks publishes each established finding through the existing
// user-disposition contract. Each request retains its candidate/finding identity;
// source results and original findings remain immutable.
func (e *Engine) reconcileReviewAsks(s *State) bool {
	changed := e.reconcileReviewGrantAsks(s)
	if s.requirementChangePending() || s.abortRequested() {
		return changed
	}
	// Recovery, validation and automatic review Asks settle with their original work.
	for id, ask := range s.PendingAsks {
		if !ask.Resolved && ask.Control != ControlRecovery && ask.Control != ControlValidation && !strings.HasPrefix(id, reviewFindingPrefix) && !s.PendingAskCurrent(ask, e.cfg.Definition) {
			ask.Resolved = true
			s.PendingAsks[id] = ask
			changed = true
		}
	}
	offers := map[string][]AskOption{}
	for _, series := range []review.Series{s.ReviewSeries.ProductReview, s.ReviewSeries.StartReadiness} {
		for candidate, finding := range series.CurrentDispositionFindings() {
			disposition, _, _ := review.EffectiveFindingDecision(series, candidate.ResultDigest, finding)
			if disposition == "" {
				offers[reviewFindingAskID(candidate.RawCandidate, finding)] = dispositionOptions(finding.ID)
			}
		}
	}
	if action, proposal := s.unsettledProposal(); proposal != nil && pipelineEnabled(e.cfg.Definition) {
		if id := planAdoptionPrefix + action; s.recordedChoice(id) == "" {
			offers[id] = dispositionOptions(action)
		}
	}
	for id, ask := range s.PendingAsks {
		if !strings.HasPrefix(id, reviewFindingPrefix) || ask.Resolved {
			continue
		}
		if _, current := offers[id]; !current {
			ask.Resolved = true
			s.PendingAsks[id] = ask
			changed = true
		}
	}
	for id, options := range offers {
		if ask, exists := s.PendingAsks[id]; exists && (!ask.Resolved || s.recordedChoice(id) != "") {
			continue
		}
		s.PendingAsks[id] = PendingAsk{RequestID: id, Control: ControlReviewFindingDecision, Options: options}
		changed = true
	}
	return changed
}

func dispositionOptions(id string) []AskOption {
	return []AskOption{{ID: AskOptionID("confirm:" + id), Label: "采纳"}, {ID: AskOptionID("dismiss:" + id), Label: "不采纳"}}
}

// dismisses reports a disposition that leaves the finding as it is.
func (choice AskOptionID) dismisses() bool {
	return strings.HasPrefix(string(choice), "dismiss:")
}

const reviewFindingPrefix = "review-finding:"

const reviewRevisionPrefix = "requirement-revision:"

// ReviewRevisionRequest opens the requirement change that carries out the
// adopted findings and answers the note on the development plan. It lasts while
// any of them is owed, so it does not offer to keep the current requirement.
func ReviewRevisionRequest(revision uint64) Event {
	return Event{
		ID: EventID(fmt.Sprintf("%s%d", reviewRevisionPrefix, revision)), Kind: KindRequestControl,
		Request: &RequestPayload{Control: ControlRequestRequirementChange, Options: RequirementRevisionOptions()[:1]},
	}
}

func reviewFindingAskID(candidate review.RawCandidate, finding review.Finding) string {
	return reviewFindingPrefix + digestOfCanonical([]string{candidate.ResultDigest, finding.ID})
}

// ReviewFindingBinding supplies the exact source of one current automatic Ask.
// The development plan is bound by the action that proposed it, and a rejected
// place of a case set by the review that rejected it.
func (s *State) ReviewFindingBinding(requestID string) (review.CorrectionInput, bool) {
	if action, plan := strings.CutPrefix(requestID, planAdoptionPrefix); plan {
		current, _ := s.unsettledProposal()
		return review.CorrectionInput{Action: review.StartReadiness, FindingID: action, ExpectedEffectiveRevision: s.ReviewSeries.StartReadiness.Effective.Revision}, current != "" && current == action && s.recordedChoice(requestID) == ""
	}
	if !strings.HasPrefix(requestID, reviewFindingPrefix) {
		return review.CorrectionInput{}, false
	}
	for _, series := range []review.Series{s.ReviewSeries.ProductReview, s.ReviewSeries.StartReadiness} {
		for candidate, finding := range series.CurrentDispositionFindings() {
			if requestID == reviewFindingAskID(candidate.RawCandidate, finding) {
				disposition, _, _ := review.EffectiveFindingDecision(series, candidate.ResultDigest, finding)
				return review.CorrectionInput{Action: series.Action, DispatchID: candidate.DispatchID, ResultDigest: candidate.ResultDigest, FindingID: finding.ID, RequirementRevision: candidate.RequirementRevision, ExpectedEffectiveRevision: series.Effective.Revision}, disposition == ""
			}
		}
	}
	return review.CorrectionInput{}, false
}

func (s *State) reviewResultAwaitingVerification(actionID string) bool {
	return slices.ContainsFunc(s.PendingReviewVerifications(), func(result WorkerResult) bool { return result.ActionID == actionID })
}

// PendingReviewCorrections selects original adopted findings whose material
// revision has not been confirmed.
func (s *State) PendingReviewCorrections() iter.Seq2[review.FindingSource, review.Finding] {
	return func(yield func(review.FindingSource, review.Finding) bool) {
		if s.Phase == PhaseTerminal || s.abortRequested() {
			return
		}
		for _, series := range []review.Series{s.ReviewSeries.ProductReview, s.ReviewSeries.StartReadiness} {
			for candidate, finding := range series.CurrentDispositionFindings() {
				disposition, _, _ := review.EffectiveFindingDecision(series, candidate.ResultDigest, finding)
				if (disposition == "CONFIRM" || disposition == "RESEVERITIZE") && !s.ReviewFindingRevised(finding) && !yield(candidate, finding) {
					return
				}
			}
		}
	}
}

// revisionOwed reports adopted findings, or a note on the development plan, that
// a requirement revision has to answer.
func (s *State) revisionOwed() bool {
	for range s.PendingReviewCorrections() {
		return true
	}
	return s.planNoteOwed()
}

// ReviewRevisionDue reports an owed revision once every reported finding and the
// proposed plan have the user's decision, so one revision carries out all of them.
func (s *State) ReviewRevisionDue(cd *definition.CompiledDefinition) bool {
	if s.requirementChangePending() || len(s.PendingReviewVerifications()) != 0 {
		return false
	}
	for _, ask := range s.PendingAsks {
		if ask.Control == ControlReviewFindingDecision && s.PendingAskCurrent(ask, cd) {
			return false
		}
	}
	return s.revisionOwed()
}

// routeGatesCurrent reports whether gates are the complete gate catalogue of
// the run's current configuration; without a catalogue every list is current.
func (e *Engine) routeGatesCurrent(state *State, gates []string) (bool, error) {
	if !e.controlFacts().Sources.RouteGates {
		return true, nil
	}
	current, err := e.configurationGates(state)
	return err == nil && sameGateSet(current, gates), err
}
