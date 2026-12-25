package testkit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func fixtureWithAction(t *testing.T) (*ProtocolFixture, string) {
	t.Helper()
	root := t.TempDir()
	fixture, err := NewProtocolFixture(root)
	if err != nil {
		t.Fatalf("new protocol fixture: %v", err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil {
		t.Fatalf("prepare ready: %v", err)
	}
	if len(issued) != 1 {
		t.Fatalf("issued actions = %+v, want one action", issued)
	}
	return fixture, issued[0].ActionID
}

func TestFaultPlanIsNamedAndSingleTrigger(t *testing.T) {
	plan := NewFaultPlan()
	plan.Arm(persistence.FaultIntentAfter)
	if err := plan.Inject(persistence.FaultIntentAfter); !errors.Is(err, ErrInjected) {
		t.Fatalf("first injection = %v, want ErrInjected", err)
	}
	if err := plan.Inject(persistence.FaultIntentAfter); err != nil {
		t.Fatalf("second injection = %v, want nil", err)
	}
	if plan.Count(persistence.FaultIntentAfter) != 1 {
		t.Fatalf("consumed count = %d, want 1", plan.Count(persistence.FaultIntentAfter))
	}
	if calls := plan.Calls(); !reflect.DeepEqual(calls, []persistence.FaultPoint{persistence.FaultIntentAfter, persistence.FaultIntentAfter}) {
		t.Fatalf("calls = %v", calls)
	}
}

func TestFakeHostSpawnCrashDoesNotRepeatSideEffect(t *testing.T) {
	fixture, actionID := fixtureWithAction(t)
	fixture.Faults.Arm(FaultSpawnAfterAttach)
	if result, err := fixture.Host.Spawn(actionID, "agent-1", "spawned"); !errors.Is(err, ErrInjected) || result.Calls != 1 {
		t.Fatalf("crashed spawn result=%+v err=%v", result, err)
	}
	summary, err := Summarize(fixture.Engine)
	if err != nil {
		t.Fatalf("summary after crashed spawn: %v", err)
	}
	if summary.RegisteredExecutions != 0 || summary.PendingActions != 1 {
		t.Fatalf("crashed spawn summary = %+v", summary)
	}
	result, err := fixture.Host.Spawn(actionID, "agent-1", "spawned")
	if err != nil {
		t.Fatalf("attach retry: %v", err)
	}
	if result.Calls != 1 || fixture.Host.SpawnCalls(actionID) != 1 {
		t.Fatalf("spawn was repeated: result=%+v calls=%d", result, fixture.Host.SpawnCalls(actionID))
	}
	if result.Acceptance.Status != "ACCEPTED" {
		t.Fatalf("attach acceptance = %+v", result.Acceptance)
	}
}

func TestFakeWorkerResultBeforeReceiptReplaysAfterRestart(t *testing.T) {
	fixture, actionID := fixtureWithAction(t)
	// 首发派发落在产品审载体步上：结果必须携带审查证据，载体完成才走审查
	// 账投影、补位签发技术审步。
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	mark := snapshot.State.PendingActions()[actionID].ReviewSeries
	acceptance, err := fixture.Worker.ReviewResultBeforeReceipt(actionID, mark, "sha256:result")
	if err != nil {
		t.Fatalf("result before receipt: %v", err)
	}
	if acceptance.Status != "STAGED" {
		t.Fatalf("staged acceptance = %+v", acceptance)
	}
	summary, err := Summarize(fixture.Engine)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary.PendingResults != 1 || summary.Results != 0 || summary.PendingActions != 1 {
		t.Fatalf("staged summary = %+v", summary)
	}
	restarted, report, err := fixture.Restart()
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if report.Outcome != persistence.RecoveryClean {
		t.Fatalf("restart recovery = %+v, want clean", report)
	}
	if _, err := restarted.Host.Spawn(actionID, "agent-1", "spawned"); err != nil {
		t.Fatalf("receipt after restart: %v", err)
	}
	if _, err := restarted.Host.Finish("completed-after-restart", actionID, workflow.ExecutionCompleted); err != nil {
		t.Fatal(err)
	}
	snapshot, err = restarted.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	verifyFakeReviewFixture(t, restarted.Engine, snapshot.State.Results[actionID])
	summary, err = Summarize(restarted.Engine)
	if err != nil {
		t.Fatalf("summary after receipt: %v", err)
	}
	// 产品审步落定后补位签发技术审步（review.readiness）：结果清账、
	// pending 换成下一条审查派发。
	if summary.PendingResults != 0 || summary.Results != 1 || summary.PendingActions != 1 {
		t.Fatalf("settled summary = %+v", summary)
	}
	snapshot, err = restarted.Engine.Load()
	if err != nil {
		t.Fatalf("load settled state: %v", err)
	}
	refill, ok := snapshot.State.PendingActions()[actionIDOfStep(snapshot.State, "review.readiness")]
	if !ok || refill.Step != "review.readiness" {
		t.Fatalf("settled pending actions = %+v, want the refilled review.readiness dispatch", snapshot.State.PendingActions())
	}
}

// The synthetic worker and independent actor are separate protocol inputs.
// This actor accepts only the declared fake complete/no-finding review after
// checking its original receipted source and confirmed fixture requirement.
func verifyFakeReviewFixture(t *testing.T, engine *runstate.Control, expected workflow.WorkerResult) {
	t.Helper()
	snapshot, err := engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	state := snapshot.State
	source := state.Results[expected.ActionID]
	_, execution, err := state.Execution(source.Execution)
	if err != nil || !reflect.DeepEqual(source, expected) || source.Review == nil || source.Review.DispatchID != source.ActionID || source.Review.RequirementRevision != state.RequirementRevision() || source.Provider != "fake-host" || execution.Reference.Provider != source.Provider || execution.Termination() == nil || source.PayloadDigest == "" || source.Review.Status != "PASS" || source.Review.Message != "fake review round" || len(source.Review.Findings) != 0 || len(state.PendingReviewVerifications()) != 1 || state.ReviewSeries.ProductReview.Completed() != 0 {
		t.Fatalf("independent synthetic actor received another source or declared semantic scenario: %+v", source)
	}
	observation := workflow.Event{ID: workflow.EventID("independent-fixture:" + source.ActionID), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: source.ActionID, Review: &workflow.ReviewVerificationObservation{ResultDigest: source.Digest, Verification: review.OperatorVerification{Checks: review.RequiredVerificationChecks(), Evidence: "Independent synthetic actor compared the exact fake-host result, original spawn receipt, confirmed fixture requirement, complete declared review and no-finding normal scenario. This fixture has no filesystem defect or severity claim."}}}}
	if accepted, err := engine.Submit(observation, runstate.Observation{}); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("independent synthetic actor rejected: %+v %v", accepted, err)
	}
}

// actionIDOfStep 返回 state 中落在给定步骤上的 actionID（无则空串）。
func actionIDOfStep(state *workflow.State, step string) string {
	for id, pending := range state.PendingActions() {
		if pending.Step == step {
			return id
		}
	}
	return ""
}

func TestSubmitResponseLossIsIdempotent(t *testing.T) {
	fixture, actionID := fixtureWithAction(t)
	if _, err := fixture.Host.Spawn(actionID, "agent-1", "spawned"); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	fixture.Faults.Arm(FaultSubmitResponseLost)
	acceptance, err := fixture.Worker.ReviewResult(actionID, review.ProductReview, "sha256:result")
	if !errors.Is(err, ErrInjected) || acceptance.Status != "ACCEPTED" {
		t.Fatalf("response-loss result=%+v err=%v", acceptance, err)
	}
	before, err := Summarize(fixture.Engine)
	if err != nil {
		t.Fatalf("summary before retry: %v", err)
	}
	retry, err := fixture.Worker.ReviewResult(actionID, review.ProductReview, "sha256:result")
	if err != nil {
		t.Fatalf("result retry: %v", err)
	}
	if retry.Status != "DUPLICATE" {
		t.Fatalf("retry acceptance = %+v", retry)
	}
	after, err := Summarize(fixture.Engine)
	if err != nil {
		t.Fatalf("summary after retry: %v", err)
	}
	if after.Revision != before.Revision+1 {
		t.Fatalf("retry event ID was not durably consumed: before=%+v after=%+v", before, after)
	}
	before.Revision = 0
	after.Revision = 0
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("retry repeated protocol effects: before=%+v after=%+v", before, after)
	}
}

func TestConcurrentSubmitLeavesOneCanonicalState(t *testing.T) {
	fixture, _ := fixtureWithAction(t)
	requestA := RequestEvent("request-a", workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Cancel abort"})
	requestB := RequestEvent("request-b", workflow.ControlAbort, workflow.AskOption{ID: "yes", Label: "yes"})
	var acceptances [2]workflow.Acceptance
	var mu sync.Mutex
	results := SubmitConcurrently(
		func() (workflow.Acceptance, error) {
			observedInput, err := fixture.VCS.Observe()
			if err != nil {
				return workflow.Acceptance{}, err
			}
			acceptance, err := fixture.Engine.Submit(requestA, observedInput)
			mu.Lock()
			acceptances[0] = acceptance
			mu.Unlock()
			return acceptance, err
		},
		func() (workflow.Acceptance, error) {
			observedInput, err := fixture.VCS.Observe()
			if err != nil {
				return workflow.Acceptance{}, err
			}
			acceptance, err := fixture.Engine.Submit(requestB, observedInput)
			mu.Lock()
			acceptances[1] = acceptance
			mu.Unlock()
			return acceptance, err
		},
	)
	for i, err := range results {
		if err == nil {
			continue
		}
		if !errors.As(err, new(*persistence.LockHeldError)) && !errors.As(err, new(*persistence.RevisionConflictError)) {
			t.Fatalf("concurrent submit %d: %v", i, err)
		}
		request := requestA
		if i == 1 {
			request = requestB
		}
		observedInput, fingerprintErr := fixture.VCS.Observe()
		if fingerprintErr != nil {
			t.Fatalf("retry fingerprint %d: %v", i, fingerprintErr)
		}
		acceptance, retryErr := fixture.Engine.Submit(request, observedInput)
		if retryErr != nil {
			t.Fatalf("retry concurrent submit %d: %v", i, retryErr)
		}
		mu.Lock()
		acceptances[i] = acceptance
		mu.Unlock()
	}
	if acceptances[0].Status != "ACCEPTED" || acceptances[1].Status != "ACCEPTED" {
		t.Fatalf("concurrent acceptances = %+v", acceptances)
	}
	snapshot, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("load after concurrent submit: %v", err)
	}
	if snapshot.Revision != 6 || len(snapshot.State.PendingAsks) != 2 || len(snapshot.State.Events) != 2 {
		t.Fatalf("concurrent state = revision %d asks %d events %d", snapshot.Revision, len(snapshot.State.PendingAsks), len(snapshot.State.Events))
	}
}

func TestLateExecutionResultIsRecordedObsolete(t *testing.T) {
	fixture, actionID := fixtureWithAction(t)
	if _, err := fixture.Host.SpawnEvent("interrupted-spawn", actionID, "interrupted-agent", "spawned"); err != nil {
		t.Fatal(err)
	}
	observedInput, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	original, err := ReserveExecution(fixture.Engine, actionID, observedInput)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Host.Finish("interrupted-stop", actionID, workflow.ExecutionInterrupted); err != nil {
		t.Fatal(err)
	}
	replacement, err := ReserveExecution(fixture.Engine, actionID, observedInput)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Ref.AttemptID != original.Ref.AttemptID || replacement.Ref.ExecutionID == original.Ref.ExecutionID {
		t.Fatalf("replacement = %+v, original = %+v", replacement.Ref, original.Ref)
	}
	late, err := workflow.NewWorkerResultEvent("late-result", actionID, "fake-host", workflow.OutcomePass, "sha256:late", "")
	if err != nil {
		t.Fatalf("late result: %v", err)
	}
	late.Result.Execution = original.Ref
	observedInput, err = fixture.VCS.Observe()
	if err != nil {
		t.Fatalf("fingerprint for late result: %v", err)
	}
	acceptance, err := fixture.Engine.Submit(late, observedInput)
	if err != nil {
		t.Fatalf("submit late result: %v", err)
	}
	if acceptance.Status != "OBSOLETE_EXECUTION" {
		t.Fatalf("late result acceptance = %+v", acceptance)
	}
	summary, err := Summarize(fixture.Engine)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary.PendingActions != 1 || summary.Attempts != 1 {
		t.Fatalf("replacement summary = %+v", summary)
	}
}

func TestExternalFingerprintRecheckBeforeAndAfterWrite(t *testing.T) {
	fixture, actionID := fixtureWithAction(t)
	initial, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatal(err)
	}
	event, err := executionEvent(fixture.Engine, "changed-before-observation", actionID, "agent-1", "spawned", initial)
	if err != nil {
		t.Fatal(err)
	}
	old, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatalf("observe original fingerprint: %v", err)
	}
	if err := fixture.VCS.Write("facts/changed-before.txt", []byte("changed")); err != nil {
		t.Fatalf("change fake VCS: %v", err)
	}
	before, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("load before fingerprint rejection: %v", err)
	}
	if _, err := fixture.Engine.Submit(event, old); err == nil {
		t.Fatal("changed-before fingerprint was accepted")
	} else {
		var changed *persistence.FingerprintChangedError
		if !errors.As(err, &changed) || changed.Committed {
			t.Fatalf("before fingerprint error = %v", err)
		}
	}
	after, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("load after fingerprint rejection: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("before fingerprint rejection changed state")
	}

	calls := 0
	_, err = fixture.Store.Save(persistence.Transaction{
		ExpectedRevision:    after.Revision,
		ExpectedFingerprint: "sha256:changed-before",
		CollectFingerprint: func() (string, error) {
			calls++
			if calls == 1 {
				return "sha256:changed-before", nil
			}
			return "sha256:changed-after", nil
		},
		Content: map[string]any{"kind": "after-fingerprint"},
	})
	if err == nil {
		t.Fatal("changed-after fingerprint was accepted")
	}
	var changed *persistence.FingerprintChangedError
	if !errors.As(err, &changed) || !changed.Committed {
		t.Fatalf("after fingerprint error = %v", err)
	}
	if calls != 2 {
		t.Fatalf("fingerprint collector calls = %d, want 2", calls)
	}
}

func TestFakeVCSTracksAndSnapshotsOnlyExplicitProjectPaths(t *testing.T) {
	project, err := NewIsolatedProject(t.TempDir())
	if err != nil {
		t.Fatalf("new isolated project: %v", err)
	}
	vcs, err := NewFakeVCS(project.Root)
	if err != nil {
		t.Fatalf("new fake VCS: %v", err)
	}
	before, err := vcs.Snapshot()
	if err != nil {
		t.Fatalf("before snapshot: %v", err)
	}
	if err := vcs.Write("state/engine.json", []byte(`{"revision":1}`)); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := vcs.Track("state/engine.json"); err != nil {
		t.Fatalf("track state: %v", err)
	}
	if err := vcs.Track(filepath.Join(project.Root, "stable", "missing")); err == nil {
		t.Fatal("missing delivery path was tracked")
	}
	if err := vcs.Write(".gates/ignored", []byte("ignored")); err != nil {
		t.Fatalf("write ignored: %v", err)
	}
	after, err := vcs.Snapshot()
	if err != nil {
		t.Fatalf("after snapshot: %v", err)
	}
	changes := vcs.Diff(before, after)
	if len(changes) != 1 || changes[0].Path != "state/engine.json" {
		t.Fatalf("snapshot changes = %+v", changes)
	}
	if got := vcs.Tracked(); !reflect.DeepEqual(got, []string{"state/engine.json"}) {
		t.Fatalf("tracked paths = %v", got)
	}
	first, err := vcs.Commit("harness")
	if err != nil {
		t.Fatalf("first commit: %v", err)
	}
	second, err := vcs.Commit("harness")
	if err != nil {
		t.Fatalf("second commit: %v", err)
	}
	if first != second {
		t.Fatalf("same snapshot commit is not deterministic: first=%+v second=%+v", first, second)
	}
	if _, err := vcs.Observe(); err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
}

func TestIsolatedProjectInstalledEnvironmentIsSeparate(t *testing.T) {
	project, err := NewIsolatedProject(t.TempDir())
	if err != nil {
		t.Fatalf("new project: %v", err)
	}
	before, err := project.Snapshot()
	if err != nil {
		t.Fatalf("before snapshot: %v", err)
	}
	marker := filepath.Join(project.Root, "state", "harness-marker")
	if err := os.WriteFile(marker, []byte("engine"), 0o600); err != nil {
		t.Fatalf("write isolated marker: %v", err)
	}
	after, err := project.Snapshot()
	if err != nil {
		t.Fatalf("after snapshot: %v", err)
	}
	if changes := (&FakeVCS{Root: project.Root}).Diff(before, after); len(changes) != 1 || changes[0].Path != "state/harness-marker" {
		t.Fatalf("isolated diff = %+v", changes)
	}
	for _, stablePath := range []string{project.StableState, project.StableRun} {
		entries, err := os.ReadDir(stablePath)
		if err != nil {
			t.Fatalf("read stable path %s: %v", stablePath, err)
		}
		if len(entries) != 0 {
			t.Fatalf("stable path %s was written: %v", stablePath, entries)
		}
	}
}

func TestSubmitConcurrentlyHelperDoesNotRaceItsResults(t *testing.T) {
	var mu sync.Mutex
	var order []string
	results := SubmitConcurrently(
		func() (workflow.Acceptance, error) {
			mu.Lock()
			order = append(order, "a")
			mu.Unlock()
			return workflow.Acceptance{Status: "ACCEPTED"}, nil
		},
		func() (workflow.Acceptance, error) {
			mu.Lock()
			order = append(order, "b")
			mu.Unlock()
			return workflow.Acceptance{Status: "ACCEPTED"}, nil
		},
	)
	if results[0] != nil || results[1] != nil || len(order) != 2 {
		t.Fatalf("concurrent helper results=%v order=%v", results, order)
	}
	if fmt.Sprint(order) == "[]" {
		t.Fatal("concurrent helper did not invoke callbacks")
	}
}
