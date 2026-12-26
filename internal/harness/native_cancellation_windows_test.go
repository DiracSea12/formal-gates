//go:build windows

package harness

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/processowner"
	"golang.org/x/sys/windows"
)

// The peers exercise the real supervisor and its inherited Windows job tree.
func TestWindowsCancellationPeer(t *testing.T) {
	directory := os.Getenv("WINDOWS_CANCELLATION_DIRECTORY")
	switch os.Getenv("WINDOWS_CANCELLATION_ROLE") {
	case "supervisor":
		os.Exit(Supervise(directory, ExecutionServices{}))
	case "cancel":
		if err := StopNativeJob(directory); err != nil {
			fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "tree":
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command(executable, "-test.run=^TestWindowsCancellationPeer$")
		child.Env = append(os.Environ(), "WINDOWS_CANCELLATION_ROLE=leaf")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := writeAtomicJSON(filepath.Join(directory, "native-process.json"), map[string]any{"pid": child.Process.Pid}); err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(os.Stdout, "original output")
		fmt.Fprint(os.Stderr, "original diagnostic")
		if err := os.WriteFile(filepath.Join(directory, "ready"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
	case "leaf":
		time.Sleep(time.Hour)
	case "complete":
		fmt.Fprint(os.Stdout, "natural completion")
		os.Exit(0)
	}
}

func TestStopNativeJobWithoutConsoleStopsOnlyOriginalTree(t *testing.T) {
	for _, caller := range []string{"current", "detached"} {
		t.Run(caller, func(t *testing.T) { assertStopNativeJobWithoutConsole(t, caller == "detached") })
	}
}

func assertStopNativeJobWithoutConsole(t *testing.T, detachedCaller bool) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outside := exec.Command(executable, "-test.run=^TestWindowsCancellationPeer$")
	outside.Env = append(os.Environ(), "WINDOWS_CANCELLATION_ROLE=leaf")
	outside.SysProcAttr = processowner.Attributes()
	outside.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outside.Process.Kill(); _ = outside.Wait() })

	directory := t.TempDir()
	request := map[string]any{
		"kind": "approved-development-check",
		"argv": []string{executable, "-test.run=^TestWindowsCancellationPeer$"}, "cwd": directory,
		"environment": map[string]any{"WINDOWS_CANCELLATION_ROLE": "tree", "WINDOWS_CANCELLATION_DIRECTORY": directory},
	}
	writeRequest(t, directory, request)
	requestBytes := readBytes(t, filepath.Join(directory, "request.json"))
	command := exec.Command(executable, "-test.run=^TestWindowsCancellationPeer$")
	command.Env = append(os.Environ(), "WINDOWS_CANCELLATION_ROLE=supervisor", "WINDOWS_CANCELLATION_DIRECTORY="+directory)
	command.SysProcAttr = processowner.Attributes()
	command.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	rootPID := waitForFileInteger(t, filepath.Join(directory, "ready"))
	native, err := readJSONFile(filepath.Join(directory, "native-process.json"))
	if err != nil {
		t.Fatal(err)
	}
	leafPID := intOf(jsondoc.Get(native, "pid"))
	handles := []windows.Handle{}
	for _, pid := range []int{command.Process.Pid, rootPID, leafPID, outside.Process.Pid} {
		handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
		if err != nil {
			t.Fatal(err)
		}
		handles = append(handles, handle)
		defer windows.CloseHandle(handle)
	}
	process, err := readJSONFile(filepath.Join(directory, "process.json"))
	if err != nil {
		t.Fatal(err)
	}
	claim := jsondoc.Object(process)
	for _, field := range []string{"request_digest", "started_at", "pgid"} {
		original := claim[field]
		if field == "request_digest" {
			claim[field] = "different request"
		} else {
			claim[field] = floatOf(original) + 60
		}
		if err := writeAtomicJSON(filepath.Join(directory, "process.json"), claim); err != nil {
			t.Fatal(err)
		}
		err := StopNativeJob(directory)
		if field != "started_at" && err == nil {
			t.Fatalf("different %s accepted cancellation", field)
		}
		if state, err := windows.WaitForSingleObject(handles[0], 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
			t.Fatalf("different %s stopped original owner: %d %v", field, state, err)
		}
		claim[field] = original
	}
	if err := writeAtomicJSON(filepath.Join(directory, "process.json"), claim); err != nil {
		t.Fatal(err)
	}
	if detachedCaller {
		cancel := exec.Command(executable, "-test.run=^TestWindowsCancellationPeer$")
		cancel.Env = append(os.Environ(), "WINDOWS_CANCELLATION_ROLE=cancel", "WINDOWS_CANCELLATION_DIRECTORY="+directory)
		cancel.SysProcAttr = processowner.Attributes()
		cancel.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
		if out, err := cancel.CombinedOutput(); err != nil {
			t.Fatalf("consoleless original cancellation failed: %v %s", err, out)
		}
	} else if err := StopNativeJob(directory); err != nil {
		t.Fatal("original cancellation from current caller failed:", err)
	}
	if state, err := windows.WaitForSingleObject(handles[0], 5000); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("cancelled owner is still running: %d %v", state, err)
	}
	if err := command.Wait(); err == nil || command.ProcessState.ExitCode() == 0 {
		t.Fatal("force-stopped original owner did not retain its actual failing process exit")
	}
	for index, handle := range handles {
		expected := uint32(windows.WAIT_OBJECT_0)
		if index == len(handles)-1 {
			expected = uint32(windows.WAIT_TIMEOUT)
		}
		state, err := windows.WaitForSingleObject(handle, 5000)
		if err != nil || state != expected {
			t.Fatalf("process %d state=%d want=%d: %v", index, state, expected, err)
		}
	}
	if !NativeJobStopped(directory) || NativeJobAlive(directory) {
		t.Fatal("original stopped tree was not observed from its original claim")
	}
	if err := StopNativeJob(directory); err != nil {
		t.Fatal("repeated original stop failed:", err)
	}
	if !bytes.Equal(requestBytes, readBytes(t, filepath.Join(directory, "request.json"))) {
		t.Fatal("cancellation changed the original request")
	}
	for name, expected := range map[string]string{"stdout.log": "original output", "stderr.log": "original diagnostic"} {
		if actual := string(readBytes(t, filepath.Join(directory, name))); actual != expected {
			t.Fatalf("original %s changed: %q", name, actual)
		}
	}
	if _, err := os.Stat(filepath.Join(directory, "exit.json")); !os.IsNotExist(err) {
		t.Fatal("force-stopped owner fabricated an execution receipt", err)
	}
	t.Logf("owner=%d exit=%d root=%d leaf=%d outsider=%d; matched tree stopped, outsider alive, original streams retained, no fabricated receipt", command.Process.Pid, command.ProcessState.ExitCode(), rootPID, leafPID, outside.Process.Pid)
}

func TestStopNativeJobWithoutConsolePreservesNaturalCompletion(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	request := map[string]any{"kind": "approved-development-check", "argv": []string{executable, "-test.run=^TestWindowsCancellationPeer$"}, "environment": map[string]any{"WINDOWS_CANCELLATION_ROLE": "complete"}}
	writeRequest(t, directory, request)
	command := exec.Command(executable, "-test.run=^TestWindowsCancellationPeer$")
	command.Env = append(os.Environ(), "WINDOWS_CANCELLATION_ROLE=supervisor", "WINDOWS_CANCELLATION_DIRECTORY="+directory)
	command.SysProcAttr = processowner.Attributes()
	command.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("natural completion: %v %s", err, out)
	}
	receiptBytes := readBytes(t, filepath.Join(directory, "exit.json"))
	receipt := readReceipt(t, directory)
	digest, err := digestOf(t, request)
	if err != nil || receipt["request_digest"] != digest || receipt["exit_code"] != float64(0) || receipt["error"] != "" {
		t.Fatal("natural completion receipt differs", receipt, err)
	}
	for range 2 {
		if err := StopNativeJob(directory); err != nil {
			t.Fatal(err)
		}
	}
	if !NativeJobStopped(directory) || !bytes.Equal(receiptBytes, readBytes(t, filepath.Join(directory, "exit.json"))) {
		t.Fatal("repeat stop changed natural completion evidence")
	}
}
