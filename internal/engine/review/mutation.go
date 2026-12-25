package review

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// AppendAuthorization 追加一条用户请求的额外语义轮授权。授权先于派发存
// 在：创建时只落理由与身份（DispatchIDs 为空账），签发闸在放行需要背书的
// 派发时自动绑上。授权身份由 (runID, action, reason,
// 序号) 派生；是否越过自动上限才允许授权，由调用方的工作流政策决定，本
// 函数只做账目变换。存在未占用的授权时拒绝——用户每次只授权恰好一轮，
// 不得预先累计。
func AppendAuthorization(set Set, runID string, action Action, reason string) (Set, error) {
	series, err := set.seriesFor(action)
	if err != nil {
		return Set{}, err
	}
	reason = strings.TrimSpace(reason)
	if _, ok := availableAuthorization(*series); ok {
		return Set{}, fmt.Errorf("review: %s has an unconsumed extra-round authorization; consume the granted round before requesting another", action)
	}
	authorization := RoundAuthorization{
		ID:                    "review-authorization-" + shortDigest(authorizationDigest(runID, action, reason, len(series.Authorizations)+1)),
		Action:                action,
		Source:                authorizationUserSource,
		Reason:                reason,
		DispatchIDs:           []string{},
		RecordedResultDigests: []string{},
	}
	series.Authorizations = append(slices.Clone(series.Authorizations), authorization)
	refresh(series)
	return set, nil
}

// BindDispatch assigns an extra round to the first authorization available to
// this dispatch. An accepted result or an in-flight dispatch occupies its slot.
func BindDispatch(set Set, runID string, action Action, dispatchID string, inFlight map[string]bool) (Set, error) {
	series, err := set.seriesFor(action)
	if err != nil {
		return Set{}, err
	}
	if strings.TrimSpace(dispatchID) == "" {
		return Set{}, fmt.Errorf("review: dispatch binding for %s requires a dispatch id", action)
	}
	index, ok := bindableAuthorization(*series, inFlight)
	if !ok {
		return Set{}, fmt.Errorf("review: %s has no unoccupied extra-round authorization for dispatch %s", action, dispatchID)
	}
	series.Authorizations = slices.Clone(series.Authorizations)
	authorization := series.Authorizations[index]
	authorization.DispatchIDs = appendUnique(slices.Clone(authorization.DispatchIDs), dispatchID)
	series.Authorizations[index] = authorization
	refresh(series)
	return set, nil
}

// BindReplacementDispatch 把换新派发绑到承载被换新旧派发的授权槽上：旧派
// 发已退位不在途，其槽不再承载在途派发，换新继承它作为背书者身份。旧派
// 发未绑定（容量自洽的签出不绑槽）时换新保持未绑定。不存在原槽时不另选
// 槽——换新不得抢占其他在途派发可依赖的干净槽。
func BindReplacementDispatch(set Set, runID string, action Action, oldDispatchID, newDispatchID string) Set {
	series, err := set.seriesFor(action)
	if err != nil {
		panic(err)
	}
	if execution, exists := series.DispatchRounds[oldDispatchID]; exists {
		series.DispatchRounds = maps.Clone(series.DispatchRounds)
		series.DispatchRounds[newDispatchID] = execution
	}
	for index, authorization := range series.Authorizations {
		if !slices.Contains(authorization.DispatchIDs, oldDispatchID) {
			continue
		}
		series.Authorizations = slices.Clone(series.Authorizations)
		authorization.DispatchIDs = appendUnique(slices.Clone(authorization.DispatchIDs), newDispatchID)
		series.Authorizations[index] = authorization
		refresh(series)
		return set
	}
	return set
}

// RecordCandidate 接纳一条完整、有效的语义审查结果：构造 finding 身份→查
// 重→授权绑定（越过自动上限的结果必须携带绑定其 dispatch 的有效授权）→
// 追加不可变候选→按全候选聚合重投影 effective→刷新容量。RUNTIME_ERROR 等
// 非语义状态在此即被拒绝，根本不建账。
func RecordCandidate(set Set, runID string, action Action, dispatch Dispatch, result Result, verification OperatorVerification) (Set, EffectiveStatus, error) {
	series, err := set.seriesFor(action)
	if err != nil {
		return Set{}, EffectiveStatus{}, err
	}
	if result.Status != statusPass && result.Status != statusFail {
		return Set{}, EffectiveStatus{}, fmt.Errorf("review: %s result status %q cannot become a review candidate (only PASS or FAIL)", action, result.Status)
	}
	verification, err = normalizeOperatorVerification(verification)
	if err != nil {
		return Set{}, EffectiveStatus{}, err
	}
	if strings.TrimSpace(dispatch.ID) == "" {
		return Set{}, EffectiveStatus{}, fmt.Errorf("review: %s candidate requires a dispatch binding", action)
	}
	if strings.TrimSpace(dispatch.RequirementRevision) == "" {
		return Set{}, EffectiveStatus{}, fmt.Errorf("review: %s candidate requires a requirement revision", action)
	}
	findings, err := resultFindings(action, result)
	if err != nil {
		return Set{}, EffectiveStatus{}, err
	}
	resultDigest := candidateDigest(runID, RawCandidate{
		Action: action, DispatchID: dispatch.ID, RequirementRevision: dispatch.RequirementRevision,
		RawStatus: result.Status, Message: result.Message, Findings: findings,
	})
	for _, existing := range series.RawCandidates {
		if existing.ResultDigest == resultDigest {
			return Set{}, EffectiveStatus{}, fmt.Errorf("review: %s result %s is already recorded", action, resultDigest)
		}
	}
	authorizationID := dispatch.AuthorizationID
	execution, issued := series.DispatchRounds[dispatch.ID]
	if !issued {
		// A caller without a separate issuance step admits the round here.
		revision := series.LimitHistory[len(series.LimitHistory)-1].Revision
		set = AdmitRound(set, action, dispatch.ID, revision)
		series, _ = set.seriesFor(action)
		execution = series.DispatchRounds[dispatch.ID]
	}
	limit, known := LimitAt(series.LimitHistory, execution.Revision)
	// Whole-result invalidation can free automatic capacity before a bound
	// result arrives. It may use that capacity under its original limit; its
	// authorization remains unoccupied unless the result explicitly uses it.
	if authorizationID == "" && execution.Completed >= limit && series.LimitedRounds() < limit {
		execution.Completed = series.LimitedRounds()
		series.DispatchRounds = maps.Clone(series.DispatchRounds)
		series.DispatchRounds[dispatch.ID] = execution
	}
	if !known || execution.Completed >= limit && authorizationID == "" {
		return Set{}, EffectiveStatus{}, fmt.Errorf("review: %s result exceeds the automatic round limit without an action-specific authorization", action)
	}
	if authorizationID != "" {
		index := slices.IndexFunc(series.Authorizations, func(a RoundAuthorization) bool { return a.ID == authorizationID })
		if index < 0 || !slices.Contains(series.Authorizations[index].DispatchIDs, dispatch.ID) {
			return Set{}, EffectiveStatus{}, fmt.Errorf("review: %s result is not bound to a valid review authorization", action)
		}
		for _, recorded := range series.Authorizations[index].RecordedResultDigests {
			if !ResultExcluded(*series, recorded) {
				return Set{}, EffectiveStatus{}, fmt.Errorf("review: authorization %s already endorses a valid result", authorizationID)
			}
		}
		series.Authorizations = slices.Clone(series.Authorizations)
		authorization := series.Authorizations[index]
		authorization.RecordedResultDigests = appendUnique(slices.Clone(authorization.RecordedResultDigests), resultDigest)
		series.Authorizations[index] = authorization
	}
	previousEffective := series.Effective
	candidate := RawCandidate{
		ID:                   "review-result-" + shortDigest(resultDigest),
		Action:               action,
		DispatchID:           dispatch.ID,
		ResultDigest:         resultDigest,
		RequirementRevision:  dispatch.RequirementRevision,
		RawStatus:            result.Status,
		Message:              result.Message,
		Findings:             findings,
		Completeness:         completenessComplete,
		AuthorizationID:      authorizationID,
		OperatorVerification: verification,
	}
	series.RawCandidates = append(slices.Clone(series.RawCandidates), candidate)
	// 新一轮审查重建本 series 自己的结论：上游失效标记随之清除。
	series.UpstreamVoid = false
	series.Effective = Effective(*series, series.Effective.Revision+1)
	refresh(series)
	if err := series.validateRoundCapacity(); err != nil {
		return Set{}, EffectiveStatus{}, err
	}
	carryDownstreamImpact(series, action, previousEffective)
	return set, series.Effective, nil
}

// ApplyCorrection 施加一条用户纠正：先做精确绑定校验，再按决定分派
// ——无先例时写首裁 Adjudication，有先例时必须精确 supersede 当前最新决定
// 并写 CorrectionReceipt，INVALIDATE_RESULT 把整轮结果判为失效。product-
// review 的 effective 由 PASS 变阻塞时，start-readiness 的投影被级联刷为
// PENDING；start-readiness 自身的变化不触碰 product-review。
func ApplyCorrection(set Set, runID, requirementRevision string, input CorrectionInput) (Set, error) {
	input.Decision = strings.ToUpper(strings.TrimSpace(input.Decision))
	input.Severity = strings.ToUpper(strings.TrimSpace(input.Severity))
	input.SeverityRationale = strings.TrimSpace(input.SeverityRationale)
	input.Invalidity = strings.ToUpper(strings.TrimSpace(input.Invalidity))
	input.DispatchID = strings.TrimSpace(input.DispatchID)
	input.ResultDigest = strings.TrimSpace(input.ResultDigest)
	input.RequirementRevision = strings.TrimSpace(input.RequirementRevision)
	input.FindingID = strings.TrimSpace(input.FindingID)
	input.Supersedes = strings.TrimSpace(input.Supersedes)
	input.Reason = strings.TrimSpace(input.Reason)
	input.Source = strings.TrimSpace(input.Source)
	series, err := set.seriesFor(input.Action)
	if err != nil {
		return Set{}, err
	}
	if !input.UserAuthorized {
		return Set{}, fmt.Errorf("review: correction requires explicit user authorization")
	}
	if input.Source == "" {
		return Set{}, fmt.Errorf("review: correction requires a non-empty source")
	}
	candidate, ok := candidateByDigest(*series, input.ResultDigest)
	if !ok || candidate.DispatchID != input.DispatchID || candidate.RequirementRevision != input.RequirementRevision {
		return Set{}, fmt.Errorf("review: correction binding does not match the recorded candidate")
	}
	// 决定账本切片先克隆到本系列再动笔（值进值出）。
	series.Adjudications = slices.Clone(series.Adjudications)
	series.Corrections = slices.Clone(series.Corrections)
	previousStatus := series.Effective.Status
	previousImpact := append([]string{}, series.Effective.DownstreamImpact...)
	nextRevision := series.Effective.Revision + 1
	if input.Decision == decisionInvalidateResult {
		receipt, invalidatesEffective, err := invalidateResult(series, runID, candidate, input, nextRevision)
		if err != nil {
			return Set{}, err
		}
		if input.Action == ProductReview && invalidatesEffective && previousStatus == statusPass {
			markUpstreamStale(&set, receipt.ID)
		}
		return set, nil
	}
	if err := correctFinding(series, runID, requirementRevision, candidate, input, previousStatus, previousImpact, nextRevision); err != nil {
		return Set{}, err
	}
	if input.Action == ProductReview && previousStatus == statusPass && series.Effective.Status == statusFail {
		markUpstreamStale(&set, series.Effective.Source)
		return set, nil
	}
	return set, nil
}

// invalidateResult 处理整轮失效：目标可为任意未被排除的候选；命中最新
// 候选（effective 绑定）时投影回到 PENDING（保留指向证据的 digest），否则
// 对余下未排除证据重投影。变更就地写入 series，返回回执与是否命中当前投影。
func invalidateResult(series *Series, runID string, candidate RawCandidate, input CorrectionInput, nextRevision int) (CorrectionReceipt, bool, error) {
	invalidatesEffective := candidate.ResultDigest == series.Effective.ResultDigest
	if input.FindingID != "" {
		return CorrectionReceipt{}, false, fmt.Errorf("review: whole-result invalidation does not take a finding id")
	}
	if input.Severity != "" || input.SeverityRationale != "" || input.Supersedes != "" {
		return CorrectionReceipt{}, false, fmt.Errorf("review: whole-result invalidation does not take severity or supersedes")
	}
	if input.Reason == "" {
		return CorrectionReceipt{}, false, fmt.Errorf("review: whole-result invalidation requires a non-empty reason")
	}
	if !validInvalidity(input.Invalidity) {
		return CorrectionReceipt{}, false, fmt.Errorf("review: whole-result invalidation must classify invalidity as INVALID, INCOMPLETE, STALE, or MISBOUND")
	}
	if ResultExcluded(*series, candidate.ResultDigest) {
		return CorrectionReceipt{}, false, fmt.Errorf("review: result %s is already invalidated", candidate.ResultDigest)
	}
	receipt := newCorrectionReceipt(runID, candidate, input, nextRevision, "VALID_RESULT:"+candidate.RawStatus, "INVALID_RESULT:"+input.Invalidity)
	series.Corrections = append(series.Corrections, receipt)
	previous := series.Effective
	series.Effective = Effective(*series, nextRevision)
	if series.UpstreamVoid {
		holdUpstreamVoid(series)
	} else if series.Effective.Status != statusPending {
		carryDownstreamImpact(series, input.Action, previous)
	}
	refresh(series)
	return receipt, invalidatesEffective, nil
}

// ValidateCorrectionTarget 判断候选中的 finding 还能否改变处置：候选须绑
// 定 requirementRevision，且未被整轮排除。
func ValidateCorrectionTarget(s Series, candidate RawCandidate, requirementRevision string) error {
	if candidate.RequirementRevision != requirementRevision {
		return fmt.Errorf("review: correction is stale: the target must be a recorded candidate bound to the current requirement revision")
	}
	if ResultExcluded(s, candidate.ResultDigest) {
		return fmt.Errorf("review: result %s was invalidated as a whole; its findings can no longer be corrected", candidate.ResultDigest)
	}
	return nil
}

// correctFinding 处理 finding 级纠正：首裁不得带 supersedes，后续纠正必须
// 精确命中当前最新决定。变更就地写入 series。
func correctFinding(series *Series, runID, requirementRevision string, candidate RawCandidate, input CorrectionInput, previousStatus string, previousImpact []string, nextRevision int) error {
	if err := ValidateCorrectionTarget(*series, candidate, requirementRevision); err != nil {
		return err
	}
	finding, ok := findingByID(candidate, input.FindingID)
	if !ok {
		return fmt.Errorf("review: correction finding %q is not part of the bound result", input.FindingID)
	}
	if !validFindingDecision(input.Decision) {
		return fmt.Errorf("review: correction decision must be CONFIRM, DISMISS, DEFER, RESEVERITIZE, INVALIDATE_FINDING, or INVALIDATE_RESULT")
	}
	if input.Invalidity != "" {
		return fmt.Errorf("review: finding correction does not take whole-result invalidity")
	}
	if input.Decision == decisionReseveritize && !validSeverity(input.Severity) {
		return fmt.Errorf("review: RESEVERITIZE requires a severity of P0, P1, P2, or P3")
	}
	if input.Decision != decisionReseveritize && input.Severity != "" {
		return fmt.Errorf("review: severity is accepted only for RESEVERITIZE")
	}
	if input.Decision == decisionReseveritize {
		if err := ValidateFindingClassification(input.Action, finding.Category, input.Severity); err != nil {
			return err
		}
	}
	if input.Decision == decisionReseveritize && blockingSeverity(input.Severity) && strings.TrimSpace(input.SeverityRationale) == "" {
		return fmt.Errorf("review: re-severity to %s requires an independent severity rationale", input.Severity)
	}
	if input.Decision != decisionReseveritize && input.SeverityRationale != "" {
		return fmt.Errorf("review: severity rationale is accepted only for RESEVERITIZE")
	}
	latestID := LatestDecisionID(*series, candidate.ResultDigest, finding.ID)
	if latestID == "" {
		if input.Supersedes != "" {
			return fmt.Errorf("review: correction cannot supersede %q: the finding has no prior adjudication", input.Supersedes)
		}
		series.Adjudications = append(series.Adjudications, newAdjudication(runID, candidate, finding, input, nextRevision))
	} else {
		if input.Supersedes != latestID {
			return fmt.Errorf("review: correction conflict: supersedes must name the current decision %s", latestID)
		}
		previousDecision, previousSeverity, _ := EffectiveFindingDecision(*series, candidate.ResultDigest, finding)
		series.Corrections = append(series.Corrections, newCorrectionReceipt(
			runID, candidate, input, nextRevision,
			decisionValue(previousDecision, previousSeverity),
			decisionValue(input.Decision, correctedSeverity(input, previousSeverity)),
		))
	}
	series.Effective = Effective(*series, nextRevision)
	if series.UpstreamVoid {
		holdUpstreamVoid(series)
	} else {
		carryDownstreamImpact(series, input.Action, EffectiveStatus{Status: previousStatus, DownstreamImpact: previousImpact})
	}
	refresh(series)
	return nil
}

// StaleSeries 在用户确认的需求修订重走范围内把单个动作的 series 刷为
// PENDING：记录来源、revision+1、清空 finding 投影、打该动作的下游影响
// 标记，四本账与计轮不动，并落 freshFloor＝本次决定的 state 代数
// ——重走态下的新鲜轮只认签发不早于该代数的派发。不做跨 series 级联
// ——用户未勾选重走的 series 即明确续用其结论（§7.2.3/§7.2.4"不勾不
// 失效"），其 PASS 由协议层的 carry 判定继续有效；上游结论被同 revision
// 纠正推翻的依赖语义（markUpstreamStale）只属于纠正路径。
func StaleSeries(set Set, action Action, source string, freshFloor uint64) Set {
	series, err := set.seriesFor(action)
	if err != nil {
		panic(err)
	}
	series.Effective.Status = statusPending
	series.Effective.Source = source
	series.Effective.Revision++
	series.Effective.BlockingFindingIDs = []string{}
	series.Effective.AdvisoryFindingIDs = []string{}
	series.Effective.DownstreamImpact = downstreamImpact(action)
	series.FreshFloor = freshFloor
	series.FreshOwed = true
	return set
}

// RestartRounds starts a new round epoch at a user-initiated requirement
// redo: earlier rounds no longer consume the automatic limit and the redo
// needs no extra authorization. Finding-driven revisions keep their epoch.
func RestartRounds(set Set, action Action, revision uint64) Set {
	series, err := set.seriesFor(action)
	if err != nil {
		panic(err)
	}
	series.RoundEpoch = revision
	refresh(series)
	return set
}

// ReleaseUpstreamVoid 解除下游的 UpstreamVoid：结论不回放任何历史快照，
// 而是按本 series 当前账本重投影（与 RecordCandidate 的 effective 推导同
// 源——含失效窗口内其自身的纠正，Revision 取当前投影代数保持单调）。
// 整轮已被下游自己判失效的当前候选不复活：结论保持 PENDING、欠新一轮。
// 何时调用（上游重新 PASS 且无已确认阻塞）由协议层按确认账本判定。
func ReleaseUpstreamVoid(set *Set) {
	series := &set.StartReadiness
	if !series.UpstreamVoid {
		return
	}
	series.UpstreamVoid = false
	if series.FreshOwed {
		// The upstream dependency recovered, but only a new downstream review
		// can discharge its requirement-redo obligation.
		return
	}
	if len(series.RawCandidates) == 0 {
		// 无候选可重投影：解除失效标记后结论保持当前投影（PENDING——上
		// 游结论重建不凭空制造本系列证据），只刷新容量投影。
		refresh(series)
		return
	}
	if ResultExcluded(*series, series.Effective.ResultDigest) {
		series.Effective.Revision++
		refresh(series)
		return
	}
	series.Effective = Effective(*series, series.Effective.Revision+1)
	refresh(series)
}

// DischargeFreshOwed 清偿 series 的新鲜轮义务——满足 floor 的新鲜轮完成
// 接纳后由协议层调用，是 FreshOwed 的唯一清除点；纠正路径永不触碰。
func DischargeFreshOwed(set Set, action Action) Set {
	series, err := set.seriesFor(action)
	if err != nil {
		panic(err)
	}
	series.FreshOwed = false
	return set
}

// IssueRound 把签发闸放行的一条带系列标记派发计入系列签发轮数（Issued）。
// 轮号由此唯一权威派生：第 1 轮（Issued==0 时签发）为规范任务键，第 N>1
// 轮任务键 scope＝十进制轮号 N——同一步骤跨轮的派发身份天然互异。
func IssueRound(set Set, action Action) Set {
	series, err := set.seriesFor(action)
	if err != nil {
		panic(err)
	}
	series.Issued++
	return set
}

// markUpstreamStale 在 product-review 的纠正把此前 PASS 的结论变为阻塞时，
// 把 start-readiness 的 effective 刷为 PENDING：其 PASS 依赖的上游结论已不
// 成立。start-readiness 的证据账本与计轮保持不动。UpstreamVoid 随之置位：
// 下游自身的纠正不解除它（holdUpstreamVoid 压住），解除只经上游重新 PASS
// 的释放路径（ReleaseUpstreamVoid）或新一轮 candidate 重建。
func markUpstreamStale(set *Set, source string) {
	series := &set.StartReadiness
	series.UpstreamVoid = true
	series.Effective.Status = statusPending
	series.Effective.Source = "UPSTREAM_CORRECTION:" + source
	series.Effective.Revision++
	series.Effective.BlockingFindingIDs = []string{}
	series.Effective.AdvisoryFindingIDs = []string{}
	series.Effective.DownstreamImpact = downstreamImpact(StartReadiness)
}

// holdUpstreamVoid 把重投影后的 effective 压回上游失效形态：结论保持
// PENDING、digest 保留指向证据、投影清空、下游影响保持该动作的表——
// 重投影只推进 revision 与 source。
func holdUpstreamVoid(series *Series) {
	series.Effective.Status = statusPending
	series.Effective.BlockingFindingIDs = []string{}
	series.Effective.AdvisoryFindingIDs = []string{}
	series.Effective.DownstreamImpact = downstreamImpact(series.Action)
}

// carryDownstreamImpact 延续 FAIL 态的下游证据标记：PASS→FAIL 打满该动作的
// 下游表；FAIL→FAIL 保留旧表；其余情况投影本身就是空表。PENDING→FAIL 属
// 于首次开阻塞，不携带历史标记。
func carryDownstreamImpact(series *Series, action Action, previous EffectiveStatus) {
	if previous.Status == statusPass && series.Effective.Status == statusFail {
		series.Effective.DownstreamImpact = downstreamImpact(action)
		return
	}
	if previous.Status == statusFail && series.Effective.Status == statusFail && len(previous.DownstreamImpact) != 0 {
		series.Effective.DownstreamImpact = append([]string{}, previous.DownstreamImpact...)
	}
}

// newAdjudication 构造首裁记录；身份摘要覆盖除 ID 外的全部字段。
func newAdjudication(runID string, candidate RawCandidate, finding Finding, input CorrectionInput, revision int) Adjudication {
	adjudication := Adjudication{
		RunID:               runID,
		Action:              input.Action,
		DispatchID:          candidate.DispatchID,
		ResultDigest:        candidate.ResultDigest,
		RequirementRevision: candidate.RequirementRevision,
		FindingID:           finding.ID,
		Decision:            input.Decision,
		Severity:            input.Severity,
		SeverityRationale:   input.SeverityRationale,
		OldValue:            decisionValue("", finding.Severity),
		NewValue:            decisionValue(input.Decision, correctedSeverity(input, finding.Severity)),
		Reason:              input.Reason,
		Source:              input.Source,
		UserAuthorized:      input.UserAuthorized,
		EffectiveRevision:   revision,
	}
	adjudication.ID = "review-adjudication-" + shortDigest(digestValue(adjudication))
	return adjudication
}

// newCorrectionReceipt 构造纠正回执；身份摘要覆盖除 ID 外的全部字段。
func newCorrectionReceipt(runID string, candidate RawCandidate, input CorrectionInput, revision int, oldValue, newValue string) CorrectionReceipt {
	receipt := CorrectionReceipt{
		RunID:               runID,
		Action:              input.Action,
		DispatchID:          candidate.DispatchID,
		ResultDigest:        candidate.ResultDigest,
		RequirementRevision: candidate.RequirementRevision,
		FindingID:           input.FindingID,
		Decision:            input.Decision,
		Severity:            input.Severity,
		SeverityRationale:   input.SeverityRationale,
		Invalidity:          input.Invalidity,
		Supersedes:          input.Supersedes,
		OldValue:            oldValue,
		NewValue:            newValue,
		Reason:              input.Reason,
		Source:              input.Source,
		UserAuthorized:      input.UserAuthorized,
		EffectiveRevision:   revision,
	}
	receipt.ID = "review-correction-" + shortDigest(digestValue(receipt))
	return receipt
}

// ValidateResult checks reviewer content before independent Operator admission.
func ValidateResult(action Action, result Result) error {
	for _, finding := range result.Findings {
		if err := ValidateFindingTitle(finding.Title); err != nil {
			return err
		}
	}
	_, err := resultFindings(action, result)
	return err
}

func resultFindings(action Action, result Result) ([]Finding, error) {
	if result.Status != statusPass && result.Status != statusFail {
		return nil, fmt.Errorf("review: %s result status %q cannot become a review candidate (only PASS or FAIL)", action, result.Status)
	}
	findings := make([]Finding, 0, len(result.Findings))
	findingIDs := map[string]bool{}
	for _, raw := range result.Findings {
		if raw.Message == "" || !validSeverity(raw.Severity) {
			return nil, fmt.Errorf("review: %s result finding %q is malformed: severity must be P0-P3 and message non-empty", action, raw.Message)
		}
		if err := ValidateFindingClassification(action, raw.Category, raw.Severity); err != nil {
			return nil, err
		}
		finding := raw
		finding.Digest = findingDigest(finding)
		finding.ID = "finding-" + shortDigest(finding.Digest)
		if findingIDs[finding.ID] {
			return nil, fmt.Errorf("review: %s result repeats finding identity %s for identical content", action, finding.ID)
		}
		findingIDs[finding.ID] = true
		findings = append(findings, finding)
	}
	return findings, nil
}
