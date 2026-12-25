//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"

	"golang.org/x/sys/windows"
)

func nativePeerDependencies() (app.Dependencies, harness.ExecutionServices) {
	dependencies := testDependencies()
	services := testExecutionServices()
	dependencies.PerformExecution = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		return harness.PerformExecution(ctx, operation, services)
	}
	services.Observed = dependencies.ExecutionObserved
	return dependencies, services
}

// The native peer acknowledges its issued identity without calling a model.
// The supervisor, process tree and termination consumer execute their real code.
func TestMain(m *testing.M) {
	if os.Getenv("FORMAL_GATES_REPAIR_PROGRAM_PEER") == "1" {
		os.Exit(repairProgramPeer())
	}
	if os.Getenv("FORMAL_GATES_CONFIRMATION_SERVE_PEER") == "1" {
		os.Exit(Run("formal-gates", os.Args[1:], IO{
			Application: testDependencies(), Services: testExecutionServices(),
			Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		}))
	}
	if os.Getenv("WORKFLOW_HOST_BOUNDARY_PEER") == "1" {
		os.Exit(workflowHostBoundaryPeer())
	}
	if os.Getenv("WINDOWS_NATIVE_CANCELLATION_PEER") != "1" {
		testkit.IsolateHostEnvironment()
		os.Exit(testkit.RunWithIsolatedHome(m.Run))
	}
	dependencies, services := nativePeerDependencies()
	if len(os.Args) != 4 {
		os.Exit(91)
	}
	directory := os.Args[3]
	if os.Args[1] == "harness" && os.Args[2] == "supervise" {
		os.Exit(harness.Supervise(directory, services))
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
		Execution              workflow.ExecutionRef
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
		var f *app.Application
		f, err = dependencies.Open(operation.Root, operation.RunID)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var result app.AdvanceResult
			result, err = f.AdmitAndAdvance(ctx, app.Session{Subscribe: true})
			if err == nil && len(result.Blocked) != 0 {
				err = fmt.Errorf("original native operation remains unavailable: %v", result.Blocked)
			}
		}
	}
	if err != nil {
		fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWorkflowWithoutConsoleAcceptsOriginalStoppedTree(t *testing.T) {
	for _, stoppedBeforeDrive := range []bool{false, true} {
		t.Run(fmt.Sprintf("stoppedBeforeDrive=%t", stoppedBeforeDrive), func(t *testing.T) {
			dependencies := testDependencies()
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
			admission, _, err := testkit.FixtureInstallation(*engineWriterAdmission(t, root))
			if err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			payload, err := os.ReadFile(executable)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(admission.LauncherPath, payload, 0700); err != nil {
				t.Fatal(err)
			}
			f, _, err := dependencies.Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: app.StartRequest{RunID: "owned-cancellation", BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: writerIntakeReceipt(t, root)}, Admission: &admission})
			if err != nil {
				t.Fatal(err)
			}
			issued, err := f.AdmitAndAdvance(context.Background(), app.Session{ReceiveOperations: func() bool { return true }})
			if err != nil || len(issued.Operations) != 1 {
				t.Fatal("original execution not issued", err)
			}
			op := issued.Operations[0]
			if op.Kind != workflow.ExecutionStart || op.Parent != "" {
				t.Fatal("fixture did not issue an independent runner", op.Kind, op.Parent)
			}
			directory := op.Directory
			archiveNativeConsumer(t, root, op)
			original := readNativeConsumerFile(t, filepath.Join(directory, "native-request.json"))
			outerPath := filepath.Join(directory, "request.json")
			originalOuter := readNativeConsumerFile(t, outerPath)
			var outer struct {
				Argv []string `json:"argv"`
			}
			if err := json.Unmarshal(originalOuter, &outer); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(outer.Argv, []string{admission.LauncherPath, "harness", "native", directory}) || !bytes.Equal(op.Request, original) {
				t.Fatalf("original signed runner differs from its registered launcher or request: %q", outer.Argv)
			}
			write := func(path string, value any) {
				t.Helper()
				body, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				mustWriteCLI(t, path, string(body))
			}
			launch := func(path string, args ...string) *exec.Cmd {
				command := exec.Command(path, args...)
				command.Env = append(os.Environ(), "WINDOWS_NATIVE_CANCELLATION_PEER=1")
				harness.DetachSupervisor(command)
				command.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
				return command
			}
			supervisor := launch(admission.LauncherPath, "harness", "supervise", directory)
			journal, err := os.Create(filepath.Join(directory, "supervisor.log"))
			if err != nil {
				t.Fatal(err)
			}
			supervisor.Stderr = journal
			t.Cleanup(func() { journal.Close() })
			if err := supervisor.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = supervisor.Process.Kill()
				_ = supervisor.Wait()
			})
			deadline := time.Now().Add(10 * time.Second)
			var native struct{ PID int }
			for {
				if err := readJSONFileInto(filepath.Join(directory, "native-process.json"), &native); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("original native peer did not acknowledge", string(readNativeConsumerFile(t, filepath.Join(directory, "supervisor.log"))))
				}
				time.Sleep(10 * time.Millisecond)
			}
			if native.PID <= 0 || native.PID == supervisor.Process.Pid {
				t.Fatalf("original supervisor did not launch a separate native child: %d", native.PID)
			}
			child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(native.PID))
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(child)
			if state, err := windows.WaitForSingleObject(child, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) || !harness.NativeJobAlive(directory) {
				t.Fatalf("original child or supervisor was not live before abort: %d %v", state, err)
			}
			run := abortNativeConsumer(t, f)
			var intent workflow.HostActionIntent
			for _, value := range run.AdapterIntents {
				if value.Terminate != nil {
					intent = value
				}
			}
			if intent.Terminate == nil || intent.Terminate.Execution != op.Ref {
				t.Fatal("abort lost original execution target", intent)
			}
			if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(directory, "native-request.json"))) {
				t.Fatal("startup changed signed native request")
			}
			operation := filepath.Join(t.TempDir(), "operation.json")
			write(operation, map[string]any{"Root": root, "RunID": run.RunID, "Directory": directory, "Execution": op.Ref})
			mode := "terminate"
			if stoppedBeforeDrive {
				mode = "stop"
			}
			if output, err := launch(executable, "operation", mode, operation).CombinedOutput(); err != nil {
				t.Fatalf("original cancellation failed: %v %s", err, output)
			}
			if state, err := windows.WaitForSingleObject(child, 5000); err != nil || state != windows.WAIT_OBJECT_0 {
				t.Fatalf("cancellation did not stop the original native child: %d %v", state, err)
			}
			dependencies.PerformExecution = func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
				return harness.PerformExecution(ctx, operation, testExecutionServices())
			}
			for range 2 {
				f, err = dependencies.Open(root, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				result, advanceErr := f.AdmitAndAdvance(context.Background(), app.Session{Perform: func(ctx context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
					return harness.PerformExecution(ctx, operation, testExecutionServices())
				}})
				run, err = result.Run, advanceErr
				if err != nil || run.Status != "ABORTED" || !harness.NativeJobStopped(directory) {
					t.Fatal("original cancellation/recovery did not finish", run.Status, err)
				}
			}
			if _, err := os.Stat(filepath.Join(directory, "exit.json")); !os.IsNotExist(err) {
				t.Fatal("force-stopped owner acquired a fabricated execution receipt", err)
			}
			if !bytes.Equal(original, readNativeConsumerFile(t, filepath.Join(directory, "native-request.json"))) ||
				!bytes.Equal(originalOuter, readNativeConsumerFile(t, outerPath)) {
				t.Fatal("stop or recovery rewrote the original runner request")
			}
		})
	}
}
