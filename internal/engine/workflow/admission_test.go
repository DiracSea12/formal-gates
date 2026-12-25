package workflow

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/review"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

func TestBoundedBusinessRetryExhaustionUsesCompiledStepPolicy(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store, err := persistence.NewStore(root, persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatal(err)
	}
	registry := testWorkflow.Registry()
	step, err := definition.NewAgentStep(
		definition.Header{ID: "retry.worker", NodeID: "retry", DefinitionVersion: testWorkflow.Version},
		definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out", Postconditions: []definition.PredicateRef{{ID: "pred.review.post"}}},
		definition.AgentSpec{Handler: "engine.review.worker.v3", Reason: definition.ReasonIndependentReview, ReviewSeries: definition.ReviewSeriesProductReview, Timeout: time.Minute},
	)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := definition.Compile(&definition.Definition{Version: testWorkflow.Version, EntryNode: "retry", Steps: []definition.Step{step}}, registry)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := newFixtureEngine(store, Config{InternalSteps: fixtureInternalSteps(), Definition: compiled, Registry: registry, Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	view, err := NewPlanningState(testWorkflow.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	observedInput := fixtureObservation{}
	if err := engine.InitWithMetadata(view, testProvider, observedInput, "", nil, "", "", nil); err != nil {
		t.Fatal(err)
	}
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 1}, observedInput)
	if err != nil || len(issued) != 1 {
		t.Fatalf("issue = %+v err=%v", issued, err)
	}
	action := issued[0].ActionID
	if _, err := engine.Submit(executionStartedEvent(t, engine, "retry-spawn", action, "retry-agent"), observedInput); err != nil {
		t.Fatal(err)
	}
	original := issued[0].Task
	for i := 1; i <= 3; i++ {
		event, err := NewWorkerResultEvent(EventID(fmt.Sprintf("retry-result-%d", i)), action, testProvider, OutcomeRuntimeError, fmt.Sprintf("sha256:retry-%d", i), definition.FailureAgentRecoverable)
		claimResultExecutionFixture(t, engine, &event)
		if err != nil {
			t.Fatal(err)
		}
		accepted, err := engine.Submit(event, completedResultObservation(t, engine, &event, observedInput))
		if err != nil || accepted.Status != OutcomeRuntimeError {
			t.Fatalf("invalid result: %+v %v", accepted, err)
		}
		snap := engine.LoadMustSucceed(t)
		if snap.State.ReviewSeries.ProductReview.Completed() != 0 {
			t.Fatal("runtime error consumed a semantic round")
		}
		if i < 3 {
			if len(snap.State.PendingActions()) != 1 {
				t.Fatalf("missing replacement: %+v", snap.State.PendingActions())
			}
			for id, pending := range snap.State.PendingActions() {
				if pending.Task != original || id == action {
					t.Fatal("retry changed task or reused execution")
				}
				action = id
			}
			if _, err := engine.Submit(executionStartedEvent(t, engine, EventID(fmt.Sprintf("retry-spawn-%d", i)), action, "retry-agent"), observedInput); err != nil {
				t.Fatal(err)
			}
		} else {
			a := snap.State.EndedAttempts()[original]
			if len(snap.State.PendingActions()) != 0 || a.BusinessFailures != 3 || a.MaxAttempts != 3 || !a.BudgetExhausted() {
				t.Fatalf("exhaustion: %+v", a)
			}
			if disputes := snap.State.stoppedDisputes(compiled); len(disputes) != 1 || disputes[0].ActionID != a.ActionID || len(snap.State.PendingAsks) != 0 {
				t.Fatal("the exhausted attempts do not await their judgment", disputes, snap.State.PendingAsks)
			}
			event.ID = "retry-result-repeated"
			repeated, err := engine.Submit(event, observedInput)
			if err != nil || repeated.Status != "DUPLICATE" {
				t.Fatalf("still-current rejected result replay = %+v err=%v", repeated, err)
			}
			after := engine.LoadMustSucceed(t)
			if !reflect.DeepEqual(after.State.EndedAttempts()[original], a) || !reflect.DeepEqual(after.State.ObsoleteResults, snap.State.ObsoleteResults) || len(after.State.RecoveryRecords) != len(snap.State.RecoveryRecords) {
				t.Fatal("repeating a still-current rejection changed its business evidence")
			}
			if replay, err := engine.Submit(event, observedInput); err != nil || !reflect.DeepEqual(replay, repeated) || engine.LoadMustSucceed(t).Revision != after.Revision {
				t.Fatalf("recorded rejection replay = %+v err=%v", replay, err)
			}
		}
	}

}

// workerResult 构造标准 PASS 结果事件。
func workerResult(t *testing.T, engine *fixtureEngine, id EventID, actionID, digest string) Event {
	t.Helper()
	ev, err := NewWorkerResultEvent(id, actionID, testProvider, OutcomePass, digest, "")
	if err != nil {
		t.Fatalf("worker result event: %v", err)
	}
	claimResultExecutionFixture(t, engine, &ev)
	return ev
}

// TestExecutionRegistrationRecordsOriginalFacts：回执接纳后落账（声明签发态），
// 任务台账不动（进度观察是独立事件），持久可重读。
func TestExecutionRegistrationRecordsOriginalFacts(t *testing.T) {
	t.Parallel()
	engine, dir, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
		t.Fatalf("issue: %v", err)
	}
	acceptance, err := engine.Submit(executionStartedEvent(t, engine, "evt-receipt-1", reviewAction, "agent-review-1"), observedInput)
	if err != nil {
		t.Fatalf("submit receipt: %v", err)
	}
	if acceptance.Status != "ACCEPTED" || acceptance.ActionID != reviewAction {
		t.Fatalf("acceptance = %+v", acceptance)
	}
	snap := engine.LoadMustSucceed(t)
	execution := executionForAction(t, snap.State, reviewAction)
	var handle struct{ Native string }
	if err := json.Unmarshal(execution.Reference.Payload, &handle); err != nil || execution.Reference.Provider != testProvider || handle.Native != "agent-review-1" || execution.Observed.Kind != ExecutionStarted {
		t.Fatalf("original registration = %+v err=%v", execution, err)
	}
	// 任务台账不动：仍在 expected、仍是 ISSUED（进度观察是独立边界）。
	if !snap.State.expectedContains(reviewTaskKey()) || snap.State.TaskStatusOf(reviewTaskKey()) != TaskIssued {
		t.Fatalf("receipt admission must not move task bookkeeping")
	}
	if len(stateBytesOf(t, dir)) == 0 {
		t.Fatal("state not durable")
	}
}

// TestExecutionRegistrationReplayPreservesIdentity：同回执逐字节重发不重复
// receipt 效果；换新事件 ID 时只占用新的事件台账键。
func TestExecutionRegistrationReplayPreservesIdentity(t *testing.T) {
	t.Parallel()
	engine, _, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := engine.Submit(executionStartedEvent(t, engine, "evt-receipt-1", reviewAction, "agent-review-1"), observedInput); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	before := engine.LoadMustSucceed(t)

	// 同事件 ID 重放：1b 台账路径。
	same, err := engine.Submit(executionStartedEvent(t, engine, "evt-receipt-1", reviewAction, "agent-review-1"), observedInput)
	if err != nil {
		t.Fatalf("same-id replay: %v", err)
	}
	if same.Status != "ACCEPTED" {
		t.Fatalf("same-id replay status = %q", same.Status)
	}
	// 换事件 ID、同回执字节：payload 级 duplicate 路径。
	dup, err := engine.Submit(executionStartedEvent(t, engine, "evt-receipt-1bis", reviewAction, "agent-review-1"), observedInput)
	if err != nil {
		t.Fatalf("cross-id replay: %v", err)
	}
	if dup.Status != "ACCEPTED" || dup.Revision != before.Revision+1 {
		t.Fatalf("cross-id replay acceptance = %+v", dup)
	}
	after := engine.LoadMustSucceed(t)
	if after.Revision != before.Revision+1 {
		t.Fatalf("cross-id replay revision: %d -> %d", before.Revision, after.Revision)
	}
	attempt, _ := after.State.AttemptForAction(reviewAction)
	if len(attempt.Executions) != 1 || len(after.State.Events) != 2 {
		t.Fatalf("record growth: executions=%d events=%d", len(attempt.Executions), len(after.State.Events))
	}

	// 同 actionID 不同回执字节：硬拒绝且零状态变化。
	conflicting, err := fixtureExecutionObservation(t, engine, "evt-receipt-2", reviewAction, testProvider, "agent-other", "SPAWNED")
	if err != nil {
		t.Fatalf("conflicting event: %v", err)
	}
	if _, err := engine.Submit(conflicting, observedInput); err == nil {
		t.Fatal("conflicting receipt accepted")
	} else if code := rejectionCode(t, err); code != CodeReceiptConflict {
		t.Fatalf("conflicting code = %q", code)
	}
	final := engine.LoadMustSucceed(t)
	if final.Revision != after.Revision || !reflect.DeepEqual(after.State, final.State) {
		t.Fatal("conflict changed state")
	}
}

// TestExecutionRegistrationRejectsInvalidIdentity：未知 action、provider mismatch（不同与空）。
func TestExecutionRegistrationRejectsInvalidIdentity(t *testing.T) {
	t.Parallel()
	engine, _, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
		t.Fatalf("issue: %v", err)
	}
	unknown, err := fixtureExecutionObservation(t, engine, "evt-u", "act:ghost/task", testProvider, "agent-x", "SPAWNED")
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if _, err := engine.Submit(unknown, observedInput); err == nil {
		t.Fatal("unknown action accepted")
	} else if code := rejectionCode(t, err); code != CodeStaleAttempt {
		t.Fatalf("unknown action code = %q", code)
	}
	mismatch, err := fixtureExecutionObservation(t, engine, "evt-m", reviewAction, "another-host", "agent-x", "SPAWNED")
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if _, err := engine.Submit(mismatch, observedInput); err == nil {
		t.Fatal("provider mismatch accepted")
	} else if code := rejectionCode(t, err); code != CodeProviderMismatch {
		t.Fatalf("provider mismatch code = %q", code)
	}
	// 空 provider 在 schema 层即拒（不降级 default）。
	if _, err := fixtureExecutionObservation(t, engine, "evt-e", reviewAction, "", "agent-x", "SPAWNED"); err == nil {
		t.Fatal("empty provider accepted at schema")
	} else if code := rejectionCode(t, err); code != CodeEventSchemaInvalid {
		t.Fatalf("empty provider code = %q", code)
	}
}

// Unknown native creation retains its exact execution across Store reopening.
func TestUnknownExecutionRegistrationSurvivesStoreReopen(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	fact := executionFact(operation.Ref, ExecutionStartUncertain, "")
	fact.RequestDigest, fact.Reference = operation.RequestDigest, NativeHandle{}
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	store, err := persistence.NewStore(directory, persistence.Config{PackageDigest: "sha256:execution-package"})
	if err != nil {
		t.Fatal(err)
	}
	e, err = newFixtureEngine(store, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ref, _, err := e.ReserveExecution(action, operation.Parent, fixtureObservation{}); err != nil || ref != operation.Ref {
		t.Fatal("unknown native create authorized another execution", ref, err)
	}
	registered := submitExecution(t, e, operation, ExecutionStarted, "")
	before, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(registered, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	after, err := e.Load()
	if err != nil || after.Revision != before.Revision {
		t.Fatal("same original registration repeated state effects", err)
	}
	attempt, execution, err := after.State.Execution(operation.Ref)
	if err != nil || len(attempt.Executions) != 1 || attempt.BusinessFailures != 0 || execution.Reference.Provider != operation.Provider || execution.Observed.Kind != ExecutionStarted {
		t.Fatal("recovered original registration changed owner or lost exact native fact", attempt, execution, err)
	}
}

// twoAgentFixture 是补位签发测试用的自定义定义：entry 前置步 + 两个
// 依赖它的 agent 步（容量 1 时一次只签发一个，PASS 后按容量补位）。
func twoAgentFixture(t *testing.T) (*definition.CompiledDefinition, *definition.Registry) {
	t.Helper()
	reg := definition.NewRegistry()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	must(reg.RegisterHandler("engine.test.parse", definition.RunnerEngineLocal))
	must(reg.RegisterHandler("engine.test.alpha", definition.RunnerAgentWorker))
	must(reg.RegisterHandler("engine.test.beta", definition.RunnerAgentWorker))
	must(reg.RegisterCodec("codec.any.in"))
	must(reg.RegisterCodec("codec.any.out"))
	must(reg.RegisterPredicate(reviewResultPredicate))
	header := func(id string, deps ...string) definition.Header {
		ds := make([]definition.StepID, 0, len(deps))
		for _, d := range deps {
			ds = append(ds, definition.StepID(d))
		}
		return definition.Header{ID: definition.StepID(id), NodeID: "n", Dependencies: ds, DefinitionVersion: testWorkflow.Version}
	}
	io := definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}
	parse, err := definition.NewLocalStep(header("prep.parse"), io, definition.LocalSpec{Handler: "engine.test.parse"})
	must(err)
	alphaIO := io
	alphaIO.Postconditions = []definition.PredicateRef{{ID: reviewResultPredicate}}
	alpha, err := definition.NewAgentStep(header("alpha.worker", "prep.parse"), alphaIO, definition.AgentSpec{
		Handler: "engine.test.alpha", Reason: definition.ReasonCreativeImplementation, Timeout: time.Minute,
	})
	must(err)
	betaIO := io
	betaIO.Postconditions = []definition.PredicateRef{{ID: reviewResultPredicate}}
	beta, err := definition.NewAgentStep(header("beta.worker", "prep.parse"), betaIO, definition.AgentSpec{
		Handler: "engine.test.beta", Reason: definition.ReasonCreativeImplementation, Timeout: time.Minute,
	})
	must(err)
	cd, err := definition.Compile(&definition.Definition{
		Version: testWorkflow.Version, EntryNode: "n",
		Steps: []definition.Step{parse, alpha, beta},
	}, reg)
	must(err)
	return cd, reg
}

// refillEngine 构造绑定双 agent 定义、容量 1 的引擎，并完成前置步、
// 签发 alpha（容量 1 只签第一个）。
func refillEngine(t *testing.T) (*fixtureEngine, string, string) {
	t.Helper()
	dir := t.TempDir()
	cd, reg := twoAgentFixture(t)
	store := mustStore(t, dir)
	engine, err := newFixtureEngine(store, Config{InternalSteps: fixtureInternalSteps(), Definition: cd, Registry: reg, Capacity: 1})
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	view, err := NewPlanningState(testWorkflow.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	if err := view.CompleteStep("prep.parse", cd); err != nil {
		t.Fatalf("complete prep: %v", err)
	}
	observedInput := fixtureObservation{}
	if err := engine.InitWithMetadata(view, testProvider, observedInput, "", nil, "", "", nil); err != nil {
		t.Fatalf("init: %v", err)
	}
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 1}, observedInput)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if len(issued) != 1 || issued[0].ActionID != "act:n/alpha.worker" {
		t.Fatalf("issued = %+v", issued)
	}
	return engine, dir, "act:n/alpha.worker"
}

// TestWorkerResultCompletesAndRefills：typed result 接纳后 expected 项
// 完成（任务 TERMINAL、step 完成、frontier 推进）并按容量补位签发
// beta（复用 SelectIssued 语义）；回执在先是正常路径。
func TestWorkerResultCompletesAndRefills(t *testing.T) {
	t.Parallel()
	engine, dir, alphaAction := refillEngine(t)
	observedInput := fixtureObservation{}
	if _, err := engine.Submit(executionStartedEvent(t, engine, "evt-r-alpha", alphaAction, "agent-alpha"), observedInput); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	result := workerResult(t, engine, "evt-res-alpha", alphaAction, "sha256:alpha-out")
	acceptance, err := engine.Submit(result, completedResultObservation(t, engine, &result, observedInput))
	if err != nil {
		t.Fatalf("result: %v", err)
	}
	if acceptance.Status != "ACCEPTED" || acceptance.ActionID != alphaAction {
		t.Fatalf("acceptance = %+v", acceptance)
	}
	if len(acceptance.Refill) != 1 || acceptance.Refill[0] != "act:n/beta.worker" {
		t.Fatalf("refill = %+v", acceptance.Refill)
	}
	snap := engine.LoadMustSucceed(t)
	alphaKey := TaskKey{Node: "n", Step: "alpha.worker"}
	betaKey := TaskKey{Node: "n", Step: "beta.worker"}
	if snap.State.TaskStatusOf(alphaKey) != TaskTerminal {
		t.Fatalf("alpha = %s, want TERMINAL", snap.State.TaskStatusOf(alphaKey))
	}
	if !containsStep(snap.State.Completed, "alpha.worker") {
		t.Fatalf("alpha step not completed: %+v", snap.State.Completed)
	}
	if !snap.State.expectedContains(betaKey) || snap.State.TaskStatusOf(betaKey) != TaskIssued {
		t.Fatalf("beta not refilled: expected=%+v status=%s", snap.State.Expected, snap.State.TaskStatusOf(betaKey))
	}
	if _, ok := snap.State.PendingActions()["act:n/beta.worker"]; !ok {
		t.Fatal("beta pending action missing")
	}
	// 重启后补位签发仍在档（同一事务原子落盘）。
	reopened := reopenEngineWith(t, dir)
	snap2 := reopened.LoadMustSucceed(t)
	if !reflect.DeepEqual(snap.State, snap2.State) {
		t.Fatal("refill not durable")
	}
}

func containsStep(steps []definition.StepID, id string) bool {
	for _, step := range steps {
		if string(step) == id {
			return true
		}
	}
	return false
}

// TestWorkerResultStagesBeforeReceipt：result 先于 native registration 到达时
// 暂存（不丢弃、不推进、STAGED 状态），回执到达后配对接纳并补位签发。
func TestWorkerResultStagesBeforeReceipt(t *testing.T) {
	t.Parallel()
	engine, _, alphaAction := refillEngine(t)
	observedInput := fixtureObservation{}

	result := workerResult(t, engine, "evt-res-early", alphaAction, "sha256:alpha-out")
	staged, err := engine.Submit(result, completedResultObservation(t, engine, &result, observedInput))
	if err != nil {
		t.Fatalf("early result: %v", err)
	}
	if staged.Status != "STAGED" || staged.ActionID != alphaAction {
		t.Fatalf("staged acceptance = %+v", staged)
	}
	snap := engine.LoadMustSucceed(t)
	if _, ok := snap.State.StagedResults[result.Result.Execution.ExecutionID]; !ok {
		t.Fatal("result not staged")
	}
	// 不推进：任务仍 ISSUED、step 未完成、无补位。
	alphaKey := TaskKey{Node: "n", Step: "alpha.worker"}
	if snap.State.TaskStatusOf(alphaKey) != TaskIssued || containsStep(snap.State.Completed, "alpha.worker") {
		t.Fatalf("staged result advanced workflow: %s completed=%+v", snap.State.TaskStatusOf(alphaKey), snap.State.Completed)
	}

	// 回执到达：配对接纳（同事务完成 + 补位）。
	acceptance, err := engine.Submit(executionStartedEvent(t, engine, "evt-r-late", alphaAction, "agent-alpha"), observedInput)
	if err != nil {
		t.Fatalf("late receipt: %v", err)
	}
	if acceptance.Status != "ACCEPTED" || len(acceptance.Refill) != 1 || acceptance.Refill[0] != "act:n/beta.worker" {
		t.Fatalf("paired acceptance = %+v", acceptance)
	}
	snap2 := engine.LoadMustSucceed(t)
	if _, still := snap2.State.StagedResults[result.Result.Execution.ExecutionID]; still {
		t.Fatal("staged result not consumed by pairing")
	}
	if snap2.State.TaskStatusOf(alphaKey) != TaskTerminal || !containsStep(snap2.State.Completed, "alpha.worker") {
		t.Fatalf("paired result did not complete task/step")
	}
	if execution := executionForAction(t, snap2.State, alphaAction); execution.Reference.Provider != testProvider {
		t.Fatal("pairing receipt not recorded")
	}
}

func TestRegistrationAfterNativeCompletionPairsResultAndRefills(t *testing.T) {
	t.Parallel()
	engine, dir, action := refillEngine(t)
	observedInput := fixtureObservation{}
	pending := engine.LoadMustSucceed(t).State.PendingActions()[action]
	result := workerResult(t, engine, "result-before-terminal", action, "sha256:alpha-out")
	if acceptance, err := engine.Submit(result, completedResultObservation(t, engine, &result, observedInput)); err != nil || acceptance.Status != "STAGED" {
		t.Fatalf("stage = %+v err=%v", acceptance, err)
	}
	waiting := engine.LoadMustSucceed(t).State
	retained, known := waiting.AttemptForAction(action)
	original := executionForAction(t, waiting, action)
	if !known || retained.ID != pending.AttemptID || original.Termination() == nil ||
		waiting.Results[action].ActionID != "" || waiting.StagedResults[original.ID].PayloadDigest != "sha256:alpha-out" {
		t.Fatalf("native completion did not preserve the exact unsettled attempt: %+v / %+v", retained, original)
	}
	engine, err := newFixtureEngine(mustStore(t, dir), engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	receipt := executionStartedEvent(t, engine, "receipt-after-terminal", action, "agent-alpha")
	accepted, err := engine.Submit(receipt, observedInput)
	if err != nil || accepted.Status != "ACCEPTED" || !reflect.DeepEqual(accepted.Refill, []string{"act:n/beta.worker"}) {
		t.Fatalf("late receipt = %+v err=%v", accepted, err)
	}
	settled := engine.LoadMustSucceed(t).State
	if got := settled.Results[action]; got.Outcome != OutcomePass || got.PayloadDigest != "sha256:alpha-out" {
		t.Fatalf("paired result = %+v", got)
	}
	if attempt, _ := settled.AttemptForAction(action); attempt.Task != pending.Task || settled.TaskStatusOf(pending.Task) != TaskTerminal || !containsStep(settled.Completed, string(pending.Task.Step)) {
		t.Fatal("receipt lost the signed task or did not complete its step")
	}
	if len(settled.StagedResults) != 0 || len(settled.EndedAttempts()) != 0 || len(settled.PendingActions()) != 1 {
		t.Fatalf("settlement bookkeeping: staged=%v ended=%v pending=%v ", settled.StagedResults, settled.EndedAttempts(), settled.PendingActions())
	}
	if replay, err := engine.Submit(receipt, observedInput); err != nil || !reflect.DeepEqual(replay, accepted) {
		t.Fatalf("same-event replay = %+v err=%v", replay, err)
	}
	if replay, err := engine.Submit(executionStartedEvent(t, engine, "receipt-replayed", action, "agent-alpha"), observedInput); err != nil || replay.Status != "HISTORICAL_EXECUTION" || len(replay.Refill) != 0 {
		t.Fatalf("same-payload replay = %+v err=%v", replay, err)
	}
	if !reflect.DeepEqual(engine.LoadMustSucceed(t).State.PendingActions(), settled.PendingActions()) {
		t.Fatal("receipt replay repeated a claim or refill")
	}
	before := stateBytesOf(t, dir)
	if _, err := engine.Submit(executionStartedEvent(t, engine, "receipt-conflict", action, "other-agent"), observedInput); err == nil || rejectionCode(t, err) != CodeReceiptConflict {
		t.Fatalf("receipt conflict = %v", err)
	}
	if !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
		t.Fatal("conflicting receipt changed durable state")
	}
}

func TestUncertainRegistrationAfterNativeCompletionPreservesReviewPairing(t *testing.T) {
	t.Parallel()
	cd, reg := productReviewDAGFixture(t, dagStep{name: "review.primary", deps: []string{"prep.parse"}})
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	observedInput := fixtureObservation{}
	pending := engine.LoadMustSucceed(t).State.PendingActions()[action]
	evidence := blockingReviewEvidence(review.ProductReview, action, "review completed before receipt")
	result, err := NewReviewWorkerResultEvent("review-before-terminal", action, testProvider, "sha256:review-result", evidence)
	claimResultExecutionFixture(t, engine, &result)
	if err != nil {
		t.Fatal(err)
	}
	if acceptance, err := engine.Submit(result, completedResultObservation(t, engine, &result, observedInput)); err != nil || acceptance.Status != "STAGED" {
		t.Fatalf("stage = %+v err=%v", acceptance, err)
	}
	observeCompletedExecution(t, engine, action)
	submitUncertainExecution(t, engine, "unknown-after-terminal", action, "review-correlation")
	staged := engine.LoadMustSucceed(t).State
	if attempt, _ := staged.AttemptForAction(action); attempt.Task != pending.Task || staged.Results[action].ActionID != "" || staged.StagedResults[attempt.Executions[0].ID].Review == nil {
		t.Fatal("UNKNOWN receipt lost task identity or settled unwitnessed evidence")
	}
	submitExecutionRegistration(t, engine, "review-worker", action)
	settled := engine.LoadMustSucceed(t).State
	if got := settled.Results[action]; got.Review == nil || got.Review.DispatchID != action || got.PayloadDigest != "sha256:review-result" {
		t.Fatalf("paired review = %+v", got)
	}
	source := settled.Results[action]
	if source.Provider != testProvider || !reflect.DeepEqual(*source.Review, evidence) || settled.ReviewSeries.ProductReview.Completed() != 0 {
		t.Fatal("raw pairing changed the original review or performed independent acceptance")
	}
	verification := Event{ID: "paired-review-verification", Kind: KindOperatorObservation, Observation: &OperatorObservationPayload{Subject: action, Review: &ReviewVerificationObservation{ResultDigest: source.Digest, Verification: reviewVerification(), Findings: []ReviewFindingVerification{{Valid: true, Reason: "The independently checked synthetic scenario declares this original P1 blocker and preserves its binding and severity."}}}}}
	if accepted, err := engine.Submit(verification, observedInput); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("independent original paired review was not accepted", accepted, err)
	}
	settled = engine.LoadMustSucceed(t).State
	if len(settled.StagedResults) != 0 || len(settled.EndedAttempts()) != 0 || settled.ReviewSeries.ProductReview.Completed() != 1 || len(settled.ReviewSeries.ProductReview.RawCandidates) != 1 {
		t.Fatalf("review settlement = %+v", settled.ReviewSeries.ProductReview)
	}
}

func TestCreationFailurePreservesOriginalBusinessObligation(t *testing.T) {
	t.Parallel()
	engine, _, action := refillEngine(t)
	failed := executionFailedEvent(t, engine, "failed-native-start", action, "")
	before := engine.LoadMustSucceed(t).State
	accepted, err := engine.Submit(failed, fixtureObservation{})
	if err != nil || accepted.Status != "ACCEPTED" || accepted.RecoveryAction != "" || len(accepted.Refill) != 0 {
		t.Fatalf("native creation failure = %+v err=%v", accepted, err)
	}
	after := engine.LoadMustSucceed(t).State
	original, _ := before.AttemptForAction(action)
	attempt, _ := after.AttemptForAction(action)
	execution := executionForAction(t, after, action)
	if execution.Observed.Kind != ExecutionStartFailed || execution.Observed.Reason != failed.Execution.Reason || len(after.Results) != 0 || attempt.ID != original.ID || attempt.BusinessFailures != original.BusinessFailures || attempt.Ended || len(attempt.Executions) != 1 || !reflect.DeepEqual(before.Completed, after.Completed) || after.TaskStatusOf(attempt.Task) != before.TaskStatusOf(original.Task) {
		t.Fatal("native creation failure changed business settlement or lost its original error")
	}
}

// TestWorkerResultNegatives：未知 action、provider mismatch、同 action
// 异字节结果冲突、FAIL 结果只终结当前任务而不推进完成 frontier。
func TestWorkerResultNegatives(t *testing.T) {
	t.Parallel()
	engine, _, alphaAction := refillEngine(t)
	observedInput := fixtureObservation{}
	if _, err := engine.Submit(executionStartedEvent(t, engine, "evt-r-alpha", alphaAction, "agent-alpha"), observedInput); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	before := engine.LoadMustSucceed(t)
	original, _ := before.State.AttemptForAction(alphaAction)
	reference, _ := before.State.ExecutionRef(original.Task)

	unknown, err := NewWorkerResultEvent("evt-res-u", "act:ghost", testProvider, OutcomePass, "sha256:x", "")
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	unknown.Result.Execution = reference
	unknown.Result.Execution.AttemptID = "unissued-attempt"
	if _, err := engine.Submit(unknown, observedInput); err == nil {
		t.Fatal("unknown action accepted")
	} else if code := rejectionCode(t, err); code != CodeStaleAttempt {
		t.Fatalf("unknown code = %q", code)
	}
	mismatch, err := NewWorkerResultEvent("evt-res-m", alphaAction, "another-host", OutcomePass, "sha256:x", "")
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	mismatch.Result.Execution = reference
	if _, err := engine.Submit(mismatch, observedInput); err == nil {
		t.Fatal("provider mismatch accepted")
	} else if code := rejectionCode(t, err); code != CodeProviderMismatch {
		t.Fatalf("mismatch code = %q", code)
	}
	if after := engine.LoadMustSucceed(t); after.Revision != before.Revision || !reflect.DeepEqual(before.State, after.State) {
		t.Fatal("rejected results changed state")
	}

	// FAIL：任务终结、step 不完成；终态化释放容量，同一提交的收尾补位
	// 立即签发兄弟 Ready（§8.2.3 释放即补位）。
	fail, err := NewWorkerResultEvent("evt-res-fail", alphaAction, testProvider, OutcomeFail, "sha256:fail", definition.FailureBusinessReject)
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	acceptance, err := engine.Submit(fail, completedResultObservation(t, engine, &fail, observedInput))
	if err != nil {
		t.Fatalf("fail result: %v", err)
	}
	if acceptance.Status != "ACCEPTED" || len(acceptance.Refill) != 1 || acceptance.Refill[0] != "act:n/beta.worker" {
		t.Fatalf("fail acceptance = %+v", acceptance)
	}
	snap := engine.LoadMustSucceed(t)
	alphaKey := TaskKey{Node: "n", Step: "alpha.worker"}
	if snap.State.TaskStatusOf(alphaKey) != TaskTerminal {
		t.Fatalf("failed task = %s, want TERMINAL", snap.State.TaskStatusOf(alphaKey))
	}
	if containsStep(snap.State.Completed, "alpha.worker") || len(snap.State.Expected) != 1 || snap.State.Expected[0].Step != "beta.worker" {
		t.Fatalf("FAIL result advanced frontier: completed=%+v expected=%+v", snap.State.Completed, snap.State.Expected)
	}
	if _, pending := snap.State.PendingActions()["act:n/beta.worker"]; !pending {
		t.Fatalf("the released capacity must immediately refill the sibling: %+v", snap.State.PendingActions())
	}

	// 同字节结果换事件 ID 重发：DUPLICATE 幂等（任务已终结、结果已落账）。
	sameBytes, err := NewWorkerResultEvent("evt-res-same", alphaAction, testProvider, OutcomeFail, "sha256:fail", definition.FailureBusinessReject)
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	sameBytes.Result.Execution = fail.Result.Execution
	dup, err := engine.Submit(sameBytes, observedInput)
	if err != nil || dup.Status != "DUPLICATE" {
		t.Fatalf("result duplicate = %+v err = %v", dup, err)
	}

	// 同 actionID 异字节结果：硬拒绝。
	different, err := NewWorkerResultEvent("evt-res-diff", alphaAction, testProvider, OutcomePass, "sha256:other", "")
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	different.Result.Execution = fail.Result.Execution
	if _, err := engine.Submit(different, observedInput); err == nil {
		t.Fatal("conflicting result accepted")
	} else if code := rejectionCode(t, err); code != CodeReceiptConflict {
		t.Fatalf("conflict code = %q", code)
	}
}

// TestDefinitionFailureResultsAreTerminalAndDiagnosable：定义/引擎缺陷结果
// 必须显式失败并回收当前 Attempt，不得进入 Operator 或 agent 恢复路径。
func TestDefinitionFailureResultsAreTerminalAndDiagnosable(t *testing.T) {
	t.Parallel()
	for _, class := range []definition.FailureClass{
		definition.FailureInvariantViolation,
		definition.FailureBlockedBug,
	} {
		t.Run(string(class), func(t *testing.T) {
			engine, _, plan, _ := preparedEngine(t)
			observedInput := fixtureObservation{}
			if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
				t.Fatalf("issue: %v", err)
			}
			if _, err := engine.Submit(executionStartedEvent(t, engine, EventID("evt-def-receipt-"+strings.ToLower(string(class))), reviewAction, "agent-review-1"), observedInput); err != nil {
				t.Fatalf("receipt: %v", err)
			}
			result, err := NewWorkerResultEvent(
				EventID("evt-def-result-"+strings.ToLower(string(class))), reviewAction,
				testProvider, OutcomeRuntimeError, "sha256:defect", class,
			)
			claimResultExecutionFixture(t, engine, &result)
			if err != nil {
				t.Fatalf("result event: %v", err)
			}
			acceptance, err := engine.Submit(result, completedResultObservation(t, engine, &result, observedInput))
			if err != nil {
				t.Fatalf("result: %v", err)
			}
			if acceptance.FailureClass != string(class) || acceptance.RecoveryAction != string(RecoveryFail) {
				t.Fatalf("failure acceptance = %+v", acceptance)
			}
			// 定义失败不回收失败派发本身：收尾补位只签账本欠轮提案（新任务
			// 键的下一轮），不进入失败任务的任何恢复路径。
			if len(acceptance.Refill) != 1 || acceptance.Refill[0] == reviewAction {
				t.Fatalf("definition failure refilled actions: %+v", acceptance.Refill)
			}

			snap := engine.LoadMustSucceed(t)
			key := reviewTaskKey()
			if snap.State.TaskStatusOf(key) != TaskTerminal {
				t.Fatalf("task status = %s, want TERMINAL", snap.State.TaskStatusOf(key))
			}
			if len(snap.State.Expected) != 1 || snap.State.Expected[0].Step != "review.worker" || snap.State.Expected[0].Scope != "2" {
				t.Fatalf("only the ledger-owed round may stay expected: %+v", snap.State.Expected)
			}
			if _, ok := snap.State.ActiveAttempts()[key]; ok {
				t.Fatalf("current Attempt remains: %+v", snap.State.ActiveAttempts()[key])
			}
			if _, ok := snap.State.PendingActions()[reviewAction]; ok {
				t.Fatalf("pending action remains: %+v", snap.State.PendingActions()[reviewAction])
			}
			stored, ok := snap.State.Results[reviewAction]
			if !ok || stored.FailureClass != class {
				t.Fatalf("stored failure result = %+v ok=%v", stored, ok)
			}
			if len(snap.State.RecoveryRecords) != 1 {
				t.Fatalf("recovery records = %+v", snap.State.RecoveryRecords)
			}
			record := snap.State.RecoveryRecords[0]
			if record.Class != class || record.Action != RecoveryFail {
				t.Fatalf("recovery record = %+v", record)
			}
			detail := strings.ToLower(record.Detail)
			if !strings.Contains(detail, "diagnose") {
				t.Fatalf("failure detail lacks diagnose guidance: %q", record.Detail)
			}
			if strings.Contains(detail, "operator") || strings.Contains(detail, "agent") {
				t.Fatalf("definition failure detail exposes recovery action: %q", record.Detail)
			}
		})
	}
}

// A transient runtime error closes its execution while the logical obligation,
// business attempts and semantic review round remain unchanged.
func TestTransientResultReplacesExecutionOfSameTask(t *testing.T) {
	t.Parallel()
	cd, reg := reviewStepsFixture(t, "product.review", "start.readiness")
	engine, _ := reviewEngine(t, cd, reg)
	action := issueReady(t, engine)[0]
	original := engine.LoadMustSucceed(t).State.PendingActions()[action]
	submitExecutionRegistration(t, engine, "transient-spawn", action)
	ev, _ := NewWorkerResultEvent("transient-result", action, testProvider, OutcomeRuntimeError, "sha256:temporary", definition.FailureTransientEngine)
	claimResultExecutionFixture(t, engine, &ev)
	accepted, err := engine.Submit(ev, completedResultObservation(t, engine, &ev, fixtureObservation{}))
	if err != nil || accepted.Status != OutcomeRuntimeError {
		t.Fatalf("invalid result %+v %v", accepted, err)
	}
	snap := engine.LoadMustSucceed(t)
	replacement := pendingActionID(t, engine)
	if replacement == action || snap.State.PendingActions()[replacement].Task != original.Task || snap.State.RejectedResults[action].Reason == "" {
		t.Fatal("retry did not preserve logical task and rejection evidence")
	}
	if attempt := snap.State.ActiveAttempts()[original.Task]; attempt.BusinessFailures != 0 {
		t.Fatal("transient host failure consumed a business attempt", attempt)
	}
	late, _ := NewWorkerResultEvent("transient-late", action, testProvider, OutcomePass, "sha256:late", "")
	claimResultExecutionFixture(t, engine, &late)
	a, err := engine.Submit(late, completedResultObservation(t, engine, &late, fixtureObservation{}))
	if err != nil || a.Status != "OBSOLETE_RESULT" {
		t.Fatalf("late result %+v %v", a, err)
	}
	submitVerifiedReviewResult(t, engine, "replacement-pass", replacement, reviewEvidenceAt(review.ProductReview, replacement, snap.State.RequirementRevision(), "PASS", "review completed", nil))
	snap = engine.LoadMustSucceed(t)
	if snap.State.ReviewSeries.ProductReview.Completed() != 1 || snap.State.Results[replacement].Outcome != OutcomePass {
		t.Fatal("replacement did not complete exactly one semantic round")
	}
}

// A definite native creation failure preserves the original error and duty.
func TestNativeStartFailureDoesNotFabricateARecoveryDecision(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	fact := executionFact(operation.Ref, ExecutionStartFailed, "")
	fact.RequestDigest, fact.Reference, fact.Reason = operation.RequestDigest, NativeHandle{}, "original native connection was rejected"
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil || execution.Observed.Reason != fact.Reason || attempt.BusinessFailures != 0 || attempt.Ended || len(snapshot.State.PendingAsks) != 0 || len(snapshot.State.PendingHostActions) != 0 {
		t.Fatal("start failure lost original evidence or manufactured business/control effects", attempt, execution, err)
	}
	if claimed, _, err := e.ClaimExecution(operation, fixtureObservation{}); err != nil || claimed {
		t.Fatal("failed original claim was repeated", claimed, err)
	}
}

func TestUnregisteredResultRemainsStagedUntilExactRegistration(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	result, err := NewWorkerResultEvent("unregistered-result", action, operation.Provider, OutcomeRuntimeError, "sha256:original-result", definition.FailureAgentRecoverable)
	if err != nil {
		t.Fatal(err)
	}
	result.Result.Execution = operation.Ref
	if accepted, err := e.Submit(result, fixtureObservation{}); err != nil || accepted.Status != "STAGED" {
		t.Fatal("unregistered result was not retained", accepted, err)
	}
	ended := executionFact(operation.Ref, ExecutionEnded, ExecutionCompleted)
	ended.RequestDigest, ended.Reference = operation.RequestDigest, NativeHandle{}
	event, err := NewExecutionObservationEvent(ended)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.State.StagedResults) != 1 || snapshot.State.Attempts[operation.Ref.AttemptID].BusinessFailures != 0 {
		t.Fatal("native end without registration admitted the semantic result")
	}
	submitExecution(t, e, operation, ExecutionStarted, "")
	snapshot, err = e.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.State.StagedResults) != 0 || snapshot.State.Attempts[operation.Ref.AttemptID].BusinessFailures != 1 || snapshot.State.RejectedResults[action].Payload.Execution != operation.Ref {
		t.Fatal("exact registration did not settle the retained original result once")
	}
}

func TestWorkerInterruptionReplayFollowsTheUnfinishedDuty(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"completed", "replaced", "original requirement restored"} {
		t.Run(boundary, func(t *testing.T) {
			engine, dir := workEngine(t, "develop", "verify")
			action := issueReady(t, engine)[0]
			submitExecutionRegistration(t, engine, "started", action)
			event, err := NewWorkerResultEvent("reported", action, testProvider, OutcomeRuntimeError, "sha256:original-report", definition.FailureAgentRecoverable)
			if err != nil {
				t.Fatal(err)
			}
			event.Result.InterruptionReason = "The assigned comparison could not be completed"
			claimResultExecutionFixture(t, engine, &event)
			if accepted, err := engine.Submit(event, fixtureObservation{}); err != nil || accepted.Status != "STAGED" {
				t.Fatal("the original report was not staged", accepted, err)
			}
			observeCompletedExecution(t, engine, action)
			engine, err = engine.reopen(mustStore(t, dir))
			if err != nil {
				t.Fatal(err)
			}
			before := engine.LoadMustSucceed(t).State
			ref := event.Result.Execution
			retry, ok := before.CurrentAttempt(ref.Task)
			if !ok || retry.ID == ref.AttemptID || retry.Generation != ref.Generation || retry.BusinessFailures != 1 || !reflect.DeepEqual(before.RejectedResults[action].Payload, workerResultRecord(event.Result)) {
				t.Fatal("the original report did not settle once and retry its duty", retry)
			}
			event.ID = "reconnected"
			if replay, err := engine.Submit(event, fixtureObservation{}); err != nil || replay.Status != "DUPLICATE" {
				t.Fatal("reconnection lost the original report", replay, err)
			}
			after := engine.LoadMustSucceed(t).State
			if !reflect.DeepEqual(before.Attempts, after.Attempts) || !reflect.DeepEqual(before.RecoveryRecords, after.RecoveryRecords) ||
				!reflect.DeepEqual(before.RejectedResults, after.RejectedResults) || !reflect.DeepEqual(before.ObsoleteResults, after.ObsoleteResults) {
				t.Fatal("the replay changed the retry or its original evidence")
			}
			if boundary == "completed" {
				submitPlainResult(t, engine, "completed", retry.ActionID)
			} else {
				change := workChange(t, engine, "rev-2", map[string]string{"develop": RequirementWorkRedo})
				askAndDecideRequirement(t, engine, "replace", "proceed", change)
				if boundary == "original requirement restored" {
					restore := workChange(t, engine, before.RequirementRevision(), map[string]string{"develop": RequirementWorkRedo})
					askAndDecideRequirement(t, engine, "restore", "proceed", restore)
				}
			}
			event.ID = "late-report"
			if late, err := engine.Submit(event, fixtureObservation{}); err != nil || late.Status != "OBSOLETE_RESULT" {
				t.Fatal("an expired duty retained the original report as current", late, err)
			}
			state := engine.LoadMustSucceed(t).State
			if history := state.ObsoleteResults[action]; len(history) != 1 || !reflect.DeepEqual(history[0], before.RejectedResults[action].Payload) {
				t.Fatal("the late report lost its original identity")
			}
		})
	}
}

func TestNativeTerminationResultStaysWithItsRetiredExecution(t *testing.T) {
	t.Parallel()
	engine, dir, action, material := executionEngine(t)
	operation := claimExecution(t, engine, action, dir, material)
	submitExecution(t, engine, operation, ExecutionStarted, "")
	end := executionFact(operation.Ref, ExecutionEnded, ExecutionFailed)
	end.RequestDigest = operation.RequestDigest
	end.FailureClass = definition.FailureAgentRecoverable
	end.Reason = "The model stopped before reporting a result"
	event, err := NewExecutionObservationEvent(end)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state := engine.LoadMustSucceed(t).State
	native := state.RejectedResults[action].Payload
	retry, ok := state.CurrentAttempt(operation.Ref.Task)
	if !ok || retry.PreviousAction != action || native.PayloadDigest != digestOfCanonical(&end) || native.Execution != operation.Ref {
		t.Fatal("the generated failure lost its original execution or retry")
	}
	late := Event{ID: "late-native-failure", Kind: KindWorkerResult, Result: &native.WorkerResultPayload}
	if replay, err := engine.Submit(late, fixtureObservation{}); err != nil || replay.Status != "OBSOLETE_RESULT" {
		t.Fatal("a native termination became a worker submission on the retry", replay, err)
	}
	if after := engine.LoadMustSucceed(t).State; !reflect.DeepEqual(after.Attempts, state.Attempts) || !reflect.DeepEqual(after.ObsoleteResults[action], WorkerResultHistory{native}) {
		t.Fatal("the late terminal evidence changed the retry or the original payload")
	}
}

func TestRecoverableResultBecomesObsoleteAfterAttemptReplacement(t *testing.T) {
	t.Parallel()
	engine, _, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := engine.Submit(executionStartedEvent(t, engine, "evt-transient-spawn-for-replacement", reviewAction, "agent-review-1"), observedInput); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	transient, err := NewWorkerResultEvent("evt-transient-result-for-replacement", reviewAction, testProvider, OutcomeRuntimeError, "sha256:temporary", definition.FailureTransientEngine)
	claimResultExecutionFixture(t, engine, &transient)
	if err != nil {
		t.Fatalf("transient result event: %v", err)
	}
	original, err := engine.Submit(transient, completedResultObservation(t, engine, &transient, observedInput))
	if err != nil {
		t.Fatalf("transient result: %v", err)
	}
	before := engine.LoadMustSucceed(t)
	retired := before.State.ObsoleteActions[reviewAction]
	replacement := before.State.PendingActions()[retired.ReplacedBy]
	if replacement.ActionID == "" {
		t.Fatal("runtime error did not install replacement")
	}
	if replay, err := engine.Submit(transient, observedInput); err != nil || !reflect.DeepEqual(replay, original) || engine.LoadMustSucceed(t).Revision != before.Revision {
		t.Fatalf("same event replay after replacement = %+v err=%v", replay, err)
	}

	late, err := NewWorkerResultEvent("evt-late-recoverable-result", reviewAction, testProvider, OutcomeRuntimeError, "sha256:temporary", definition.FailureTransientEngine)
	claimResultExecutionFixture(t, engine, &late)
	if err != nil {
		t.Fatalf("late result event: %v", err)
	}
	acceptance, err := engine.Submit(late, completedResultObservation(t, engine, &late, observedInput))
	if err != nil || acceptance.Status != "OBSOLETE_RESULT" {
		t.Fatalf("late result = %+v err=%v", acceptance, err)
	}
	snapshot := engine.LoadMustSucceed(t)
	archived := snapshot.State.ObsoleteResults[reviewAction]
	if len(archived) != 1 || !reflect.DeepEqual(archived[0], workerResultRecord(late.Result)) {
		t.Fatalf("obsolete result lost original evidence: %+v", archived)
	}
	recovery := snapshot.State.RecoveryRecords
	if len(recovery) != len(before.State.RecoveryRecords)+1 {
		t.Fatalf("late result recovery evidence = %+v", recovery)
	}
	last := recovery[len(recovery)-1]
	if last.ActionID != retired.ActionID || last.AttemptID != retired.AttemptID || last.Revision != snapshot.Revision || snapshot.State.PendingActions()[replacement.ActionID] != replacement {
		t.Fatal("late result did not remain bound to the retired attempt")
	}
	late.ID = "evt-late-recoverable-result-repeated"
	repeat, err := engine.Submit(late, observedInput)
	if err != nil || repeat.Status != "OBSOLETE_RESULT" {
		t.Fatalf("archived result replay = %+v err=%v", repeat, err)
	}
	after := engine.LoadMustSucceed(t)
	if !reflect.DeepEqual(after.State.ObsoleteResults[reviewAction], archived) || len(after.State.RecoveryRecords) != len(recovery) || after.State.PendingActions()[replacement.ActionID] != replacement {
		t.Fatal("repeating archived evidence changed the archive or current duty")
	}
	if replay, err := engine.Submit(late, observedInput); err != nil || !reflect.DeepEqual(replay, repeat) || engine.LoadMustSucceed(t).Revision != after.Revision {
		t.Fatalf("recorded archived result replay = %+v err=%v", replay, err)
	}
}

func TestUnknownNativeStartKeepsItsOriginalErrorAndClaim(t *testing.T) {
	e, directory, action, material := executionEngine(t)
	operation := claimExecution(t, e, action, directory, material)
	fact := executionFact(operation.Ref, ExecutionStartUncertain, "")
	fact.RequestDigest, fact.Reference, fact.Reason = operation.RequestDigest, NativeHandle{}, "original creation request lost its acknowledgement"
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil || execution.Observed.Reason != fact.Reason || execution.Termination() != nil || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 {
		t.Fatal("unknown observation was treated as lost", attempt, execution, err)
	}
	if ref, _, err := e.ReserveExecution(action, operation.Parent, fixtureObservation{}); err != nil || ref != operation.Ref {
		t.Fatal("unknown request acquired another writer", ref, err)
	}
}

// TestFreeUserEventRejectedThroughSubmit：越权自由 USER_* 事件在统一
// 接纳面上拒绝且零状态变化（衔接 1b 封闭 kind）。
func TestFreeUserEventRejectedThroughSubmit(t *testing.T) {
	t.Parallel()
	engine, dir, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
		t.Fatalf("issue: %v", err)
	}
	before := stateBytesOf(t, dir)
	rogue := Event{ID: "evt-rogue", Kind: EventKind("USER_FORCE_SEAL")}
	if _, err := engine.Submit(rogue, observedInput); err == nil {
		t.Fatal("free USER_* event accepted")
	} else if code := rejectionCode(t, err); code != CodeUnknownEventKind {
		t.Fatalf("rogue code = %q", code)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("rogue event changed state bytes")
	}
	if _, err := engine.Submit(executionStartedEvent(t, engine, "evt-recv-after-rogue", reviewAction, "agent-1"), observedInput); err != nil {
		t.Fatalf("engine unusable after rogue event: %v", err)
	}
}

// reopenEngineWith 用双 agent fixture 配置在同一状态目录重开引擎（补位
// 签发的重启语义验证）。
func reopenEngineWith(t *testing.T, dir string) *fixtureEngine {
	t.Helper()
	cd, reg := twoAgentFixture(t)
	engine, err := newFixtureEngine(mustStore(t, dir), Config{InternalSteps: fixtureInternalSteps(), Definition: cd, Registry: reg, Capacity: 1})
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	return engine
}

// parallelTailsFixture 构造"产品审标记步＋三个并列无标记尾步"的定义：
// 容量边界测试用（容量小于尾步数）。
func parallelTailsFixture(t *testing.T) (*definition.CompiledDefinition, *definition.Registry) {
	t.Helper()
	reg := definition.NewRegistry()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	must(reg.RegisterHandler("engine.test.prep", definition.RunnerEngineLocal))
	must(reg.RegisterHandler("engine.test.reviewer", definition.RunnerAgentWorker))
	must(reg.RegisterCodec("codec.any.in"))
	must(reg.RegisterCodec("codec.any.out"))
	must(reg.RegisterPredicate(reviewResultPredicate))
	header := func(id string, deps ...string) definition.Header {
		ds := make([]definition.StepID, 0, len(deps))
		for _, d := range deps {
			ds = append(ds, definition.StepID(d))
		}
		return definition.Header{ID: definition.StepID(id), NodeID: "review", Dependencies: ds, DefinitionVersion: testWorkflow.Version}
	}
	io := definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out",
		Postconditions: []definition.PredicateRef{{ID: reviewResultPredicate}}}
	prep, err := definition.NewLocalStep(header("prep.parse"), definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}, definition.LocalSpec{Handler: "engine.test.prep"})
	must(err)
	product, err := definition.NewAgentStep(header("product.review", "prep.parse"), io, definition.AgentSpec{
		Handler: "engine.test.reviewer", Reason: definition.ReasonIndependentReview,
		ReviewSeries: definition.ReviewSeriesProductReview, Timeout: time.Minute,
	})
	must(err)
	steps := []definition.Step{prep, product}
	for _, name := range []string{"tail.a", "tail.b", "tail.c"} {
		step, err := definition.NewAgentStep(header(name, "product.review"), io, definition.AgentSpec{
			Handler: "engine.test.reviewer", Reason: definition.ReasonSemanticJudgment, Timeout: time.Minute,
		})
		must(err)
		steps = append(steps, step)
	}
	cd, err := definition.Compile(&definition.Definition{Version: testWorkflow.Version, EntryNode: "review", Steps: steps}, reg)
	must(err)
	return cd, reg
}

// TestFailedBranchRefillsTheFreedCapacityImmediately：三支并列尾步容量
// 2——一支 FAILED 回执经 RecoveryFail 终态化释放容量的同一提交内，事务
// 收尾立即补签第三支（§8.2.3 释放即补位，无需 Drive）。
func TestFailedBranchRefillsTheFreedCapacityImmediately(t *testing.T) {
	t.Parallel()
	cd, reg := parallelTailsFixture(t)
	engine, _ := reviewEngineCapacity(t, cd, reg, 2)
	observedInput := fixtureObservation{}

	first := issueReady(t, engine)[0]
	submitVerifiedReviewResult(t, engine, "result-refill-product", first, reviewEvidence(review.ProductReview, first, "", "PASS", "clean", nil))
	snap := engine.LoadMustSucceed(t)
	if len(snap.State.PendingActions()) != 2 {
		t.Fatalf("capacity 2 must hold two tail dispatches: %+v", snap.State.PendingActions())
	}
	var victim string
	remaining := map[string]bool{}
	for id, pending := range snap.State.PendingActions() {
		remaining[pending.Step] = true
		victim = id
	}
	submitExecutionRegistration(t, engine, "failed-branch-started", victim)
	failed, err := NewWorkerResultEvent("failed-branch-result", victim, testProvider, OutcomeFail, "sha256:branch-failure", definition.FailureBusinessReject)
	if err != nil {
		t.Fatalf("failed receipt event: %v", err)
	}
	acceptance, err := engine.Submit(failed, completedResultObservation(t, engine, &failed, observedInput))
	if err != nil || acceptance.Status != "ACCEPTED" {
		t.Fatalf("failed receipt = %v %+v", err, acceptance)
	}
	if len(acceptance.Refill) != 1 {
		t.Fatalf("the freed capacity must refill in the same submit: %+v", acceptance)
	}
	snap = engine.LoadMustSucceed(t)
	if len(snap.State.PendingActions()) != 2 {
		t.Fatalf("the third branch was not issued: %+v", snap.State.PendingActions())
	}
	refilled, issued := snap.State.PendingActions()[acceptance.Refill[0]]
	if !issued || remaining[refilled.Step] {
		t.Fatalf("the refilled dispatch must be the third branch: %+v", snap.State.PendingActions())
	}
	if _, err := engine.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
}
