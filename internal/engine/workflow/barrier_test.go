package workflow

import (
	"sort"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

func TestRequirementBarrierHoldsExecutionReservation(t *testing.T) {
	t.Parallel()
	engine, dir, action, _ := executionEngine(t)
	observedInput := userConfirmation()
	request, err := NewRequirementRequestEvent("req-hold-recovery", requirementPackageOf(nil), requirementOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(request, observedInput); err != nil {
		t.Fatal(err)
	}

	before := stateBytesOf(t, dir)
	if _, _, err := engine.ReserveExecution(action, "fixture-parent", observedInput); err == nil {
		t.Fatal("attempt recovery accepted while the barrier holds")
	} else if code := rejectionCode(t, err); code != CodeChangeBarrierActive {
		t.Fatalf("recovery code = %q", code)
	}
	if after := stateBytesOf(t, dir); string(before) != string(after) {
		t.Fatal("barrier rejection changed state bytes")
	}

	abortExistingAsk(t, engine, "req-hold-recovery")
	if ref, _, err := engine.ReserveExecution(action, "fixture-parent", observedInput); err != nil || ref.ExecutionID == "" {
		t.Fatal("execution was not reserved after the barrier lifted", ref, err)
	}
}

// hostAskStepsFixture 用本地步骤与 HostAction 验证运行时 Ask 屏障解除后的收尾。
func hostAskStepsFixture(t *testing.T) (*definition.CompiledDefinition, *definition.Registry) {
	t.Helper()
	reg := testWorkflow.Registry()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	header := func(id string, deps ...string) definition.Header {
		ds := make([]definition.StepID, 0, len(deps))
		for _, d := range deps {
			ds = append(ds, definition.StepID(d))
		}
		return definition.Header{ID: definition.StepID(id), NodeID: "review", Dependencies: ds, DefinitionVersion: testWorkflow.Version}
	}
	io := definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}
	prep, err := definition.NewLocalStep(header("prep.parse"), io, definition.LocalSpec{Handler: "engine.entry.parse"})
	must(err)
	host, err := definition.NewHostActionStep(header("fan.transport", "prep.parse"), io, definition.HostActionSpec{
		Handler: "engine.fan.transport", Boundary: definition.BoundaryAgentDispatchAPI,
		Operation: opTransport, Schema: "schema.candidate.review-range", Timeout: 10 * time.Second,
	})
	must(err)
	join, err := definition.NewLocalStep(header("after.join", "fan.transport"),
		io, definition.LocalSpec{Handler: "engine.fan.join"})
	must(err)
	cd, err := definition.Compile(&definition.Definition{Version: testWorkflow.Version, EntryNode: "review",
		Steps: []definition.Step{prep, host, join}}, reg)
	must(err)
	return cd, reg
}

// TestBarrierHoldsSettlementsUntilTheAskResolves：EXECUTED 回执与
// 取消终止决定在屏障期只落观察与决定事实——intent 清算、frontier
// settle 与汇合步全部挂起，Ask 解除的同一事务统一收尾完成。
func TestBarrierHoldsSettlementsUntilTheAskResolves(t *testing.T) {
	t.Parallel()
	cd, reg := hostAskStepsFixture(t)
	engine, _ := reviewEngine(t, cd, reg)
	observedInput := userConfirmation()

	// 取消终止 Ask 先建，host intent 随后，最后立屏障。
	abortAsk := requestEvent("req-hold-abort", ControlAbort, AskOption{ID: "cancel", Label: "取消终止"})
	if _, err := engine.Submit(abortAsk, observedInput); err != nil {
		t.Fatalf("submit abort ask: %v", err)
	}
	intent, _, err := prepareHostIntentForReceipt(t, engine, opTransport, map[string]any{"stage": "fan.slice"}, "", observedInput)
	if err != nil {
		t.Fatalf("intent: %v", err)
	}
	if intent.Step != "fan.transport" {
		t.Fatalf("intent step = %q, want the frontier host step", intent.Step)
	}
	change, err := NewRequirementRequestEvent("req-hold-settle", requirementPackageOf(nil), requirementOptions()...)
	if err != nil {
		t.Fatalf("change ask event: %v", err)
	}
	if _, err := engine.Submit(change, observedInput); err != nil {
		t.Fatalf("submit change ask: %v", err)
	}

	// EXECUTED 回执：观察照常落账，清算挂起。
	if _, err := engine.Submit(hostReceipt(t, "evt-hold-executed", intent), observedInput); err != nil {
		t.Fatalf("executed receipt: %v", err)
	}
	snap := engine.LoadMustSucceed(t)
	if recorded, ok := snap.State.HostActionReceipts[intent.ActionID]; !ok || recorded.Status != HostActionStatusExecuted {
		t.Fatalf("executed receipt observation = %+v ok=%v", recorded, ok)
	}
	if _, pending := snap.State.PendingHostActions[intent.ActionID]; !pending {
		t.Fatal("the barrier must keep the intent unsettled")
	}
	if len(snap.State.HeldHostSettles) != 1 || snap.State.HeldHostSettles[0] != intent.ActionID {
		t.Fatalf("held settles = %v", snap.State.HeldHostSettles)
	}
	if snap.State.stepCompleted("fan.transport") {
		t.Fatal("frontier settle ran during the barrier")
	}
	heldTrail := false
	for _, record := range snap.State.RecoveryRecords {
		if record.ActionID == intent.ActionID && strings.Contains(record.Detail, "held while the requirement change barrier holds") {
			heldTrail = true
		}
	}
	if !heldTrail {
		t.Fatalf("no held-settlement trail: %+v", snap.State.RecoveryRecords)
	}

	// 取消终止决定（处置表放行）：决定落账，settle 挂起。
	token, err := engine.Freshness("req-hold-abort")
	if err != nil {
		t.Fatalf("freshness: %v", err)
	}
	cancel, err := NewDecideEvent("evt-hold-abort", "req-hold-abort", token, "cancel")
	if err != nil {
		t.Fatalf("cancel decide event: %v", err)
	}
	if _, err := engine.Submit(cancel, observedInput); err != nil {
		t.Fatalf("cancel decide during the barrier: %v", err)
	}
	snap = engine.LoadMustSucceed(t)
	if _, decided := snap.State.Decisions["req-hold-abort"]; !decided {
		t.Fatal("the cancel decision was not recorded")
	}
	if !snap.State.FrontierSettleHeld {
		t.Fatal("the decide settle must be held while the barrier holds")
	}

	// 解除：同一事务统一收尾——intent 清算、frontier settle、汇合步完成。
	abortExistingAsk(t, engine, "req-hold-settle")
	snap = engine.LoadMustSucceed(t)
	if _, pending := snap.State.PendingHostActions[intent.ActionID]; pending {
		t.Fatal("the lifting transaction did not settle the intent")
	}
	if len(snap.State.HeldHostSettles) != 0 || snap.State.FrontierSettleHeld {
		t.Fatalf("held settle ledgers must clear: %v %v", snap.State.HeldHostSettles, snap.State.FrontierSettleHeld)
	}
	for _, step := range []definition.StepID{"fan.transport", "after.join"} {
		if !snap.State.stepCompleted(step) {
			t.Fatalf("step %s not settled at the lift", step)
		}
	}
	if _, err := engine.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
}

type failedRoutingFacts struct {
	staged, results, completed, businessFailures int
	originalEnded                                bool
	rejectedReason                               string
}

func driveEndedFailure(t *testing.T, duringBarrier bool) failedRoutingFacts {
	t.Helper()
	cd, reg := reviewStepsFixture(t, "product.review")
	engine, _ := reviewEngine(t, cd, reg)
	observed := userConfirmation()
	action := issueReady(t, engine)[0]
	started := executionStartedEvent(t, engine, "failure-started", action, "original-worker")
	if _, err := engine.Submit(started, observed); err != nil {
		t.Fatal(err)
	}
	result, err := NewWorkerResultEvent("failure-result", action, testProvider, OutcomeRuntimeError, "sha256:invalid-output", definition.FailureAgentRecoverable)
	if err != nil {
		t.Fatal(err)
	}
	result.Result.Execution = started.Execution.Ref
	if acceptance, err := engine.Submit(result, observed); err != nil || acceptance.Status != "STAGED" {
		t.Fatal("result before native termination must stay staged", acceptance, err)
	}
	request, err := NewRequirementRequestEvent("requirement-hold", requirementPackageOf(nil), requirementOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(request, observed); err != nil {
		t.Fatal(err)
	}
	ended := *started.Execution
	ended.EventID, ended.Kind, ended.Cause = "failure-ended", ExecutionEnded, ExecutionCompleted
	event, err := NewExecutionObservationEvent(ended)
	if err != nil {
		t.Fatal(err)
	}
	if duringBarrier {
		if _, err := engine.Submit(event, observed); err != nil {
			t.Fatal(err)
		}
		snapshot := engine.LoadMustSucceed(t)
		attempt, execution, err := snapshot.State.Execution(ended.Ref)
		if err != nil || execution.Termination() == nil || attempt.Ended || attempt.BusinessFailures != 0 || len(snapshot.State.StagedResults) != 1 {
			t.Fatal("barrier lost the original end or prematurely advanced its business result", attempt, execution, err)
		}
	}
	abortExistingAsk(t, engine, "requirement-hold")
	if !duringBarrier {
		if _, err := engine.Submit(event, observed); err != nil {
			t.Fatal(err)
		}
	}
	state := engine.LoadMustSucceed(t).State
	attempt := state.Attempts[ended.Ref.AttemptID]
	return failedRoutingFacts{staged: len(state.StagedResults), results: len(state.Results), completed: state.ReviewSeries.ProductReview.Completed(), businessFailures: attempt.BusinessFailures, originalEnded: attempt.Ended, rejectedReason: state.RejectedResults[action].Reason}
}

func TestEndedFailureConvergesAcrossBarrierOrders(t *testing.T) {
	during, after := driveEndedFailure(t, true), driveEndedFailure(t, false)
	if during != after {
		t.Fatal("barrier order changed original failure disposition", during, after)
	}
	if during.staged != 0 || during.results != 0 || during.completed != 0 || during.businessFailures != 1 || !during.originalEnded || during.rejectedReason == "" {
		t.Fatal("one ended business failure was not retained and accounted once", during)
	}
}

// completionFacts 是审查轮完成后的终态投影：系列完成数与结论、结果账、
// 完成步集合、pending 派发面、任务态与在途 Attempt 数。
type completionFacts struct {
	completed  int
	status     string
	boundTo    string
	results    int
	staging    int
	steps      string
	dispatches string
	taskStates string
	attempts   int
}

// driveCompletionOrder 走一条完成顺序：回执先落账后，结果先到（直接完
// 成路径）或任务先报 TERMINAL（terminal 对账路径）。
func driveCompletionOrder(t *testing.T, paired bool) completionFacts {
	t.Helper()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	observedInput := fixtureObservation{}
	product := issueReady(t, engine)[0]
	if _, err := engine.Submit(executionStartedEvent(t, engine, "spawn-completion", product, "agent-completion"), observedInput); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	result, err := NewReviewWorkerResultEvent("result-completion", product, testProvider, "sha256:payload-completion",
		reviewEvidence(review.ProductReview, product, "", "PASS", "the round completes", nil))
	if err != nil {
		t.Fatalf("result event: %v", err)
	}
	claimResultExecutionFixture(t, engine, &result)
	expected := "STAGED"
	if paired {
		expected = "ACCEPTED"
		observedInput = completedResultObservation(t, engine, &result)
	}
	if acceptance, err := engine.Submit(result, observedInput); err != nil || acceptance.Status != expected {
		t.Fatalf("result: %v %+v", err, acceptance)
	}
	if !paired {
		observeCompletedExecution(t, engine, product)
	}
	source := engine.LoadMustSucceed(t).State.Results[product]
	if source.PayloadDigest != result.Result.PayloadDigest || source.Review.RequirementRevision != "rev-1" || source.Review.Status != "PASS" || len(source.Review.Findings) != 0 {
		t.Fatal("independent arrival-order fixture lost its original complete review")
	}
	observation := Event{ID: "independent-completion-verification", Kind: KindOperatorObservation, Observation: &OperatorObservationPayload{Subject: product, Review: &ReviewVerificationObservation{ResultDigest: source.Digest, Verification: reviewVerification()}}}
	if _, err := engine.Submit(observation, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}

	snap := engine.LoadMustSucceed(t)
	series := snap.State.ReviewSeries.ProductReview
	stepIDs := make([]string, 0, len(snap.State.Completed))
	for _, id := range snap.State.Completed {
		stepIDs = append(stepIDs, string(id))
	}
	dispatches := make([]string, 0, len(snap.State.PendingActions()))
	for _, action := range snap.State.PendingActions() {
		dispatches = append(dispatches, action.Step)
	}
	taskStates := make([]string, 0, len(snap.State.Tasks))
	for key, status := range snap.State.Tasks {
		taskStates = append(taskStates, key.String()+":"+string(status.Status))
	}
	sort.Strings(stepIDs)
	sort.Strings(dispatches)
	sort.Strings(taskStates)
	return completionFacts{
		completed:  series.Completed(),
		status:     series.Effective.Status,
		boundTo:    series.Effective.RequirementRevision,
		results:    len(snap.State.Results),
		staging:    len(snap.State.StagedResults),
		steps:      strings.Join(stepIDs, ","),
		dispatches: strings.Join(dispatches, ","),
		taskStates: strings.Join(taskStates, ","),
		attempts:   len(snap.State.ActiveAttempts()),
	}
}

// The original native ending and semantic result converge in either order.
func TestStagedAndPairedResultsReachTheSameState(t *testing.T) {
	t.Parallel()
	resultFirst := driveCompletionOrder(t, false)
	paired := driveCompletionOrder(t, true)
	if resultFirst != paired {
		t.Fatalf("terminal states diverge across orders:\nresult-first:  %+v\npaired:       %+v", resultFirst, paired)
	}
	if resultFirst.completed != 1 || resultFirst.status != "PASS" || resultFirst.boundTo != "rev-1" || resultFirst.results != 1 || resultFirst.staging != 0 {
		t.Fatalf("completion facts = %+v", resultFirst)
	}
	if !strings.Contains(resultFirst.steps, "product.review") {
		t.Fatalf("the review step must complete: %q", resultFirst.steps)
	}
	if resultFirst.dispatches != "start.readiness" {
		t.Fatalf("the pending dispatch face = %q, want the follow-up readiness dispatch", resultFirst.dispatches)
	}
	if resultFirst.attempts != 1 {
		t.Fatalf("the follow-up dispatch must hold one current attempt: %d", resultFirst.attempts)
	}
}

// TestUnknownReceiptAttachPairsWhenTheBarrierLifts：UNKNOWN 回执与对账挂
// 接是观察事实（屏障期照常落账），暂存配对接纳挂起；Ask 解除的同一事
// 务完成配对（Results 入账、计轮、暂存清空）。
func TestUnknownReceiptAttachPairsWhenTheBarrierLifts(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review")
	engine, _ := reviewEngine(t, cd, reg)
	observedInput := userConfirmation()
	product := issueReady(t, engine)[0]

	staged, err := NewReviewWorkerResultEvent("result-attach-staged", product, testProvider, "sha256:payload-attach-staged",
		reviewEvidence(review.ProductReview, product, "", "PASS", "staged before the unknown receipt", nil))
	if err != nil {
		t.Fatalf("staged event: %v", err)
	}
	registered := executionStartedEvent(t, engine, "registered-original", product, "agent-attach")
	staged.Result.Execution = registered.Execution.Ref
	if acceptance, err := engine.Submit(staged, completedResultObservation(t, engine, &staged)); err != nil || acceptance.Status != "STAGED" {
		t.Fatalf("stage: %v %+v", err, acceptance)
	}

	request, err := NewRequirementRequestEvent("req-attach-hold", requirementPackageOf(nil), requirementOptions()...)
	if err != nil {
		t.Fatalf("request event: %v", err)
	}
	if _, err := engine.Submit(request, observedInput); err != nil {
		t.Fatalf("submit request: %v", err)
	}
	if _, err := engine.Submit(executionUnknownEvent(t, engine, "spawn-attach-unknown", product, "agent-attach"), observedInput); err != nil {
		t.Fatalf("unknown receipt during the barrier: %v", err)
	}

	if _, err := engine.Submit(registered, observedInput); err != nil {
		t.Fatal(err)
	}
	snap := engine.LoadMustSucceed(t)
	if execution := executionForAction(t, snap.State, product); execution.Reference.Provider != testProvider || execution.Termination() == nil {
		t.Fatalf("original native facts = %+v", execution)
	}
	if _, kept := snap.State.StagedResults[registered.Execution.Ref.ExecutionID]; !kept {
		t.Fatal("the pairing must stay suspended while the barrier holds")
	}
	if series := snap.State.ReviewSeries.ProductReview; series.Completed() != 0 {
		t.Fatalf("the suspended pairing must not count: completed=%d", series.Completed())
	}
	if ask, ok := snap.State.PendingAsks["req-attach-hold"]; !ok || ask.Resolved || !snap.State.RequirementBarrierActive() {
		t.Fatal("native registration lost the original unresolved requirement question")
	}
	if _, recorded := snap.State.Results[product]; recorded {
		t.Fatal("native registration admitted business evidence across the requirement barrier")
	}

	abortExistingAsk(t, engine, "req-attach-hold")
	snap = engine.LoadMustSucceed(t)
	if _, admitted := snap.State.Results[product]; !admitted {
		t.Fatal("the paired result must reach Results in the lifting transaction")
	}
	if _, kept := snap.State.StagedResults[executionForAction(t, snap.State, product).ID]; kept {
		t.Fatalf("the paired round must leave staging: %+v", snap.State.StagedResults)
	}
	if snap.State.ReviewSeries.ProductReview.Completed() != 0 {
		t.Fatal("physical receipt pairing must not count a semantic round")
	}
	verifyOriginalFixtureReview(t, engine, staged)
	series := engine.LoadMustSucceed(t).State.ReviewSeries.ProductReview
	if series.Completed() != 1 || series.Effective.Status != "PASS" {
		t.Fatalf("the independently accepted paired round did not complete: completed=%d %+v", series.Completed(), series.Effective)
	}
	if _, err := engine.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
}
