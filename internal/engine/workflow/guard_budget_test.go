package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	definition "formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

// guardPipelineFixture 构造一个验证管线就位的权威状态（拓扑、路线、确认计
// 划、case-set 与已签发 QA 派发事实），供额度派生与签发闸的行为测试使用。
func guardPipelineFixture(t *testing.T) (*fixtureEngine, *State, TaskKey) {
	t.Helper()
	dir := t.TempDir()
	store, err := persistence.NewStore(dir, persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatal(err)
	}
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	engine, err := newFixtureEngine(store, Config{InternalSteps: fixtureInternalSteps(), Definition: cd, Registry: definition.WorkflowRegistry(), Capacity: 4})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewPlanningState(definition.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	state := newRunState(*view)
	state.RunID = "guard-run"
	state.RunProvider = testProvider
	state.IntakeReceipt = &IntakeReceipt{
		Confirmation: IntakeConfirmationReceipt{RequirementSource: "requirements.md", RequirementRevision: "rev-1", SolutionRevision: "solution"},
		IntakeDigest: "sha256:intake", Revision: 1,
	}
	state.IntakeConfirmationReceipt = &state.IntakeReceipt.Confirmation
	state.NativeRoot = t.TempDir()
	state.RequirementRevisions = []ConfirmedRevision{{
		Revision: "rev-1", Source: RequirementSourceIntake,
		Classification: RequirementClassificationIntake, StateRevision: 1,
	}}
	state.Topology = &TopologyBinding{Decision: "no-split", Note: "single lane"}
	state.RouteConfirmed = true
	state.SelectedGates = []string{"blackbox", "gate.quality"}
	plan := &developmentplan.GranularityReview{Reason: "one batch", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{{
		ID: "batch-1", Deliverable: "command", PublicEntry: "app run",
	}}}
	state.Results = map[string]WorkerResult{
		"act:readiness-plan": {WorkerResultPayload: WorkerResultPayload{ActionID: "act:readiness-plan", Outcome: OutcomePass, Review: &ReviewResultEvidence{
			Action: review.StartReadiness, DispatchID: "act:readiness-plan",
			RequirementRevision: "rev-1", Status: "PASS",
			GranularityReview: plan,
		}}}}
	state.acceptDevelopmentPlan(plan, "act:readiness-plan")
	qaTask := pipelineTask(cd, "engine.qa.execution.v4", "wave-1:BLACKBOX")
	gateTask := pipelineTask(cd, "engine.gate.v3", "wave-1:quality")
	state.Validation = &Validation{
		RequirementRevision: "rev-1", Generation: 0,
		Sets:     map[qa.ReviewKind]*CaseSet{qa.ReviewBlackbox: {Version: "case-v1", Status: "FROZEN", LimitHistory: []review.LimitInterval{{Value: settings.DefaultRoundLimit, Revision: 1}}}},
		Findings: map[string]*ValidationFinding{}, Problems: map[string]*ValidationProblem{},
		Waves: []ValidationWave{{
			ID: "wave-1", Status: "COLLECTING", Scope: qa.ScopeFull,
			LimitHistory:        []review.LimitInterval{{Value: settings.DefaultRoundLimit, Revision: 1}},
			Candidate:           qa.ValidationCandidate{Identity: "native-1", Digest: "sha256:native-1"},
			RequirementRevision: "rev-1", Generation: 0, RouteDigest: state.validationRouteDigest(state.RouteConfirmed),
			Versions:       map[qa.ReviewKind]string{qa.ReviewBlackbox: "case-v1"},
			ExpectedDigest: "sha256:expected-1",
			Targets: map[string]*ValidationTarget{
				qaTask.String():   {Task: qaTask, Kind: "QA", Mode: qa.ReviewBlackbox, Status: "PENDING"},
				gateTask.String(): {Task: gateTask, Kind: "GATE", Gate: "gate.quality", Status: "PENDING"},
			},
		}},
	}
	// 一条已签发 QA execution 事实：DispatchBindings 承载 actionID→task。
	state.DispatchBindings["act:qa-1"] = WorkBinding{Task: qaTask, WaveID: "wave-1", Candidate: "native-1", Generation: 0}
	state.setAttemptFixture(qaTask, Attempt{IssuedAction: IssuedAction{ActionID: "act:qa-1", Task: qaTask}, ID: "att:qa-1", Business: true, MaxAttempts: definition.BusinessAttemptLimit, Work: &WorkBinding{Task: qaTask, WaveID: "wave-1", Candidate: "native-1", Generation: 0}}, false)
	return engine, state, qaTask
}

// TestGuardBudgetDerivesFromAuthoritativeState：包络就位后额度投影从权威
// 事实派生——授权全集（确认批次任务＋已建 wave 的两个 target）立即占 3 个基础
// 槽位、已签发 QA 派发占用其中 1 个；digest 随 case-set 版本变化（AC-058
// engine 侧）。
func TestGuardBudgetDerivesFromAuthoritativeState(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	budget, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if budget == nil || budget.RequestAllowance != 3 || budget.UsedRequests != 1 || budget.UsedRetries != 0 {
		t.Fatalf("budget = %+v", budget)
	}
	if !strings.HasPrefix(budget.BudgetBasisDigest, "sha256:") {
		t.Fatalf("digest = %q", budget.BudgetBasisDigest)
	}
	state.Validation.Sets[qa.ReviewBlackbox].Version = "case-v2"
	changed, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatalf("derive after thaw: %v", err)
	}
	if changed.BudgetBasisDigest == budget.BudgetBasisDigest {
		t.Fatal("case-set version change did not change the basis digest")
	}
}

// TestGuardBudgetNotEngagedBeforePipeline：受理前/重走再确认窗口（拓扑或路
// 线未绑定）包络不生效——投影为 nil，审查系列派发不受影响。
func TestGuardBudgetNotEngagedBeforePipeline(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	state.Topology = nil
	budget, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if budget != nil {
		t.Fatalf("budget = %+v, want nil in the re-confirmation window", budget)
	}
}

// TestGuardIssuanceAllowsSourceBackedTask：wave target 派发（QA/GATE 证明来
// 源）在预算内照常放行。
func TestGuardIssuanceAllowsSourceBackedTask(t *testing.T) {
	t.Parallel()
	engine, state, qaTask := guardPipelineFixture(t)
	gate := engine.guardIssuanceGate(state)
	if err := gate(IssuedSet{{ActionID: "act:qa-2", Task: qaTask, Step: qaTask.Step}}); err != nil {
		t.Fatalf("backed candidate blocked: %v", err)
	}
}

// TestGuardIssuanceBlocksUnbackedTask：无授权来源的新 TaskKey（raw finding
// 式扩容）零签发、可区分拒绝；guard 自身无授权路径。
func TestGuardIssuanceBlocksUnbackedTask(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	cd := engine.cfg.Definition
	// 伪造一个不在任何 wave/plan/set 中的 repair 任务：唯一 repair 来源是
	// wave.Repair（adjudication 完成、收齐后建立），本状态没有。
	rogue := pipelineTask(cd, "engine.repair.v7", "sha256:rogue-candidate")
	gate := engine.guardIssuanceGate(state)
	err := gate(IssuedSet{{ActionID: "act:rogue", Task: rogue, Step: rogue.Step}})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardAllowanceBlocked {
		t.Fatalf("rogue repair issuance = %v, want GUARD_ALLOWANCE_BLOCKED", err)
	}
	// raw finding 不产生 source/TaskKey：账本里无该任务时，basis 不因 finding
	// 存在而扩张（fixture 无 findings；此处验证 gate 对未建账任务一律拒绝）。
	if state.Validation.Findings != nil && len(state.Validation.Findings) > 0 {
		t.Fatal("fixture unexpectedly carries findings")
	}
}

// TestGuardIssuanceBlocksExhaustedRetry：有限 retry 耗尽的 TaskKey 重派＝零
// 签发；一次性追加（MaxAttempts+1）后同 TaskKey 恢复放行且 digest 变化
// （AC-059）。
func TestGuardIssuanceBlocksExhaustedRetry(t *testing.T) {
	t.Parallel()
	engine, state, qaTask := guardPipelineFixture(t)
	state.setAttemptFixture(qaTask, Attempt{ID: "att:1", BusinessFailures: 2, MaxAttempts: 2, IssuedAction: IssuedAction{ActionID: "act:qa-1", Task: qaTask}}, true)
	gate := engine.guardIssuanceGate(state)
	err := gate(IssuedSet{{ActionID: "act:qa-2", Task: qaTask, Step: qaTask.Step}})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardAllowanceBlocked {
		t.Fatalf("exhausted retry = %v, want GUARD_ALLOWANCE_BLOCKED", err)
	}
	before, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	// 用户一次性追加一个 attempt：只更新该 TaskKey 的有限 retry policy。
	extended := state.EndedAttempts()[qaTask]
	extended.MaxAttempts = 3

	state.setAttemptFixture(qaTask, extended, true)
	if err := gate(IssuedSet{{ActionID: "act:qa-2", Task: qaTask, Step: qaTask.Step}}); err != nil {
		t.Fatalf("extended retry blocked: %v", err)
	}
	after, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	if after.BudgetBasisDigest == before.BudgetBasisDigest {
		t.Fatal("retry policy extension did not change the basis digest")
	}
	if after.RequestAllowance != before.RequestAllowance {
		t.Fatalf("retry extension changed the base slots: %d -> %d", before.RequestAllowance, after.RequestAllowance)
	}
}

// TestGuardUsedRetriesCountsExecutionsBeyondTheFirst：UsedRetries 与 guard
// 自身算术同口径（AC-055：retryAllowance=Σ max(0, MaxAttempts−1)）——每个
// TaskKey 的首个执行占 request 槽，其余执行才计 retry。执行由原派发
// bindings 证明，当前或已终 Attempt 仅提供有限策略。
func TestGuardUsedRetriesCountsExecutionsBeyondTheFirst(t *testing.T) {
	t.Parallel()
	engine, state, qaTask := guardPipelineFixture(t)
	state.DispatchBindings["act:qa-2"] = state.DispatchBindings["act:qa-1"]
	state.setAttemptFixture(qaTask, Attempt{
		ID: "att:qa-2", BusinessFailures: definition.BusinessAttemptLimit, MaxAttempts: definition.BusinessAttemptLimit, IssuedAction: IssuedAction{ActionID: "act:qa-2", Task: qaTask},
	}, true)
	exhausted, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	if exhausted.UsedRetries != 1 || exhausted.RetryAllowance != 6 || exhausted.TotalAllowance != 9 {
		t.Fatalf("exhausted budget = %+v, want retries 1/6 total 2/9 (full authorized set)", exhausted)
	}
	if exhausted.UsedRequests != 1 || exhausted.RequestAllowance != 3 {
		t.Fatalf("exhausted request slots = %d/%d, want 1/3", exhausted.UsedRequests, exhausted.RequestAllowance)
	}

	engine, state, qaTask = guardPipelineFixture(t)
	state.setAttemptFixture(qaTask, Attempt{
		ID: "att:qa-1", BusinessFailures: 1, MaxAttempts: definition.BusinessAttemptLimit,
		IssuedAction: IssuedAction{ActionID: "act:qa-1", Task: qaTask},
	}, false)
	midFlight, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	if midFlight.UsedRetries != 0 || midFlight.RetryAllowance != 6 {
		t.Fatalf("mid-flight budget = %+v, want retries 0/6", midFlight)
	}
	if err := engine.guardIssuanceGate(state)(IssuedSet{{ActionID: "act:qa-2", Task: qaTask, Step: qaTask.Step}}); err != nil {
		t.Fatalf("mid-flight retry issuance blocked: %v", err)
	}
}

func TestGuardResetRetainsAttemptsOfPreservedGeneration(t *testing.T) {
	e, state, task := guardPipelineFixture(t)
	first := state.Attempts["att:qa-1"]
	second := first
	second.ID, second.ActionID = "att:qa-2", "act:qa-2"
	state.Attempts[second.ID] = second
	state.DispatchIssueRevisions[first.ActionID] = 2
	state.DispatchIssueRevisions[second.ActionID] = 3
	state.Results[second.ActionID] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: second.ActionID, Outcome: OutcomePass}}
	state.Tasks[task] = Task{Status: TaskTerminal, Generation: first.Generation}
	state.Decisions["reset"] = RecordedDecision{Control: ControlReset, Choice: "proceed", Revision: 10, Reset: &ResetDecision{Applied: true, Confirmed: true}}
	if got := issuedGuardTasks(state, e.cfg.Definition)[task]; got != 2 {
		t.Fatalf("preserved generation has %d issued attempts, want both original attempts", got)
	}
	delete(state.Results, second.ActionID)
	current := first
	current.ID, current.ActionID, current.Generation = "att:qa-current", "act:qa-current", first.Generation+1
	state.Attempts[current.ID] = current
	state.DispatchIssueRevisions[current.ActionID] = 11
	state.Results[current.ActionID] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: current.ActionID, Outcome: OutcomePass}}
	state.Tasks[task] = Task{Status: TaskTerminal, Generation: current.Generation}
	if got := issuedGuardTasks(state, e.cfg.Definition)[task]; got != 1 {
		t.Fatalf("completed replacement generation counted %d attempts, want only its own issuance", got)
	}
}

// TestGuardBlocksOutOfPlanBatchScope：开发批次签发的封闭性——候选 scope 必须
// 属于确认计划的批次任务集；计划外 batch scope 无授权来源（GUARD_ALLOWANCE_
// BLOCKED），确认批次任务照常放行。
func TestGuardBlocksOutOfPlanBatchScope(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	cd := engine.cfg.Definition
	rogue := pipelineTask(cd, "engine.development.batch.v6", "plan:unconfirmed:batch-rogue")
	gate := engine.guardIssuanceGate(state)
	err := gate(IssuedSet{{ActionID: "act:dev-rogue", Task: rogue, Step: rogue.Step}})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardAllowanceBlocked {
		t.Fatalf("out-of-plan batch scope = %v, want GUARD_ALLOWANCE_BLOCKED", err)
	}
	_, plan, _ := state.confirmedDevelopmentPlan()
	if plan == nil {
		t.Fatal("fixture lacks a confirmed development plan")
	}
	planned := state.currentPlanTask(cd, plan, plan.Batches[0].ID)
	if err := gate(IssuedSet{{ActionID: "act:dev-1", Task: planned, Step: planned.Step}}); err != nil {
		t.Fatalf("confirmed plan batch task blocked: %v", err)
	}
}

// TestGuardBlockedBugOnMisalignedLedger：已签发事实对不上账（无授权来源的
// 已签发派发）＝BLOCKED_BUG 派生失败。
func TestGuardBlockedBugOnMisalignedLedger(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	cd := engine.cfg.Definition
	rogue := pipelineTask(cd, "engine.repair.v7", "sha256:rogue-candidate")
	state.DispatchBindings["act:rogue"] = WorkBinding{Task: rogue, WaveID: "wave-1"}
	state.setAttemptFixture(rogue, Attempt{IssuedAction: IssuedAction{ActionID: "act:rogue", Task: rogue}, ID: "att:rogue"}, false)
	_, err := engine.deriveGuardBudget(state)
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardBlockedBug {
		t.Fatalf("misaligned ledger = %v, want BLOCKED_BUG", err)
	}
}

// An exhausted attempt blocks another issuance from its sole failure count.
func TestGuardExhaustedAttemptBlocksFurtherIssuance(t *testing.T) {
	t.Parallel()
	engine, state, qaTask := guardPipelineFixture(t)
	state.setAttemptFixture(qaTask, Attempt{ID: "att:1", BusinessFailures: 2, MaxAttempts: 2, IssuedAction: IssuedAction{ActionID: "act:qa-1", Task: qaTask}}, true)
	gate := engine.guardIssuanceGate(state)
	err := gate(IssuedSet{{ActionID: "act:qa-2", Task: qaTask, Step: qaTask.Step}})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardAllowanceBlocked {
		t.Fatalf("exhausted attempt issuance = %v, want GUARD_ALLOWANCE_BLOCKED", err)
	}
}

// TestGuardBudgetLoadBoundaryRejectsTamperedProjection：持久投影与事实重算
// 不一致（篡改）＝BLOCKED_BUG 拒绝读取；一致投影正常加载（恢复后投影与账本
// 一致）。
func TestGuardBudgetLoadBoundaryRejectsTamperedProjection(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	budget, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	state.Guard = budget
	if err := engine.verifyGuardBudget(state); err != nil {
		t.Fatalf("consistent projection rejected: %v", err)
	}
	tampered := *budget
	tampered.UsedRetries = budget.UsedRetries + 1
	state.Guard = &tampered
	err = engine.verifyGuardBudget(state)
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardBlockedBug {
		t.Fatalf("tampered projection = %v, want BLOCKED_BUG", err)
	}
	state.Guard = budget
	state.Validation.Sets[qa.ReviewBlackbox].Version = "case-v2"
	err = engine.verifyGuardBudget(state)
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardBlockedBug {
		t.Fatalf("tampered basis fact = %v, want BLOCKED_BUG", err)
	}
}

// 外部中断只退休原物理执行，保留同一业务 Attempt 和额度；
// 派发资格仍由 guard 核验原授权来源。
func TestInterruptedExecutionPreservesAttemptAndGuardAllowance(t *testing.T) {
	t.Parallel()
	engine, state, qaTask := guardedFunnelFixture(t)
	state.setPendingFixture("act:qa-1", PendingAction{ActionID: "act:qa-1", Task: qaTask, Step: string(qaTask.Step), AttemptID: "att:qa-1"})
	state.setAttemptFixture(qaTask, Attempt{
		ID: "att:qa-1", BusinessFailures: 0, MaxAttempts: 2, Business: true,
		IssuedAction: IssuedAction{ActionID: "act:qa-1", Task: qaTask, Step: qaTask.Step},
		Bindings:     AttemptBindings{Task: qaTask, Snapshot: "fp", Responsibility: state.RunProvider},
	}, false)
	state.setExecutionFixture("act:qa-1", ExecutionObservation{Ref: ExecutionRef{Task: qaTask}, Kind: ExecutionStarted, Reference: nativeHandleFixture(state.RunProvider, "qa-agent")})
	ref, _ := state.ExecutionRef(qaTask)
	original := state.Attempts[ref.AttemptID]
	finishExecutionFixture(t, state, ref, ExecutionInterrupted)
	if err := engine.advanceExecutions(state, 9, Observation{}); err != nil {
		t.Fatal(err)
	}
	current, execution, err := state.Execution(ref)
	if err != nil || current.ID != original.ID || current.Generation != original.Generation || current.BusinessFailures != 0 || current.MaxAttempts != 2 || current.Ended || execution.RetiredReason == "" {
		t.Fatal("external termination changed the business obligation or budget", current, execution, err)
	}
	if err := engine.guardIssuanceGate(state)(IssuedSet{{ActionID: "act:qa-2", Task: qaTask, Step: qaTask.Step}}); err != nil {
		t.Fatal("unchanged business allowance failed its shared guard", err)
	}
	// 已登记但无法归属计划的治理任务由 guard 拒收，不改变原 Attempt 额度。
	rogue := pipelineTask(engine.cfg.Definition, "engine.development.batch.v6", "plan:rogue:rogue")
	state.setPendingFixture("act:rogue", PendingAction{ActionID: "act:rogue", Task: rogue, Step: string(rogue.Step), AttemptID: "att:rogue"})
	state.setAttemptFixture(rogue, Attempt{ID: "att:rogue", BusinessFailures: 0, MaxAttempts: 2, Business: true,
		IssuedAction: IssuedAction{ActionID: "act:rogue", Task: rogue, Step: rogue.Step},
		Bindings:     AttemptBindings{Task: rogue, Snapshot: "fp", Responsibility: state.RunProvider}}, false)
	state.setExecutionFixture("act:rogue", ExecutionObservation{Ref: ExecutionRef{Task: rogue}, Kind: ExecutionStarted, Reference: nativeHandleFixture(state.RunProvider, "rogue-agent")})
	_, err = engine.deriveGuardBudget(state)
	var rejected *RejectedError
	if !errors.As(err, &rejected) || rejected.Code != CodeGuardBlockedBug {
		t.Fatalf("misaligned replacement = %v, want BLOCKED_BUG", err)
	}
	if _, installed := state.ActiveAttempts()[rogue]; !installed {
		t.Fatal("blocked replacement must leave zero state")
	}
	if state.ActiveAttempts()[rogue].BusinessFailures != 0 {
		t.Fatalf("blocked replacement changed the attempt ledger: %+v", state.ActiveAttempts()[rogue])
	}
}

func gateTaskKeyOf(w *ValidationWave) string {
	for _, target := range w.Targets {
		if target.Kind == "GATE" {
			return target.Task.String()
		}
	}
	return ""
}

// TestGuardBasisKeepsEstablishedRepairAcrossWaveRegression：已签返修的 wave
// 回归（路线重绑置 INVALIDATED＋新到未裁决 finding）不撤销其 RepairSource 声
// 明——授权全集与 basis 声明集共用 establishedRepairWaves 单一归属点，账目
// 不因回归错位（假阳性 BLOCKED_BUG 硬停）。
func TestGuardBasisKeepsEstablishedRepairAcrossWaveRegression(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	cd := engine.cfg.Definition
	w := &state.Validation.Waves[0]
	gateTask := pipelineTask(cd, "engine.gate.v3", "wave-1:quality")
	for _, target := range w.Targets {
		if target.Kind == "GATE" {
			target.Status = "FAIL"
			target.ResultAction = "act:gate-1"
		} else {
			target.Status = "PASS"
			target.ResultAction = "act:qa-1"
		}
	}
	state.Validation.Findings["finding-1"] = &ValidationFinding{
		ID: "finding-1", WaveID: w.ID, Target: gateTask.String(),
		History: []FindingResolution{{Decision: "NEW", ProblemID: "problem-1", Severity: "P2", AcceptedRevision: 2}},
	}
	w.Status = "REPAIR"
	w.Repair = &ValidationRepair{Task: pipelineTask(cd, "engine.repair.v7", "native-1"), Problems: []string{"problem-1"}}
	// 返修已签发（签发代数在账）。
	state.DispatchBindings["act:repair-1"] = WorkBinding{Task: w.Repair.Task, WaveID: w.ID, Candidate: "native-1", Generation: 1}
	state.DispatchIssueRevisions["act:repair-1"] = 8
	if _, err := engine.deriveGuardBudget(state); err != nil {
		t.Fatalf("established repair basis failed before the regression: %v", err)
	}
	// 回归：wave 失效但返修仍在账，未裁决 finding 到达。
	w.Status = "INVALIDATED"
	state.Validation.Findings["finding-raw"] = &ValidationFinding{
		ID: "finding-raw", WaveID: w.ID, Target: gateTask.String(),
		Raw: &review.Finding{Message: "carried re-execution failed", Severity: "P2"},
	}
	budget, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatalf("regressed wave broke the repair basis: %v", err)
	}
	if budget == nil {
		t.Fatal("guard envelope disappeared after the regression")
	}
}

// TestGuardEnvelopeLeavesSeriesCountersSole：guard 是横切包络，不改写 series
// 轮次/Attempt 代次/wave 计数——同一签发事实下系列与 attempt 账本读数保持
// 其自身语义。
func TestGuardEnvelopeLeavesSeriesCountersSole(t *testing.T) {
	t.Parallel()
	engine, state, qaTask := guardPipelineFixture(t)
	state.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0)
	originalAttempt := state.ActiveAttempts()[qaTask]
	if err := engine.refreshGuardBudget(state); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if state.ReviewSeries.ProductReview.Completed() != 0 || len(state.Validation.Waves) != 1 {
		t.Fatalf("guard refresh mutated series/wave ledgers: %+v", state.ReviewSeries)
	}
	if state.Guard == nil || state.Guard.UsedRequests != 1 {
		t.Fatalf("projection = %+v", state.Guard)
	}
	if _, stillIssued := state.DispatchBindings["act:qa-1"]; !stillIssued {
		t.Fatal("guard refresh mutated the dispatch ledger")
	}
	if !reflect.DeepEqual(state.ActiveAttempts()[qaTask], originalAttempt) || state.EndedAttempts()[qaTask].ID != "" {
		t.Fatal("guard refresh mutated the attempt ledger")
	}
}

// TestGuardBasisDeclaresEstablishedSources：adjudication 完成、wave 收齐后
// 的有效义务与唯一返修 TaskKey 进 basis（预授权 repair 机械加入）；raw
// finding（未裁决）不产生 source。
func TestGuardBasisDeclaresEstablishedSources(t *testing.T) {
	t.Parallel()
	engine, state, _ := guardPipelineFixture(t)
	cd := engine.cfg.Definition
	w := &state.Validation.Waves[0]
	for _, target := range w.Targets {
		if target.Kind == "GATE" {
			target.Status = "FAIL"
			target.ResultAction = "act:gate-1"
		} else {
			target.Status = "PASS"
			target.ResultAction = "act:qa-1"
		}
	}
	// 未裁决的 raw finding：wave 仍在收集中，不得进入 established sources。
	basis, err := engine.guardBasis(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(basis.EstablishedObligations) != 0 || len(basis.EstablishedRepairs) != 0 {
		t.Fatalf("collecting wave produced established sources: %+v", basis)
	}
	// 收齐且裁决完成后：finding 指向 problem、有效义务与唯一 repair TaskKey
	// 进入 basis（预授权 repair 机械加入，未签发也占槽）。
	w.Status = "REPAIR"
	w.Repair = &ValidationRepair{Task: pipelineTask(cd, "engine.repair.v7", "native-1"), Problems: []string{"problem-1"}}
	state.Validation.Findings["finding-1"] = &ValidationFinding{
		ID: "finding-1", WaveID: w.ID, Target: gateTaskKeyOf(w),
		History: []FindingResolution{{Decision: "NEW", ProblemID: "problem-1", Severity: "P1", AcceptedRevision: 2}},
	}
	state.Validation.Problems["problem-1"] = &ValidationProblem{ID: "problem-1", FindingIDs: []string{"finding-1"}}
	basis, err = engine.guardBasis(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(basis.EstablishedObligations) == 0 || len(basis.EstablishedRepairs) != 1 {
		t.Fatalf("established sources = %+v %+v", basis.EstablishedObligations, basis.EstablishedRepairs)
	}
	if basis.EstablishedRepairs[0].ID != w.Repair.Task.String() {
		t.Fatalf("repair source = %+v", basis.EstablishedRepairs)
	}
	// repair 任务此刻可签发（预授权机械加入，不需额外确认）。
	if err := engine.guardIssuanceGate(state)(IssuedSet{{ActionID: "act:repair-1", Task: w.Repair.Task, Step: w.Repair.Task.Step}}); err != nil {
		t.Fatalf("pre-authorized repair blocked: %v", err)
	}
	// 声明未签发的返修槽位属于授权全集：RequestAllowance 反映 4 个授权槽
	//（批次＋QA target＋门 target＋返修）而占用仍为 1（headroom 可见，
	// AC-059 预授权机械加入）。
	headroom, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	if headroom.RequestAllowance != 4 || headroom.UsedRequests != 1 {
		t.Fatalf("declared-unissued repair headroom = %+v, want allowance 4 used 1", headroom)
	}
	// 预授权 repair 签发后其基础槽位进入额度（占用即计数）。
	state.DispatchBindings["act:repair-1"] = WorkBinding{Task: w.Repair.Task, WaveID: w.ID}
	state.setAttemptFixture(w.Repair.Task, Attempt{IssuedAction: IssuedAction{ActionID: "act:repair-1", Task: w.Repair.Task}, ID: "att:repair-1"}, false)
	after, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	if after.RequestAllowance != 4 || after.UsedRequests != 2 {
		t.Fatalf("budget after repair issuance = %+v", after)
	}
}

// TestRepairAskSummaryCarriesAuthorizationFacts：REPAIR Ask 摘要按
// draft:372-375 逐项携带：完整 findings/problems（含历史裁决）、QA scope
// （wave 逐 target 状态与必跑用例）、已用/剩余轮数、dispatch signature/
// TaskKey、engine allowance（权威 Guard 投影）与 owner cost/token cap 可用性。
func TestRepairAskSummaryCarriesAuthorizationFacts(t *testing.T) {
	t.Parallel()
	engine, state := guardRepairFixture(t)
	w := &state.Validation.Waves[0]
	budget, err := engine.deriveGuardBudget(state)
	if err != nil {
		t.Fatal(err)
	}
	state.Guard = budget

	summary := state.describeValidation(ValidationRequest{Kind: "REPAIR", Target: w.ID}).Summary
	var face struct {
		Detail struct {
			RequirementRevision string `json:"RequirementRevision"`
			Wave                string `json:"Wave"`
			WavesUsed           int    `json:"WavesUsed"`
			RemainingAutomatic  int    `json:"RemainingAutomatic"`
			TaskKey             string `json:"TaskKey"`
			DispatchActionID    string `json:"DispatchActionID"`
			Repair              struct {
				Findings []map[string]any `json:"Findings"`
				Problems []map[string]any `json:"Problems"`
			} `json:"Repair"`
			Targets []struct {
				Task          string   `json:"Task"`
				Status        string   `json:"Status"`
				RequiredCases []string `json:"RequiredCases"`
			} `json:"Targets"`
		} `json:"Detail"`
		EngineAllowance string `json:"EngineAllowance"`
		OwnerCost       string `json:"OwnerCost"`
		TokenCap        string `json:"TokenCap"`
		StateRevision   uint64 `json:"StateRevision"`
	}
	if err := json.Unmarshal(summary, &face); err != nil {
		t.Fatalf("summary: %v", err)
	}
	if face.Detail.Wave != w.ID || face.Detail.TaskKey != w.Repair.Task.String() {
		t.Fatalf("wave/task = %+v", face.Detail)
	}
	if face.Detail.WavesUsed != 0 || face.Detail.RemainingAutomatic != 3 {
		t.Fatalf("rounds = %+v", face.Detail)
	}
	if len(face.Detail.Repair.Findings) == 0 || len(face.Detail.Repair.Problems) == 0 {
		t.Fatalf("repair detail = %+v", face.Detail.Repair)
	}
	if len(face.Detail.Targets) != 2 {
		t.Fatalf("QA scope targets = %+v", face.Detail.Targets)
	}
	if !strings.Contains(face.EngineAllowance, budget.BudgetBasisDigest) || !strings.HasPrefix(face.EngineAllowance, "AVAILABLE") {
		t.Fatalf("engine allowance = %q", face.EngineAllowance)
	}
	if face.OwnerCost != "UNAVAILABLE" || face.TokenCap != "UNAVAILABLE" {
		t.Fatalf("owner/token = %q %q", face.OwnerCost, face.TokenCap)
	}
}

// guardRepairFixture supplies the collected targets and adjudicated problem
// owned by a current unsigned repair, without consuming a repair authorization.
func guardRepairFixture(t *testing.T) (*fixtureEngine, *State) {
	t.Helper()
	engine, state, _ := guardPipelineFixture(t)
	cd := engine.cfg.Definition
	w := &state.Validation.Waves[0]
	for _, target := range w.Targets {
		if target.Kind == "GATE" {
			target.Status = "FAIL"
			target.ResultAction = "act:gate-1"
		} else {
			target.Status = "PASS"
			target.ResultAction = "act:qa-1"
			target.RequiredCases = []string{"normal"}
		}
	}
	w.Status = "REPAIR"
	w.Repair = &ValidationRepair{Task: pipelineTask(cd, "engine.repair.v7", "native-1"), Problems: []string{"problem-1"}}
	state.Validation.Findings["finding-1"] = &ValidationFinding{
		ID: "finding-1", WaveID: w.ID, Target: gateTaskKeyOf(w),
		History: []FindingResolution{{Decision: "NEW", ProblemID: "problem-1", Severity: "P1", Reason: "broken normal path", AcceptedRevision: 2}},
	}
	state.Validation.Problems["problem-1"] = &ValidationProblem{ID: "problem-1", FindingIDs: []string{"finding-1"}}
	return engine, state
}

// exhaustRepairRounds spends the automatic rounds, so the repair waits for the user.
func exhaustRepairRounds(state *State) {
	wave := state.currentValidationWave()
	wave.Counted, wave.LimitHistory = true, []review.LimitInterval{{Value: 1, Revision: 1}}
}

// The commit point records the committed allowance with an open Ask. The
// question itself has not changed, so it keeps its identity.
func TestValidationAskRecordsCommittedAllowance(t *testing.T) {
	t.Parallel()
	engine, state := guardRepairFixture(t)
	exhaustRepairRounds(state)
	state.PendingAsks = map[string]PendingAsk{}
	if !state.ensureValidationAsk(ValidationRequest{Kind: "REPAIR", Target: state.Validation.Waves[0].ID}, 7) {
		t.Fatal("ask not created")
	}
	var ask PendingAsk
	for id, a := range state.PendingAsks {
		if !a.Resolved {
			ask = a
			_ = id
		}
	}
	if ask.Validation == nil || ask.Validation.Digest == "" {
		t.Fatalf("ask = %+v", ask)
	}
	question, record := ask.Validation.Digest, string(ask.Validation.Summary)
	if err := engine.refreshGuardBudget(state); err != nil {
		t.Fatal(err)
	}
	rebindValidationAsks(state, 8, nil)
	if state.PendingAsks[ask.RequestID].Resolved || ask.Validation.Binding.Task != state.Validation.Waves[0].Repair.Task {
		t.Fatal("current repair offer lost its executable obligation")
	}
	if ask.Validation.StateRevision != 8 {
		t.Fatalf("Ask revision = %d, want committed revision 8", ask.Validation.StateRevision)
	}
	if ask.Validation.Digest != question || string(ask.Validation.Summary) == record || !strings.Contains(string(ask.Validation.Summary), state.Guard.BudgetBasisDigest) {
		t.Fatalf("the committed allowance changed the question or is missing from its record: %s", ask.Validation.Summary)
	}
}

// The exhausted obligation stays blocked across Store reopen. Attempting to
// issue its current plan creates no dispatch and changes no persisted state.
func TestExhaustedPlanDoesNotIssueOrWrite(t *testing.T) {
	t.Parallel()
	engine, state, qaTask := guardedFunnelFixture(t)
	state.setAttemptFixture(qaTask, Attempt{
		ID: "att:qa-1", BusinessFailures: 2, MaxAttempts: 2,
		IssuedAction: IssuedAction{ActionID: "act:qa-1", Task: qaTask},
	}, true)
	dir := t.TempDir()
	store, err := persistence.NewStore(dir, persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, _ := (Facts{}).Digest()
	revision, err := store.Save(persistence.Transaction{
		ExpectedFingerprint: fingerprint, CollectFingerprint: (fixtureObservation{}).Fingerprint, Content: state,
	})
	if err != nil {
		t.Fatalf("persist fixture: %v", err)
	}
	statePath := filepath.Join(dir, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := newFixtureEngine(mustStoreAt(t, dir), Config{InternalSteps: fixtureInternalSteps(),
		Definition: engine.cfg.Definition, Registry: engine.cfg.Registry, Capacity: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	observedInput := fixtureObservation{}
	plan, _, err := reopened.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != KindWait {
		t.Fatalf("exhausted obligation became executable: %+v", plan.Next)
	}
	beforeIssue := reopened.LoadMustSucceed(t)
	issued, _, err := reopened.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput)
	if err == nil || !strings.Contains(err.Error(), "plan kind WAIT is not READY") {
		t.Fatalf("blocked plan issuance was not refused: %v", err)
	}
	if len(issued) != 0 {
		t.Fatalf("refused issue returned dispatches: %+v", issued)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("guard refusal through the public funnel changed persisted state")
	}
	if snap, err := reopened.Load(); err != nil || snap.Revision != revision.Revision {
		t.Fatalf("reload after refusal = %v revision=%d want %d", err, snap.Revision, revision.Revision)
	} else if !reflect.DeepEqual(snap.State.PendingActions(), beforeIssue.State.PendingActions()) ||
		!reflect.DeepEqual(snap.State.Attempts, beforeIssue.State.Attempts) ||
		!reflect.DeepEqual(snap.State.HostActionReceipts, beforeIssue.State.HostActionReceipts) ||
		!reflect.DeepEqual(snap.State.Cost, beforeIssue.State.Cost) {
		t.Fatal("refused issue changed dispatches, receipts or cost")
	}
}

// guardedFunnelFixture 是治理任务可直接 Ready 的最小定义（entry 本地步＋
// development.batch 与 qa.execution agent 步——管线启用需要 batch 步在
// 定义内），配同一套管线事实；qa.execution 任务不依赖审查系列载体步。
func guardedFunnelFixture(t *testing.T) (*fixtureEngine, *State, TaskKey) {
	t.Helper()
	reg := definition.NewRegistry()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	must(reg.RegisterHandler("engine.funnel.parse", definition.RunnerEngineLocal))
	must(reg.RegisterHandler("engine.development.batch.v6", definition.RunnerAgentWorker))
	must(reg.RegisterHandler("engine.qa.execution.v4", definition.RunnerAgentWorker))
	must(reg.RegisterCodec("codec.any.in"))
	must(reg.RegisterCodec("codec.any.out"))
	must(reg.RegisterPredicate(reviewResultPredicate))
	must(reg.RegisterHandler("engine.check", definition.RunnerHostAdapter))
	must(reg.RegisterSchema("schema.check"))
	must(reg.RegisterOperation("op.check"))
	header := func(id string, deps ...string) definition.Header {
		ds := make([]definition.StepID, 0, len(deps))
		for _, d := range deps {
			ds = append(ds, definition.StepID(d))
		}
		return definition.Header{ID: definition.StepID(id), NodeID: "funnel", Dependencies: ds, DefinitionVersion: "1"}
	}
	io := definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
		Postconditions: []definition.PredicateRef{{ID: reviewResultPredicate}}}
	parse, err := definition.NewLocalStep(header("prep.parse"), definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}, definition.LocalSpec{Handler: "engine.funnel.parse"})
	must(err)
	agent := func(id, handler string) definition.Step {
		spec := definition.AgentSpec{Handler: definition.HandlerID(handler), Reason: definition.ReasonSemanticJudgment, Timeout: time.Minute}
		if handler == "engine.development.batch.v6" {
			spec.Reason = definition.ReasonCreativeImplementation
		}
		step, err := definition.NewAgentStep(header(id, "prep.parse"), io, spec)
		must(err)
		return step
	}
	check, err := definition.NewHostActionStep(header("check.execute", "qa.execution"), definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}, definition.HostActionSpec{Handler: "engine.check", Boundary: definition.BoundaryExternalCapability, Operation: "op.check", Schema: "schema.check"})
	must(err)
	cd, err := definition.Compile(&definition.Definition{
		Version: "1", EntryNode: "funnel",
		Steps: []definition.Step{parse, agent("development.worker", "engine.development.batch.v6"), agent("qa.execution", "engine.qa.execution.v4"), check},
	}, reg)
	must(err)
	engine, err := newFixtureEngine(mustStoreAt(t, t.TempDir()), Config{InternalSteps: fixtureInternalSteps(), Definition: cd, Registry: reg, Capacity: 4})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewPlanningState(cd.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	if err := view.CompleteStep("prep.parse", cd); err != nil {
		t.Fatal(err)
	}
	state := newRunState(*view)
	state.RunID = "guard-run"
	state.RunProvider = testProvider
	state.IntakeReceipt = &IntakeReceipt{
		Confirmation: IntakeConfirmationReceipt{RequirementSource: "requirements.md", RequirementRevision: "rev-1", SolutionRevision: "solution"},
		IntakeDigest: "sha256:intake", Revision: 1,
	}
	state.IntakeConfirmationReceipt = &state.IntakeReceipt.Confirmation
	state.NativeRoot = t.TempDir()
	state.RequirementRevisions = []ConfirmedRevision{{
		Revision: "rev-1", Source: RequirementSourceIntake,
		Classification: RequirementClassificationIntake, StateRevision: 1,
	}}
	state.Topology = &TopologyBinding{Decision: "no-split", Note: "single lane"}
	state.RouteConfirmed = true
	state.SelectedGates = []string{"blackbox"}
	plan := &developmentplan.GranularityReview{Reason: "one batch", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{{
		ID: "batch-1", Deliverable: "command", PublicEntry: "app run",
	}}}
	state.Results = map[string]WorkerResult{
		"act:readiness-plan": {WorkerResultPayload: WorkerResultPayload{ActionID: "act:readiness-plan", Outcome: OutcomePass, Review: &ReviewResultEvidence{
			Action: review.StartReadiness, DispatchID: "act:readiness-plan",
			RequirementRevision: "rev-1", Status: "PASS",
			GranularityReview: plan,
		}}}}
	state.acceptDevelopmentPlan(plan, "act:readiness-plan")
	qaTask := TaskKey{Node: "funnel", Step: "qa.execution", Scope: "wave-1:BLACKBOX"}
	state.Validation = &Validation{
		RequirementRevision: "rev-1", Generation: state.requirementGeneration(),
		Sets:     map[qa.ReviewKind]*CaseSet{qa.ReviewBlackbox: {Version: "case-v1", Status: "FROZEN"}},
		Findings: map[string]*ValidationFinding{}, Problems: map[string]*ValidationProblem{},
		Waves: []ValidationWave{{
			ID: "wave-1", Status: "COLLECTING", Scope: qa.ScopeFull,
			Candidate:           qa.ValidationCandidate{Identity: "native-1", Digest: "sha256:native-1"},
			RequirementRevision: "rev-1",
			Generation:          state.requirementGeneration(),
			RouteDigest:         state.validationRouteDigest(state.RouteConfirmed),
			Versions:            map[qa.ReviewKind]string{qa.ReviewBlackbox: "case-v1"},
			ExpectedDigest:      "sha256:expected-1",
			Targets: map[string]*ValidationTarget{
				qaTask.String(): {Task: qaTask, Kind: "QA", Mode: qa.ReviewBlackbox, Status: "PENDING"},
			},
		}},
	}
	state.applyRoundLimits(state.AppliedConfiguration(), 1)
	state.DispatchBindings["act:qa-1"] = WorkBinding{Task: qaTask, WaveID: "wave-1", Candidate: "native-1", RequirementRevision: "rev-1", Generation: state.requirementGeneration()}
	manifest := qa.AcceptanceManifest{Binding: qa.ManifestBinding{SourceBinding: qa.SourceBinding{RunID: state.RunID, RequirementRevision: "rev-1", SolutionRevision: "solution"}, ReviewKind: qa.ReviewBlackbox}, Cases: []qa.AcceptanceCase{{CaseID: "governed", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: "printf governed"}}}}, Edges: []qa.CoverageEdge{{SourceID: "source", PointID: "point", CaseID: "governed"}}}
	w := &state.Validation.Waves[0]
	w.Coverage = state.coverageContract(&w.Candidate)
	w.Coverage.RequiredSources.Sources = []qa.RequiredSource{{SourceID: "source", Category: qa.ProductRequirement, Applicability: qa.QAApplicability}}
	manifest.Binding = qa.ManifestBinding{SourceBinding: w.Coverage.RequiredSources.Binding, ReviewKind: qa.ReviewBlackbox, RouteScope: state.validationRouteDigest(state.RouteConfirmed), TopologyScope: digestOfCanonical(state.Topology)}
	manifest.Sources = []string{"source"}
	manifest.Points = []qa.AcceptancePoint{{PointID: "point", ObservableBehavior: "emit governed", Oracle: "governed"}}
	manifest.Cases[0].Scenario, manifest.Cases[0].PublicEntry, manifest.Cases[0].Preconditions, manifest.Cases[0].Steps, manifest.Cases[0].Oracle = "NORMAL", "printf governed", "isolated candidate", "run approved command", "governed"
	manifest.Edges[0].ReviewKind = qa.ReviewBlackbox
	state.Validation.Sets[qa.ReviewBlackbox].Manifest = manifest
	w.Coverage.Manifests = []qa.AcceptanceManifest{manifest}
	w.Reviews = []qa.ReviewResult{{Binding: manifest.Binding, Scope: qa.ScopeFull, SetStatus: qa.StatusPass, SourceDecisions: []qa.ReviewDecision{{ID: "source", Status: qa.StatusPass}}, PointDecisions: []qa.ReviewDecision{{ID: "point", Status: qa.StatusPass}}, CaseDecisions: []qa.ReviewDecision{{ID: "governed", Status: qa.StatusPass}}}}
	w.Targets[qaTask.String()].RequiredCases = []string{"governed"}
	state.NativeResources = map[string]NativeResource{}
	state.PendingHostActions = map[string]HostActionIntent{}
	state.HostActionReceipts = map[string]HostActionReceipt{}
	resource := state.taskResource(qaTask, cd)
	resource.Status = "READY"
	resource.Identity = w.Candidate.Identity
	state.NativeResources[resource.ID] = resource
	plans, err := state.qaCheckPlans(w.Targets[qaTask.String()], cd)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plans {
		addQAOperationReceipt(t, state, p, "governed", 0)
	}
	return engine, state, qaTask
}

func mustStoreAt(t *testing.T, dir string) *persistence.Store {
	t.Helper()
	store, err := persistence.NewStore(dir, persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestGuardBudgetKeepsFrozenSourcesWhenGateAndQASelectionsChange(t *testing.T) {
	t.Parallel()
	e, state, qaDispatch := guardPipelineFixture(t)
	original := state.validationRouteDigest(state.RouteConfirmed)
	state.SelectedGates = []string{"security"}
	observation := pipelineTask(e.cfg.Definition, "engine.validation.observation.v3", "original-observation")
	state.DispatchBindings["original-observation"] = WorkBinding{Task: observation, RouteScope: original}
	state.setAttemptFixture(observation, Attempt{IssuedAction: IssuedAction{ActionID: "original-observation", Task: observation}, ID: "att:original-observation"}, false)
	basis, err := e.guardBasis(state)
	if err != nil {
		t.Fatal(err)
	}
	result, err := Calculate(basis)
	if err != nil {
		t.Fatal(err)
	}
	sources := map[Provenance]bool{}
	for _, source := range result.Basis.HistoricalSources {
		sources[source] = true
	}
	for _, source := range []Provenance{{Kind: RouteSource, Identity: Identity{ID: "validation-route", Revision: original}}, {Kind: GateSource, Identity: Identity{ID: "gate.quality", Revision: original}}, {Kind: QASource, Identity: Identity{ID: string(qa.ReviewBlackbox), Revision: "case-v1"}}} {
		if !sources[source] {
			t.Fatalf("original source disappeared: %+v", source)
		}
	}
	found := false
	for _, task := range result.Basis.ExternalTasks {
		if task.TaskKey == qaDispatch {
			found = true
		}
	}
	if !found {
		t.Fatal("an original issued QA disappeared from accounting")
	}
}

func TestGuardBudgetKeepsIssuedDevelopmentAuthorizationAcrossConfigurationChanges(t *testing.T) {
	t.Parallel()
	e, state, _ := guardPipelineFixture(t)
	state.SelectedGates = []string{}
	state.Validation.Waves = nil
	state.Validation.Sets = map[qa.ReviewKind]*CaseSet{}
	_, original, _ := state.confirmedDevelopmentPlan()
	task := state.planTasks(e.cfg.Definition)[0]
	state.DispatchBindings = map[string]WorkBinding{"issued-development": {Task: task, PlanRequest: developmentplan.ContractDigest(original), BatchID: original.Batches[0].ID}}
	state.Attempts = map[string]Attempt{}
	state.Tasks = map[TaskKey]Task{}
	state.setAttemptFixture(task, Attempt{IssuedAction: IssuedAction{ActionID: "issued-development", Task: task}, ID: "att:issued-development"}, false)
	originalSource := Provenance{Kind: BatchSource, Identity: Identity{ID: "development-plan", Revision: developmentplan.ContractDigest(original)}}
	for _, change := range []string{"close", "reopen", "replace plan", "close after plan replacement"} {
		t.Run(change, func(t *testing.T) {
			switch change {
			case "close", "close after plan replacement":
				state.FlowSelection = &FlowSelection{Disabled: []string{"development"}}
			case "reopen":
				state.FlowSelection = nil
			case "replace plan":
				next := *original
				next.Batches = append([]developmentplan.DevelopmentBatch(nil), original.Batches...)
				next.Batches[0].Deliverable = "another confirmed deliverable"
				state.Results["replacement-plan"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "replacement-plan", Outcome: OutcomePass, Review: &ReviewResultEvidence{GranularityReview: &next}}}
				state.acceptDevelopmentPlan(&next, "replacement-plan")
			}
			basis, err := e.guardBasis(state)
			if err != nil {
				t.Fatal(err)
			}
			result, err := Calculate(basis)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, external := range result.Basis.ExternalTasks {
				if external.TaskKey == task {
					found = true
					if external.Provenance != originalSource {
						t.Fatalf("issued development switched authorization: %+v, want %+v", external.Provenance, originalSource)
					}
				} else if change == "replace plan" && external.Provenance.Identity.Revision != result.Basis.Batch.Revision {
					t.Fatalf("new development retained an unrelated plan: %+v", external.Provenance)
				}
			}
			if !found {
				t.Fatal("issued development disappeared from accounting")
			}
		})
	}
}
