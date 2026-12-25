package app

import (
	"bytes"
	"context"
	"encoding/json"
	"formal-gates/internal/app/runstate"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"errors"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestOnlyOriginalControllerClaimsExecution(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	other := session
	other.Parent = currentParentSession
	other.Caller = host.Call{Provider: host.Codex, Session: currentParentSession}
	if result, err := f.AdmitAndAdvance(context.Background(), other); err != nil || len(result.Operations) != 0 {
		t.Fatal("another conversation received the execution", result.Operations, err)
	}
	snapshot, err := f.engine.Load()
	if err != nil || len(snapshot.State.Attempts) != 1 {
		t.Fatal("expected one issued attempt", err)
	}
	for _, attempt := range snapshot.State.Attempts {
		if len(attempt.Executions) != 0 {
			t.Fatal("refused claim left an execution")
		}
		if operation, err := f.prepareExecution(t.Context(), attempt.IssuedAction.ActionID, other); operation != nil || err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") {
			t.Fatal("another conversation claimed the execution", operation, err)
		}
	}
	op := onlyExecution(t, executionAdvance(t, f, session))
	if op.Parent != originalParentSession {
		t.Fatal("execution did not bind the original controller")
	}
	owners, err := f.dependencies.ParentRuns(f.root, originalParentSession, "")
	if err != nil || len(owners) != 1 || owners[0].Err != nil || owners[0].Owner.runID != f.runID {
		t.Fatal("original controller cannot find its run", err)
	}
	owners, err = f.dependencies.ParentRuns(f.root, "unrelated-parent", "")
	if err != nil || len(owners) != 0 {
		t.Fatal("unrelated parent acquired a run", err)
	}
	executionAdvance(t, f, session, executionEvent(t, executionStarted(t, op)))
	if _, err := f.QueueWorkerMessage(1, "Keep this message for the original child"); err != nil {
		t.Fatal(err)
	}
	for _, connection := range []Session{
		{Provider: host.Codex, Parent: "unrelated-parent", ReceiveOperations: func() bool { return true }},
		{Provider: host.DeepSeek, Parent: session.Parent, ReceiveOperations: func() bool { return true }},
	} {
		result, err := f.AdmitAndAdvance(context.Background(), connection)
		if err != nil || len(result.Operations) != 0 || len(result.Blocked) == 0 {
			t.Fatal("unrelated connection received original native work", err)
		}
	}
	request := testkit.RequestEvent("stop-current-parent", workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	if _, _, _, err := f.submit(request, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	token, err := f.Freshness(string(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	decision, err := workflow.NewDecideEvent("stop-current-parent-decision", workflow.RequestID(request.ID), token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.submit(decision, "USER_INTERACTION", true); err != nil {
		t.Fatal(err)
	}
	wrong := session
	wrong.Parent = "unrelated-parent"
	result, err := f.AdmitAndAdvance(context.Background(), wrong)
	if err != nil || len(result.Operations) != 0 || len(result.Blocked) == 0 {
		t.Fatal("unrelated parent received a Stop", err)
	}
	result = executionAdvance(t, f, session)
	stopped := false
	for _, operation := range result.Operations {
		stopped = stopped || operation.Kind == workflow.ExecutionStop && operation.Ref == op.Ref && operation.Parent == op.Parent
	}
	if !stopped {
		t.Fatal("original parent lost its exact Stop")
	}
}

func TestCancelledRunnerPreparationLeavesOriginalWorkForNextCall(t *testing.T) {
	f, session := executionApplication(t, host.DeepSeek)
	issued, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bind := f.dependencies.NativeExecutionBinding
	f.dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		binding, err := bind(provider, values)
		cancel()
		return binding, err
	}
	cancelled, err := f.AdmitAndAdvance(ctx, session)
	if !errors.Is(err, context.Canceled) || len(cancelled.Operations) != 0 || len(cancelled.Run.Attempts) != 1 {
		t.Fatal("cancelled preparation did not leave its original duty pending", cancelled.Operations, err)
	}
	var original workflow.ExecutionRef
	for _, attempt := range cancelled.Run.Attempts {
		execution, ok := attempt.CurrentExecution()
		if !ok || execution.ClaimRevision != 0 {
			t.Fatal("cancelled preparation claimed its original start", execution)
		}
		original = workflow.ExecutionRef{RunID: cancelled.Run.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
		for _, name := range []string{"native-request.json", "request.json"} {
			if _, err := os.Stat(filepath.Join(ExecutionDirectory(issued.WorkerMaterials[attempt.ActionID], original), name)); !os.IsNotExist(err) {
				t.Fatal("cancelled preparation published its original request", name, err)
			}
		}
	}
	operation := onlyExecution(t, executionAdvance(t, f, session))
	if operation.Kind != workflow.ExecutionStart || operation.Ref != original || operation.Parent != "" || operation.Material != issued.WorkerMaterials[operation.Material.ActionID] {
		t.Fatal("next call did not claim its exact original runner duty", operation.Kind, operation.Ref, operation.Material)
	}
	body, err := os.ReadFile(filepath.Join(operation.Directory, "native-request.json"))
	if err != nil || !bytes.Equal(body, operation.Request) {
		t.Fatal("next call published different original bytes", err)
	}
}

func TestExecutionPreparationCannotOverwriteAClaimedSelection(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	bind := f.dependencies.NativeExecutionBinding
	f.dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		if !once.Swap(true) {
			close(entered)
			<-resume
		}
		return bind(provider, values)
	}
	type completed struct {
		value AdvanceResult
		err   error
	}
	done := make(chan completed, 1)
	go func() {
		value, err := f.AdmitAndAdvance(context.Background(), session)
		done <- completed{value, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("original preparation did not reach its configuration binding")
	}
	t.Cleanup(func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	})
	testkit.ConfigureNativePaths(t, f.root, host.Codex, host.DeepSeek)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(f.root, home, "project", "execution", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.DeepSeek}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	other, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	current := onlyExecution(t, executionAdvance(t, other, session))
	if current.Kind != workflow.ExecutionStart || current.Provider != host.DeepSeek || current.Parent != "" {
		t.Fatal("new selection did not claim its original runner transport")
	}
	path := filepath.Join(current.Directory, "native-request.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	supervisorPath := filepath.Join(current.Directory, "request.json")
	supervisorRequest, err := os.ReadFile(supervisorPath)
	if err != nil {
		t.Fatal(err)
	}
	var supervisor any
	decoder := json.NewDecoder(bytes.NewReader(supervisorRequest))
	decoder.UseNumber()
	if err := decoder.Decode(&supervisor); err != nil {
		t.Fatal(err)
	}
	digest, err := proofcodec.CanonicalDigest(supervisor)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	process := exec.Command(executable, "-test.run=^TestClaimedWorkerProcess$")
	process.Env = append(os.Environ(), "FORMAL_GATES_CLAIMED_PROCESS=1")
	harness.DetachSupervisor(process)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Process.Kill(); _ = process.Wait() })
	pid := process.Process.Pid
	started, ok := proofcodec.ProcessCreationTime(pid)
	if !ok {
		t.Fatal("original supervisor creation time is unavailable")
	}
	pgid, err := proofcodec.NativeProcessGroupID(pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testkit.WriteProcessEvidence(current.Directory, pid, pgid, started, digest); err != nil {
		t.Fatal(err)
	}
	probe := current
	probe.Kind = workflow.ExecutionObserve
	fact, err := harness.PerformExecution(t.Context(), probe, harness.ExecutionServices{})
	if err != nil || fact.Kind != workflow.ExecutionRunning || fact.Ref != current.Ref || fact.RequestDigest != current.RequestDigest {
		t.Fatal("current selection did not register its original supervisor", fact, err)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, _, err := other.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("original process observation was not accepted", accepted, err)
	}
	close(resume)
	late := <-done
	if late.err != nil || len(late.value.Blocked) != 0 {
		t.Fatal("late preparer did not observe the actual claim", late.err, late.value.Blocked)
	}
	observed := onlyExecution(t, late.value)
	if observed.Kind != workflow.ExecutionObserve || observed.Ref != current.Ref || observed.RequestDigest != current.RequestDigest ||
		observed.Provider != current.Provider || !observed.Choice.Equal(current.Choice) || observed.Material != current.Material ||
		observed.SourceResult != current.SourceResult || !bytes.Equal(observed.Request, before) {
		t.Fatal("late preparer issued a second Start or retained its stale request")
	}
	observedFact, err := harness.PerformExecution(t.Context(), observed, harness.ExecutionServices{})
	if err != nil || observedFact.Kind != workflow.ExecutionRunning || observedFact.EventID != fact.EventID ||
		!bytes.Equal(observedFact.Reference.Payload, fact.Reference.Payload) || !harness.NativeJobAlive(current.Directory) {
		t.Fatal("late preparer did not observe the same live original supervisor", observedFact, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("late preparer overwrote claimed request bytes", err)
	}
	if after, err := os.ReadFile(supervisorPath); err != nil || !bytes.Equal(supervisorRequest, after) {
		t.Fatal("late preparer changed the original supervisor request", err)
	}
	t.Logf("one original supervisor PID %d, one signed execution %s, late receiver %s", pid, current.Ref.ExecutionID, observed.Kind)
}

func TestExecutionPreparationUsesCurrentTerminationAfterConcurrentClaim(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	bind := f.dependencies.NativeExecutionBinding
	f.dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		if !once.Swap(true) {
			close(entered)
			<-resume
		}
		return bind(provider, values)
	}
	t.Cleanup(func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	})
	type completed struct {
		value AdvanceResult
		err   error
	}
	done := make(chan completed, 1)
	go func() {
		value, err := f.AdmitAndAdvance(t.Context(), session)
		done <- completed{value, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("preparation did not reach its original binding")
	}
	current := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, current)
	executionAdvance(t, f, session, executionEvent(t, started))
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionFailed, "original-native-failure"
	ended.FailureClass, ended.Reason = definition.FailureUserActionRequired, "The original native execution needs a user decision"
	result, err := f.AdmitAndAdvance(t.Context(), session, executionEvent(t, ended))
	if err != nil || len(result.Run.PendingAsks) != 1 {
		t.Fatal("concurrent owner did not reach the original recovery decision", err)
	}
	request := filepath.Join(current.Directory, "native-request.json")
	before, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	close(resume)
	late := <-done
	if late.err != nil || len(late.value.Operations) != 0 || len(late.value.Run.PendingAsks) != 1 || late.value.Run.PendingAsks[0].RequestID != result.Run.PendingAsks[0].RequestID {
		t.Fatal("late preparation did not return the current original recovery boundary", late.err, len(late.value.Operations))
	}
	after, err := os.ReadFile(request)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("late preparation changed the original claimed request", err)
	}
}

func TestExecutionReplacesUnclaimedPreparationAfterConfigurationChange(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var action string
	for id := range run.PendingActions {
		action = id
	}
	interrupted := errors.New("original claim publication interrupted")
	var requestPath string
	store, err := persistence.NewStore(f.stateDir, runPersistenceConfig(persistence.Config{
		PackageDigest: f.envelope.PackageDigest, DefinitionSource: f.envelope.DefinitionSource,
		InstalledTargetIdentity: f.envelope.InstalledTargetIdentity, AcquireAdmission: f.admission.acquire,
		FaultInjector: func(point persistence.FaultPoint) error {
			if point != persistence.FaultIntentBefore {
				return nil
			}
			snapshot, err := f.engine.Load()
			if err != nil {
				return err
			}
			attempt, ok := snapshot.State.AttemptForAction(action)
			if !ok {
				return nil
			}
			ref, ok := snapshot.State.ExecutionRef(attempt.Task)
			if !ok {
				return nil
			}
			path := filepath.Join(ExecutionDirectory(run.WorkerMaterials[action], ref), "native-request.json")
			if _, err := os.Stat(path); os.IsNotExist(err) {
				return nil
			} else if err != nil {
				return err
			}
			requestPath = path
			return interrupted
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	configuration := workflow.Config{}
	configuration.Definition, configuration.Registry = f.definition, definition.WorkflowRegistry()
	configuration.NativeRoot, configuration.Capacity = f.root, storedRunCapacity(t, f)
	engine, err := runstate.New(store, configuration, f.dependencies.runSources(f.root, f.admission, f.runtimeFiles))
	if err != nil {
		t.Fatal(err)
	}
	f.store, f.engine = store, engine
	if _, err := f.prepareExecution(t.Context(), action, session); !errors.Is(err, interrupted) {
		t.Fatal("original pre-claim publication was not interrupted", err)
	}
	prepared, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, ok := snapshot.State.AttemptForAction(action)
	if !ok {
		t.Fatal("interruption lost original obligation")
	}
	execution, ok := attempt.CurrentExecution()
	if !ok || execution.ClaimRevision != 0 || execution.RequestDigest != "" {
		t.Fatal("preparation failure claimed an unstarted writer")
	}
	testkit.ConfigureNativePaths(t, f.root, host.Codex, host.DeepSeek)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(f.root, home, "project", "execution", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.DeepSeek}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reopened, err := f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	operation := onlyExecution(t, executionAdvance(t, reopened, session))
	if operation.Kind != workflow.ExecutionStart || operation.Ref.ExecutionID != execution.ID || operation.Ref.AttemptID != attempt.ID || operation.Provider != host.DeepSeek || operation.Parent != "" {
		t.Fatal("unclaimed original slot did not use the new configured runner")
	}
	claimed, err := os.ReadFile(requestPath)
	if err != nil || bytes.Equal(prepared, claimed) || !bytes.Equal(claimed, operation.Request) {
		t.Fatal("stale preparation blocked or replaced claimed original request", err)
	}
	repeated := onlyExecution(t, executionAdvance(t, reopened, session))
	unchanged, err := os.ReadFile(requestPath)
	if err != nil || repeated.Kind != workflow.ExecutionStart || repeated.Ref != operation.Ref ||
		repeated.Provider != operation.Provider || !repeated.Choice.Equal(operation.Choice) || repeated.Locator != operation.Locator ||
		repeated.Material != operation.Material || repeated.RequestDigest != operation.RequestDigest ||
		!bytes.Equal(claimed, unchanged) || !bytes.Equal(repeated.Request, claimed) {
		t.Fatal("the unstarted runner did not retain its original signed request", repeated, err)
	}
	if _, err := os.Stat(filepath.Join(operation.Directory, "process.json")); !os.IsNotExist(err) {
		t.Fatal("a receiver-only retry crossed the supervisor boundary", err)
	}
}
