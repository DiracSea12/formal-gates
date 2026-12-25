package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func TestConcurrentRunnerStartsReuseOneOriginalSupervisor(t *testing.T) {
	f, _, services, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer", host.Codex)
	op := issueRunnerForStartTest(t, f, controller)
	archiveExecutionEvidence(t, root, op.Directory)
	gate := runnerClaimGate(t, op.Directory)
	originalRequest := readExecutionBytes(t, filepath.Join(op.Directory, "native-request.json"))
	originalMaterial := readExecutionBytes(t, op.Material.Path)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type result struct {
		fact workflow.ExecutionObservation
		err  error
	}
	settled := make(chan result, 2)
	start := func() {
		go func() {
			fact, err := harness.PerformExecution(ctx, op, services)
			settled <- result{fact, err}
		}()
	}
	start()
	awaitRunnerGate(t, gate, "supervise-", 1)
	waiting, stopWaiting := context.WithTimeout(ctx, 350*time.Millisecond)
	defer stopWaiting()
	if _, err := harness.PerformExecution(waiting, op, services); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("the second caller could not cancel its observation of the pending start", err)
	}
	if wrappers := awaitRunnerGate(t, gate, "supervise-", 1); len(wrappers) != 1 {
		t.Fatal("a pending original start dispatched another supervisor", wrappers)
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "process.json")); !os.IsNotExist(err) {
		t.Fatal("a wrapper entered the claim before release", err)
	}
	start()
	releaseRunnerGate(t, gate)
	var original workflow.NativeHandle
	for range cap(settled) {
		select {
		case value := <-settled:
			fact := value.fact
			if value.err != nil || fact.Ref != op.Ref || fact.RequestDigest != op.RequestDigest ||
				fact.Kind != workflow.ExecutionRunning && fact.Kind != workflow.ExecutionEnded || fact.Reference.Provider != op.Provider {
				t.Fatal("start did not return the original process", fact, value.err)
			}
			if original.Provider != "" && !bytes.Equal(original.Payload, fact.Reference.Payload) {
				t.Fatal("concurrent starts found different supervisors", original, fact.Reference)
			}
			original = fact.Reference
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	var identity struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(original.Payload, &identity); err != nil || identity.PID <= 0 {
		t.Fatal("supervisor has no original PID", original, err)
	}
	exits := awaitRunnerGate(t, gate, "exit-", 1)
	ownerPID := strconv.Itoa(identity.PID)
	diagnostic := string(readExecutionBytes(t, filepath.Join(op.Directory, "supervisor.log")))
	if len(exits) != 1 || exits["exit-"+ownerPID] != "0" || diagnostic != "" {
		t.Fatal("the original supervisor reported the run's next duty as its own failure", identity, exits, diagnostic)
	}
	children := awaitRunnerGate(t, gate, "native-", 1)
	deadline := time.Now().Add(5 * time.Second)
	for coordination.ProcessAlive(identity.PID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(children) != 1 || !harness.NativeJobStopped(op.Directory) {
		t.Fatal("original workload did not run and stop exactly once", children)
	}
	repeated, err := harness.PerformExecution(ctx, op, services)
	if err != nil || repeated.Kind != workflow.ExecutionEnded || repeated.Cause != workflow.ExecutionCompleted ||
		repeated.SourceResult == "" || !bytes.Equal(repeated.Reference.Payload, original.Payload) {
		t.Fatal("known termination reentered the original workload", repeated, err)
	}
	wrong := op
	wrong.Request = append(bytes.Clone(op.Request), '\n')
	wrong.RequestDigest = definition.Digest(wrong.Request)
	if _, err := harness.PerformExecution(ctx, wrong, services); err == nil || !strings.Contains(err.Error(), "published original") {
		t.Fatal("wrong signed bytes read or relaunched the original process", err)
	}
	if !bytes.Equal(originalRequest, readExecutionBytes(t, filepath.Join(op.Directory, "native-request.json"))) ||
		!bytes.Equal(originalMaterial, readExecutionBytes(t, op.Material.Path)) {
		t.Fatal("parallel or repeat start changed the frozen inputs")
	}
	var stored struct{ Content workflow.State }
	readExecutionJSON(t, filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json"), &stored)
	attempt, execution, err := stored.Content.Execution(op.Ref)
	if err != nil || attempt.BusinessFailures != 0 || execution.RequestDigest != op.RequestDigest || len(attempt.Executions) != 1 ||
		attempt.Material == nil || *attempt.Material != op.Material {
		t.Fatal("parallel recovery changed the signed attempt or budget", attempt, execution, err)
	}
	wrappers := awaitRunnerGate(t, gate, "supervise-", 1)
	if len(wrappers) != 1 || wrappers["supervise-"+ownerPID] != op.Directory {
		t.Fatal("the original supervisor was launched more than once", identity, wrappers)
	}
	t.Logf("original %s, supervisor %d, wrappers %v, one original workload %v", op.Ref.ExecutionID, identity.PID, wrappers, children)
}

func TestRunnerStopSealsOriginalClaimBeforeLateSupervisor(t *testing.T) {
	f, dependencies, services, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer", host.Codex)
	op := issueRunnerForStartTest(t, f, controller)
	archiveExecutionEvidence(t, root, op.Directory)
	gate := runnerClaimGate(t, op.Directory)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	closed := make(chan error, 1)
	go func() {
		fact, err := harness.PerformExecution(ctx, op, services)
		if err == nil && (fact.Kind != workflow.ExecutionStartUncertain || fact.Ref != op.Ref) {
			err = errors.New("cancelled receiver did not retain its unconfirmed original start")
		}
		closed <- err
	}()
	wrappers := awaitRunnerGate(t, gate, "supervise-", 1)
	cancel()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("original receiver did not close")
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "process.json")); !os.IsNotExist(err) {
		t.Fatal("the live original wrapper claimed the process before release", err)
	}
	waiting, stopWaiting := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer stopWaiting()
	if _, err := harness.PerformExecution(waiting, op, services); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("the original launcher released its claim window when the foreground caller cancelled", err)
	}
	if pending := awaitRunnerGate(t, gate, "supervise-", 1); len(pending) != 1 {
		t.Fatal("foreground cancellation started a second original supervisor", pending)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, _, err := f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "Cancel the original unstarted runner."})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, decision); err != nil {
		t.Fatal(err)
	}
	stops := make(chan workflow.ExecutionOperation, 4)
	dependencies.PerformExecution = func(ctx context.Context, issued workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if issued.Kind == workflow.ExecutionStart {
			return workflow.ExecutionObservation{}, errors.New("accepted cancellation allowed a new runner launch")
		}
		if issued.Kind == workflow.ExecutionStop {
			stops <- issued
		}
		return harness.PerformExecution(ctx, issued, services)
	}
	f, err = dependencies.Open(root, op.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.AdmitAndAdvance(context.Background(), app.Session{})
	if err != nil || result.Run.Status != "ABORTED" {
		t.Fatal("stop did not settle the original cancellation", result.Run.Status, result.Blocked, err)
	}
	var stopped workflow.ExecutionOperation
	select {
	case stopped = <-stops:
		if stopped.Ref != op.Ref || stopped.RequestDigest != op.RequestDigest || stopped.ControlRequestID == "" || stopped.StopDelivery == 0 || len(stops) != 0 {
			t.Fatal("cancellation did not use one original stop delivery", stopped, len(stops))
		}
	default:
		t.Fatal("cancellation supplied no original stop")
	}
	path := filepath.Join(op.Directory, "process.json")
	receipt := readExecutionBytes(t, path)
	var originalSupervisor any
	decoder := json.NewDecoder(bytes.NewReader(readExecutionBytes(t, filepath.Join(op.Directory, "request.json"))))
	decoder.UseNumber()
	if err := decoder.Decode(&originalSupervisor); err != nil {
		t.Fatal(err)
	}
	digest, err := proofcodec.CanonicalDigest(originalSupervisor)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		PID                 int    `json:"pid"`
		RequestDigest       string `json:"request_digest"`
		NativeRequestDigest string `json:"native_request_digest"`
		StopRequestID       string `json:"stop_request_id"`
		StopDelivery        uint64 `json:"stop_delivery"`
	}
	if err := json.Unmarshal(receipt, &stored); err != nil || stored.PID != 0 || stored.RequestDigest != digest || stored.NativeRequestDigest != op.RequestDigest ||
		stored.StopRequestID != stopped.ControlRequestID || stored.StopDelivery != stopped.StopDelivery {
		t.Fatal("unstarted stop did not retain the precise original receipt", stored, digest, err)
	}
	releaseRunnerGate(t, gate)
	exits := awaitRunnerGate(t, gate, "exit-", 1)
	for marker := range wrappers {
		if exits["exit-"+strings.TrimPrefix(marker, "supervise-")] != "2" {
			t.Fatal("the already running wrapper was not refused after cancellation", wrappers, exits)
		}
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "fixture-native-launcher")); !os.IsNotExist(err) {
		t.Fatal("late wrapper launched a child after cancellation", err)
	}
	observed, err := harness.PerformExecution(context.Background(), op, services)
	if err != nil || observed.Kind != workflow.ExecutionNotStarted || observed.Ref != op.Ref || observed.ControlRequestID != stopped.ControlRequestID ||
		observed.StopDelivery != stopped.StopDelivery || !bytes.Equal(receipt, readExecutionBytes(t, path)) {
		t.Fatal("reopened start did not retain the original cancellation", observed, err)
	}
	stopped.StopDelivery++
	if _, err := harness.PerformExecution(context.Background(), stopped, services); err == nil || !strings.Contains(err.Error(), "original delivery") {
		t.Fatal("a different stop delivery accepted the original cancellation", err)
	}
	t.Logf("original %s stop %s delivery %d refused late wrapper %v", op.Ref.ExecutionID, observed.ControlRequestID, observed.StopDelivery, exits)
}

func issueRunnerForStartTest(t *testing.T, f *app.Application, controller app.Session) workflow.ExecutionOperation {
	t.Helper()
	issued, err := f.AdmitAndAdvance(context.Background(), controller)
	if err != nil || len(issued.Operations) != 1 || issued.Operations[0].Kind != workflow.ExecutionStart || issued.Operations[0].Parent != "" {
		t.Fatal("expected one issued runner start", issued, err)
	}
	return issued.Operations[0]
}

func runnerClaimGate(t *testing.T, directory string) string {
	t.Helper()
	gate := t.TempDir()
	if err := os.WriteFile(filepath.Join(gate, "directory"), []byte(directory), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORMAL_GATES_TEST_SUPERVISOR_GATE", gate)
	t.Cleanup(func() { releaseRunnerGate(t, gate) })
	return gate
}

func releaseRunnerGate(t *testing.T, gate string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(gate, "release"), nil, 0600); err != nil {
		t.Error(err)
	}
}

func awaitRunnerGate(t *testing.T, gate, prefix string, count int) map[string]string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		paths, err := filepath.Glob(filepath.Join(gate, prefix+"*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(paths) >= count {
			values := make(map[string]string, len(paths))
			for _, path := range paths {
				value := readExecutionBytes(t, path)
				if len(value) != 0 {
					values[filepath.Base(path)] = string(value)
				}
			}
			if len(values) >= count {
				return values
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d original %s records", count, prefix)
	return nil
}

func readExecutionBytes(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestNativeCommandPreservesIssuedRunnerAfterRejectedInvocation(t *testing.T) {
	f, _, services, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer", host.Codex)
	issued, err := f.AdmitAndAdvance(context.Background(), controller)
	if err != nil || len(issued.Operations) != 1 {
		t.Fatal("original issuance", issued, err)
	}
	op := issued.Operations[0]
	archiveExecutionEvidence(t, root, op.Directory)
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	originalState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	originals := map[string][]byte{}
	for _, name := range []string{"request.json", "native-request.json"} {
		originals[name], err = os.ReadFile(filepath.Join(op.Directory, name))
		if err != nil {
			t.Fatal(err)
		}
	}
	var diagnostics bytes.Buffer
	reject := func() {
		t.Helper()
		diagnostics.Reset()
		if code := harness.RunCommand([]string{"native", op.Directory}, bytes.NewReader(nil), io.Discard, &diagnostics, services); code != 1 || diagnostics.Len() == 0 {
			t.Fatal("misrouted native call was accepted", code, &diagnostics)
		}
		for _, name := range []string{"native-error.json", "source.json", "exit.json", "native-process.json"} {
			if _, err := os.Stat(filepath.Join(op.Directory, name)); !os.IsNotExist(err) {
				t.Fatal("rejected native call published original execution evidence", name, err)
			}
		}
	}
	for range 2 {
		reject()
		if _, err := os.Stat(filepath.Join(op.Directory, "process.json")); !os.IsNotExist(err) {
			t.Fatal("misrouted native call claimed the original supervisor", err)
		}
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(originalState, after) {
		t.Fatal("rejected native call changed the issued workflow qualification", err)
	}
	observe := op
	observe.Kind = workflow.ExecutionObserve
	if _, err := harness.PerformExecution(context.Background(), observe, services); !os.IsNotExist(err) {
		t.Fatal("unstarted observation invented an execution", err)
	}
	unlock, err := coordination.AcquireExistingPathWaiting(filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "promotion.lock"), "original application write window")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	started, err := harness.PerformExecution(context.Background(), op, services)
	if err != nil || started.Kind != workflow.ExecutionRunning || started.Ref != op.Ref || started.RequestDigest != op.RequestDigest {
		t.Fatal("rejected native command blocked the original start", started, err)
	}
	t.Cleanup(func() {
		if harness.NativeJobAlive(op.Directory) {
			_ = harness.StopNativeJob(op.Directory)
		}
	})
	process, err := os.ReadFile(filepath.Join(op.Directory, "process.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		PID                 int     `json:"pid"`
		Started             float64 `json:"started_at"`
		RequestDigest       string  `json:"request_digest"`
		ChildStartAttempted *bool   `json:"child_start_attempted"`
	}
	if err := json.Unmarshal(process, &recorded); err != nil {
		t.Fatal(err)
	}
	var outer any
	decoder := json.NewDecoder(bytes.NewReader(originals["request.json"]))
	decoder.UseNumber()
	if err := decoder.Decode(&outer); err != nil {
		t.Fatal(err)
	}
	digest, err := proofcodec.CanonicalDigest(outer)
	if err != nil || recorded.PID <= 0 || recorded.Started <= 0 || recorded.RequestDigest != digest || recorded.ChildStartAttempted == nil || *recorded.ChildStartAttempted {
		t.Fatal("correct start lost its unentered original supervisor identity", recorded, err)
	}
	repeated, err := harness.PerformExecution(context.Background(), op, services)
	if err != nil || repeated.Kind != workflow.ExecutionRunning || repeated.EventID != started.EventID || !bytes.Equal(repeated.Reference.Payload, started.Reference.Payload) {
		t.Fatal("reopening before the original supervisor acknowledgement changed its identity", repeated, err)
	}
	reject()
	if after, err := os.ReadFile(filepath.Join(op.Directory, "process.json")); err != nil || !bytes.Equal(process, after) {
		t.Fatal("rejected native call changed the live original owner", err)
	}
	unlock()
	unlock = nil
	deadline := time.Now().Add(15 * time.Second)
	var ended workflow.ExecutionObservation
	for time.Now().Before(deadline) {
		ended, err = harness.PerformExecution(context.Background(), observe, services)
		if err == nil && ended.Kind == workflow.ExecutionEnded {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || ended.Kind != workflow.ExecutionEnded || ended.Cause != workflow.ExecutionCompleted || ended.SourceResult == "" || !bytes.Equal(ended.Reference.Payload, started.Reference.Payload) {
		t.Fatal("original supervisor child did not finish along the original identity", ended, err)
	}
	for _, name := range []string{"process.json", "exit.json", "source.json"} {
		originals[name], err = os.ReadFile(filepath.Join(op.Directory, name))
		if err != nil {
			t.Fatal(err)
		}
	}
	if code := harness.RunNative(op.Directory, &diagnostics, services); code != 0 {
		t.Fatal("original result could not be reread", code, &diagnostics)
	}
	for name, before := range originals {
		if after, err := os.ReadFile(filepath.Join(op.Directory, name)); err != nil || !bytes.Equal(before, after) {
			t.Fatal("native command changed original evidence", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "native-error.json")); !os.IsNotExist(err) {
		t.Fatal("successful original retained an unrelated invocation failure", err)
	}
}

func TestRunnerInterruptionBeforeAdmissionRecoversOriginalDuty(t *testing.T) {
	f, dependencies, services, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer", host.Codex)
	issued, err := f.AdmitAndAdvance(context.Background(), controller)
	if err != nil || len(issued.Operations) != 1 {
		t.Fatal("original issuance", issued, err)
	}
	op := issued.Operations[0]
	unlock, err := coordination.AcquireExistingPathWaiting(filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "promotion.lock"), "original application write window")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	started, err := harness.PerformExecution(context.Background(), op, services)
	if err != nil || started.Kind != workflow.ExecutionRunning {
		t.Fatal("original supervisor did not report its actual process", started, err)
	}
	var process struct {
		PID                 int   `json:"pid"`
		ChildStartAttempted *bool `json:"child_start_attempted"`
	}
	readExecutionJSON(t, filepath.Join(op.Directory, "process.json"), &process)
	if process.PID <= 0 || process.ChildStartAttempted == nil || *process.ChildStartAttempted {
		t.Fatal("fixture passed the child boundary while the original admission lock was held", process)
	}
	child, err := os.FindProcess(process.PID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Kill() })
	if err := child.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for coordination.ProcessAlive(process.PID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if coordination.ProcessAlive(process.PID) {
		t.Fatal("original supervisor did not stop")
	}
	unlock()
	unlock = nil
	dependencies.VerifyExecutionObservation = func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		return harness.VerifyExecutionObservation(operation, fact, caller, services)
	}
	f, err = dependencies.Open(root, op.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	// The original start reply was never admitted. Recovery must discover the
	// original process's termination through the public observation boundary.
	view, err := observeExecution(f, context.Background(), app.Session{ObserveOnly: true}, op.Ref, workflow.ExecutionObservation{}, host.Call{})
	if err != nil {
		t.Fatal("original interrupted runner was not recoverable", err)
	}
	attempt := view.Run.Attempts[op.Ref.Task]
	if attempt.ID != op.Ref.AttemptID || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 || attempt.Executions[0].Termination() == nil || attempt.Executions[0].Termination().Cause != workflow.ExecutionInterrupted || attempt.Executions[0].RetiredReason == "" {
		t.Fatal("confirmed interruption changed the original business duty", attempt)
	}
	next, err := f.AdmitAndAdvance(context.Background(), controller)
	if err != nil || len(next.Operations) != 1 {
		t.Fatal("original duty was not automatically reissued", next, err)
	}
	replacement := next.Operations[0]
	if replacement.Kind != workflow.ExecutionStart || replacement.Ref.ExecutionID == op.Ref.ExecutionID || replacement.Ref.AttemptID != op.Ref.AttemptID || replacement.Material != op.Material || replacement.Ref.Generation != op.Ref.Generation {
		t.Fatal("recovery changed more than the physical execution", replacement)
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "fixture-native-launcher")); !os.IsNotExist(err) {
		t.Fatal("interrupted supervisor invoked its child", err)
	}
	t.Logf("original %s stopped before admission; replacement %s retained attempt %s", op.Ref.ExecutionID, replacement.Ref.ExecutionID, replacement.Ref.AttemptID)
}

func TestRunnerWaitCancellationPreservesLiveOriginalExecution(t *testing.T) {
	f, _, services, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer", host.Codex)
	issued, err := f.AdmitAndAdvance(context.Background(), controller)
	if err != nil || len(issued.Operations) != 1 {
		t.Fatal("original issuance", err)
	}
	op := issued.Operations[0]
	unlock, err := coordination.AcquireExistingPathWaiting(filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "promotion.lock"), "original application write window")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, err := harness.PerformExecution(ctx, op, services)
	if err != nil || started.Kind != workflow.ExecutionRunning {
		t.Fatal("original runner start", started, err)
	}
	var original struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(started.Reference.Payload, &original); err != nil {
		t.Fatal(err)
	}
	child, err := os.FindProcess(original.PID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if coordination.ProcessAlive(original.PID) {
			_ = child.Kill()
		}
	})
	cancel()
	if !coordination.ProcessAlive(original.PID) || harness.NativeJobStopped(op.Directory) {
		t.Fatal("foreground cancellation stopped the original work")
	}
	unlock()
	unlock = nil
	op.Kind = workflow.ExecutionObserve
	var ended workflow.ExecutionObservation
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ended, err = harness.PerformExecution(context.Background(), op, services)
		if err == nil && ended.Kind == workflow.ExecutionEnded {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || ended.Kind != workflow.ExecutionEnded || ended.Cause != workflow.ExecutionCompleted || ended.SourceResult == "" || string(ended.Reference.Payload) != string(started.Reference.Payload) {
		t.Fatal("original live runner did not complete with its stable identity", ended, err)
	}
	verified, err := harness.VerifyExecutionObservation(op, started, host.Call{}, services)
	if err != nil || verified.EventID != ended.EventID {
		t.Fatal("lost completion reply did not use original evidence", verified, err)
	}
}

func TestRunnerAdmissionFailurePreservesBusinessAllowance(t *testing.T) {
	f, dependencies, services, root, controller := newNativeExecutionApplication(t, host.Devin, "local-peer", host.Codex)
	issued, err := f.AdmitAndAdvance(context.Background(), controller)
	if err != nil || len(issued.Operations) != 1 {
		t.Fatal("original issuance", issued, err)
	}
	op := issued.Operations[0]
	const reason = "original workspace admission is unavailable"
	services.AdmitWorkspace = func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		body, err := json.Marshal(request["engine"])
		var engine struct{ Execution workflow.ExecutionRef }
		if err != nil || json.Unmarshal(body, &engine) != nil || directory != op.Directory || engine.Execution != op.Ref {
			t.Fatal("admission lost the original issued execution", directory, engine, err)
		}
		return worker.WorkspaceAccess{}, errors.New(reason)
	}
	if code := harness.Supervise(op.Directory, services); code != 1 {
		t.Fatal("original admission failure was hidden", code)
	}
	originals := map[string][]byte{}
	for _, name := range []string{"request.json", "native-request.json", "process.json", "exit.json"} {
		originals[name], err = os.ReadFile(filepath.Join(op.Directory, name))
		if err != nil {
			t.Fatal(err)
		}
	}
	var diagnostics bytes.Buffer
	if code := harness.RunNative(op.Directory, &diagnostics, services); code != 1 || diagnostics.Len() == 0 {
		t.Fatal("unavailable original result was hidden", code, &diagnostics)
	}
	for name, before := range originals {
		if after, err := os.ReadFile(filepath.Join(op.Directory, name)); err != nil || !bytes.Equal(before, after) {
			t.Fatal("result observation changed the original execution", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "native-error.json")); !os.IsNotExist(err) {
		t.Fatal("result observation overwrote original admission failure evidence", err)
	}
	dependencies.VerifyExecutionObservation = func(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		return harness.VerifyExecutionObservation(operation, fact, caller, services)
	}
	f, err = dependencies.Open(root, op.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		view, err := observeExecution(f, context.Background(), app.Session{ObserveOnly: true}, op.Ref, workflow.ExecutionObservation{}, host.Call{})
		if err != nil {
			t.Fatal("original pre-child error did not recover", err)
		}
		attempt := view.Run.Attempts[op.Ref.Task]
		if attempt.ID != op.Ref.AttemptID || attempt.BusinessFailures != 0 || len(attempt.Executions) != 1 || attempt.Executions[0].Termination() == nil || attempt.Executions[0].Termination().Cause != workflow.ExecutionFailed || !strings.HasPrefix(attempt.Executions[0].Termination().Reason, reason) {
			t.Fatal("environment failure consumed or replaced the original business duty", attempt)
		}
		if len(view.Run.RecoveryRecords) != 1 || view.Run.RecoveryRecords[0].Class != definition.FailureUserActionRequired || view.Run.RecoveryRecords[0].Action != workflow.RecoveryAsk || len(view.Run.PendingAsks) != 1 || len(view.Operations) != 0 {
			t.Fatal("original admission failure bypassed its existing user disposition", view.Run.RecoveryRecords, view.Run.PendingAsks, view.Operations)
		}
	}
	if _, err := os.Stat(filepath.Join(op.Directory, "fixture-native-launcher")); !os.IsNotExist(err) {
		t.Fatal("refused runner invoked its native child", err)
	}
}
