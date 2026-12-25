package testkit

import (
	"bytes"
	"encoding/json"
	"errors"
	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
	"formal-gates/internal/engine/workflow"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/review"
)

func TestHarnessReviewResultsAcceptedAndPreservedAfterRestart(t *testing.T) {
	for _, test := range []struct {
		name    string
		options HarnessOptions
		wantErr error
	}{
		{name: "smoke", options: HarnessOptions{Scenario: "smoke"}},
		{name: "semantic-recovery", options: HarnessOptions{Scenario: "failure-routing", FailureClass: string(definition.FailureAgentRecoverable), Declared: "true"}},
		{name: "response-loss", options: HarnessOptions{Scenario: "fault", Fault: string(FaultSubmitResponseLost)}, wantErr: ErrInjected},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			test.options.ProjectRoot = root
			report, err := RunHarness(test.options)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("scenario error = %v, want %v", err, test.wantErr)
			}
			wantStatus := "PASS"
			if test.wantErr != nil {
				wantStatus = "ERROR"
			}
			if report.Status != wantStatus || len(report.Actions) != 1 || report.Snapshot == nil || report.Summary.Results != 1 {
				t.Fatalf("scenario report = %+v", report)
			}
			actionID := report.Actions[0].ActionID
			accepted := false
			for _, acceptance := range report.Acceptances {
				if acceptance.Kind == "WORKER_RESULT" {
					if acceptance.ActionID != actionID || acceptance.Status != "ACCEPTED" {
						t.Fatalf("result acceptance = %+v", acceptance)
					}
					accepted = true
				}
			}
			if !accepted {
				t.Fatal("no accepted worker result in report")
			}
			state := report.Snapshot.State
			result := state.Results[actionID]
			if result.ActionID != actionID || result.Outcome != workflow.OutcomePass || result.Review == nil || result.Review.Action != review.ProductReview || result.Review.DispatchID != actionID || result.Review.RequirementRevision != state.RequirementRevision() {
				t.Fatalf("persisted result = %+v", result)
			}
			fixture, err := NewProtocolFixture(root)
			if err != nil {
				t.Fatal(err)
			}
			verifyFakeReviewFixture(t, fixture.Engine, result)
			verified, err := fixture.Engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			state = verified.State
			series := state.ReviewSeries.ProductReview
			if series.Completed() != 1 || series.Effective.Status != "PASS" || len(series.RawCandidates) != 1 || series.RawCandidates[0].DispatchID != actionID {
				t.Fatalf("persisted review series = %+v", series)
			}
			restarted, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "recover"})
			if err != nil {
				t.Fatal(err)
			}
			if restarted.Snapshot == nil || restarted.Summary.Results != 1 || !reflect.DeepEqual(restarted.Snapshot.State.Results[actionID], result) || !reflect.DeepEqual(restarted.Snapshot.State.ReviewSeries.ProductReview, series) {
				t.Fatalf("restart lost accepted review evidence: %+v", restarted)
			}
		})
	}
}

func TestHarnessEnvelopeBarrierDoesNotCreateTarget(t *testing.T) {
	for _, field := range []string{"writer", "stateSchemaVersion", "workflowDefinitionVersion", "definitionDigest", "packageDigest"} {
		t.Run(field, func(t *testing.T) {
			root := t.TempDir()
			report, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "envelope", MissingField: field})
			if err != nil {
				t.Fatalf("envelope scenario: %v", err)
			}
			if len(report.Errors) != 1 || report.Errors[0].Code != persistence.UnsupportedRunVersionCode {
				t.Fatalf("errors = %+v", report.Errors)
			}
			if _, err := os.Stat(report.StatePath); !os.IsNotExist(err) {
				t.Fatalf("write barrier created target: %v", err)
			}
		})
	}
}

func TestHarnessEnvelopeWriteReportsBarrierBytesAndValidWrite(t *testing.T) {
	root := t.TempDir()
	blocked, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "envelope-write", MissingField: "definition-digest"})
	if err != nil {
		t.Fatal(err)
	}
	if blocked.Metadata["errorCode"] != persistence.UnsupportedRunVersionCode || blocked.Metadata["targetBytes"] != int64(0) {
		t.Fatalf("blocked envelope report = %+v", blocked)
	}
	if info, statErr := os.Stat(blocked.StatePath); statErr != nil || info.Size() != 0 {
		t.Fatalf("blocked target = info=%v err=%v, want fresh zero-byte target", info, statErr)
	}
	validRoot := t.TempDir()
	valid, err := RunHarness(HarnessOptions{ProjectRoot: validRoot, Scenario: "envelope-write"})
	if err != nil {
		t.Fatal(err)
	}
	if valid.Metadata["targetBytes"].(int64) == 0 {
		t.Fatalf("valid envelope did not write target: %+v", valid.Metadata)
	}
	before, err := os.ReadFile(valid.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	blockedExisting, err := RunHarness(HarnessOptions{ProjectRoot: validRoot, Scenario: "envelope-write", MissingField: "definition-digest"})
	if err != nil {
		t.Fatal(err)
	}
	if blockedExisting.Metadata["targetBytes"] != int64(len(before)) {
		t.Fatalf("existing target size changed in report: %+v", blockedExisting.Metadata)
	}
	after, err := os.ReadFile(valid.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("rejected envelope rewrote an existing target")
	}
}

func TestHarnessUnknownExecutionRetainsItsOriginalWriter(t *testing.T) {
	report, err := RunHarness(HarnessOptions{ProjectRoot: t.TempDir(), Scenario: "unknown-receipt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Next) != 1 || report.Next[0].Kind != workflow.KindHostAction || len(report.Snapshot.State.ActiveAttempts()) != 1 {
		t.Fatalf("unobservable execution lost its original writer: %+v", report)
	}
}

func TestHarnessDefinitionFixtureDeclaredness(t *testing.T) {
	fixture := filepath.Join(t.TempDir(), "definition.json")
	data, _ := json.Marshal(map[string]any{"declared": true})
	if err := os.WriteFile(fixture, data, 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := RunHarness(HarnessOptions{ProjectRoot: t.TempDir(), Scenario: "definition-declaredness", DefinitionFixture: fixture})
	if err != nil || report.Metadata["declared"] != true || len(report.RecoveryPlan) != 1 || report.RecoveryPlan[0].Action != workflow.RecoveryAgent {
		t.Fatalf("declared fixture = %+v err=%v", report, err)
	}
	data, _ = json.Marshal(map[string]any{"declared": false})
	if err := os.WriteFile(fixture, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunHarness(HarnessOptions{ProjectRoot: t.TempDir(), Scenario: "definition-declaredness", DefinitionFixture: fixture}); err == nil {
		t.Fatal("undeclared semantic recovery accepted")
	}
}

func TestHarnessCapacityOneLeavesSecondEligibleTaskQueued(t *testing.T) {
	root := t.TempDir()
	initial, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "capacity-refill", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(initial.Actions) != 1 || len(initial.Acceptances) != 0 || len(initial.Next) != 1 || initial.Next[0].Kind != workflow.KindReady {
		t.Fatalf("capacity initial report = %+v", initial)
	}
	original, err := os.ReadFile(initial.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "load"})
	if err != nil {
		t.Fatal(err)
	}
	state := reopened.Snapshot.State
	first, second := TaskKey("capacity", "TASK_1"), TaskKey("capacity", "TASK_2")
	pending := state.PendingActions()
	if !reflect.DeepEqual(state.Expected, []workflow.TaskKey{first, second}) || len(pending) != 1 ||
		pending[initial.Actions[0].ActionID].Task != first || state.TaskStatusOf(first) != workflow.TaskIssued ||
		state.TaskStatusOf(second) != workflow.TaskQueued || len(state.ActiveAttempts()) != 1 {
		t.Fatalf("capacity one failed to leave the second eligible task waiting: expected=%v pending=%+v tasks=%+v", state.Expected, pending, state.Tasks)
	}
	after, err := os.ReadFile(initial.StatePath)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("reopen changed the capacity admission state", err)
	}
}

func TestHarnessResultBeforeReceiptSettlesAfterRestart(t *testing.T) {
	report, err := RunHarness(HarnessOptions{ProjectRoot: t.TempDir(), Scenario: "result-before-receipt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Acceptances) != 3 || report.Acceptances[0].Status != "STAGED" || report.Recovery.Outcome != persistence.RecoveryClean {
		t.Fatalf("result-before-receipt report = %+v", report)
	}
	if report.Summary.PendingResults != 0 || report.Summary.Results != 1 || report.SideEffects["fakeHost.spawn"] != 1 {
		t.Fatalf("settled report = %+v", report)
	}
}

func TestHarnessTerminalReplayUsesDurableSummaryWithoutWrites(t *testing.T) {
	root := t.TempDir()
	terminal, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "terminal"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(terminal.SummaryPath)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "terminal-replay"})
	if err != nil {
		t.Fatal(err)
	}
	if len(replay.Acceptances) != 1 || !reflect.DeepEqual(replay.Acceptances[0], terminal.Terminal.LastEventReceipt) || replay.Next[0].Kind != workflow.KindComplete {
		t.Fatalf("terminal replay = %+v", replay)
	}
	if _, err := os.Stat(terminal.StatePath); !os.IsNotExist(err) {
		t.Fatalf("terminal replay restored active state: %v", err)
	}
	if _, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "submit-request", EventID: "after-terminal"}); err == nil {
		t.Fatal("terminal run accepted a new request")
	}
	if _, err := os.Stat(terminal.StatePath); !os.IsNotExist(err) {
		t.Fatalf("terminal submit recreated active state: %v", err)
	}
	if _, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "terminal-replay", PayloadDigest: "sha256:mismatch"}); err == nil {
		t.Fatal("terminal event digest mismatch was accepted")
	} else {
		var rejected *workflow.RejectedError
		if !errors.As(err, &rejected) || rejected.Code != workflow.CodeDuplicateEventMismatch {
			t.Fatalf("mismatch error = %v", err)
		}
	}
	after, err := os.ReadFile(terminal.SummaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("terminal replay changed durable summary")
	}
}

func TestHarnessTerminalSummaryRequiresVersionEnvelope(t *testing.T) {
	root := t.TempDir()
	report, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "terminal"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(report.SummaryPath)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`"writer": "engine",`), nil, 1)
	if err := os.WriteFile(report.SummaryPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), data...)
	if _, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "query-terminal"}); err == nil {
		t.Fatal("terminal summary without writer was accepted")
	}
	if _, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "submit-request", EventID: "advance-invalid-terminal"}); err == nil {
		t.Fatal("terminal summary without writer permitted an advance")
	}
	if _, err := os.Stat(report.StatePath); !os.IsNotExist(err) {
		t.Fatalf("rejected terminal advance created active state: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(root, "engine-state", terminalSummaryName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("rejected terminal query rewrote summary")
	}
}

func TestHarnessReplaceAfterRecoveryPreservesFakeVCSCount(t *testing.T) {
	root := t.TempDir()
	crashed, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "fault", Fault: string(persistence.FaultExecuteAfter)})
	if !errors.Is(err, persistence.ErrInjectedCrash) {
		t.Fatalf("replace-after error = %v", err)
	}
	if crashed.SideEffects["fakeVCS.fault-replace-after"] != 1 {
		t.Fatalf("crashed side effects = %+v", crashed.SideEffects)
	}
	recovered, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "recover"})
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Recovery.Outcome != persistence.RecoveryCommitted || recovered.SideEffects["fakeVCS.fault-replace-after"] != 1 {
		t.Fatalf("recovery report = %+v", recovered)
	}
	continued, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "submit-request", EventID: "after-recovery"})
	if err != nil {
		t.Fatal(err)
	}
	if len(continued.Acceptances) != 1 || continued.SideEffects["fakeVCS.fault-replace-after"] != 1 {
		t.Fatalf("continued report = %+v", continued)
	}
	// write.lock 是持久的目录互斥工件（内核文件锁永不删除），不属于协议
	// 残留；.tmp 与 intent 才是必须清除的协议字节。
	for _, path := range continued.Paths {
		if filepath.Ext(path) == ".tmp" || path == "engine-state/state.json.intent" {
			t.Fatalf("recovery left protocol artifact %q", path)
		}
	}
}

func TestHarnessInvalidEventsPreserveRevisionAndBytesOracle(t *testing.T) {
	root := t.TempDir()
	initialized, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "initialize"})
	if err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(initialized.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	report, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "invalid-events"})
	if err != nil {
		t.Fatal(err)
	}
	afterBytes, err := os.ReadFile(report.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("invalid event submissions changed the state bytes")
	}
	if len(report.Acceptances) != 0 {
		t.Fatalf("invalid event acceptances = %+v, want none", report.Acceptances)
	}
	if len(report.Revisions) != 2 || report.Revisions[0] != report.Revisions[1] {
		t.Fatalf("invalid event revisions = %v, want an unchanged revision pair", report.Revisions)
	}
	for _, issue := range report.Errors {
		if issue.Code == workflow.CodeStaleFreshness {
			t.Fatalf("invalid event report included stale freshness error: %+v", issue)
		}
	}
}

func TestHarnessFailureRoutingTransientFailureConsumesNoAttempt(t *testing.T) {
	root := t.TempDir()
	report, err := RunHarness(HarnessOptions{
		ProjectRoot:  root,
		Scenario:     "failure-routing",
		FailureClass: string(definition.FailureTransientEngine),
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metadata["retryPolicyMaxAttempts"] != 3 {
		t.Fatalf("transient retry policy = %+v, want 3", report.Metadata)
	}
	// Host and connection failures consume no business attempt (formal-flow.md).
	if got := report.Metadata["retryAttemptSequence"]; !reflect.DeepEqual(got, []int{0, 0, 0, 0}) {
		t.Fatalf("transient retry trace = %+v", report.Metadata)
	}
	if len(report.RecoveryPlan) != 1 || report.RecoveryPlan[0].Action != workflow.RecoveryRetryEffect {
		t.Fatalf("transient recovery plan = %+v, want one RETRY_EFFECT plan", report.RecoveryPlan)
	}
	if len(report.Next) != 1 || report.Next[0].Kind == workflow.KindAsk {
		t.Fatalf("transient Next records = %+v, want the original work without an Ask", report.Next)
	}
	if report.SideEffects["spawn"] != 4 || report.SideEffects["initialSpawn"] != 1 || report.Metadata["newSpawns"] != 4 {
		t.Fatalf("transient spawn accounting = sideEffects=%+v metadata=%+v", report.SideEffects, report.Metadata)
	}
	registry := testWorkflow.Registry()
	step, err := definition.NewAgentStep(definition.Header{ID: "retry.worker", NodeID: "retry", DefinitionVersion: testWorkflow.Version}, definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out", Postconditions: []definition.PredicateRef{{ID: "pred.review.post"}}}, definition.AgentSpec{Handler: "engine.review.worker.v3", Reason: definition.ReasonIndependentReview, ReviewSeries: definition.ReviewSeriesUnaffiliated, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := definition.Compile(&definition.Definition{Version: testWorkflow.Version, EntryNode: "retry", Steps: []definition.Step{step}}, registry)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := NewProtocolFixtureWithDefinition(root, compiled, registry, 1)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshot.State, report.Snapshot.State) {
		t.Fatal("report did not retain the actual persisted state")
	}
	attempt := snapshot.State.ActiveAttempts()[workflow.TaskKey{Node: "retry", Step: "retry.worker"}]
	if attempt.BusinessFailures != 0 || attempt.BudgetExhausted() || len(snapshot.State.RejectedResults) != 4 {
		t.Fatal("transient failures consumed the original attempt", attempt, snapshot.State.RejectedResults)
	}
	for _, rejected := range snapshot.State.RejectedResults {
		if rejected.Payload.FailureClass != definition.FailureTransientEngine || rejected.Payload.Outcome != workflow.OutcomeRuntimeError {
			t.Fatal("retry report lost original failure content")
		}
	}
}

func TestHarnessRegisteredScenarioCensus(t *testing.T) {
	for _, scenario := range []string{
		"revision-sequence", "idempotency", "freshness", "concurrent-submit", "cas",
		"lock-recovery", "lifecycle", "invalid-events",
		"result-before-receipt", "next-sequence", "failure-routing",
	} {
		t.Run(scenario, func(t *testing.T) {
			report, err := RunHarness(HarnessOptions{ProjectRoot: t.TempDir(), Scenario: scenario})
			if err != nil {
				t.Fatalf("%s: %v\nreport=%+v", scenario, err, report)
			}
			if report.Status != "PASS" {
				t.Fatalf("%s status = %s", scenario, report.Status)
			}
		})
	}
	for _, mode := range []string{"transient", "nontransient", "unknown", "receipt-one", "receipt-multiple", "receipt-none"} {
		t.Run("interruption/"+mode, func(t *testing.T) {
			report, err := RunHarness(HarnessOptions{ProjectRoot: t.TempDir(), Scenario: "interruption", Interruption: mode})
			if err != nil {
				t.Fatalf("%s: %v\nreport=%+v", mode, err, report)
			}
			if len(report.Snapshot.State.ActiveAttempts()) != 1 || report.Metadata["execution"] == nil {
				t.Fatalf("%s lost its original business obligation: %+v", mode, report)
			}
		})
	}
	t.Run("request-decision", func(t *testing.T) {
		root := t.TempDir()
		request, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "submit-request", EventID: "census-request"})
		if err != nil {
			t.Fatal(err)
		}
		token := request.Freshness["census-request"]
		decisionReport, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "submit-decision", EventID: "census-decision", RequestID: "census-request", PayloadDigest: token})
		if err != nil {
			t.Fatal(err)
		}
		if len(decisionReport.Acceptances) != 1 || decisionReport.Acceptances[0].Status != "ACCEPTED" {
			t.Fatalf("decision report = %+v", decisionReport)
		}
	})
}

func TestHarnessNamedFaultCensus(t *testing.T) {
	persistencePoints := []persistence.FaultPoint{
		persistence.FaultIntentBefore, persistence.FaultIntentAfter,
		persistence.FaultTempSyncBefore, persistence.FaultTempSyncAfter,
		persistence.FaultExecuteBefore, persistence.FaultExecuteAfter,
		persistence.FaultObserveBefore,
		persistence.FaultCommitResponseLost,
	}
	for _, point := range persistencePoints {
		t.Run(string(point), func(t *testing.T) {
			root := t.TempDir()
			if _, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "fault", Fault: string(point)}); !errors.Is(err, persistence.ErrInjectedCrash) {
				t.Fatalf("fault %s error = %v", point, err)
			}
			recovered, err := RunHarness(HarnessOptions{ProjectRoot: root, Scenario: "recover"})
			if err != nil {
				t.Fatalf("recover %s: %v", point, err)
			}
			for _, path := range recovered.Paths {
				if filepath.Ext(path) == ".tmp" || path == "engine-state/state.json.intent" {
					t.Fatalf("fault %s left artifact %q", point, path)
				}
			}
		})
	}
	for _, point := range []persistence.FaultPoint{
		FaultSpawnAfterAttach, FaultResultBeforeReceipt,
		FaultSubmitResponseLost,
	} {
		t.Run(string(point), func(t *testing.T) {
			if _, err := RunHarness(HarnessOptions{ProjectRoot: t.TempDir(), Scenario: "fault", Fault: string(point)}); !errors.Is(err, ErrInjected) {
				t.Fatalf("fault %s error = %v", point, err)
			}
		})
	}
}
