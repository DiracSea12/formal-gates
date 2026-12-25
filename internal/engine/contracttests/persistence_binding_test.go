package contracttests

import (
	"errors"
	"os"
	"reflect"
	"sort"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func persistenceFixtureRejectCode(t *testing.T, err error, want string) {
	t.Helper()
	var rejected *workflow.RejectedError
	if !errors.As(err, &rejected) || rejected.Code != want {
		t.Fatalf("error = %v, want protocol code %s", err, want)
	}
}

func persistenceFixtureUnchanged(t *testing.T, before workflow.Snapshot, engine *runstate.Control) {
	t.Helper()
	after, err := engine.Load()
	if err != nil {
		t.Fatalf("Load after rejected operation: %v", err)
	}
	if after.Revision != before.Revision || !reflect.DeepEqual(after.State, before.State) {
		t.Fatalf("rejected operation changed state: revision %d -> %d", before.Revision, after.Revision)
	}
}

func persistenceFixtureLiveLedger(t *testing.T, engine *runstate.Control, task workflow.TaskKey, attempt workflow.Attempt, pending workflow.PendingAction, status workflow.TaskStatus, revision uint64) {
	t.Helper()
	snapshot, err := engine.Load()
	if err != nil {
		t.Fatalf("Load live task state: %v", err)
	}
	if snapshot.Revision != revision || snapshot.State.TaskStatusOf(task) != status {
		t.Fatalf("live task revision/status = %d/%s, want %d/%s", snapshot.Revision, snapshot.State.TaskStatusOf(task), revision, status)
	}
	if len(snapshot.State.Expected) != 1 || snapshot.State.Expected[0] != task {
		t.Fatalf("expected ledger = %v, want [%s]", snapshot.State.Expected, task.String())
	}
	currentAttempt, ok := snapshot.State.CurrentAttempt(task)
	if !ok || !reflect.DeepEqual(currentAttempt, attempt) || len(snapshot.State.Attempts) != 1 {
		t.Fatalf("current Attempt = %+v present=%v, want exactly %+v", currentAttempt, ok, attempt)
	}
	currentPending, ok := snapshot.State.PendingActions()[pending.ActionID]
	if !ok || !reflect.DeepEqual(currentPending, pending) || len(snapshot.State.PendingActions()) != 1 {
		t.Fatalf("pending action = %+v present=%v, want exactly %+v", currentPending, ok, pending)
	}
}

// persistenceFixtureStateArtifacts 是状态目录的期望常驻集合：state.json 之外，
// write.lock 是持久的目录互斥工件（内核文件锁永不删除）。
var persistenceFixtureStateArtifacts = []string{"state.json", "write.lock"}

func persistenceFixtureArtifactNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

func TestPersistenceProtocolNativeExecutionMaintainsExpectedAttemptLedger(t *testing.T) {
	fixture, err := testkit.NewProtocolFixture(t.TempDir())
	if err != nil {
		t.Fatalf("NewProtocolFixture: %v", err)
	}
	issued, err := fixture.PrepareReady()
	if err != nil || len(issued) != 1 {
		t.Fatalf("PrepareReady: actions=%v err=%v", issued, err)
	}
	action := issued[0]
	baseline, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("Load issued state: %v", err)
	}
	attempt, ok := baseline.State.CurrentAttempt(action.Task)
	if !ok || attempt.ActionID != action.ActionID || attempt.ID == "" || attempt.Bindings.Task != action.Task || attempt.Bindings.Snapshot == "" || attempt.Bindings.Responsibility != "fake-host" || attempt.Plan.PlanDigest == "" || attempt.Plan.DefinitionDigest == "" || attempt.Plan.StateDigest == "" || attempt.Plan.ObservationDigest == "" {
		t.Fatalf("issued Attempt = %+v present=%v", attempt, ok)
	}
	pending, ok := baseline.State.PendingActions()[action.ActionID]
	if !ok || pending.ActionID != action.ActionID || pending.Task != action.Task || pending.Step != string(attempt.Step) || pending.AttemptID != attempt.ID {
		t.Fatalf("pending action = %+v present=%v", pending, ok)
	}
	persistenceFixtureLiveLedger(t, fixture.Engine, action.Task, attempt, pending, workflow.TaskIssued, baseline.Revision)
	observedInput, err := fixture.VCS.Observe()
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	operation := reserveFixtureExecution(t, fixture, action.ActionID)
	bound, err := fixture.Engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	foreign := nativeFixtureEvent(t, operation, "foreign-progress", workflow.ExecutionRunning, "native-worker", "")
	foreign.Execution.Ref.ExecutionID = "missing-execution"
	if _, err := fixture.Engine.Submit(foreign, observedInput); err == nil {
		t.Fatal("foreign execution progress was accepted")
	} else {
		persistenceFixtureRejectCode(t, err, workflow.CodeStaleAttempt)
	}
	persistenceFixtureUnchanged(t, bound, fixture.Engine)
	attempt, _ = bound.State.CurrentAttempt(action.Task)
	for _, kind := range []workflow.ExecutionObservationKind{workflow.ExecutionStarted, workflow.ExecutionRunning} {
		event := nativeFixtureEvent(t, operation, workflow.EventID(kind), kind, "native-worker", "")
		accepted, err := fixture.Engine.Submit(event, observedInput)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatalf("native observation %s = %+v err=%v", kind, accepted, err)
		}
		attempt.Executions[0].Reference = event.Execution.Reference
		attempt.Executions[0].Observed = event.Execution
		persistenceFixtureLiveLedger(t, fixture.Engine, action.Task, attempt, pending, workflow.TaskIssued, accepted.Revision)
	}
	accepted, err := fixture.Worker.ResultEventFor("business-result", action.ActionID, pending.ReviewSeries, "sha256:result")
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("business result did not settle the original duty", accepted, err)
	}
	final, err := fixture.Engine.Load()
	if err != nil {
		t.Fatalf("Load terminal state: %v", err)
	}
	if final.State.TaskStatusOf(action.Task) != workflow.TaskTerminal || len(final.State.Expected) != 0 || len(final.State.ActiveAttempts()) != 0 || len(final.State.Attempts) != 1 || len(final.State.PendingActions()) != 0 {
		t.Fatalf("terminal ledger = status=%s expected=%v attempts=%v pending=%v", final.State.TaskStatusOf(action.Task), final.State.Expected, final.State.Attempts, final.State.PendingActions())
	}
	_, execution, err := final.State.Execution(operation.Ref)
	if err != nil || execution.Termination() == nil || execution.Termination().Cause != workflow.ExecutionCompleted || final.State.Results[action.ActionID].Execution != operation.Ref {
		t.Fatal("the settled duty did not retain its original execution and termination", execution, err)
	}
	if _, ok := final.State.Events[string(foreign.ID)]; ok {
		t.Fatal("foreign execution rejection entered event ledger")
	}
}
