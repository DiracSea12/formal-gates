package app

import (
	"formal-gates/internal/engine/testkit"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

// plannedThreeBatchDriver 构造三批确认计划（parser 独立、command 依赖
// parser、independent 独立）的验证管线 run。
func plannedThreeBatchDriver(t *testing.T, gates ...string) *validationDriver {
	t.Helper()
	p := commandPlan()
	base := p.Batches[0]
	p.Batches = nil
	for _, id := range []string{"parser", "command", "independent"} {
		b := base
		b.ID = id
		b.Subtasks = []plan.DevelopmentSubtask{{ID: id + "-body", Description: "implement " + id}}
		b.Artifacts = []string{id + ".go"}
		if id == "command" {
			b.DependsOn = []string{"parser"}
		}
		p.Batches = append(p.Batches, b)
	}
	return plannedValidationDriver(t, nil, p, gates...)
}

// TestGuardAuthorizedSetCountsConfirmedDependentBatchesStably：已确认授权全集
// 立即覆盖全部批次（依赖未 Ready 同样计数）与 QA 设计槽，完成前驱后 basis
// digest 不随签发进度漂移（额度事实源＝确认计划，非已签发事实）。
func TestGuardAuthorizedSetCountsConfirmedDependentBatchesStably(t *testing.T) {
	t.Parallel()
	d := plannedThreeBatchDriver(t, "blackbox")
	if d.run.GuardBudget == nil {
		t.Fatal("guard envelope is not engaged for the confirmed plan")
	}
	before := *d.run.GuardBudget
	if before.RequestAllowance != 4 {
		t.Fatalf("authorized set = %d slots, want 3 batches + QA design slot = 4", before.RequestAllowance)
	}
	independent, independentInput := planBatchAction(d, "independent")
	d.business(independent, workflow.ValidationResult{Binding: independentInput.Binding, Development: batchEvidence(independentInput), Status: "PASS"})
	// 串行单元共用 run 开发工作区：parser 在 independent 完成后签发，
	// command 等待 parser。
	id, input := planBatchAction(d, "parser")
	prerequisite := *d.run.GuardBudget
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"})
	d.drive()
	after := *d.run.GuardBudget
	if after.RequestAllowance != before.RequestAllowance || after.BudgetBasisDigest != before.BudgetBasisDigest {
		t.Fatalf("confirmed-plan basis drifted after completing a prerequisite: %+v -> %+v", before, after)
	}
	if after.UsedRequests != prerequisite.UsedRequests+1 {
		t.Fatalf("issuing the dependent batch must consume a request slot: %d -> %d", prerequisite.UsedRequests, after.UsedRequests)
	}
}

// Business failures consume the finite task policy; physical retries do not.
func TestExhaustedBusinessBudgetIsJudgedEachTime(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	var original workflow.Attempt
	for failure := 1; failure <= attemptLimit; failure++ {
		action, _ := d.action("engine.qa.design.v6")
		original, _ = driverState(t, d).AttemptForAction(action)
		reportModelFailure(d, action)
		ended, _ := driverState(t, d).AttemptForAction(action)
		if ended.BusinessFailures != failure || ended.MaxAttempts != attemptLimit {
			t.Fatal("business failure budget lost its original facts", ended)
		}
		d.reopen()
	}
	if stopped := awaitStoppedWork(d).Stopped; stopped.Failures != attemptLimit || stopped.BlockingFact != "" {
		t.Fatal("the exhausted work is not what is judged", stopped)
	}
	sendBackStoppedWork(d)
	action, _ := d.action("engine.qa.design.v6")
	next, _ := driverState(t, d).AttemptForAction(action)
	if next.ID == original.ID || next.Task != original.Task || next.BusinessFailures != attemptLimit || next.MaxAttempts != attemptLimit+1 {
		t.Fatal("single retry changed original task or failure count", next)
	}
	d.receipt(action)
	if registered, _ := driverState(t, d).AttemptForAction(action); registered.BusinessFailures != attemptLimit {
		t.Fatal("registration consumed a business failure")
	}
	reportModelFailure(d, action)
	if stopped := awaitStoppedWork(d).Stopped; stopped.Failures != attemptLimit+1 {
		t.Fatal("the additional attempt was not judged again", stopped)
	}
}

func writeTranscript(t *testing.T, path string, lines []string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCostPublicChainHoldsPendingThenRecordsExactUsage(t *testing.T) {
	t.Parallel()
	d, operation := meteredReview(t)
	action := operation.Material.ActionID
	d.receipt(action)
	samples, err := d.f.executionSamples(nil)
	if err != nil {
		t.Fatal(err)
	}
	for ref, source := range samples.Costs {
		if ref.Execution == operation.Ref && source.State != workflow.CostSourcePending {
			t.Fatal("live original writer's cost was prematurely settled", source)
		}
	}
	result, err := testkit.NewReviewWorkerResultEvent(d.eventID(), action, d.host(), "sha256:result", workflow.ReviewResultEvidence{Action: review.ProductReview, DispatchID: action, RequirementRevision: d.revision, Status: "PASS", Findings: []review.Finding{}})
	if err != nil {
		t.Fatal(err)
	}
	result.Result.Execution = operation.Ref
	if accepted := d.submit(result); accepted.Status != "STAGED" {
		t.Fatal("live writer's final result was not held", accepted)
	}
	transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
	writeTranscript(t, transcript, []string{`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":3}}}`})
	bindMeteredSource(t, d.f, operation, transcript)
	d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	d.drive()
	state := driverState(t, d)
	entry := state.Cost.Dispatches[operation.Ref.ExecutionID]
	if state.Results[action].Outcome != workflow.OutcomePass || entry.Source != "transcript" || entry.InputCacheMissTokens != 11 || entry.InputCacheHitTokens != 3 || entry.OutputTokens != 7 {
		t.Fatal("public completion lost original result or exact usage", entry)
	}
}

// TestOwnerBaselineAndTerminalDelta：来源稳定的 owner 在 start 取基线、终态量
// 差值（不含启动前历史）；重复终态处理幂等不重复累计。
func TestOwnerBaselineAndTerminalDelta(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	transcript := filepath.Join(root, "owner.jsonl")
	writeTranscript(t, transcript, []string{
		`{"type":"assistant","uuid":"base-1","message":{"id":"msg-base-1","usage":{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":10}}}`,
	})
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Owner: OwnerBinding{Transcript: transcript, Provider: "claude-code"}, Request: StartRequest{RunID: "owner-run", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt()}, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "ACTIVE" {
		t.Fatalf("run status = %s", run.Status)
	}
	writeTranscript(t, transcript, []string{
		`{"type":"assistant","uuid":"base-1","message":{"id":"msg-base-1","usage":{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":10}}}`,
		`{"type":"assistant","uuid":"delta-1","message":{"id":"msg-delta-1","usage":{"input_tokens":5,"output_tokens":2,"cache_read_input_tokens":1}}}`,
	})
	driver := &validationDriver{t: t, f: f, run: run}
	abortRun(t, driver)
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "ABORTED" {
		t.Fatalf("run status = %s", run.Status)
	}
	owner := run.Cost.Owner
	if owner == nil || owner.Source != "transcript" {
		t.Fatalf("owner delta = %+v, want precise transcript source", owner)
	}
	if owner.InputCacheMissTokens != 5 || owner.InputCacheHitTokens != 1 || owner.OutputTokens != 2 || owner.TotalInputTokens != 6 {
		t.Fatalf("owner delta counted pre-start history: %+v", owner)
	}
	first, err := f.readSummary()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Drive(); err != nil {
		t.Fatal(err)
	}
	second, err := f.readSummary()
	if err != nil {
		t.Fatal(err)
	}
	firstCost, secondCost := first.Termination.Cost, second.Termination.Cost
	if firstCost.Owner == nil || secondCost.Owner == nil || *firstCost.Owner != *secondCost.Owner {
		t.Fatalf("terminal owner recording is not idempotent: %+v vs %+v", firstCost.Owner, secondCost.Owner)
	}
}

// TestOwnerMissingBaselineMarksUnavailable：基线来源缺失（owner transcript
// 不存在）＝UNAVAILABLE 零数字，不写估算；同 transcript 重叠的双边事实由
// dispatch_budget_boundary_test 的 TestOwnerOverlapMarksBothRunsUnavailable 覆盖。
func TestOwnerMissingBaselineMarksUnavailable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Owner: OwnerBinding{Transcript: filepath.Join(root, "missing.jsonl"), Provider: "claude-code"}, Request: StartRequest{RunID: "owner-missing", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt()}, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatal(err)
	}
	driver := &validationDriver{t: t, f: f, run: run}
	abortRun(t, driver)
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if run.Cost.Owner == nil || run.Cost.Owner.Source != "unavailable" || run.Cost.Owner.TotalInputTokens != 0 {
		t.Fatalf("missing-baseline owner interval = %+v, want UNAVAILABLE with zero numbers", run.Cost.Owner)
	}
}

// TestTokenCapConfigurationStates：无配置＝UNAVAILABLE；非法配置＝明确报错；
// 有配置且达到＝治理派发零签发＋DISPATCH_BUDGET_DISPOSITION Ask，
// 「continue」一次授权解锁一个 Ready batch 后重新拦截（不累积）。
func TestTokenCapConfigurationStates(t *testing.T) {
	t.Parallel()
	t.Run("unavailable without config", func(t *testing.T) {
		d := plannedValidationDriverAt(t, t.TempDir(), fixtureProvider, nil, commandPlan(), "blackbox")
		if d.run.GuardBudget == nil || d.run.GuardBudget.TokenCapStatus != workflow.TokenCapUnavailable {
			t.Fatalf("token cap = %+v without configuration", d.run.GuardBudget)
		}
	})

	t.Run("invalid config is a clear start error", func(t *testing.T) {
		root := t.TempDir()
		writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":-3}`)
		_, _, err := testDependencies().Start(StartOptions{Root: root, Request: StartRequest{RunID: "bad-cap", DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt()}, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)})
		if err == nil || !strings.Contains(err.Error(), "token-cap.json") {
			t.Fatalf("invalid cap config error = %v", err)
		}
	})

	t.Run("reached cap blocks governed dispatch and one continue unlocks once", func(t *testing.T) {
		root := t.TempDir()
		// 原 transcript 的已知总量达到配置上限；未知用量不作零费用承诺。

		writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
		d := plannedValidationDriverAt(t, root, meteredProvider, nil, commandPlan(), "blackbox")
		action, input := planBatchAction(d, "command")
		completeMeteredDispatch(t, d, root, action, "original-worker", []string{`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":3}}}`}, &workflow.WorkerResultPayload{ActionID: action, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "development-result", Validation: &workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"}})
		d.drive()

		if d.run.GuardBudget == nil || d.run.GuardBudget.TokenCapStatus != workflow.TokenCapExceeded {
			t.Fatalf("reached cap status = %+v", d.run.GuardBudget)
		}
		for action := range d.run.ValidationInputs {
			if _, err := fixtureExecution(t, d.f, action); err == nil || !strings.Contains(err.Error(), "GUARD_ALLOWANCE_BLOCKED") {
				t.Fatal("reached cap allowed a native start", err)
			}
		}
		d.reopen()

		var ask PendingAskFace
		for _, face := range d.run.PendingAsks {
			if face.Validation != nil && face.Validation.Kind == workflow.KindDispatchBudgetDisposition {
				ask = face
			}
		}
		if ask.RequestID == "" {
			t.Fatal("reached cap did not land a budget disposition ask")
		}
		d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
			Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "continue",
			Validation: &workflow.ValidationDecision{Reason: "one bounded batch continues", Digest: ask.Validation.Digest, StateRevision: d.run.Revision},
		}})
		if len(d.run.ValidationInputs) == 0 {
			t.Fatal("continue authorization unlocked no governed dispatch")
		}
		ready, _ := d.action("engine.qa.design.v6")
		if _, err := fixtureExecution(t, d.f, ready); err != nil {
			t.Fatal("authorized ready work could not claim its native start", err)
		}

		snap, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		issued := len(snap.State.PendingActions())
		d.drive()
		snap, err = d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.State.PendingActions()) > issued {
			t.Fatal("one-time continue authorization unlocked more than one batch")
		}
	})
}
