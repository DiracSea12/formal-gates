package app

// Dispatch budgets gate new work while preserving original completion, usage,
// and one-time user dispositions across physical replacement and reopen.

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

// meteredProvider 是暴露 transcript 计量链的宿主 provider。
const meteredProvider = "claude-code"

func writeTokenCap(t *testing.T, root string, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".gates"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gates", "token-cap.json"), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

// completeMeteredDispatch 完成一次派发的宿主侧观察与结果提交（真实 transcript
// 用量经 bridge 记入 cost 投影）。
func completeMeteredDispatch(t *testing.T, d *validationDriver, root, action, agent string, transcriptLines []string, result *workflow.WorkerResultPayload) workflow.Acceptance {
	t.Helper()
	transcript := filepath.Join(root, agent+".jsonl")
	writeTranscript(t, transcript, transcriptLines)
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	bindMeteredSource(t, d.f, operation, transcript)
	d.receipt(action)
	return d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: result})
}

func TestPhysicalReplacementAtReachedTokenCapLandsBudgetAsk(t *testing.T) {
	t.Parallel()
	d, stopped := interruptedAtTokenCap(t)
	before := driverState(t, d)
	if _, err := fixtureExecution(t, d.f, stopped.Material.ActionID); err == nil || !strings.Contains(err.Error(), "GUARD_ALLOWANCE_BLOCKED") {
		t.Fatal("physical replacement crossed the token cap", err)
	}
	d.reopen()
	state := driverState(t, d)
	attempt, _ := state.AttemptForAction(stopped.Material.ActionID)
	original, _ := before.AttemptForAction(stopped.Material.ActionID)
	execution, _ := attempt.CurrentExecution()
	if execution.ID != stopped.Ref.ExecutionID || len(attempt.Executions) != len(original.Executions) || execution.RetiredReason == "" || attempt.ID != original.ID || attempt.BusinessFailures != original.BusinessFailures || state.Guard.UsedRetries != before.Guard.UsedRetries {
		t.Fatal("blocked replacement changed business budget or acquired another Start")
	}
	budgetAsk(d)
}

func interruptedAtTokenCap(t *testing.T) (*validationDriver, workflow.ExecutionOperation) {
	t.Helper()
	d, operation := meteredQAWorker(t)
	transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
	writeTranscript(t, transcript, []string{`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":3}}}`})
	bindMeteredSource(t, d.f, operation, transcript)
	d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	d.drive()
	state := driverState(t, d)
	entry := state.Cost.Dispatches[operation.Ref.ExecutionID]
	if entry.Source != "transcript" || entry.TotalInputTokens+entry.OutputTokens != 21 {
		t.Fatal("original usage did not reach the cap", entry)
	}
	return d, operation
}

func meteredQAWorker(t *testing.T) (*validationDriver, workflow.ExecutionOperation) {
	t.Helper()
	root := t.TempDir()
	writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
	d := plannedValidationDriverAt(t, root, meteredProvider, nil, commandPlan(), "blackbox")
	development, input := planBatchAction(d, "command")
	completeMeteredDispatch(t, d, root, development, "developer", []string{`{"type":"assistant","uuid":"development","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`}, &workflow.WorkerResultPayload{ActionID: development, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "development-result", Validation: &workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"}})
	d.drive()
	action, _ := d.action("engine.qa.design.v6")
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(action)
	return d, operation
}

func TestPreexistingReservationConsumesItsClaimAuthorization(t *testing.T) {
	t.Parallel()
	d, original := meteredQAWorker(t)
	action := original.Material.ActionID
	d.submit(fixtureExecutionFact(t, d.f, original, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	observations, err := d.f.executionSamples(nil)
	if err != nil {
		t.Fatal(err)
	}
	reserved, reservationRevision, err := d.f.engine.ReserveExecution(action, original.Parent, observations)
	if err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(original.Directory, "native-usage.jsonl")
	writeTranscript(t, transcript, []string{`{"type":"assistant","uuid":"late-original","message":{"usage":{"input_tokens":21,"output_tokens":0}}}`})
	bindMeteredSource(t, d.f, original, transcript)
	if _, err := fixtureExecution(t, d.f, action); err == nil || !strings.Contains(err.Error(), "GUARD_ALLOWANCE_BLOCKED") {
		t.Fatal("late original usage did not block the unclaimed reservation", err)
	}
	d.reopen()
	ask := budgetAsk(d)
	if err := submitDecide(d, ask, "continue", "claim the original reservation once"); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	claimed, err := fixtureExecution(t, d.f, action)
	if err != nil || claimed.Ref != reserved {
		t.Fatal("authorized claim replaced its original reservation", claimed, err)
	}
	d.receipt(action)
	state := driverState(t, d)
	_, execution, _ := state.Execution(reserved)
	t.Logf("reservation revision=%d grant revision=%d claim revision=%d", reservationRevision, state.Decisions[ask.RequestID].Revision, execution.ClaimRevision)
	d.submit(fixtureExecutionFact(t, d.f, claimed, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	d.reopen()
	if _, err := fixtureExecution(t, d.f, action); err == nil || !strings.Contains(err.Error(), "GUARD_ALLOWANCE_BLOCKED") {
		t.Fatal("claim after an older reservation did not consume its one authorization", err)
	}
	after := driverState(t, d)
	attempt, _ := after.AttemptForAction(action)
	if attempt.BusinessFailures != 0 || after.Guard.UsedRetries != 0 || len(attempt.Executions) != 2 || after.Cost.Dispatches[original.Ref.ExecutionID].TotalInputTokens != 21 {
		t.Fatal("blocked next start changed the original obligation or cumulative usage")
	}
}

// TestResultSubmissionSurvivesTokenCapRefillBoundary：结果提交的同事务 refill
// 在 cap 边界零签发——观察事实（结果＋精确用量）照常落账，Ask 落地，事务不被
// 边界拒绝（重投必再拒的 wedge 不存在）。
func TestResultSubmissionSurvivesTokenCapRefillBoundary(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
	p := commandPlan()
	base := p.Batches[0]
	p.Batches = nil
	for _, id := range []string{"parser", "command"} {
		b := base
		b.ID = id
		b.Subtasks = []developmentplan.DevelopmentSubtask{{ID: id + "-body", Description: "implement " + id}}
		b.Artifacts = []string{id + ".go"}
		if id == "command" {
			b.DependsOn = []string{"parser"}
		}
		p.Batches = append(p.Batches, b)
	}
	d := plannedValidationDriverAt(t, root, meteredProvider, nil, p, "blackbox")
	first, input := planBatchAction(d, "parser")
	originalAttempt := d.run.Attempts[input.Binding.Task]
	accepted := completeMeteredDispatch(t, d, root, first, "agent-parser", []string{
		`{"type":"assistant","uuid":"u1","message":{"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":3}}}`,
	}, &workflow.WorkerResultPayload{ActionID: first, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "parser-digest", Validation: &workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"}})
	if accepted.Status != "ACCEPTED" {
		t.Fatalf("result at the cap boundary status = %s: %v", accepted.Status, accepted)
	}
	snap, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := actionCost(t, snap.State, first)
	if entry.Source != "transcript" || entry.TotalInputTokens+entry.OutputTokens != 21 {
		t.Fatalf("boundary dropped the observation: cost = %+v", entry)
	}
	// Accepted edits keep their original execution until programmed checks settle.
	record, recorded := snap.State.Results[first]
	if !recorded || record.Outcome != workflow.OutcomePass {
		t.Fatalf("boundary dropped the accepted result: %+v", record)
	}
	if _, staged := snap.State.StagedResults[record.Execution.ExecutionID]; staged {
		t.Fatal("accepted result stayed staged at the boundary")
	}
	if attempt := snap.State.ActiveAttempts()[input.Binding.Task]; attempt.ID != originalAttempt.ID || attempt.ActionID != first {
		t.Fatal("boundary re-issued the original edit execution")
	}
	d.drive()
	snap, err = d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, issued := snap.State.PendingActions()[first]; issued || snap.State.TaskStatusOf(input.Binding.Task) != workflow.TaskTerminal {
		t.Fatal("programmed source checks did not complete and clear the original action")
	}
	checks := map[string]bool{}
	for action, receipt := range snap.State.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" {
			continue
		}
		var evidence workflow.CheckEvidence
		if decodeReceiptEvidence(receipt, &evidence) != nil || evidence.SourceActionID != first {
			continue
		}
		intent := snap.State.ReconciledEffects[action].Intent
		if intent == nil || intent.Adapter == nil {
			t.Fatal("check receipt lost its original approved invocation")
		}
		var params workflow.CheckParameters
		body, _ := json.Marshal(intent.Adapter.Params)
		if json.Unmarshal(body, &params) != nil || receipt.Status != workflow.HostActionStatusExecuted || evidence.ExitCode != 0 || evidence.Error != "" || evidence.SourceIdentity != params.SourceIdentity || evidence.SourceDigest != params.SourceDigest {
			t.Fatal("original check receipt did not prove successful execution on its frozen source")
		}
		for _, approved := range input.Development.Batch.Checks {
			if params.Check == approved {
				checks[approved.ID] = true
			}
		}
	}
	if len(checks) != len(input.Development.Batch.Checks) {
		t.Fatal("original action completed without every approved check receipt")
	}
	for pendingID, pending := range snap.State.PendingActions() {
		if input := snap.State.ValidationInputs(d.f.definition)[pendingID]; input.Development != nil && input.Development.Batch.ID == "command" {
			t.Fatalf("dependent batch issued at the reached cap: %s %+v", pendingID, pending)
		}
	}
	asked := false
	for _, ask := range snap.State.PendingAsks {
		if ask.Validation != nil && ask.Validation.Kind == workflow.KindDispatchBudgetDisposition && !ask.Resolved {
			asked = true
		}
	}
	if !asked {
		t.Fatal("the cap boundary did not land a budget disposition ask")
	}
}

func TestBudgetContinueUnlocksOneBlockedRecoveryOnly(t *testing.T) {
	t.Parallel()
	d, stopped := interruptedAtTokenCap(t)
	action := stopped.Material.ActionID
	if _, err := fixtureExecution(t, d.f, action); err == nil {
		t.Fatal("replacement crossed the reached cap")
	}
	d.reopen()
	ask := budgetAsk(d)
	decision := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "continue", Validation: &workflow.ValidationDecision{Reason: "one bounded physical replacement", Digest: ask.Validation.Digest, StateRevision: d.run.Revision}}}
	accepted := d.submit(decision)
	replacement, err := fixtureExecution(t, d.f, action)
	if err != nil || replacement.Ref.ExecutionID == stopped.Ref.ExecutionID || replacement.Ref.AttemptID != stopped.Ref.AttemptID {
		t.Fatal("continue did not unlock the original unfinished obligation", replacement, err)
	}
	d.receipt(action)
	if repeated := d.submit(decision); !reflect.DeepEqual(repeated, accepted) {
		t.Fatal("continue replay changed its original acceptance")
	}
	d.reopen()
	d.submit(fixtureExecutionFact(t, d.f, replacement, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	if _, err := fixtureExecution(t, d.f, action); err == nil || !strings.Contains(err.Error(), "GUARD_ALLOWANCE_BLOCKED") {
		t.Fatal("one continue unlocked a second physical replacement", err)
	}
	d.reopen()
	next := budgetAsk(d)
	if next.RequestID == ask.RequestID {
		t.Fatal("second boundary reused the consumed authorization")
	}
	state := driverState(t, d)
	attempt, execution, err := state.Execution(replacement.Ref)
	if err != nil || execution.Termination() == nil || attempt.BusinessFailures != 0 || state.Guard.UsedRetries != 0 {
		t.Fatal("physical replacement consumed business budget", attempt, err)
	}
}

func TestDelayedRegistrationRetainsMeteredExecutionIdentity(t *testing.T) {
	t.Parallel()
	for _, resultFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("result-first=%t", resultFirst), func(t *testing.T) {
			d, operation := meteredReview(t)
			action := operation.Material.ActionID
			uncertain := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
			uncertain.Execution.Kind, uncertain.Execution.Reference, uncertain.Execution.Reason = workflow.ExecutionStartUncertain, workflow.NativeHandle{}, "native creation reply was not received"
			d.submit(uncertain)
			transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
			writeTranscript(t, transcript, []string{`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":5,"output_tokens":2,"cache_read_input_tokens":1}}}`})
			bindMeteredSource(t, d.f, operation, transcript)
			result, err := workflow.NewReviewWorkerResultEvent(d.eventID(), action, d.host(), "sha256:result", workflow.ReviewResultEvidence{Action: review.ProductReview, DispatchID: action, RequirementRevision: d.revision, Status: "PASS", Findings: []review.Finding{}})
			if err != nil {
				t.Fatal(err)
			}
			result.Result.Execution = operation.Ref
			var accepted workflow.Acceptance
			if resultFirst {
				accepted = d.submit(result)
				if accepted.Status != "STAGED" {
					t.Fatal("unregistered result acquired authority", accepted)
				}
			}
			d.receipt(action)
			started := driverState(t, d)
			_, registered, _ := started.Execution(operation.Ref)
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			if resultFirst {
				d.submit(ended)
			} else {
				var run Run
				accepted, run, _, err = d.f.submit(result, "", false, *ended.Execution)
				if err != nil {
					t.Fatal(err)
				}
				d.run = run
				if accepted.Status != "ACCEPTED" {
					t.Fatal("registered original result not accepted", accepted)
				}
			}
			state := driverState(t, d)
			entry := state.Cost.Dispatches[operation.Ref.ExecutionID]
			_, execution, _ := state.Execution(operation.Ref)
			if entry.Source != "transcript" || entry.InputCacheMissTokens != 5 || entry.InputCacheHitTokens != 1 || entry.OutputTokens != 2 || !reflect.DeepEqual(execution.Reference, registered.Reference) || state.Results[action].Execution != operation.Ref {
				t.Fatal("late registration lost original usage, handle or result", entry)
			}
			d.reopen()
			if replay := d.submit(result); !reflect.DeepEqual(replay, accepted) {
				t.Fatal("original result replay changed acceptance", replay)
			}
			after := driverState(t, d)
			if !reflect.DeepEqual(after.Cost, state.Cost) || !reflect.DeepEqual(after.Results[action], state.Results[action]) {
				t.Fatal("replay changed original result or usage")
			}
		})
	}
}

func TestTerminalRunRetiresParentDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	const parent = "original-controller"
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Owner: OwnerBinding{Session: parent}, Request: StartRequest{RunID: "terminal-discovery", BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: testReceipt()}, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "ACTIVE" {
		t.Fatalf("run status = %s", run.Status)
	}
	runs, err := f.dependencies.ParentRuns(root, parent, "")
	if err != nil || len(runs) != 1 || runs[0].RunID != run.RunID || runs[0].Err != nil {
		t.Fatalf("active run missing from parent discovery: %v %v", runs, err)
	}
	if run, err = abortVerifiedRun(t, f); err != nil {
		t.Fatal(err)
	}
	if run.Status != "ABORTED" {
		t.Fatalf("run status = %s", run.Status)
	}
	if _, err = f.Drive(); err != nil {
		t.Fatal(err)
	}
	runs, err = f.dependencies.ParentRuns(root, parent, "")
	if err != nil || len(runs) != 0 {
		t.Fatalf("terminal run remains discoverable to original parent: %v %v", runs, err)
	}
}

// submitDecide 提交一条 DECIDE 决定并返回提交错误（判拒断言用：零状态变化由
// 调用方核对账本）。
func submitDecide(d *validationDriver, ask PendingAskFace, choice, reason string) error {
	d.t.Helper()
	_, _, err := d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: workflow.AskOptionID(choice),
		Validation: &workflow.ValidationDecision{Reason: reason, Digest: ask.Validation.Digest, StateRevision: d.run.Revision},
	}})
	return err
}

// budgetAsk 返回当前投影里未决的预算处置 Ask 面。
func budgetAsk(d *validationDriver) PendingAskFace {
	d.t.Helper()
	for _, face := range d.run.PendingAsks {
		if face.Validation != nil && face.Validation.Kind == workflow.KindDispatchBudgetDisposition {
			return face
		}
	}
	d.t.Fatalf("no pending budget disposition ask: %+v", d.run.PendingAsks)
	return PendingAskFace{}
}

func reportModelFailure(d *validationDriver, action string) {
	d.t.Helper()
	d.receipt(action)
	operation, err := fixtureExecution(d.t, d.f, action)
	if err != nil {
		d.t.Fatal(err)
	}
	failed := fixtureExecutionFact(d.t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID()))
	failed.Execution.FailureClass = "AGENT_RECOVERABLE_SEMANTIC_ERROR"
	failed.Execution.Reason = "ModelOutput: tool input is invalid JSON"
	d.submit(failed)
	d.drive()
}

// Recovery of an ended task retains its original unfinished input and does not
// turn an unknown interruption into another model failure.
func TestPhysicalReplacementPreservesPriorBusinessFailures(t *testing.T) {
	t.Parallel()
	for _, used := range []int{0, attemptLimit - 1} {
		t.Run(fmt.Sprintf("prior-failures=%d", used), func(t *testing.T) {
			d := newValidationDriver(t, "blackbox")
			for range used {
				action, _ := d.action("engine.qa.design.v6")
				reportModelFailure(d, action)
			}
			action, input := d.action("engine.qa.design.v6")
			d.receipt(action)
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Fatal(err)
			}
			before := driverState(t, d)
			attempt, _, _ := before.Execution(operation.Ref)
			if attempt.BusinessFailures != used {
				t.Fatal("fixture lost accepted prior business failures", attempt.BusinessFailures)
			}
			unknown := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
			unknown.Execution.Kind, unknown.Execution.Reason = workflow.ExecutionUnobservable, "original writer cannot yet be observed"
			d.submit(unknown)
			d.reopen()
			held, err := fixtureExecution(t, d.f, action)
			if err != nil || held.Ref != operation.Ref {
				t.Fatal("unknown writer was replaced", err)
			}
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID()))
			accepted := d.submit(ended)
			replacement, err := fixtureExecution(t, d.f, action)
			if err != nil || replacement.Ref.ExecutionID == operation.Ref.ExecutionID || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Material != operation.Material {
				t.Fatal("stopped original duty lost frozen input", replacement, err)
			}
			state := driverState(t, d)
			kept, _, _ := state.Execution(replacement.Ref)
			if kept.BusinessFailures != used || kept.MaxAttempts != attemptLimit || kept.ID != attempt.ID || kept.Task != input.Binding.Task || state.Guard.UsedRetries != before.Guard.UsedRetries {
				t.Fatal("physical replacement changed the business budget", kept)
			}
			d.reopen()
			if repeated := d.submit(ended); !reflect.DeepEqual(repeated, accepted) {
				t.Fatal("original stop replay changed acceptance")
			}
			after := driverState(t, d)
			if len(after.Attempts) != len(state.Attempts) || len(after.Attempts[kept.ID].Executions) != len(kept.Executions) {
				t.Fatal("reopen or repeated stop created another attempt/execution")
			}
		})
	}
}

// The judgment of exhausted work and the token continuation can be decided in
// either order. Only the judgment extends the task policy, once each time.
func TestJudgedRetryIsIndependentOfTokenContinuation(t *testing.T) {
	t.Parallel()
	for _, tokenFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("token-first=%t", tokenFirst), func(t *testing.T) {
			root := t.TempDir()
			writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
			d := plannedValidationDriverAt(t, root, meteredProvider, nil, commandPlan(), "blackbox")
			action, input := planBatchAction(d, "command")
			completeMeteredDispatch(t, d, root, action, "development", []string{`{"type":"assistant","uuid":"zero","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`}, &workflow.WorkerResultPayload{ActionID: action, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "development-result", Validation: &workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"}})
			d.drive()
			var task workflow.TaskKey
			for used := 1; used <= attemptLimit; used++ {
				action, input = d.action("engine.qa.design.v6")
				task = input.Binding.Task
				operation, err := fixtureExecution(t, d.f, action)
				if err != nil {
					t.Fatal(err)
				}
				transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
				tokens := 0
				if used == attemptLimit {
					tokens = 21
				}
				writeTranscript(t, transcript, []string{fmt.Sprintf(`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":%d,"output_tokens":0}}}`, tokens)})
				bindMeteredSource(t, d.f, operation, transcript)
				reportModelFailure(d, action)
			}
			for _, kind := range []bool{tokenFirst, !tokenFirst} {
				if !kind {
					sendBackStoppedWork(d)
					continue
				}
				ask, choice := budgetAsk(d), "continue"
				decision := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: workflow.AskOptionID(choice), Validation: &workflow.ValidationDecision{Reason: "one bounded authorization", Digest: ask.Validation.Digest, StateRevision: d.run.Revision}}}
				accepted := d.submit(decision)
				d.reopen()
				if repeated := d.submit(decision); !reflect.DeepEqual(repeated, accepted) {
					t.Fatal("authorization replay changed original acceptance")
				}
			}
			d.drive()
			replacement, _ := d.action("engine.qa.design.v6")
			d.receipt(replacement)
			state := driverState(t, d)
			attempt, _ := state.AttemptForAction(replacement)
			if attempt.Task != task || attempt.MaxAttempts != attemptLimit+1 || attempt.BusinessFailures != attemptLimit {
				t.Fatal("token continuation changed the single business extension", attempt)
			}
			reportModelFailure(d, replacement)
			if works := stoppedWorks(d); len(works) != 1 || works[0].Stopped.Failures != attemptLimit+1 {
				t.Fatal("the additional attempt was not judged again", works)
			}
		})
	}
}

func TestTokenContinuationClaimsEveryTaskInItsReadyBatch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
	d := plannedValidationDriverAt(t, root, meteredProvider, nil, commandPlan(), "blackbox")
	var tasks []workflow.TaskKey
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.qa.design.v6" || input.Development != nil {
			tasks = append(tasks, input.Binding.Task)
		}
	}
	if len(tasks) != 2 {
		t.Fatal("confirmed parallel development and QA obligations were not issued", tasks)
	}
	for index, task := range tasks {
		for failure := 1; failure <= attemptLimit; failure++ {
			state := driverState(t, d)
			attempt := state.ActiveAttempts()[task]
			operation, err := fixtureExecution(t, d.f, attempt.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			tokens := 0
			if index == len(tasks)-1 && failure == attemptLimit {
				tokens = 21
			}
			transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
			writeTranscript(t, transcript, []string{fmt.Sprintf(`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":%d,"output_tokens":0}}}`, tokens)})
			bindMeteredSource(t, d.f, operation, transcript)
			reportModelFailure(d, attempt.ActionID)
		}
	}
	if works := stoppedWorks(d); len(works) != len(tasks) {
		t.Fatal("one judgment does not list all exhausted work", works)
	}
	sendBackStoppedWork(d)
	if err := submitDecide(d, budgetAsk(d), "continue", "release the current ready batch once"); err != nil {
		t.Fatal(err)
	}
	d.drive()
	state := driverState(t, d)
	var issuedRevision uint64
	var operations []workflow.ExecutionOperation
	for _, task := range tasks {
		attempt := state.ActiveAttempts()[task]
		revision := state.DispatchIssueRevisions[attempt.ActionID]
		if revision == 0 || issuedRevision != 0 && revision != issuedRevision {
			t.Fatal("ready obligations did not share their authorized issuance", issuedRevision, revision)
		}
		issuedRevision = revision
		operation, err := fixtureExecution(t, d.f, attempt.ActionID)
		if err != nil {
			t.Fatal("authorized batch could not claim every task", task, err)
		}
		d.receipt(attempt.ActionID)
		operations = append(operations, operation)
		d.reopen()
	}
	for _, operation := range operations {
		d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	}
	d.reopen()
	for _, operation := range operations {
		if _, err := fixtureExecution(t, d.f, operation.Material.ActionID); err == nil || !strings.Contains(err.Error(), "GUARD_ALLOWANCE_BLOCKED") {
			t.Fatal("spent batch authorization admitted another physical start", err)
		}
		attempt, _, _ := driverState(t, d).Execution(operation.Ref)
		if attempt.BusinessFailures != attemptLimit || attempt.MaxAttempts != attemptLimit+1 || len(attempt.Executions) != 1 {
			t.Fatal("physical boundary changed the original business extension", attempt)
		}
	}
}

// TestOwnerOverlapMarksBothRunsUnavailable：owner 区间重叠是双边持久事实——后
// 启动 run 经协议幂等入口把重叠补写进先启动 run 的 owner 投影，
// 双方终态都记 UNAVAILABLE 零数字。
func TestOwnerOverlapMarksBothRunsUnavailable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	verifiedStartFixture(t, root)
	transcript := filepath.Join(root, "shared.jsonl")
	writeTranscript(t, transcript, []string{`{"type":"assistant","uuid":"base","message":{"id":"msg-base","usage":{"input_tokens":9,"output_tokens":4}}}`})
	start := func(id string) *Application {
		preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		f, _, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Owner: OwnerBinding{Transcript: transcript, Provider: meteredProvider}, Request: StartRequest{RunID: id, BaseSnapshot: testkit.FrozenSnapshot, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	first := start("first")
	second := start("second")
	writeTranscript(t, transcript, []string{
		`{"type":"assistant","uuid":"base","message":{"id":"msg-base","usage":{"input_tokens":9,"output_tokens":4}}}`,
		`{"type":"assistant","uuid":"during-both","message":{"id":"msg-during-both","usage":{"input_tokens":15,"output_tokens":8}}}`,
	})
	// second 先终态：自身检测＝UNAVAILABLE。
	secondRun, err := abortVerifiedRun(t, second)
	if err != nil {
		t.Fatal(err)
	}
	if secondRun.Status != "ABORTED" || secondRun.Cost == nil || secondRun.Cost.Owner == nil || secondRun.Cost.Owner.Source != "unavailable" || secondRun.Cost.Owner.TotalInputTokens != 0 {
		t.Fatalf("second owner interval = %+v, want UNAVAILABLE with zero numbers", secondRun.Cost.Owner)
	}
	// first 后终态：重叠事实由 second 启动时经协议入口补写，不得报精确区间。
	firstRun, err := abortVerifiedRun(t, first)
	if err != nil {
		t.Fatal(err)
	}
	if firstRun.Cost.Owner == nil || firstRun.Cost.Owner.Source != "unavailable" || firstRun.Cost.Owner.TotalInputTokens != 0 || firstRun.Cost.Owner.OutputTokens != 0 {
		t.Fatalf("first owner interval = %+v, want UNAVAILABLE with zero numbers", firstRun.Cost.Owner)
	}
	// first 终态的 UNAVAILABLE 即 peer 侧持久事实的证明：其启动布尔已定，
	// 只有 second 启动时经协议入口补写的 Overlapped 能改变终态报告。
}

// TestUnreliableUsageMarksCapUnavailableAndKeepsIssuing：存在不可计量派发（未
// 知用量）且已知总量未达 cap——cap 状态诚实 UNAVAILABLE，闸不拦截（已知总量
// 未达下界），后续治理派发照常签出。
func TestUnreliableUsageMarksCapUnavailableAndKeepsIssuing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":100}`)
	p := commandPlan()
	base := p.Batches[0]
	p.Batches = nil
	for _, id := range []string{"parser", "command"} {
		b := base
		b.ID = id
		b.Subtasks = []developmentplan.DevelopmentSubtask{{ID: id + "-body", Description: "implement " + id}}
		b.Artifacts = []string{id + ".go"}
		if id == "command" {
			b.DependsOn = []string{"parser"}
		}
		p.Batches = append(p.Batches, b)
	}
	d := plannedValidationDriverAt(t, root, meteredProvider, nil, p, "blackbox")
	first, input := planBatchAction(d, "parser")
	operation, err := fixtureExecution(t, d.f, first)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(first)
	garbage := filepath.Join(operation.Directory, "native-usage.jsonl")
	writeTranscript(t, garbage, []string{"not a transcript line"})
	bindMeteredSource(t, d.f, operation, garbage)
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: first, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "parser-digest", Validation: &workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"}}})
	if d.run.GuardBudget == nil || d.run.GuardBudget.TokenCapStatus != workflow.TokenCapUnavailable {
		t.Fatalf("unreliable usage advertised cap = %+v", d.run.GuardBudget)
	}
	if got := actionCost(t, driverState(t, d), first).Source; got != "unavailable" {
		t.Fatalf("precondition: parser dispatch source = %s", got)
	}
	// 已知总量（0）未达 cap：闸不拦截，依赖批次照常签出。
	d.drive()
	commandID, _ := planBatchAction(d, "command")
	if commandID == "" || commandID == first {
		t.Fatalf("dependent batch not issued although the known total was below the cap: %q", commandID)
	}
}

// TestKnownTotalAtCapStillGatesWhenUsageUnreliable：存在不可计量派发且已知总
// 量已达 cap——状态 UNAVAILABLE（余量不可信），但闸保持已知总量下界语义：已
// 知量达上限仍零签发＋落预算处置 Ask（未知用量只会更多）。
func TestKnownTotalAtCapStillGatesWhenUsageUnreliable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTokenCap(t, root, `{"engineDispatchMaxTotalTokens":21}`)
	plan := commandPlan()
	base := plan.Batches[0]
	plan.Batches = nil
	for _, id := range []string{"independent", "parser", "command"} {
		batch := base
		batch.ID = id
		batch.Artifacts = []string{id + ".go"}
		batch.Subtasks = []developmentplan.DevelopmentSubtask{{ID: id + "-body", Description: "implement " + id}}
		if id == "command" {
			batch.DependsOn = []string{"parser"}
		}
		plan.Batches = append(plan.Batches, batch)
	}
	d := plannedValidationDriverAt(t, root, meteredProvider, nil, plan, "blackbox")
	unknown, input := planBatchAction(d, "independent")
	completeMeteredDispatch(t, d, root, unknown, "unavailable-worker", []string{"not a transcript line"}, &workflow.WorkerResultPayload{ActionID: unknown, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "independent-result", Validation: &workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"}})
	d.drive()
	first, input := planBatchAction(d, "parser")
	completeMeteredDispatch(t, d, root, first, "known-worker", []string{`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":3}}}`}, &workflow.WorkerResultPayload{ActionID: first, Provider: d.host(), Outcome: workflow.OutcomePass, PayloadDigest: "parser-result", Validation: &workflow.ValidationResult{Binding: input.Binding, Development: batchEvidence(input), Status: "PASS"}})
	d.drive()
	state := driverState(t, d)
	entry := actionCost(t, state, first)
	if actionCost(t, state, unknown).Source != "unavailable" || entry.Source != "transcript" || entry.TotalInputTokens+entry.OutputTokens != 21 || state.Guard.TokenCapStatus != workflow.TokenCapUnavailable {
		t.Fatal("known lower bound or unavailable usage changed", state.Guard, entry)
	}
	for action, input := range state.ValidationInputs(d.f.definition) {
		if input.Development != nil && input.Development.Batch.ID == "command" {
			t.Fatal("dependent batch issued above the known token lower bound", action)
		}
	}
	budgetAsk(d)
}

func TestStagedNativeCostObservationSettlesThroughDrive(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, source := range []string{"PENDING", "READY", "UNAVAILABLE", "READY_BARRIER"} {
		t.Run(source, func(t *testing.T) {
			d, operation := meteredReview(t)
			action := operation.Material.ActionID
			d.receipt(action)
			result, err := workflow.NewReviewWorkerResultEvent(d.eventID(), action, d.host(), "sha256:result", workflow.ReviewResultEvidence{Action: review.ProductReview, DispatchID: action, RequirementRevision: d.revision, Status: "PASS", Findings: []review.Finding{}})
			if err != nil {
				t.Fatal(err)
			}
			result.Result.Execution = operation.Ref
			accepted := d.submit(result)
			if accepted.Status != "STAGED" {
				t.Fatal("live writer's final result was not held", accepted)
			}
			before := driverState(t, d)
			if source == "PENDING" {
				d.drive()
				d.reopen()
				d.drive()
				after := driverState(t, d)
				if !reflect.DeepEqual(before.Cost, after.Cost) || !reflect.DeepEqual(before.Results, after.Results) || !reflect.DeepEqual(before.StagedResults, after.StagedResults) {
					t.Fatal("pending source changed accepted facts")
				}
				return
			}
			if source == "READY_BARRIER" {
				request, err := workflow.NewRequirementRequestEvent("source-barrier", workflow.RequirementDecisionPackage{CandidateRevision: "sha256:new-document", DeltaDigest: "sha256:clarification", ImpactDigest: "sha256:preserved", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
				if err != nil {
					t.Fatal(err)
				}
				d.submit(request)
			}
			if source != "UNAVAILABLE" {
				transcript := filepath.Join(operation.Directory, "native-usage.jsonl")
				writeTranscript(t, transcript, []string{`{"type":"assistant","uuid":"original","message":{"usage":{"input_tokens":5,"output_tokens":2,"cache_read_input_tokens":1}}}`})
				bindMeteredSource(t, d.f, operation, transcript)
			}
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
			d.drive()
			state := driverState(t, d)
			if source == "READY_BARRIER" {
				if state.Results[action].Outcome != "" || state.StagedResults[operation.Ref.ExecutionID].PayloadDigest != "sha256:result" || state.ReviewSeries.ProductReview.Completed() != 0 {
					t.Fatal("original source crossed requirement barrier")
				}
				token, err := d.f.engine.Freshness("source-barrier")
				if err != nil {
					t.Fatal(err)
				}
				decision, err := workflow.NewDecideEvent("source-barrier-decision", "source-barrier", token, "abort")
				if err != nil {
					t.Fatal(err)
				}
				d.submit(decision)
				state = driverState(t, d)
			}
			record := state.Results[action]
			if record.Outcome != workflow.OutcomePass || record.PayloadDigest != "sha256:result" || record.Execution != operation.Ref {
				t.Fatal("ready original result not admitted", record)
			}
			entry := state.Cost.Dispatches[operation.Ref.ExecutionID]
			if source == "UNAVAILABLE" {
				if entry.Source != "unavailable" || entry.Reason == "" || entry.TotalInputTokens != 0 || entry.OutputTokens != 0 {
					t.Fatal("missing source fabricated consumption", entry)
				}
			} else if entry.Source != "transcript" || entry.InputCacheMissTokens != 5 || entry.InputCacheHitTokens != 1 || entry.OutputTokens != 2 {
				t.Fatal("original consumption changed", entry)
			}
			d.reopen()
			d.drive()
			if replay := d.submit(result); !reflect.DeepEqual(replay, accepted) {
				t.Fatal("original staged acceptance changed on replay", replay)
			}
			after := driverState(t, d)
			if !reflect.DeepEqual(state.Cost, after.Cost) || !reflect.DeepEqual(state.Results[action], after.Results[action]) {
				t.Fatal("reopen/replay recounted original result or usage")
			}
		})
	}
}

func TestDelayedRegistrationKeepsOriginalWriterUntilTermination(t *testing.T) {
	t.Parallel()
	d, operation := meteredReview(t)
	action := operation.Material.ActionID
	uncertain := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
	uncertain.Execution.Kind, uncertain.Execution.Reference, uncertain.Execution.Reason = workflow.ExecutionStartUncertain, workflow.NativeHandle{}, "original creation reply unavailable"
	d.submit(uncertain)
	d.receipt(action)
	before := driverState(t, d)
	original, registered, _ := before.Execution(operation.Ref)
	unknown := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
	unknown.Execution.Kind, unknown.Execution.Reason = workflow.ExecutionUnobservable, "original registered child cannot yet be observed"
	d.submit(unknown)
	d.reopen()
	held, err := fixtureExecution(t, d.f, action)
	if err != nil || held.Ref != operation.Ref || held.Kind != workflow.ExecutionObserve {
		t.Fatal("unknown original child was replaced", held, err)
	}
	d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
	replacement, err := fixtureExecution(t, d.f, action)
	if err != nil || replacement.Ref.ExecutionID == operation.Ref.ExecutionID || replacement.Ref.AttemptID != operation.Ref.AttemptID || replacement.Material != operation.Material {
		t.Fatal("proved termination lost its original obligation", replacement, err)
	}
	d.receipt(action)
	state := driverState(t, d)
	attempt, old, err := state.Execution(operation.Ref)
	if err != nil || !reflect.DeepEqual(old.Reference, registered.Reference) || old.Termination() == nil || attempt.BusinessFailures != original.BusinessFailures {
		t.Fatal("replacement rewrote original identity or failure budget", err)
	}
	if _, err := state.WorkerExecutionIdentity(operation.Ref, d.f.definition); err == nil {
		t.Fatal("retired writer retained current qualification")
	}
	if _, err := state.WorkerExecutionIdentity(replacement.Ref, d.f.definition); err != nil {
		t.Fatal("registered replacement lacks current qualification", err)
	}
}
