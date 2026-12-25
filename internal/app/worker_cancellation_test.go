package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestWorkerInterruptionPreservesCancellationBeforeAcknowledgement(t *testing.T) {
	for _, control := range []workflow.ControlKind{workflow.ControlAbort, workflow.ControlReset} {
		t.Run(string(control), func(t *testing.T) {
			f, root := workerMaterialFacade(t)
			testkit.ConfigureNativePaths(t, root, host.Devin)
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := settings.EditConfiguration(root, home, "project", "工作", nil, func(configuration *settings.Configuration) error {
				configuration.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.Devin}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			run, err := f.Drive()
			if err != nil {
				t.Fatal(err)
			}
			var ref workflow.WorkerMaterial
			for _, material := range run.WorkerMaterials {
				ref = material
				break
			}
			prepared, err := f.prepareExecution(t.Context(), ref.ActionID, Session{})
			if err != nil || prepared == nil {
				t.Fatal("runner request was not issued", err)
			}
			invocation := *prepared
			if err != nil {
				t.Fatal(err)
			}
			write := func(name string, value any) {
				t.Helper()
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(invocation.Directory, name), raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(invocation.Directory, 0700); err != nil {
				t.Fatal(err)
			}
			process := exec.Command(os.Args[0], "-test.run=^TestClaimedWorkerProcess$")
			process.Env = append(os.Environ(), "FORMAL_GATES_CLAIMED_PROCESS=1")
			harness.DetachSupervisor(process)
			started := time.Now()
			if err := process.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = process.Process.Kill(); _ = process.Wait() })
			write("owner", nil)
			var supervisor map[string]any
			decoder := json.NewDecoder(bytes.NewReader(readWorkerFile(t, filepath.Join(invocation.Directory, "request.json"))))
			decoder.UseNumber()
			if err := decoder.Decode(&supervisor); err != nil {
				t.Fatal(err)
			}
			digest, err := proofcodec.CanonicalDigest(supervisor)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := testkit.WriteProcessEvidence(invocation.Directory, process.Process.Pid, process.Process.Pid, started, digest); err != nil {
				t.Fatal(err)
			}
			native := exec.Command(os.Args[0], "-test.run=^TestClaimedWorkerProcess$")
			native.Env = append(os.Environ(), "FORMAL_GATES_CLAIMED_PROCESS=1")
			harness.DetachSupervisor(native)
			if err := native.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = native.Process.Kill(); _ = native.Wait() })
			write("native-process.json", map[string]any{"pid": native.Process.Pid, "pgid": native.Process.Pid})
			if !harness.NativeJobAlive(invocation.Directory) {
				t.Fatal("claimed supervisor is not alive")
			}
			if _, err := f.Drive(); err != nil {
				t.Fatal(err)
			}
			invocation.Kind = workflow.ExecutionObserve
			fact, err := harness.PerformExecution(context.Background(), invocation, harness.ExecutionServices{})
			if err != nil || fact.Kind != workflow.ExecutionRunning {
				t.Fatal("original supervisor was not observed running", err, fact.Kind)
			}
			event, err := workflow.NewExecutionObservationEvent(fact)
			if err != nil {
				t.Fatal(err)
			}
			if accepted, _, err := f.Submit(event); err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal("original process registration was not admitted", accepted, err)
			}
			if control == workflow.ControlAbort {
				decideAbort(t, f)
			} else {
				request := testkit.RequestEvent("request-reset", workflow.ControlReset, workflow.AskOption{ID: "proceed", Label: "Reset"})
				_, run, err = submitDirectUser(t, f, request)
				if err != nil {
					t.Fatal(err)
				}
				ask := run.PendingAsks[askPosition(t, run, workflow.ControlReset)-1]
				snapshot, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				preview := snapshot.State.PendingAsks[ask.RequestID].Reset
				decision := workflow.Event{ID: "decide-reset", Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Reset: &workflow.ResetDecision{PreviewDigest: preview.Digest, Reason: "Reset the current run"}}}
				if _, _, err := submitDirectUser(t, f, decision); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := f.engine.Drive(runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			before, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			termination := false
			for _, intent := range before.State.PendingHostActions {
				termination = termination || intent.Terminate != nil && intent.Terminate.Execution == invocation.Ref
			}
			if !termination {
				t.Fatal("cancellation did not issue original termination")
			}
			if err := process.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = process.Wait()
			if harness.NativeJobAlive(invocation.Directory) || harness.NativeJobStopped(invocation.Directory) {
				t.Fatal("lost supervisor must retain its original live native child")
			}
			for _, name := range []string{"identity.json", "exit.json"} {
				if _, err := os.Stat(filepath.Join(invocation.Directory, name)); !os.IsNotExist(err) {
					t.Fatalf("expected unacknowledged lost writer, %s: %v", name, err)
				}
			}
			for index := 0; index < 2; index++ {
				operation, err := f.ExecutionOperation(invocation.Ref)
				if err != nil {
					t.Fatal(err)
				}
				fact, err := harness.PerformExecution(context.Background(), operation, harness.ExecutionServices{})
				if err != nil || fact.Kind != workflow.ExecutionUnobservable {
					t.Fatal("live native child was falsely observed stopped", fact.Kind, err)
				}
				event, err := workflow.NewExecutionObservationEvent(fact)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.Submit(event); err != nil {
					t.Fatal(err)
				}
				after, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				_, execution, err := after.State.Execution(invocation.Ref)
				if err != nil || execution.Termination() != nil || !reflect.DeepEqual(after.State.PendingHostActions, before.State.PendingHostActions) {
					t.Fatal("observation resolved original cancellation before the child stopped", err)
				}
				if index != 0 && after.Revision != before.Revision {
					t.Fatal("repeated exact observation rewrote authority")
				}
				before = after
			}

		})
	}
}
