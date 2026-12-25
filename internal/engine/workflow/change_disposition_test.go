// change_disposition_test.go 覆盖需求变化处置与派发生命周期、系列标记
// 的交集：在途（pending）、暂存（证据到回执未到）、隔离（屏障期回执与
// 证据都在）、任务终态（terminal）四种生命周期 × 重走本系列/重走他系列/
// 续用/放弃 × 产品审/技术审/非开发前标记的可达组合逐个驱动到终局。每个
// 组合断言同一组事实：Results 与 Obsolete 的归属、series 计轮、屏障期内
// 不出现新派发身份、账本照常加载。
package workflow

import (
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
)

// intersectionFixture 返回引擎与在途的目标步派发：非开发前标记走完双审
// 与拓扑后取目标；开发前系列通过整轮失效产生一条待补的新鲜评审。
func intersectionFixture(t *testing.T, mark definition.ReviewSeriesAction) (*fixtureEngine, string, string) {
	t.Helper()
	targetStep := "tail.gate"
	switch mark {
	case definition.ReviewSeriesProductReview:
		targetStep = "tail.product"
	case definition.ReviewSeriesStartReadiness:
		targetStep = "tail.readiness"
	}
	cd, reg := agentStepsDefinition(t, func(step string) definition.AgentSpec {
		series := definition.ReviewSeriesUnaffiliated
		if strings.Contains(step, "readiness") {
			series = definition.ReviewSeriesStartReadiness
		} else if strings.Contains(step, "product") {
			series = definition.ReviewSeriesProductReview
		}
		return definition.AgentSpec{
			Handler: "engine.test.reviewer", Reason: definition.ReasonIndependentReview,
			ReviewSeries: series, Timeout: time.Minute,
		}
	}, "product.review", "start.readiness", targetStep)
	engine, dir := reviewEngine(t, cd, reg)
	if mark == definition.ReviewSeriesUnaffiliated {
		walkToDevelopment(t, engine)
		return engine, dir, pendingActionID(t, engine)
	}
	return engine, dir, walkToInFlightRound(t, engine, seriesEvidenceOf(mark))
}

// walkToInFlightRound 完成首轮 PASS 后，由用户明确判定整轮无效，取得
// 弥补该证据缺口的在途轮。无效首轮保留原始证据但不占 completed 容量。
// readiness 系列先通过产品审以满足顺序门。
func walkToInFlightRound(t *testing.T, engine *fixtureEngine, action review.Action) string {
	t.Helper()
	if action == review.StartReadiness {
		product := issueReady(t, engine)[0]
		submitVerifiedReviewResult(t, engine, "result-ix-gate", product, reviewEvidence(review.ProductReview, product, "", "PASS", "gate round", nil))
	} else {
		issueReady(t, engine)
	}
	round1 := pendingActionID(t, engine)
	submitVerifiedReviewResult(t, engine, "result-ix-round-1", round1, reviewEvidence(action, round1, "", "PASS", "initial review", nil))
	invalidateSeriesRoundOf(t, engine, "req-ix-invalidate", action, round1)
	snap := engine.LoadMustSucceed(t)
	series, _ := snap.State.ReviewSeries.Series(action)
	if len(series.RawCandidates) != 1 || series.Completed() != 0 || !review.ResultExcluded(series, series.RawCandidates[0].ResultDigest) {
		t.Fatalf("the invalidated review must remain evidence without consuming capacity: %+v", series)
	}
	for id, pending := range snap.State.PendingActions() {
		if pending.ReviewSeries == action {
			return id
		}
	}
	t.Fatalf("no fresh review dispatch for %s after whole-result invalidation", action)
	return ""
}

// intersectionChange 描述一组含义不变的需求变化决定：redoProduct/redoReadiness
// 勾选重走范围，不勾选即续用；abort 为放弃；digest 参与包身份。
type intersectionChange struct {
	name           string
	redoProduct    bool
	redoReadiness  bool
	abort          bool
	deltaDigest    string
	reason         string
	decisionReason string
	workDecisions  []RequirementWorkDecision
}

func (c intersectionChange) payload() *RequirementDecisionPayload {
	return &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: c.deltaDigest,
		ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
		Classification: RequirementClassificationPreserved, RedoProductReview: c.redoProduct,
		RedoStartReadiness: c.redoReadiness,
		WorkDecisions:      c.workDecisions},
		BaseRevision: "rev-1", Reason: c.decisionReason}
}

// drive 在引擎上提交一个 Ask 并按变更描述决定。
func (c intersectionChange) drive(t *testing.T, engine *fixtureEngine, requestID string) {
	t.Helper()
	if c.abort {
		request, err := NewRequirementRequestEvent(EventID(requestID), requirementPackageOf(nil), requirementOptions()...)
		if err != nil {
			t.Fatalf("request %s: %v", requestID, err)
		}
		if _, err := engine.Submit(request, userConfirmation()); err != nil {
			t.Fatalf("submit request %s: %v", requestID, err)
		}
		abortExistingAsk(t, engine, requestID)
		return
	}
	askAndDecideRequirement(t, engine, requestID, "proceed", c.payload())
}

// intersectionCheck 断言交集组的共同事实：屏障期无新派发身份、账本可加载。
func intersectionCheck(t *testing.T, engine *fixtureEngine) {
	t.Helper()
	snap := engine.LoadMustSucceed(t)
	for actionID := range snap.State.PendingActions() {
		if strings.HasPrefix(actionID, "retry:") {
			t.Fatalf("a replacement identity appeared while the change was pending: %s", actionID)
		}
	}
	if _, err := engine.Load(); err != nil {
		t.Fatalf("the ledger must load after the disposition: %v", err)
	}
}

// targetSeriesOf 把目标标记映射到期望的系列账本（非开发前标记无系列账）。
func targetSeriesOf(t *testing.T, engine *fixtureEngine, mark definition.ReviewSeriesAction) *review.Series {
	t.Helper()
	snap := engine.LoadMustSucceed(t)
	switch mark {
	case definition.ReviewSeriesProductReview:
		return &snap.State.ReviewSeries.ProductReview
	case definition.ReviewSeriesStartReadiness:
		return &snap.State.ReviewSeries.StartReadiness
	}
	return nil
}

// TestPendingDispatchDispositionAcrossChangesAndMarks：在途派发 × 变化 ×
// 标记。重走本系列→决定事务内退位旧任务并签发新任务；重走他系列、
// 续用、放弃→派发原样在途，其结果按原绑定接纳。
func TestPendingDispatchDispositionAcrossChangesAndMarks(t *testing.T) {
	t.Parallel()
	redone := intersectionChange{name: "redo own series", redoProduct: true, deltaDigest: "sha256:ix-redo-product", decisionReason: "the product walk is redone"}
	rows := []struct {
		mark    definition.ReviewSeriesAction
		change  intersectionChange
		freshOK bool // 重走本系列：新任务完成新鲜轮
		stays   bool // 派发原样在途：原派发直接完成
	}{
		{definition.ReviewSeriesProductReview, redone, true, false},
		{definition.ReviewSeriesProductReview, intersectionChange{name: "redo other series", redoReadiness: true, deltaDigest: "sha256:ix-redo-other", decisionReason: "only the readiness walk is redone"}, false, true},
		{definition.ReviewSeriesStartReadiness, intersectionChange{name: "redo own series", redoReadiness: true, deltaDigest: "sha256:ix-redo-readiness", decisionReason: "the readiness walk is redone"}, true, false},
		{definition.ReviewSeriesUnaffiliated, intersectionChange{name: "redo both predevelopment series", redoProduct: true, redoReadiness: true, deltaDigest: "sha256:ix-redo-both", decisionReason: "both walks are redone"}, false, true},
		{definition.ReviewSeriesProductReview, intersectionChange{name: "preserved carry", deltaDigest: "sha256:ix-preserved", decisionReason: "meaning preserved"}, false, true},
		{definition.ReviewSeriesProductReview, intersectionChange{name: "abort", abort: true, deltaDigest: "sha256:ix-abort", decisionReason: "the change is dropped"}, false, true},
	}
	for _, row := range rows {
		t.Run(row.change.name+" on "+string(row.mark), func(t *testing.T) {
			engine, _, target := intersectionFixture(t, row.mark)
			original := engine.LoadMustSucceed(t).State.PendingActions()[target]
			originalTask := original.Task
			if row.freshOK {
				submitExecutionRegistration(t, engine, "original-live-dispatch", target)
			}
			if row.mark == definition.ReviewSeriesUnaffiliated {
				work, err := engine.RequirementWork()
				if err != nil || len(work) != 1 || work[0].ActionID != target {
					t.Fatalf("the gate must have an explicit carry identity: %+v %v", work, err)
				}
				row.change.workDecisions = []RequirementWorkDecision{{Work: work[0], Disposition: RequirementWorkCarry, Reason: "the gate is unaffected by the predevelopment review redo"}}
			}
			readinessTarget := pendingActionOfStep(t, engine, "start.readiness")
			row.change.drive(t, engine, "req-ix-pending")
			snap := engine.LoadMustSucceed(t)
			if row.freshOK {
				retired := snap.State.ObsoleteActions[target]
				if snap.State.PendingActions()[target] != original || retired.Task != originalTask || retired.AttemptID != original.AttemptID || snap.State.TaskStatusOf(originalTask) == TaskTerminal {
					t.Fatal("redo lost its original live identity before the exact stop")
				}
				stopSupersededDispatch(t, engine, target)
				snap = engine.LoadMustSucceed(t)
				if _, still := snap.State.PendingActions()[target]; still {
					t.Fatal("the dispatch of the redone series must be retired after its exact stop")
				}
				if _, retired := snap.State.ObsoleteActions[target]; !retired || snap.State.TaskStatusOf(originalTask) != TaskTerminal {
					t.Fatal("the redone obligation must retire its dispatch and terminate its task")
				}
				for _, pending := range snap.State.PendingActions() {
					if pending.ReviewSeries == seriesEvidenceOf(row.mark) && pending.Task == originalTask {
						t.Fatal("a requirement redo must create a new task rather than retry the old task")
					}
				}
				completeReviewAfterRedo(t, engine, target, "result-ix-fresh", reviewEvidenceAt(seriesEvidenceOf(row.mark), "dispatch-ix-fresh", "rev-2", "PASS", "fresh round after the redo", nil))
			} else if row.stays {
				if _, still := snap.State.PendingActions()[target]; !still {
					t.Fatal("a dispatch outside the redo scope must stay in flight")
				}
				if _, obsolete := snap.State.ObsoleteActions[target]; obsolete {
					t.Fatal("a dispatch outside the redo scope must not be retired")
				}
				if row.mark == definition.ReviewSeriesUnaffiliated {
					submitPlainResult(t, engine, "result-ix-plain", target)
				} else {
					submitVerifiedReviewResult(t, engine, "result-ix-carry", target, reviewEvidenceAt(seriesEvidenceOf(row.mark), "dispatch-ix-carry", "rev-1", "PASS", "carried binding", nil))
					if row.change.redoReadiness {
						// 产品审恢复 PASS 后，重走的 readiness 才满足顺序门。
						completeReviewAfterRedo(t, engine, readinessTarget, "result-ix-fresh-other", reviewEvidenceAt(review.StartReadiness, "dispatch-ix-fresh-other", "rev-2", "PASS", "fresh readiness round after the redo", nil))
					}
				}
			}
			snap = engine.LoadMustSucceed(t)
			if _, inResults := snap.State.Results[target]; !inResults && !row.freshOK {
				t.Fatalf("the completing result must be owned by Results: %+v", snap.State.Results)
			}
			if _, voided := snap.State.ObsoleteResults[target]; voided && !row.freshOK {
				t.Fatal("an admitted result must not be voided")
			}
			if series := targetSeriesOf(t, engine, row.mark); series != nil {
				if series.Completed() != 1 || series.Effective.Status != "PASS" {
					t.Fatalf("the target series = completed %d %+v", series.Completed(), series.Effective)
				}
			}
			intersectionCheck(t, engine)
		})
	}
}

// seriesEvidenceOf 给目标标记对应的开发前系列返回证据动作。
func seriesEvidenceOf(mark definition.ReviewSeriesAction) review.Action {
	switch mark {
	case definition.ReviewSeriesStartReadiness:
		return review.StartReadiness
	default:
		return review.ProductReview
	}
}

// submitPlainResult 提交无审查证据的 PASS worker result（非开发前派发的
// 正常完成形态）。
func submitPlainResult(t *testing.T, engine *fixtureEngine, event, actionID string) {
	t.Helper()
	if _, err := engine.Submit(executionStartedEvent(t, engine, EventID("spawn-"+event), actionID, "agent-"+event), fixtureObservation{}); err != nil {
		t.Fatalf("plain spawn: %v", err)
	}
	ev, err := NewWorkerResultEvent(EventID(event), actionID, testProvider, OutcomePass, "sha256:payload-"+event, "")
	claimResultExecutionFixture(t, engine, &ev)
	if err != nil {
		t.Fatalf("plain result event: %v", err)
	}
	if acceptance, err := engine.Submit(ev, completedResultObservation(t, engine, &ev)); err != nil || acceptance.Status != "ACCEPTED" {
		t.Fatalf("plain result: %v %+v", err, acceptance)
	}
}

// TestStagedDispatchDispositionAcrossChanges：证据先到（暂存、回执未到）
// × 变化。重走本系列→暂存被声明处置作废，新鲜轮在新任务上完成；
// 他系列重走、续用、放弃→暂存保留，迟到回执配对完成。
func TestStagedDispatchDispositionAcrossChanges(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name   string
		mark   definition.ReviewSeriesAction
		change intersectionChange
		redone bool
	}{
		{"redo own series voids the staged evidence", definition.ReviewSeriesProductReview,
			intersectionChange{redoProduct: true, deltaDigest: "sha256:ix-staged-redo", decisionReason: "the product walk is redone"}, true},
		{"redo other series keeps the staging", definition.ReviewSeriesStartReadiness,
			intersectionChange{redoProduct: true, deltaDigest: "sha256:ix-staged-other", decisionReason: "only the product walk is redone"}, false},
		{"preserved carry pairs the late receipt", definition.ReviewSeriesProductReview,
			intersectionChange{deltaDigest: "sha256:ix-staged-preserved", decisionReason: "meaning preserved"}, false},
		{"abort pairs the late receipt", definition.ReviewSeriesProductReview,
			intersectionChange{abort: true, deltaDigest: "sha256:ix-staged-abort", decisionReason: "the change is dropped"}, false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			engine, _, target := intersectionFixture(t, row.mark)
			observedInput := userConfirmation()
			staged, err := NewReviewWorkerResultEvent("result-ix-staged", target, testProvider, "sha256:payload-ix-staged",
				reviewEvidence(seriesEvidenceOf(row.mark), target, "", "PASS", "evidence before the receipt", nil))
			claimResultExecutionFixture(t, engine, &staged)
			if err != nil {
				t.Fatalf("staged event: %v", err)
			}
			if acceptance, err := engine.Submit(staged, completedResultObservation(t, engine, &staged, observedInput)); err != nil || acceptance.Status != "STAGED" {
				t.Fatalf("stage: %v %+v", err, acceptance)
			}
			row.change.drive(t, engine, "req-ix-staged")
			snap := engine.LoadMustSucceed(t)
			if row.redone {
				if _, kept := snap.State.StagedResults[executionForAction(t, snap.State, target).ID]; kept {
					t.Fatal("the staged evidence of the redone series must leave staging")
				}
				if _, voided := snap.State.ObsoleteResults[target]; !voided {
					t.Fatal("the staged evidence of the redone series must be voided")
				}
				if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 0 {
					t.Fatalf("the voided round must not count: completed=%d", series.Completed())
				}
				completeReviewAfterRedo(t, engine, target, "result-ix-staged-fresh", reviewEvidenceAt(review.ProductReview, "dispatch-ix-staged-fresh", "rev-2", "PASS", "fresh round on the new task", nil))
			} else if row.change.redoProduct {
				// 顺序门在产品审重走期关闭：迟到回执照常落账，配对挂起、
				// 暂存保留，计轮为零。
				if _, kept := snap.State.StagedResults[executionForAction(t, snap.State, target).ID]; !kept {
					t.Fatal("staging outside the redo scope must be kept")
				}
				receipt := executionStartedEvent(t, engine, "spawn-ix-staged", target, "agent-ix-staged")
				if acceptance, err := engine.Submit(receipt, observedInput); err != nil || acceptance.Status != "ACCEPTED" {
					t.Fatalf("late receipt during the redo: %v %+v", err, acceptance)
				}
				snap = engine.LoadMustSucceed(t)
				if _, kept := snap.State.StagedResults[executionForAction(t, snap.State, target).ID]; !kept {
					t.Fatal("the suspended pairing must keep the staging")
				}
				if series := snap.State.ReviewSeries.StartReadiness; series.Completed() != 0 {
					t.Fatalf("a suspended round must not count: completed=%d", series.Completed())
				}
				suspended := false
				for _, record := range snap.State.RecoveryRecords {
					if record.ActionID == target && strings.Contains(record.Detail, "stays pending until the product-review conclusion re-passes") {
						suspended = true
					}
				}
				if !suspended {
					t.Fatalf("no suspension trail: %+v", snap.State.RecoveryRecords)
				}
			} else {
				if _, kept := snap.State.StagedResults[executionForAction(t, snap.State, target).ID]; !kept {
					t.Fatal("staging outside the redo scope must be kept")
				}
				receipt := executionStartedEvent(t, engine, "spawn-ix-staged", target, "agent-ix-staged")
				if acceptance, err := engine.Submit(receipt, observedInput); err != nil || acceptance.Status != "ACCEPTED" {
					t.Fatalf("late receipt pairing: %v %+v", err, acceptance)
				}
				verifyCompleteFixtureReview(t, engine, target)
				if series := targetSeriesOf(t, engine, row.mark); series.Completed() != 1 || series.Effective.Status != "PASS" {
					t.Fatalf("the paired round = completed %d %+v", series.Completed(), series.Effective)
				}
			}
			intersectionCheck(t, engine)
		})
	}
}

// TestQuarantinedDispatchDispositionAcrossChanges：屏障期隔离（回执与证据
// 都在账）× 变化。重走本系列→解除时按声明作废、不重放；续用→解除时携原
// revision 与用户理由重放完成；放弃→解除时原样接纳；双 Ask 期隔离持有到
// 最后一个决定，持有期无重放也无新派发身份。
func TestQuarantinedDispatchDispositionAcrossChanges(t *testing.T) {
	t.Parallel()
	quarantine := func(t *testing.T, engine *fixtureEngine, target string) {
		t.Helper()
		observedInput := userConfirmation()
		if _, err := engine.Submit(executionStartedEvent(t, engine, "spawn-ix-q", target, "agent-ix-q"), observedInput); err != nil {
			t.Fatalf("receipt: %v", err)
		}
		ev, err := NewReviewWorkerResultEvent("result-ix-q", target, testProvider, "sha256:payload-ix-q",
			reviewEvidence(review.ProductReview, target, "", "PASS", "quarantined while the ask pends", nil))
		claimResultExecutionFixture(t, engine, &ev)
		if err != nil {
			t.Fatalf("event: %v", err)
		}
		if acceptance, err := engine.Submit(ev, completedResultObservation(t, engine, &ev, observedInput)); err != nil || acceptance.Status != "QUARANTINED" {
			t.Fatalf("quarantine: %v %+v", err, acceptance)
		}
	}
	t.Run("redo own series voids the quarantined evidence at the lift", func(t *testing.T) {
		engine, _, target := intersectionFixture(t, definition.ReviewSeriesProductReview)
		request, err := NewRequirementRequestEvent("req-ix-q-redo", requirementPackageOf(&RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-q-redo",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved, RedoProductReview: true},
			BaseRevision: "rev-1", Reason: "the product walk is redone"}), requirementOptions()...)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if _, err := engine.Submit(request, userConfirmation()); err != nil {
			t.Fatalf("submit request: %v", err)
		}
		quarantine(t, engine, target)
		token, err := engine.Freshness("req-ix-q-redo")
		if err != nil {
			t.Fatalf("freshness: %v", err)
		}
		if _, err := engine.Submit(requirementDecideEvent(t, "req-ix-q-redo", token, "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-q-redo",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved, RedoProductReview: true},
			BaseRevision: "rev-1", Reason: "the product walk is redone"}), userConfirmation()); err != nil {
			t.Fatalf("decide: %v", err)
		}
		snap := engine.LoadMustSucceed(t)
		if _, admitted := snap.State.Results[target]; admitted {
			t.Fatal("the quarantined evidence of the redone series must not be admitted")
		}
		if _, voided := snap.State.ObsoleteResults[target]; !voided {
			t.Fatal("the quarantined evidence of the redone series must be voided")
		}
		if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 0 {
			t.Fatalf("the voided round must not count: completed=%d", series.Completed())
		}
		completeReviewAfterRedo(t, engine, target, "result-ix-q-fresh", reviewEvidenceAt(review.ProductReview, "dispatch-ix-q-fresh", "rev-2", "PASS", "fresh round on the new task", nil))
		intersectionCheck(t, engine)
	})
	t.Run("preserved carry replays with the revision and the user reason", func(t *testing.T) {
		engine, _, target := intersectionFixture(t, definition.ReviewSeriesProductReview)
		request, err := NewRequirementRequestEvent("req-ix-q-carry", requirementPackageOf(&RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-q-carry",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved},
			BaseRevision: "rev-1", Reason: "meaning preserved, nothing redone"}), requirementOptions()...)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if _, err := engine.Submit(request, userConfirmation()); err != nil {
			t.Fatalf("submit request: %v", err)
		}
		quarantine(t, engine, target)
		askAndDecideRequirement(t, engine, "req-ix-q-carry", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-q-carry",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved},
			BaseRevision: "rev-1", Reason: "meaning preserved, nothing redone"})
		snap := engine.LoadMustSucceed(t)
		if _, admitted := snap.State.Results[target]; !admitted {
			t.Fatal("the carried result must reach Results")
		}
		verifyCompleteFixtureReview(t, engine, target)
		snap = engine.LoadMustSucceed(t)
		if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 1 || series.Effective.Status != "PASS" || series.Effective.RequirementRevision != "rev-1" {
			t.Fatalf("the carried round = completed %d %+v", series.Completed(), series.Effective)
		}
		carried := false
		for _, record := range snap.State.RecoveryRecords {
			if record.ActionID == target && strings.Contains(record.Detail, "carried by requirement decision req-ix-q-carry (meaning preserved, nothing redone)") {
				carried = true
			}
		}
		if !carried {
			t.Fatalf("the carry trail must carry the deciding request and the user reason: %+v", snap.State.RecoveryRecords)
		}
		intersectionCheck(t, engine)
	})
	t.Run("abort replays the quarantine unchanged", func(t *testing.T) {
		engine, _, target := intersectionFixture(t, definition.ReviewSeriesProductReview)
		request, err := NewRequirementRequestEvent("req-ix-q-abort", requirementPackageOf(nil), requirementOptions()...)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if _, err := engine.Submit(request, userConfirmation()); err != nil {
			t.Fatalf("submit request: %v", err)
		}
		quarantine(t, engine, target)
		abortExistingAsk(t, engine, "req-ix-q-abort")
		snap := engine.LoadMustSucceed(t)
		if _, admitted := snap.State.Results[target]; !admitted {
			t.Fatal("the replayed result must reach Results after the abort")
		}
		verifyCompleteFixtureReview(t, engine, target)
		snap = engine.LoadMustSucceed(t)
		if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 1 || series.Effective.RequirementRevision != "rev-1" {
			t.Fatalf("the replayed round = completed %d %+v", series.Completed(), series.Effective)
		}
		intersectionCheck(t, engine)
	})
	t.Run("dual asks hold the quarantine until the last decision", func(t *testing.T) {
		engine, _, target := intersectionFixture(t, definition.ReviewSeriesProductReview)
		observedInput := userConfirmation()
		for _, requestID := range []string{"req-ix-q-hold", "req-ix-q-last"} {
			if requestID == "req-ix-q-last" {
				restorePendingRequirementAsk(t, engine, "req-ix-q-hold", requestID, requirementPackageOf(nil))
				continue
			}
			request, err := NewRequirementRequestEvent(EventID(requestID), requirementPackageOf(nil), requirementOptions()...)
			if err != nil {
				t.Fatalf("request %s: %v", requestID, err)
			}
			if _, err := engine.Submit(request, observedInput); err != nil {
				t.Fatalf("submit request %s: %v", requestID, err)
			}
		}
		quarantine(t, engine, target)
		abortExistingAsk(t, engine, "req-ix-q-hold")
		snap := engine.LoadMustSucceed(t)
		if len(snap.State.QuarantinedResults) != 1 {
			t.Fatalf("the quarantine ledger must stay held while another ask pends: %+v", snap.State.QuarantinedResults)
		}
		if _, admitted := snap.State.Results[target]; admitted {
			t.Fatal("no replay may run while the barrier holds")
		}
		if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 0 {
			t.Fatalf("no round may complete while the barrier holds: completed=%d", series.Completed())
		}
		intersectionCheck(t, engine)
		abortExistingAsk(t, engine, "req-ix-q-last")
		verifyCompleteFixtureReview(t, engine, target)
		snap = engine.LoadMustSucceed(t)
		if len(snap.State.QuarantinedResults) != 0 || snap.State.ReviewSeries.ProductReview.Completed() != 1 {
			t.Fatalf("the last decision must replay the quarantine: held=%d completed=%d",
				len(snap.State.QuarantinedResults), snap.State.ReviewSeries.ProductReview.Completed())
		}
	})
}

// A requirement decision either carries or retires the original quarantined result.
func TestQuarantinedReviewDispositionAfterNativeCompletion(t *testing.T) {
	t.Parallel()
	t.Run("redo of another series carries the original result", func(t *testing.T) {
		engine, _, target := intersectionFixture(t, definition.ReviewSeriesProductReview)
		readinessTarget := pendingActionOfStep(t, engine, "start.readiness")
		observedInput := userConfirmation()
		request, err := NewRequirementRequestEvent("req-ix-term-other", requirementPackageOf(&RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-term-other",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved, RedoStartReadiness: true},
			BaseRevision: "rev-1", Reason: "only the readiness walk is redone"}), requirementOptions()...)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if _, err := engine.Submit(request, observedInput); err != nil {
			t.Fatalf("submit request: %v", err)
		}
		if _, err := engine.Submit(executionStartedEvent(t, engine, "spawn-ix-term", target, "agent-ix-term"), observedInput); err != nil {
			t.Fatalf("receipt: %v", err)
		}
		ev, err := NewReviewWorkerResultEvent("result-ix-term", target, testProvider, "sha256:payload-ix-term",
			reviewEvidence(review.ProductReview, target, "", "PASS", "quarantined while its native execution was running", nil))
		claimResultExecutionFixture(t, engine, &ev)
		if err != nil {
			t.Fatalf("event: %v", err)
		}
		if acceptance, err := engine.Submit(ev, observedInput); err != nil || acceptance.Status != "QUARANTINED" {
			t.Fatalf("quarantine: %v %+v", err, acceptance)
		}
		ended := observeCompletedExecution(t, engine, target)
		if held := engine.LoadMustSucceed(t).State.QuarantinedResults[string(ev.ID)]; held.Execution != ended.Ref || held.PayloadDigest != ev.Result.PayloadDigest {
			t.Fatal("the ending did not retain its quarantined result", held)
		}
		askAndDecideRequirement(t, engine, "req-ix-term-other", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-term-other",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved, RedoStartReadiness: true},
			BaseRevision: "rev-1", Reason: "only the readiness walk is redone"})
		verifyCompleteFixtureReview(t, engine, target)
		// readiness 原任务被重走决定终止，产品审恢复后以新任务完成新鲜轮。
		completeReviewAfterRedo(t, engine, readinessTarget, "result-ix-term-readiness", reviewEvidenceAt(review.StartReadiness, "dispatch-ix-term-readiness", "rev-2", "PASS", "fresh readiness round after the redo", nil))
		snap := engine.LoadMustSucceed(t)
		if admitted := snap.State.Results[target]; admitted.Execution != ended.Ref || admitted.PayloadDigest != ev.Result.PayloadDigest {
			t.Fatal("the original execution's record must carry into Results", admitted)
		}
		if _, voided := snap.State.ObsoleteResults[target]; voided {
			t.Fatal("a reconciled record must not be voided")
		}
		if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 1 || series.Effective.Status != "PASS" {
			t.Fatalf("the reconciled round = completed %d %+v", series.Completed(), series.Effective)
		}
		reconciled := false
		for _, record := range snap.State.RecoveryRecords {
			if record.ActionID == target && strings.Contains(record.Detail, "carried by requirement decision req-ix-term-other") {
				reconciled = true
			}
		}
		if !reconciled {
			t.Fatalf("no reconciliation trail: %+v", snap.State.RecoveryRecords)
		}
		intersectionCheck(t, engine)
	})
	t.Run("redo of the own series voids the quarantined evidence by declaration", func(t *testing.T) {
		engine, _, target := intersectionFixture(t, definition.ReviewSeriesProductReview)
		observedInput := userConfirmation()
		request, err := NewRequirementRequestEvent("req-ix-term-own", requirementPackageOf(&RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-term-own",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved, RedoProductReview: true},
			BaseRevision: "rev-1", Reason: "the product walk is redone"}), requirementOptions()...)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if _, err := engine.Submit(request, observedInput); err != nil {
			t.Fatalf("submit request: %v", err)
		}
		if _, err := engine.Submit(executionStartedEvent(t, engine, "spawn-ix-term-own", target, "agent-ix-term-own"), observedInput); err != nil {
			t.Fatalf("receipt: %v", err)
		}
		ev, err := NewReviewWorkerResultEvent("result-ix-term-own", target, testProvider, "sha256:payload-ix-term-own",
			reviewEvidence(review.ProductReview, target, "", "PASS", "quarantined while its native execution was running", nil))
		claimResultExecutionFixture(t, engine, &ev)
		if err != nil {
			t.Fatalf("event: %v", err)
		}
		if acceptance, err := engine.Submit(ev, observedInput); err != nil || acceptance.Status != "QUARANTINED" {
			t.Fatalf("quarantine: %v %+v", err, acceptance)
		}
		ended := observeCompletedExecution(t, engine, target)
		if held := engine.LoadMustSucceed(t).State.QuarantinedResults[string(ev.ID)]; held.Execution != ended.Ref || held.PayloadDigest != ev.Result.PayloadDigest {
			t.Fatal("the ending did not retain its quarantined result", held)
		}
		askAndDecideRequirement(t, engine, "req-ix-term-own", "proceed", &RequirementDecisionPayload{RequirementDecisionPackage: RequirementDecisionPackage{CandidateRevision: "rev-2", DeltaDigest: "sha256:ix-term-own",
			ImpactDigest: "sha256:impact", Source: RequirementSourceUserInitiated,
			Classification: RequirementClassificationPreserved, RedoProductReview: true},
			BaseRevision: "rev-1", Reason: "the product walk is redone"})
		snap := engine.LoadMustSucceed(t)
		if _, admitted := snap.State.Results[target]; admitted {
			t.Fatal("the quarantined evidence of the redone series must not reconcile")
		}
		if _, voided := snap.State.ObsoleteResults[target]; !voided {
			t.Fatal("the quarantined evidence of the redone series must be voided by declaration")
		}
		if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 0 {
			t.Fatalf("the voided round must not count: completed=%d", series.Completed())
		}
		intersectionCheck(t, engine)
	})
}
