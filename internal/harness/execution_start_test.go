package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func readRequest(t *testing.T, directory string) any {
	t.Helper()
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestExecutionStartRefusalSurvivesLostReplyAndReplay(t *testing.T) {
	directory := t.TempDir()
	op := fixtureOperation(directory)
	op.Kind = workflow.ExecutionStart
	op.Request = json.RawMessage(`{"provider":"zcode"}`)
	op.RequestDigest = definition.Digest(op.Request)
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), op.Request, 0600); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"kind": "native", "argv": []string{filepath.Join(directory, "missing-launcher"), "harness", "native", directory}, "cwd": directory}
	writeRequest(t, directory, request)
	request = jsondoc.Object(readRequest(t, directory))
	fact, err := PerformExecution(context.Background(), op, ExecutionServices{})
	if err != nil || fact.Kind != workflow.ExecutionStartFailed || fact.Reference.Provider != "" {
		t.Fatal("uninvoked start lost its original refusal", fact, err)
	}
	process, err := readJSONFile(fact.Source)
	digest, _ := jsondoc.CanonicalDigest(request)
	if err != nil || jsondoc.Get(process, "request_digest") != digest || jsondoc.Get(process, "start_error") != fact.Reason || jsondoc.Get(process, "pid") != nil {
		t.Fatal("durable refusal does not contain the original request and OS error", process, err)
	}
	original := readBytes(t, fact.Source)
	for _, kind := range []workflow.ExecutionOperationKind{workflow.ExecutionObserve, workflow.ExecutionStop, workflow.ExecutionStart} {
		op.Kind = kind
		got, err := PerformExecution(context.Background(), op, ExecutionServices{})
		if err != nil || !hostEvidenceEqual(got, fact) {
			t.Fatal("lost reply changed original refusal", kind, got, err)
		}
		verified, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
		if err != nil || !hostEvidenceEqual(verified, fact) || !bytes.Equal(original, readBytes(t, fact.Source)) {
			t.Fatal("public verification replaced original refusal", verified, err)
		}
	}
}

func TestSupervisorClaimPublishesOneCompleteOriginal(t *testing.T) {
	directory := t.TempDir()
	request := map[string]any{"kind": "native", "argv": []string{os.Args[0], "-test.run=^TestExecutionProcessPeer$"}, "cwd": directory, "engine": map[string]any{"execution": fixtureOperation(directory).Ref}}
	writeRequest(t, directory, request)
	request = jsondoc.Object(readRequest(t, directory))
	var admitted atomic.Int32
	services := ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) {
		admitted.Add(1)
		process, err := readJSONFile(filepath.Join(directory, "process.json"))
		if err != nil || jsondoc.Get(process, "child_start_attempted") != false || intOf(jsondoc.Get(process, "pid")) != os.Getpid() {
			t.Error("admission began without the original unentered process", process, err)
		}
		return worker.WorkspaceAccess{}, nil
	}}
	results := make(chan int, 8)
	var calls sync.WaitGroup
	for range cap(results) {
		calls.Add(1)
		go func() {
			defer calls.Done()
			results <- Supervise(directory, services)
		}()
	}
	calls.Wait()
	close(results)
	winners := 0
	for code := range results {
		if code == 0 {
			winners++
		} else if code != 2 {
			t.Fatal("concurrent supervisor failed outside the original claim", code)
		}
	}
	process, err := readJSONFile(filepath.Join(directory, "process.json"))
	digest, _ := jsondoc.CanonicalDigest(request)
	if winners != 1 || admitted.Load() != 1 || err != nil || intOf(jsondoc.Get(process, "pid")) != os.Getpid() || jsondoc.Get(process, "request_digest") != digest || jsondoc.Get(process, "child_start_attempted") != true || floatOf(jsondoc.Get(process, "started_at")) <= 0 {
		t.Fatal("claim did not exclusively publish the complete original identity", winners, process, err)
	}
	receipt, err := readJSONFile(filepath.Join(directory, "exit.json"))
	if err != nil || proofcodec.VerifyProcess(directory, jsondoc.Object(receipt), request) != "" || intOf(jsondoc.Get(receipt, "exit_code")) != 0 {
		t.Fatal("winning supervisor did not retain its original completion", receipt, err)
	}
	original := readBytes(t, filepath.Join(directory, "process.json"))
	if code := Supervise(directory, ExecutionServices{}); code != 2 || !bytes.Equal(original, readBytes(t, filepath.Join(directory, "process.json"))) {
		t.Fatal("repeat supervisor replaced the original claim", code)
	}
	if _, err := os.Stat(filepath.Join(directory, "owner")); !os.IsNotExist(err) {
		t.Fatal("claim published a separate owner marker", err)
	}
}

func TestSupervisorAdmissionFailurePreservesOriginalFacts(t *testing.T) {
	directory := t.TempDir()
	request := map[string]any{"kind": "native", "argv": []string{"must-not-start"}, "engine": map[string]any{"execution": fixtureOperation(directory).Ref}}
	writeRequest(t, directory, request)
	request = jsondoc.Object(readRequest(t, directory))
	services := ExecutionServices{AdmitWorkspace: func(actual string, given map[string]any) (worker.WorkspaceAccess, error) {
		if actual != directory || !hostEvidenceEqual(given, request) {
			t.Fatal("admission changed original request")
		}
		process, err := readJSONFile(filepath.Join(directory, "process.json"))
		if err != nil || intOf(jsondoc.Get(process, "pid")) != os.Getpid() || jsondoc.Get(process, "child_start_attempted") != false {
			t.Fatal("admission began without the complete original claim", process, err)
		}
		return worker.WorkspaceAccess{}, errors.New("original execution no longer has workspace admission")
	}}
	if code := Supervise(directory, services); code != 1 {
		t.Fatal("admission refusal was hidden", code)
	}
	fact, err := PerformExecution(context.Background(), fixtureOperation(directory), ExecutionServices{})
	if err != nil || fact.Kind != workflow.ExecutionEnded || fact.Cause != workflow.ExecutionFailed || !bytes.HasPrefix([]byte(fact.Reason), []byte("original execution no longer has workspace admission")) {
		t.Fatal("admission refusal lost its original terminal fact", fact, err)
	}
	exit, err := readJSONFile(filepath.Join(directory, "exit.json"))
	if err != nil || proofcodec.VerifyProcess(directory, jsondoc.Object(exit), request) != "" || jsondoc.Get(exit, "error") != "original execution no longer has workspace admission" {
		t.Fatal("admission failure did not retain original receipt contents", exit, err)
	}
	verified, err := VerifyExecutionObservation(fixtureOperation(directory), workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
	if err != nil || !hostEvidenceEqual(verified, fact) {
		t.Fatal("lost admission-error reply did not recover through common observation", verified, err)
	}
}

func TestStoppedRunnerDistinguishesUnenteredChildFromMissingTree(t *testing.T) {
	directory := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestExecutionProcessPeer$")
	child.Env = append(os.Environ(), "FORMAL_GATES_EXECUTION_PROCESS_PEER=1")
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	DetachSupervisor(child)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		input.Close()
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	created, ok := proofcodec.ProcessCreationTime(child.Process.Pid)
	if !ok {
		t.Fatal("original creation time unavailable")
	}
	request := map[string]any{"kind": "native", "engine": map[string]any{"execution": fixtureOperation(directory).Ref}}
	writeRequest(t, directory, request)
	digest, err := jsondoc.CanonicalDigest(readRequest(t, directory))
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	for _, attempted := range []bool{false, true} {
		process := map[string]any{"pid": child.Process.Pid, "pgid": child.Process.Pid, "started_at": float64(created.UnixNano()) / 1e9, "request_digest": digest, "child_start_attempted": attempted}
		if err := writeAtomicJSON(filepath.Join(directory, "process.json"), process); err != nil {
			t.Fatal(err)
		}
		fact, err := PerformExecution(context.Background(), fixtureOperation(directory), ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		if !attempted && (fact.Kind != workflow.ExecutionEnded || fact.Cause != workflow.ExecutionInterrupted) {
			t.Fatal("original pre-child interruption was not confirmed", fact)
		}
		if attempted && (fact.Kind != workflow.ExecutionUnobservable || NativeJobStopped(directory)) {
			t.Fatal("missing child evidence became a proved stop after entering creation", fact)
		}
	}
}

func TestOwnerOnlyClaimRemainsReservedWithoutStopProof(t *testing.T) {
	directory := t.TempDir()
	op := fixtureOperation(directory)
	op.Kind = workflow.ExecutionStart
	writeRequest(t, directory, map[string]any{"kind": "native", "argv": []string{"must-not-start", "harness", "native", directory}})
	if err := os.WriteFile(filepath.Join(directory, "owner"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PerformExecution(context.Background(), op, ExecutionServices{}); err == nil {
		t.Fatal("owner-only evidence silently restarted execution")
	}
	if NativeJobStopped(directory) {
		t.Fatal("owner-only claim invented a stopped process")
	}
	if code := Supervise(directory, ExecutionServices{}); code != 2 {
		t.Fatal("owner-only claim was not preserved", code)
	}
	for _, name := range []string{"process.json", "supervisor.log", "exit.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("owner-only claim was rewritten", name, err)
		}
	}
}

func TestDirectNativeClaimPrecedesWorkspaceAdmission(t *testing.T) {
	directory := t.TempDir()
	request := map[string]any{"kind": "native", "provider": "zcode", "engine": map[string]any{"execution": fixtureOperation(directory).Ref}}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	called := 0
	services := ExecutionServices{AdmitWorkspace: func(actual string, given map[string]any) (worker.WorkspaceAccess, error) {
		called++
		if actual != directory || !hostEvidenceEqual(given, request) {
			t.Fatal("direct admission changed request")
		}
		process, err := readJSONFile(filepath.Join(directory, "process.json"))
		digest, digestErr := jsondoc.CanonicalDigest(given)
		if err != nil || digestErr != nil || intOf(jsondoc.Get(process, "pid")) != os.Getpid() || jsondoc.Get(process, "request_digest") != digest || jsondoc.Get(process, "child_start_attempted") != false {
			t.Fatal("direct native process entered admission without its original identity", process, err, digestErr)
		}
		return worker.WorkspaceAccess{}, errors.New("original direct admission refused")
	}}
	if code := RunNative(directory, io.Discard, services); code != 1 || called != 1 {
		t.Fatal("direct admission refusal lost", code, called)
	}
	original := readBytes(t, filepath.Join(directory, "process.json"))
	originalError := readBytes(t, filepath.Join(directory, "native-error.json"))
	if code := RunNative(directory, io.Discard, services); code != 1 || called != 1 || !bytes.Equal(original, readBytes(t, filepath.Join(directory, "process.json"))) || !bytes.Equal(originalError, readBytes(t, filepath.Join(directory, "native-error.json"))) {
		t.Fatal("direct invocation repeated its claimed work", code, called)
	}
}

func TestNativeCommandLeavesOriginalChecksExecutable(t *testing.T) {
	for _, kind := range []string{"check", "approved-development-check", "approved-qa-check"} {
		t.Run(kind, func(t *testing.T) {
			directory := t.TempDir()
			request := map[string]any{"kind": kind, "argv": []string{os.Args[0], "-test.run=^TestExecutionProcessPeer$"}, "cwd": directory, "engine": map[string]any{"actionId": "original-check"}}
			writeRequest(t, directory, request)
			request = jsondoc.Object(readRequest(t, directory))
			original := readBytes(t, filepath.Join(directory, "request.json"))
			var diagnostics bytes.Buffer
			if code := RunNative(directory, &diagnostics, ExecutionServices{}); code != 1 || diagnostics.Len() == 0 {
				t.Fatal("wrong check entry did not report its invocation error", code, &diagnostics)
			}
			for _, name := range []string{"process.json", "native-error.json", "source.json", "exit.json"} {
				if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
					t.Fatal("wrong check entry wrote original execution evidence", name, err)
				}
			}
			services := ExecutionServices{AdmitWorkspace: func(actual string, given map[string]any) (worker.WorkspaceAccess, error) {
				if actual != directory || !hostEvidenceEqual(given, request) {
					t.Fatal("check admission changed the original request", given)
				}
				return worker.WorkspaceAccess{}, nil
			}}
			if code := Supervise(directory, services); code != 0 {
				t.Fatal("rejected native command blocked the original check", code)
			}
			receipt, err := readJSONFile(filepath.Join(directory, "exit.json"))
			if err != nil || proofcodec.VerifyProcess(directory, jsondoc.Object(receipt), request) != "" || intOf(jsondoc.Get(receipt, "exit_code")) != 0 || !bytes.Equal(original, readBytes(t, filepath.Join(directory, "request.json"))) {
				t.Fatal("check completion lost its original inputs or result", receipt, err)
			}
			fields := 8
			if kind == "check" {
				fields = 6
			}
			if len(jsondoc.Object(receipt)) != fields || (jsondoc.Get(receipt, "tool_identity") != nil) != (fields == 8) || (jsondoc.Get(receipt, "environment_identity") != nil) != (fields == 8) {
				t.Fatal("supervisor changed the original receipt fields", kind, receipt)
			}
		})
	}
}
