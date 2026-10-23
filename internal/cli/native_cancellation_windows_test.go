//go:build windows

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"

	"golang.org/x/sys/windows"
)

// The native peer acknowledges its issued identity without calling a model.
// The supervisor, process tree and termination consumer execute their real code.
func TestMain(m *testing.M) {
	if os.Getenv("WORKFLOW_HOST_BOUNDARY_PEER") == "1" {
		os.Exit(workflowHostBoundaryPeer())
	}
	if os.Getenv("WINDOWS_NATIVE_CANCELLATION_PEER") != "1" {
		os.Exit(m.Run())
	}
	facade.NativeStartVerifier = harness.NativeStartEvidence
	facade.NativeJobAlive = harness.NativeJobAlive
	facade.NativeJobStopped = harness.NativeJobStopped
	if len(os.Args) != 4 {
		os.Exit(91)
	}
	directory := os.Args[3]
	if os.Args[1] == "harness" && os.Args[2] == "supervise" {
		os.Exit(harness.Supervise(directory, harness.ExecutionServices{Admit: facade.AdmitExecution}))
	}
	if os.Args[1] == "harness" && os.Args[2] == "native" {
		var request map[string]any
		if err := readJSONFileInto(filepath.Join(directory, "native-request.json"), &request); err != nil || request["provider"] != "devin" {
			os.Exit(92)
		}
		body, err := json.Marshal(map[string]any{"identity": "owned-native", "workspace": request["workspace"], "acknowledgement": map[string]any{"sessionId": "owned-native"}})
		if err != nil {
			os.Exit(93)
		}
		if err := os.WriteFile(filepath.Join(directory, "identity.json"), body, 0600); err != nil {
			os.Exit(93)
		}
		body, err = json.Marshal(map[string]any{"pid": os.Getpid()})
		if err != nil {
			os.Exit(94)
		}
		if err := os.WriteFile(filepath.Join(directory, "native-process.json"), body, 0600); err != nil {
			os.Exit(94)
		}
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	var operation struct {
		Root, RunID, Directory string
		Intent                 protocol.HostActionIntent
	}
	if err := readJSONFileInto(directory, &operation); err != nil {
		os.Exit(95)
	}
	var err error
	if os.Args[2] == "stop" {
		err = harness.StopNativeJob(operation.Directory)
		deadline := time.Now().Add(5 * time.Second)
		for err == nil && !harness.NativeJobStopped(operation.Directory) {
			if time.Now().After(deadline) {
				err = fmt.Errorf("original stopped tree was not observed")
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	} else {
		var f *facade.Facade
		f, err = facade.Open(operation.Root, operation.RunID)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = terminateWorkflowWorker(ctx, f, operation.Intent)
		}
	}
	if err != nil {
		fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWorkflowWithoutConsoleAcceptsOriginalStoppedTree(t *testing.T) {
	previousStart, previousAlive, previousStopped := facade.NativeStartVerifier, facade.NativeJobAlive, facade.NativeJobStopped
	facade.NativeStartVerifier, facade.NativeJobAlive, facade.NativeJobStopped = harness.NativeStartEvidence, harness.NativeJobAlive, harness.NativeJobStopped
	t.Cleanup(func() {
		facade.NativeStartVerifier, facade.NativeJobAlive, facade.NativeJobStopped = previousStart, previousAlive, previousStopped
	})
	for _, stoppedBeforeDrive := range []bool{false, true} {
		t.Run(fmt.Sprintf("stoppedBeforeDrive=%t", stoppedBeforeDrive), func(t *testing.T) {
			root := t.TempDir()
			testkit.ConfigureNativePaths(t, root, "devin")
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := settings.SaveConfiguration(root, home, "project", "取消", "", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.EditConfiguration(root, home, "project", "取消", nil, func(configuration *settings.Configuration) error {
				configuration.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "devin"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.UseConfiguration(root, home, "project", "取消", nil); err != nil {
				t.Fatal(err)
			}
			f, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, VCSRunner: frozenGitRunner{}, Request: facade.StartRequest{RunID: "owned-cancellation", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: engineWriterAdmission(t, root)})
			if err != nil {
				t.Fatal(err)
			}
			run, err := f.Drive()
			if err != nil || len(run.WorkerMaterials) != 1 {
				t.Fatal("original worker not issued", err)
			}
			var material facade.WorkerMaterial
			for _, value := range run.WorkerMaterials {
				material = value
			}
			native, outer, directory, _, err := f.WorkerExecutionRequest(material, "")
			if err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			proof, refusal := harness.FileProof(executable)
			if refusal != "" {
				t.Fatal(refusal)
			}
			native["binding"] = map[string]any{"provider": "devin", "launch": map[string]any{"executable": executable}, "files": map[string]any{executable: map[string]any{"sha256": proof.SHA256, "size": proof.Size}}}
			write := func(path string, value any) {
				t.Helper()
				body, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				mustWriteCLI(t, path, string(body))
			}
			write(filepath.Join(directory, "native-request.json"), native)
			write(filepath.Join(directory, "request.json"), outer)
			var argv []string
			body, err := json.Marshal(outer["argv"])
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(body, &argv); err != nil {
				t.Fatal(err)
			}
			payload, err := os.ReadFile(executable)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(argv[0]), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(argv[0]+".exe", payload, 0700); err != nil {
				t.Fatal(err)
			}
			launch := func(path string, args ...string) *exec.Cmd {
				command := exec.Command(path, args...)
				command.Env = append(os.Environ(), "WINDOWS_NATIVE_CANCELLATION_PEER=1")
				harness.DetachSupervisor(command)
				command.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
				return command
			}
			supervisor := launch(argv[0], "harness", "supervise", directory)
			if err := supervisor.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = supervisor.Process.Kill(); _ = supervisor.Wait() })
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(directory, "native-process.json")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("original native peer did not acknowledge")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := f.ObserveWorkerStart(material, directory, harness.NativeStartEvidence); err != nil {
				t.Fatal(err)
			}
			request, err := protocol.NewRequestEvent("abort-original", protocol.ControlAbort, protocol.AskOption{ID: "abort", Label: "Abort"})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.Submit(request); err != nil {
				t.Fatal(err)
			}
			token, err := f.Freshness(string(request.ID))
			if err != nil {
				t.Fatal(err)
			}
			decision, err := protocol.NewDecideEvent("abort-decision", protocol.RequestID(request.ID), token, "abort")
			if err != nil {
				t.Fatal(err)
			}
			if _, run, err = f.Submit(decision); err != nil {
				t.Fatal(err)
			}
			run, err = f.Drive()
			if err != nil {
				t.Fatal(err)
			}
			var intent protocol.HostActionIntent
			for _, value := range run.AdapterIntents {
				if value.Terminate != nil {
					intent = value
				}
			}
			if intent.Terminate == nil || intent.Terminate.WorkerActionID != material.ActionID || intent.Terminate.Identity != "owned-native" {
				t.Fatal("abort lost original signed termination target", intent)
			}
			operation := filepath.Join(t.TempDir(), "operation.json")
			write(operation, map[string]any{"Root": root, "RunID": run.RunID, "Directory": directory, "Intent": intent})
			mode := "terminate"
			if stoppedBeforeDrive {
				mode = "stop"
			}
			if output, err := launch(executable, "operation", mode, operation).CombinedOutput(); err != nil {
				t.Fatalf("original cancellation failed: %v %s", err, output)
			}
			for range 2 {
				f, err = facade.Open(root, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				run, err = f.Drive()
				if err != nil || run.Status != "ABORTED" || !harness.NativeJobStopped(directory) {
					t.Fatal("original cancellation/recovery did not finish", run.Status, err)
				}
			}
			if _, err := os.Stat(filepath.Join(directory, "exit.json")); !os.IsNotExist(err) {
				t.Fatal("force-stopped owner acquired a fabricated execution receipt", err)
			}
		})
	}
}
