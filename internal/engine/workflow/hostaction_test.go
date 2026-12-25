package workflow

import (
	"bytes"
	"reflect"
	"slices"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

// opTransport 是 checked-in 定义注册的唯一 host adapter operation。
const opTransport = "op.fan.transport"

// prepareHostIntentForReceipt persists adapter protocol input for receipt tests.
func prepareHostIntentForReceipt(t *testing.T, engine *fixtureEngine, operation definition.OperationID, params any, correlation string, input fixtureObservation) (HostActionIntent, uint64, error) {
	t.Helper()
	revision, state, err := engine.load()
	if err != nil {
		return HostActionIntent{}, 0, err
	}
	intent, err := engine.prepareAdapterIntent(state, revision+1, operation, params, correlation)
	if err != nil {
		return HostActionIntent{}, 0, err
	}
	state.PendingHostActions[intent.ActionID] = intent
	committed, err := engine.seedState(state, revision, input)
	if err != nil {
		return HostActionIntent{}, 0, err
	}
	return intent, committed, nil
}

// hostReceipt 构造与 intent 精确匹配的 EXECUTED 回执事件。
func hostReceipt(t *testing.T, id EventID, intent HostActionIntent) Event {
	t.Helper()
	if intent.Adapter == nil {
		t.Fatal("hostReceipt requires adapter intent")
	}
	ev, err := NewAdapterHostActionReceiptEvent(id, intent.ActionID, intent.Adapter.Operation,
		testProvider, "corr-1", intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{})
	if err != nil {
		t.Fatalf("host action receipt event: %v", err)
	}
	return ev
}

func unknownHostReceipt(t *testing.T, id EventID, intent HostActionIntent) Event {
	t.Helper()
	if intent.Adapter == nil {
		t.Fatal("unknownHostReceipt requires adapter intent")
	}
	ev, err := NewAdapterHostActionReceiptEvent(id, intent.ActionID, intent.Adapter.Operation,
		testProvider, "corr-unknown", intent.PayloadDigest, HostActionStatusUnknown, "", "", map[string]any{})
	if err != nil {
		t.Fatalf("unknown host action receipt event: %v", err)
	}
	return ev
}

// TestHostActionIntentPersistedBeforeExecute：intent 先持久化（pending
// 落账、含参数 digest），回执接纳后 intent 清账、回执留档。
func TestHostActionIntentPersistedBeforeExecute(t *testing.T) {
	t.Parallel()
	engine, _, _, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	params := map[string]any{"stage": "fan.slice", "generation": float64(2)}
	intent, revision, err := prepareHostIntentForReceipt(t, engine, opTransport, params, "", observedInput)
	if err != nil {
		t.Fatalf("execute host action: %v", err)
	}
	if revision != 2 || intent.ActionID != "hact:"+string(HostActionExecuteAdapterOperation)+":2" {
		t.Fatalf("intent = %+v revision = %d", intent, revision)
	}
	if intent.Operation != HostActionExecuteAdapterOperation || intent.Adapter == nil || intent.PayloadDigest == "" || !reflect.DeepEqual(intent.Adapter.Params, params) {
		t.Fatalf("intent params/digest = %+v", intent)
	}
	snap := engine.LoadMustSucceed(t)
	if _, ok := snap.State.PendingHostActions[intent.ActionID]; !ok {
		t.Fatal("intent not persisted before host execution")
	}

	acceptance, err := engine.Submit(hostReceipt(t, "evt-hr-1", intent), observedInput)
	if err != nil {
		t.Fatalf("receipt: %v", err)
	}
	if acceptance.Status != "ACCEPTED" || acceptance.ActionID != intent.ActionID {
		t.Fatalf("acceptance = %+v", acceptance)
	}
	snap2 := engine.LoadMustSucceed(t)
	if _, settled := snap2.State.PendingHostActions[intent.ActionID]; settled {
		t.Fatal("intent not cleared after receipt admission")
	}
	recorded, ok := snap2.State.HostActionReceipts[intent.ActionID]
	if !ok || recorded.Operation != HostActionExecuteAdapterOperation || recorded.AdapterOperation != opTransport || recorded.Status != HostActionStatusExecuted {
		t.Fatalf("recorded receipt = %+v ok=%v", recorded, ok)
	}

	// 逐字节重发（新事件 ID）：不重复 receipt 效果，但占用新事件 ID。
	dup, err := engine.Submit(hostReceipt(t, "evt-hr-1bis", intent), observedInput)
	if err != nil {
		t.Fatalf("duplicate receipt: %v", err)
	}
	if dup.Status != "DUPLICATE" {
		t.Fatalf("duplicate acceptance = %+v", dup)
	}
	snap3 := engine.LoadMustSucceed(t)
	if snap3.Revision != snap2.Revision+1 || len(snap3.State.HostActionReceipts) != len(snap2.State.HostActionReceipts) || len(snap3.State.Events) != len(snap2.State.Events)+1 {
		t.Fatal("duplicate receipt did not produce exactly one event-ledger commit")
	}
}

// TestAdapterIntentRejectsUnknownOperationAndCommandParameters verifies that
// unknown operations and command-shaped parameters cannot become durable intents.
func TestAdapterIntentRejectsUnknownOperationAndCommandParameters(t *testing.T) {
	t.Parallel()
	engine, _, _, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	before := engine.LoadMustSucceed(t)

	if _, _, err := prepareHostIntentForReceipt(t, engine, "shell.exec", map[string]any{"cmd": "rm -rf /"}, "", observedInput); err == nil {
		t.Fatal("unregistered operation accepted")
	} else if code := rejectionCode(t, err); code != CodeOperationNotRegistered {
		t.Fatalf("unregistered code = %q", code)
	}
	if _, _, err := prepareHostIntentForReceipt(t, engine, "", map[string]any{"cmd": "anything"}, "", observedInput); err == nil {
		t.Fatal("empty operation accepted")
	} else if code := rejectionCode(t, err); code != CodeOperationNotRegistered {
		t.Fatalf("empty operation code = %q", code)
	}
	if _, _, err := prepareHostIntentForReceipt(t, engine, opTransport, "rm -rf / --no-preserve-root", "", observedInput); err == nil {
		t.Fatal("string command params accepted")
	} else if code := rejectionCode(t, err); code != CodeFreeCommandForm {
		t.Fatalf("free command code = %q", code)
	}
	if _, _, err := prepareHostIntentForReceipt(t, engine, opTransport, []string{"ls", "-la"}, "", observedInput); err == nil {
		t.Fatal("array command params accepted")
	}
	after := engine.LoadMustSucceed(t)
	if after.Revision != before.Revision || !reflect.DeepEqual(before.State, after.State) {
		t.Fatal("rejected host actions changed state（宿主零执行应有零落账）")
	}

	// 合法 operation + nil 参数（空对象）可持久化 intent。
	if _, _, err := prepareHostIntentForReceipt(t, engine, opTransport, nil, "", observedInput); err != nil {
		t.Fatalf("nil params: %v", err)
	}
}

// TestHostActionReceiptNegatives：未知 intent、provider mismatch、
// operation/参数 digest 与 intent 不一致、同 actionID 异字节回执。
func TestHostActionReceiptNegatives(t *testing.T) {
	t.Parallel()
	engine, _, _, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	intent, _, err := prepareHostIntentForReceipt(t, engine, opTransport, map[string]any{"stage": "v"}, "", observedInput)
	if err != nil {
		t.Fatalf("intent: %v", err)
	}
	before := engine.LoadMustSucceed(t)

	unknown, err := NewAdapterHostActionReceiptEvent("evt-hr-u", "hact:ghost:1", opTransport,
		testProvider, "c", digestOfCanonical(map[string]any{"k": "v"}), HostActionStatusExecuted, "", "", map[string]any{})
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if _, err := engine.Submit(unknown, observedInput); err == nil {
		t.Fatal("unknown intent accepted")
	} else if code := rejectionCode(t, err); code != CodeUnknownAction {
		t.Fatalf("unknown intent code = %q", code)
	}

	mismatchProvider, err := NewAdapterHostActionReceiptEvent("evt-hr-p", intent.ActionID, opTransport,
		"another-host", "c", intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{})
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if _, err := engine.Submit(mismatchProvider, observedInput); err == nil {
		t.Fatal("provider mismatch accepted")
	} else if code := rejectionCode(t, err); code != CodeProviderMismatch {
		t.Fatalf("provider code = %q", code)
	}

	wrongOperation, err := NewAdapterHostActionReceiptEvent("evt-hr-o", intent.ActionID, "op.other",
		testProvider, "c", intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{})
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if _, err := engine.Submit(wrongOperation, observedInput); err == nil {
		t.Fatal("wrong operation accepted")
	} else if code := rejectionCode(t, err); code != CodeIntentMismatch {
		t.Fatalf("operation code = %q", code)
	}

	wrongDigest, err := NewAdapterHostActionReceiptEvent("evt-hr-d", intent.ActionID, opTransport,
		testProvider, "c", "sha256:tampered-params", HostActionStatusExecuted, "", "", map[string]any{})
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if _, err := engine.Submit(wrongDigest, observedInput); err == nil {
		t.Fatal("wrong params digest accepted")
	} else if code := rejectionCode(t, err); code != CodeIntentMismatch {
		t.Fatalf("digest code = %q", code)
	}

	if after := engine.LoadMustSucceed(t); after.Revision != before.Revision || !reflect.DeepEqual(before.State, after.State) {
		t.Fatal("rejected receipts changed state")
	}

	// 正确回执接纳后，同 actionID 异字节回执硬拒绝。
	if _, err := engine.Submit(hostReceipt(t, "evt-hr-ok", intent), observedInput); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	conflicting, err := NewAdapterHostActionReceiptEvent("evt-hr-x", intent.ActionID, opTransport,
		testProvider, "c2", intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{})
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if _, err := engine.Submit(conflicting, observedInput); err == nil {
		t.Fatal("conflicting receipt accepted")
	} else if code := rejectionCode(t, err); code != CodeReceiptConflict {
		t.Fatalf("conflict code = %q", code)
	}
	// intent 已清账：再发正确回执也是 duplicate（幂等）而非 unknown。
	dup, err := engine.Submit(hostReceipt(t, "evt-hr-ok2", intent), observedInput)
	if err != nil || dup.Status != "DUPLICATE" {
		t.Fatalf("post-settlement duplicate = %+v err = %v", dup, err)
	}
	t.Run("protocol host receipt provider", func(t *testing.T) {
		engine, dir := newTestEngine(t)
		collectCalls := 0

		view, err := NewPlanningState(testWorkflow.Version, PhaseIntakeRegistered)
		if err != nil {
			t.Fatalf("view: %v", err)
		}
		for _, step := range []definition.StepID{"entry.parse"} {
			if err := view.CompleteStep(step, engine.cfg.Definition); err != nil {
				t.Fatalf("complete %s: %v", step, err)
			}
		}

		confirmation := &IntakeConfirmationReceipt{
			Source: "fake-adapter", Authority: IntakeAuthorityStableDriver, Transport: IntakeTransportStableLauncher,
			RequirementSource: "requirement.md", RequirementRevision: "rev-1",
			Artifacts:        []IntakeArtifact{{Path: "requirement.md", Revision: "r1"}},
			SolutionRevision: "s1", SolutionDigest: "sha256:solution",
		}
		if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, "", confirmation, "", "", nil); err != nil {
			t.Fatalf("init: %v", err)
		}
		if _, err := engine.RecordIntakeReceipt(IntakeReceipt{Confirmation: *confirmation, IntakeDigest: "sha256:testkit-intake"}, fixtureObservation{}); err != nil {
			t.Fatalf("intake: %v", err)
		}

		plan, _, err := engine.Plan(fixtureObservation{})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, fixtureObservation{})
		if err != nil || len(issued) != 1 {
			t.Fatalf("issue: %+v err=%v", issued, err)
		}

		observedInput := fixtureObservation{}
		observedInput.Read = func() (Facts, error) { collectCalls++; return Facts{}, nil }
		intent, _, err := prepareHostIntentForReceipt(t, engine, opTransport, map[string]any{"stage": "protocol"}, "", observedInput)
		if err != nil {
			t.Fatalf("intent: %v", err)
		}
		event, err := NewAdapterHostActionReceiptEvent("protocol-wrong-provider-host-receipt", intent.ActionID, intent.Adapter.Operation, "wrong-provider", "host-correlation", intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{})
		if err != nil {
			t.Fatalf("event: %v", err)
		}
		before := engine.LoadMustSucceed(t)
		beforeBytes := stateBytesOf(t, dir)
		beforeCalls := collectCalls
		if _, err := engine.Submit(event, observedInput); err == nil {
			t.Fatal("wrong provider accepted")
		} else if code := rejectionCode(t, err); code != CodeProviderMismatch {
			t.Fatalf("provider code=%s", code)
		}
		after := engine.LoadMustSucceed(t)
		if after.Revision != before.Revision || !reflect.DeepEqual(after.State, before.State) || !reflect.DeepEqual(stateBytesOf(t, dir), beforeBytes) || collectCalls != beforeCalls {
			t.Fatal("provider rejection changed state or collected external facts")
		}
	})

}

// TestHostActionSchemaNegatives：回执 payload 的 schema 负向
// （空 operation 即自由命令形态、空 provider、非法 status）。
func TestHostActionSchemaNegatives(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		action string
		op     definition.OperationID
		status string
	}{
		{"empty operation", "a", "", HostActionStatusExecuted},
		{"bogus status", "a", opTransport, "OK"},
	}
	for _, tc := range cases {
		if _, err := NewAdapterHostActionReceiptEvent("evt-x", tc.action, tc.op, testProvider, "c", "sha256:d", tc.status, "", "", map[string]any{}); err == nil {
			t.Fatalf("%s accepted", tc.name)
		} else if code := rejectionCode(t, err); code != CodeEventSchemaInvalid {
			t.Fatalf("%s code = %q", tc.name, code)
		}
	}
	if _, err := NewAdapterHostActionReceiptEvent("evt-x", "a", opTransport, "", "c", "sha256:d", HostActionStatusExecuted, "", "", map[string]any{}); err == nil {
		t.Fatal("empty provider accepted")
	}
}

// TestAdapterOperationSchemaRejectsUndeclaredData verifies that the adapter
// branch cannot persist arbitrary map fields in either intent parameters or
// receipt evidence.
func TestAdapterOperationSchemaRejectsUndeclaredData(t *testing.T) {
	t.Parallel()
	engine, _, _, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	before := engine.LoadMustSucceed(t)
	for _, params := range []map[string]any{
		{"command": "free-form"},
		{"stage": true},
	} {
		if _, _, err := prepareHostIntentForReceipt(t, engine, opTransport, params, "", observedInput); err == nil {
			t.Fatalf("undeclared/ill-typed parameters accepted: %+v", params)
		} else if code := rejectionCode(t, err); code != CodeOperationSchemaInvalid {
			t.Fatalf("parameter rejection code = %q", code)
		}
	}
	if after := engine.LoadMustSucceed(t); after.Revision != before.Revision || !reflect.DeepEqual(after.State, before.State) {
		t.Fatal("rejected adapter parameters changed state")
	}

	intent, _, err := prepareHostIntentForReceipt(t, engine, opTransport, map[string]any{"stage": "fan.slice"}, "", observedInput)
	if err != nil {
		t.Fatalf("valid adapter intent: %v", err)
	}
	receipt, err := NewAdapterHostActionReceiptEvent(
		"evt-host-evidence-invalid", intent.ActionID, opTransport, testProvider, "corr",
		intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{"unregistered": "value"},
	)
	if err != nil {
		t.Fatalf("construct structurally valid receipt: %v", err)
	}
	beforeReceipt := engine.LoadMustSucceed(t)
	if _, err := engine.Submit(receipt, observedInput); err == nil {
		t.Fatal("undeclared adapter evidence accepted")
	} else if code := rejectionCode(t, err); code != CodeOperationSchemaInvalid {
		t.Fatalf("evidence rejection code = %q", code)
	}
	if after := engine.LoadMustSucceed(t); after.Revision != beforeReceipt.Revision || !reflect.DeepEqual(after.State, beforeReceipt.State) {
		t.Fatal("rejected adapter evidence changed state")
	}
}

// TestFailedHostActionReceiptRoutesAndAllowsRetry verifies that FAILED does not
// masquerade as EXECUTED and clear a retryable pending intent.
func TestFailedHostActionReceiptRoutesAndAllowsRetry(t *testing.T) {
	t.Parallel()
	engine, _, _, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	intent, _, err := prepareHostIntentForReceipt(t, engine, opTransport, map[string]any{"stage": "fan.slice"}, "", observedInput)
	if err != nil {
		t.Fatalf("intent: %v", err)
	}
	failed, err := NewAdapterHostActionReceiptEvent(
		"evt-host-failed", intent.ActionID, opTransport, testProvider, "corr-failed",
		intent.PayloadDigest, HostActionStatusFailed, definition.FailureTransientEngine, "connection reset", map[string]any{},
	)
	if err != nil {
		t.Fatalf("failed receipt event: %v", err)
	}
	acceptance, err := engine.Submit(failed, observedInput)
	if err != nil || acceptance.RecoveryAction != string(RecoveryRetryEffect) {
		t.Fatalf("failed receipt acceptance = %+v err=%v", acceptance, err)
	}
	afterFailure := engine.LoadMustSucceed(t)
	if len(afterFailure.State.HostActionFailures[intent.ActionID]) != 1 || afterFailure.State.HostActionFailures[intent.ActionID][0].Reason != "connection reset" || len(afterFailure.State.RecoveryRecords) != 1 {
		t.Fatalf("host failure/recovery ledger = %+v / %+v", afterFailure.State.HostActionFailures, afterFailure.State.RecoveryRecords)
	}
	if _, pending := afterFailure.State.PendingHostActions[intent.ActionID]; !pending {
		t.Fatal("retryable FAILED receipt cleared pending intent")
	}
	if _, settled := afterFailure.State.HostActionReceipts[intent.ActionID]; settled {
		t.Fatal("FAILED receipt occupied settled receipt slot")
	}
	if retried, err := engine.Submit(hostReceipt(t, "evt-host-retried", intent), observedInput); err != nil || retried.Status != "ACCEPTED" {
		t.Fatalf("EXECUTED retry = %+v err=%v", retried, err)
	}
}

func TestAgentTerminationRequiresExactNativeEnd(t *testing.T) {
	t.Parallel()
	engine, directory, plan, _ := preparedEngine(t)
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	started := executionStartedEvent(t, engine, "agent-started", reviewAction, "agent-review-1")
	if _, err := engine.Submit(started, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	revision, state, err := engine.load()
	if err != nil {
		t.Fatal(err)
	}
	terminate, err := engine.agentHostIntent(state, HostActionTerminateAgent, reviewAction, started.Execution.Ref.ExecutionID, "replace stale worker", "corr-terminate", revision+1)
	if err != nil {
		t.Fatal(err)
	}
	state.PendingHostActions[terminate.ActionID] = terminate
	if _, err := engine.seedState(state, revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if terminate.Operation != HostActionTerminateAgent || terminate.Terminate == nil || terminate.Terminate.Execution != started.Execution.Ref || terminate.Adapter != nil {
		t.Fatal("termination union lost original execution", terminate)
	}
	ack := *started.Execution
	ack.Kind, ack.EventID, ack.ControlRequestID = ExecutionStopAccepted, "stop-accepted", terminate.ActionID
	ack.Source = "original-native-stop-acceptance"
	event, err := NewExecutionObservationEvent(ack)
	if err != nil {
		t.Fatal(err)
	}
	acceptance, err := engine.Submit(event, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	afterAcceptance := engine.LoadMustSucceed(t)
	acceptedReceipt := afterAcceptance.State.HostActionReceipts[terminate.ActionID]
	if acceptedReceipt.Status != HostActionStatusAccepted || acceptedReceipt.Source != ack.Source || acceptedReceipt.Digest != digestOfCanonical(ack) || acceptedReceipt.PayloadDigest != terminate.PayloadDigest {
		t.Fatal("native acceptance lost the original request or source", acceptedReceipt)
	}
	if _, pending := afterAcceptance.State.PendingHostActions[terminate.ActionID]; !pending {
		t.Fatal("native acceptance settled the original stop duty")
	}
	if _, executable := afterAcceptance.State.ExecutableHostActions(engine.cfg.Definition)[terminate.ActionID]; executable {
		t.Fatal("accepted native stop remained eligible for another call")
	}
	beforeReplay := stateBytesOf(t, directory)
	engine, err = newFixtureEngine(mustStore(t, directory), engine.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if repeated, err := engine.Submit(event, fixtureObservation{}); err != nil || !reflect.DeepEqual(acceptance, repeated) || !bytes.Equal(beforeReplay, stateBytesOf(t, directory)) {
		t.Fatal("reopened acceptance replay changed its original receipt", repeated, err)
	}
	running := *started.Execution
	running.Kind, running.EventID = ExecutionRunning, "still-running-after-stop-acceptance"
	runningEvent, err := NewExecutionObservationEvent(running)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(runningEvent, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	afterRunning := engine.LoadMustSucceed(t)
	_, execution, err := afterRunning.State.Execution(started.Execution.Ref)
	if err != nil || execution.Termination() != nil || execution.Observed.Kind != ExecutionRunning || !reflect.DeepEqual(acceptedReceipt, afterRunning.State.HostActionReceipts[terminate.ActionID]) {
		t.Fatal("running observation changed native acceptance or fabricated termination", execution, err)
	}
	if _, executable := afterRunning.State.ExecutableHostActions(engine.cfg.Definition)[terminate.ActionID]; executable {
		t.Fatal("running observation reissued an accepted stop")
	}
	receipt := Event{ID: "agent-terminated", Kind: KindHostActionReceipt, HostAction: &HostActionReceiptPayload{ActionID: terminate.ActionID, Operation: HostActionTerminateAgent, Provider: testProvider, Correlation: "corr-terminate", PayloadDigest: terminate.PayloadDigest, Status: HostActionStatusExecuted}}
	if _, err := engine.Submit(receipt, fixtureObservation{}); err == nil {
		t.Fatal("claimed native stop was accepted without termination")
	}
	ended := *started.Execution
	ended.Kind, ended.Cause, ended.EventID = ExecutionEnded, ExecutionCancelled, "native-cancelled"
	endedEvent, err := NewExecutionObservationEvent(ended)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(endedEvent, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	final := engine.LoadMustSucceed(t)
	if !reflect.DeepEqual(acceptedReceipt, final.State.HostActionReceipts[terminate.ActionID]) {
		t.Fatal("original stop receipt was lost", final.State.HostActionReceipts)
	}
	if _, pending := final.State.PendingHostActions[terminate.ActionID]; pending || final.State.ReconciledEffects[terminate.ActionID].Intent.Terminate.Execution != started.Execution.Ref {
		t.Fatal("true native termination did not settle the exact original stop", final.State.ReconciledEffects)
	}
}

func TestWorkerRetirementRequiresNativeTermination(t *testing.T) {
	t.Parallel()
	for _, exact := range []bool{false, true} {
		t.Run(map[bool]string{false: "termination-unproven", true: "native-end"}[exact], func(t *testing.T) {
			e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
			ref, _ := s.ExecutionRef(pending.Task)
			if exact {
				finishExecutionFixture(t, s, ref, ExecutionCancelled)
			}
			if _, err := e.stopControlledWorkers(s, "stop-original", "Stop ", 4, true); err != nil {
				t.Fatal(err)
			}
			_, retired := s.ObsoleteActions[pending.ActionID]
			if retired != exact {
				t.Fatal("worker retirement did not use the exact native termination", retired, exact)
			}
			if !exact && (s.PendingActions()[pending.ActionID] != pending || len(s.PendingHostActions) != 1) {
				t.Fatal("unproven stop lost original termination duty")
			}
		})
	}
}

// Identical operations settle only the Step carried by their pending intent.
func TestHostActionRepeatedOperationSettlesBoundStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		node, parse, askOne, askTwo, hostOne, hostTwo string
		requestOne, requestTwo, decideOne, decideTwo  EventID
	}{
		{"binding", "entry.parse", "ask.one", "ask.two", "host.one", "host.two", "binding-request-one", "binding-request-two", "binding-decision-one", "binding-decision-two"},
		{"repair", "repair.parse", "repair.ask.one", "repair.ask.two", "repair.host.one", "repair.host.two", "qa-repair-request-one", "qa-repair-request-two", "qa-repair-decision-one", "qa-repair-decision-two"},
	} {
		t.Run(tc.node, func(t *testing.T) {
			header := func(id string, deps ...definition.StepID) definition.Header {
				return definition.Header{ID: definition.StepID(id), NodeID: definition.NodeID(tc.node), Dependencies: deps, DefinitionVersion: testWorkflow.Version}
			}
			io := definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}
			parse, err := definition.NewLocalStep(header(tc.parse), io, definition.LocalSpec{Handler: "engine.entry.parse"})
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			steps := []definition.Step{parse}
			for _, id := range []string{tc.hostOne, tc.hostTwo} {
				host, err := definition.NewHostActionStep(header(id, definition.StepID(tc.parse)), io, definition.HostActionSpec{Handler: "engine.fan.transport", Boundary: definition.BoundaryAgentDispatchAPI, Operation: opTransport, Schema: "schema.candidate.review-range", Timeout: time.Minute})
				if err != nil {
					t.Fatalf("host %s: %v", id, err)
				}
				steps = append(steps, host)
			}
			compiled, err := definition.Compile(&definition.Definition{Version: testWorkflow.Version, EntryNode: definition.NodeID(tc.node), Steps: steps}, testWorkflow.Registry())
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			engine, _ := newTestEngine(t)
			engine, err = newFixtureEngine(engine.store, Config{Definition: compiled, Registry: testWorkflow.Registry(), Capacity: 4, InternalSteps: fixtureInternalSteps()})
			if err != nil {
				t.Fatalf("engine: %v", err)
			}
			view, err := NewPlanningState(compiled.Version, PhaseIntakeRegistered)
			if err != nil {
				t.Fatalf("view: %v", err)
			}
			if err := view.CompleteStep(definition.StepID(tc.parse), compiled); err != nil {
				t.Fatalf("complete parse: %v", err)
			}

			confirmation := &IntakeConfirmationReceipt{
				Source: "fake-adapter", Authority: IntakeAuthorityStableDriver, Transport: IntakeTransportStableLauncher,
				RequirementSource: "requirement.md", RequirementRevision: "rev-1",
				Artifacts:        []IntakeArtifact{{Path: "requirement.md", Revision: "r1"}},
				SolutionRevision: "s1", SolutionDigest: "sha256:solution",
			}
			if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, "", confirmation, "", "", nil); err != nil {
				t.Fatalf("init: %v", err)
			}
			if _, err := engine.RecordIntakeReceipt(IntakeReceipt{Confirmation: *confirmation, IntakeDigest: "sha256:testkit-intake"}, fixtureObservation{}); err != nil {
				t.Fatalf("intake: %v", err)
			}

			observedInput := userConfirmation()
			for _, pair := range []struct{ request, decide EventID }{{tc.requestOne, tc.decideOne}, {tc.requestTwo, tc.decideTwo}} {
				request := requestEvent(pair.request, ControlAbort, AskOption{ID: "cancel", Label: "Keep running"})
				if _, err := engine.Submit(request, observedInput); err != nil {
					t.Fatalf("submit request: %v", err)
				}
			}
			for _, pair := range []struct{ request, decide EventID }{{tc.requestOne, tc.decideOne}, {tc.requestTwo, tc.decideTwo}} {
				token, err := engine.Freshness(RequestID(pair.request))
				if err != nil {
					t.Fatalf("freshness: %v", err)
				}
				decide, err := NewDecideEvent(pair.decide, RequestID(pair.request), token, "cancel")
				if err != nil {
					t.Fatalf("decide: %v", err)
				}
				if _, err := engine.Submit(decide, observedInput); err != nil {
					t.Fatalf("submit decide: %v", err)
				}
			}
			var intents []HostActionIntent
			for index, input := range []struct {
				stage, step string
				id          EventID
				correlation string
			}{
				{"first", tc.hostOne, "fake-host-receipt-1", "fake-correlation-1"}, {"second", tc.hostTwo, "fake-host-receipt-2", "fake-correlation-2"},
			} {
				before := engine.LoadMustSucceed(t)
				intent, revision, err := prepareHostIntentForReceipt(t, engine, opTransport, map[string]any{"stage": input.stage}, "", observedInput)
				if err != nil || intent.Step != definition.StepID(input.step) || revision != before.Revision+1 {
					t.Fatalf("intent=%+v revision=%d err=%v", intent, revision, err)
				}
				event, err := NewAdapterHostActionReceiptEvent(input.id, intent.ActionID, intent.Adapter.Operation, testProvider, input.correlation, intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{})
				if err != nil {
					t.Fatalf("receipt: %v", err)
				}
				accepted, err := engine.Submit(event, observedInput)
				if err != nil || accepted.Status != "ACCEPTED" || accepted.Revision != revision+1 {
					t.Fatalf("acceptance=%+v err=%v", accepted, err)
				}
				snapshot := engine.LoadMustSucceed(t)
				if snapshot.Revision != accepted.Revision {
					t.Fatalf("snapshot revision=%d acceptance=%d", snapshot.Revision, accepted.Revision)
				}
				receipt, ok := snapshot.State.HostActionReceipts[intent.ActionID]
				if !ok || receipt.Step != definition.StepID(input.step) || receipt.Status != HostActionStatusExecuted || !slices.Contains(snapshot.State.Completed, definition.StepID(input.step)) {
					t.Fatalf("receipt=%+v completed=%v", receipt, snapshot.State.Completed)
				}
				if index == 0 && slices.Contains(snapshot.State.Completed, definition.StepID(tc.hostTwo)) {
					t.Fatal("first receipt completed the second step")
				}
				intents = append(intents, intent)
			}
			snapshot := engine.LoadMustSucceed(t)
			for index, step := range []string{tc.hostOne, tc.hostTwo} {
				if !slices.Contains(snapshot.State.Completed, definition.StepID(step)) || snapshot.State.HostActionReceipts[intents[index].ActionID].Step != definition.StepID(step) {
					t.Fatalf("final receipts=%+v completed=%v", snapshot.State.HostActionReceipts, snapshot.State.Completed)
				}
			}
		})
	}
}

// Registered schemas preserve normalized parameters and complete receipt fields.
func TestAdapterReceiptPreservesRegisteredSchemaFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		stage                                                 string
		invalidID, validID                                    EventID
		invalidCorrelation, validCorrelation, invalidIdentity string
		evidence                                              map[string]any
	}{
		{"qa-schema", "qa-invalid-host-receipt", "qa-valid-host-receipt", "qa-correlation", "qa-correlation", "qa-host", map[string]any{"identity": "qa-receipt", "digest": "sha256:receipt"}},
		{"protocol-fixture", "protocol-host-schema-invalid", "protocol-host-schema-valid", "protocol-host-correlation", "receipt-correlation-exact", "protocol-host", map[string]any{"identity": "receipt-evidence-identity", "digest": "sha256:receipt-evidence"}},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			engine, dir := newTestEngine(t)
			collectCalls := 0

			view, err := NewPlanningState(testWorkflow.Version, PhaseIntakeRegistered)
			if err != nil {
				t.Fatalf("view: %v", err)
			}
			for _, step := range []definition.StepID{"entry.parse"} {
				if err := view.CompleteStep(step, engine.cfg.Definition); err != nil {
					t.Fatalf("complete %s: %v", step, err)
				}
			}

			confirmation := &IntakeConfirmationReceipt{
				Source: "fake-adapter", Authority: IntakeAuthorityStableDriver, Transport: IntakeTransportStableLauncher,
				RequirementSource: "requirement.md", RequirementRevision: "rev-1",
				Artifacts:        []IntakeArtifact{{Path: "requirement.md", Revision: "r1"}},
				SolutionRevision: "s1", SolutionDigest: "sha256:solution",
			}
			if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, "", confirmation, "", "", nil); err != nil {
				t.Fatalf("init: %v", err)
			}
			if _, err := engine.RecordIntakeReceipt(IntakeReceipt{Confirmation: *confirmation, IntakeDigest: "sha256:testkit-intake"}, fixtureObservation{}); err != nil {
				t.Fatalf("intake: %v", err)
			}

			plan, _, err := engine.Plan(fixtureObservation{})
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			issued, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, fixtureObservation{})
			if err != nil || len(issued) != 1 {
				t.Fatalf("issue: %+v err=%v", issued, err)
			}

			observedInput := fixtureObservation{}
			observedInput.Read = func() (Facts, error) { collectCalls++; return Facts{}, nil }
			baseline := engine.LoadMustSucceed(t)
			beforeBytes := stateBytesOf(t, dir)
			for _, invalid := range []struct {
				name      string
				operation definition.OperationID
				params    any
				code      string
			}{
				{"unregistered operation", "op.not.registered", map[string]any{}, CodeOperationNotRegistered},
				{"undeclared parameter", opTransport, map[string]any{"command": "echo bypass"}, CodeOperationSchemaInvalid},
				{"wrong parameter type", opTransport, map[string]any{"stage": 42}, CodeOperationSchemaInvalid},
			} {
				t.Run(invalid.name, func(t *testing.T) {
					beforeCalls := collectCalls
					if _, _, err := prepareHostIntentForReceipt(t, engine, invalid.operation, invalid.params, "", observedInput); err == nil {
						t.Fatal("invalid intent accepted")
					} else if code := rejectionCode(t, err); code != invalid.code {
						t.Fatalf("code=%s want=%s", code, invalid.code)
					}
					after := engine.LoadMustSucceed(t)
					if after.Revision != baseline.Revision || !reflect.DeepEqual(after.State, baseline.State) || !reflect.DeepEqual(stateBytesOf(t, dir), beforeBytes) || collectCalls != beforeCalls {
						t.Fatal("invalid intent changed state or collected external facts")
					}
				})
			}
			intent, revision, err := prepareHostIntentForReceipt(t, engine, opTransport, map[string]any{"stage": tc.stage, "generation": 2}, "", observedInput)
			if err != nil || revision != baseline.Revision+1 || intent.Operation != HostActionExecuteAdapterOperation || intent.Adapter == nil || intent.Terminate != nil || intent.PayloadDigest == "" {
				t.Fatalf("intent=%+v revision=%d err=%v", intent, revision, err)
			}
			afterIntent := engine.LoadMustSucceed(t)
			pending, ok := afterIntent.State.PendingHostActions[intent.ActionID]
			wantParams := map[string]any{"stage": tc.stage, "generation": float64(2)}
			if afterIntent.Revision != revision || !ok || pending.ActionID != intent.ActionID || pending.Operation != intent.Operation || pending.PayloadDigest != intent.PayloadDigest || pending.Terminate != nil || pending.Adapter == nil || pending.Adapter.Operation != intent.Adapter.Operation || !reflect.DeepEqual(pending.Adapter.Params, wantParams) {
				t.Fatalf("pending=%+v present=%v", pending, ok)
			}
			invalid, err := NewAdapterHostActionReceiptEvent(tc.invalidID, intent.ActionID, intent.Adapter.Operation, testProvider, tc.invalidCorrelation, intent.PayloadDigest, HostActionStatusExecuted, "", "", map[string]any{"identity": tc.invalidIdentity, "digest": "sha256:observed", "undeclared": true})
			if err != nil {
				t.Fatalf("invalid evidence constructor: %v", err)
			}
			beforeBytes = stateBytesOf(t, dir)
			beforeCalls := collectCalls
			if _, err := engine.Submit(invalid, observedInput); err == nil {
				t.Fatal("invalid evidence accepted")
			} else if code := rejectionCode(t, err); code != CodeOperationSchemaInvalid {
				t.Fatalf("evidence code=%s", code)
			}
			afterRejected := engine.LoadMustSucceed(t)
			if afterRejected.Revision != afterIntent.Revision || !reflect.DeepEqual(afterRejected.State, afterIntent.State) || !reflect.DeepEqual(stateBytesOf(t, dir), beforeBytes) || collectCalls != beforeCalls {
				t.Fatal("invalid evidence changed state or collected external facts")
			}
			valid, err := NewAdapterHostActionReceiptEvent(tc.validID, intent.ActionID, intent.Adapter.Operation, testProvider, tc.validCorrelation, intent.PayloadDigest, HostActionStatusExecuted, "", "", tc.evidence)
			if err != nil {
				t.Fatalf("valid evidence: %v", err)
			}
			acceptance, err := engine.Submit(valid, fixtureObservation{})
			if err != nil || acceptance.Status != "ACCEPTED" || acceptance.Revision != afterIntent.Revision+1 {
				t.Fatalf("acceptance=%+v err=%v", acceptance, err)
			}
			settled := engine.LoadMustSucceed(t)
			if settled.Revision != acceptance.Revision {
				t.Fatalf("settled revision=%d acceptance=%d", settled.Revision, acceptance.Revision)
			}
			if _, pending := settled.State.PendingHostActions[intent.ActionID]; pending {
				t.Fatal("executed intent remains pending")
			}
			receipt, ok := settled.State.HostActionReceipts[intent.ActionID]
			if !ok || len(settled.State.HostActionReceipts) != 1 {
				t.Fatalf("receipts=%+v present=%v", settled.State.HostActionReceipts, ok)
			}
			if receipt.ActionID != intent.ActionID || receipt.Operation != HostActionExecuteAdapterOperation || receipt.AdapterOperation != intent.Adapter.Operation || receipt.Step != pending.Step || receipt.Provider != testProvider || receipt.Correlation != tc.validCorrelation || receipt.PayloadDigest != intent.PayloadDigest || receipt.Status != HostActionStatusExecuted || receipt.FailureClass != "" || receipt.AdapterEvidence == nil || !reflect.DeepEqual(receipt.AdapterEvidence.Values, tc.evidence) || receipt.Digest == "" {
				t.Fatalf("receipt=%+v", receipt)
			}
		})
	}
}
