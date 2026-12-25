//go:build windows

package harness

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"formal-gates/internal/processowner"
	"golang.org/x/sys/windows"
)

// Descendants hold real files without sharing the command's output pipes.
// Joining the owner must release those files before it returns to its caller.
func TestOwnedProcessSettlesFileHoldingDescendants(t *testing.T) {
	if role := os.Getenv("OWNED_FILE_ROLE"); role != "" {
		runFileHoldingDescendant(t, role)
		return
	}
	for _, operation := range []string{"Join", "Stop", "JoinDuringDescendantCreation", "StopDuringDescendantCreation"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			held := filepath.Join(directory, "held")
			if err := os.Mkdir(held, 0700); err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			command := exec.Command(executable, "-test.run=^TestOwnedProcessSettlesFileHoldingDescendants$")
			command.Env = append(os.Environ(), "OWNED_FILE_ROLE=parent", "OWNED_FILE_DIRECTORY="+directory)
			command.Stdout, command.Stderr = output, output
			owner, err := processowner.StartOwnedProcess(command)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = owner.Stop() })
			waitForFile(t, filepath.Join(directory, "ready"))
			retained := []windows.Handle{}
			defer func() {
				for _, handle := range retained {
					_ = windows.CloseHandle(handle)
				}
			}()
			for index := 0; index < 8; index++ {
				body, err := os.ReadFile(filepath.Join(directory, "ready-"+fmt.Sprint(index)))
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.ParseUint(string(body), 10, 32)
				if err != nil {
					t.Fatal(err)
				}
				handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
				if err != nil {
					t.Fatal(err)
				}
				retained = append(retained, handle)
			}
			mainHandle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(owner.Cmd.Process.Pid))
			if err != nil {
				t.Fatal(err)
			}
			retained = append(retained, mainHandle)
			for index := 0; index < 8; index++ {
				path := filepath.Join(held, fmt.Sprint(index))
				if err := os.Remove(path); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
					t.Fatalf("descendant did not retain its file %s: %v", path, err)
				}
			}
			if strings.HasSuffix(operation, "DuringDescendantCreation") {
				if err := os.WriteFile(filepath.Join(directory, "spawn"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				waitForFile(t, filepath.Join(directory, "ready-late-0"))
			}

			if strings.HasPrefix(operation, "Join") {
				if err := os.WriteFile(filepath.Join(directory, "exit"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var result error
			if strings.HasPrefix(operation, "Join") {
				result = owner.Join()
			} else {
				result = owner.Stop()
			}
			if err := os.Remove(filepath.Join(held, "0")); err != nil {
				t.Errorf("%s returned before descendant released its file: %v", operation, err)
			}
			for _, handle := range retained {
				if status, err := windows.WaitForSingleObject(handle, 0); err != nil || status != windows.WAIT_OBJECT_0 {
					t.Errorf("retained original process not terminated: status=%d err=%v", status, err)
				}
			}
			if strings.HasPrefix(operation, "Stop") {
				var exit *exec.ExitError
				if !errors.As(result, &exit) || result.Error() != exit.Error() {
					t.Errorf("stop added a settlement failure: %v", result)
				}
			}
			if strings.HasPrefix(operation, "Join") && result != nil {
				t.Errorf("natural exit failed: %v", result)
			}
			var callers sync.WaitGroup
			for index := 0; index < 8; index++ {
				callers.Add(1)
				go func(stop bool) {
					defer callers.Done()
					var repeated error
					if stop {
						repeated = owner.Stop()
					} else {
						repeated = owner.Join()
					}
					if repeated != result {
						t.Error("repeated caller received another completion result")
					}
				}(index%2 == 0)
			}
			callers.Wait()
			if err := os.RemoveAll(held); err != nil {
				t.Errorf("%s returned before descendants released files: %v", operation, err)
			}
			// Repeated joins observe the same settled owner rather than killing again.
			_ = owner.Join()
			_ = owner.Stop()
		})
	}
}

var (
	kernel32           = windows.NewLazySystemDLL("kernel32.dll")
	debugActiveProcess = kernel32.NewProc("DebugActiveProcess")
	waitForDebugEvent  = kernel32.NewProc("WaitForDebugEvent")
	continueDebugEvent = kernel32.NewProc("ContinueDebugEvent")
)

// slowExit attaches to pid as its debugger, so that the exit of the process
// lasts delay after its termination was accepted. The returned function waits
// for that exit.
func slowExit(t *testing.T, pid int, delay time.Duration) (exited func()) {
	t.Helper()
	const exitProcess, debugContinue = 5, 0x00010002
	attached, finished := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(finished)
		// A debugger is one thread.
		runtime.LockOSThread()
		if ok, _, err := debugActiveProcess.Call(uintptr(pid)); ok == 0 {
			attached <- err
			return
		}
		attached <- nil
		for {
			// DEBUG_EVENT starts with its code, process and thread IDs.
			var event [64]uint32
			if ok, _, _ := waitForDebugEvent.Call(uintptr(unsafe.Pointer(&event)), windows.INFINITE); ok == 0 {
				return
			}
			if event[0] == exitProcess {
				time.Sleep(delay)
			}
			_, _, _ = continueDebugEvent.Call(uintptr(event[1]), uintptr(event[2]), debugContinue)
			if event[0] == exitProcess {
				return
			}
		}
	}()
	if err := <-attached; err != nil {
		t.Fatal(err)
	}
	return func() { <-finished }
}

// A busy machine can take any time to finish a termination it accepted. The
// command that succeeded stays successful, with its whole output.
func TestOwnedProcessWaitsForASlowDescendantExit(t *testing.T) {
	t.Parallel()
	directory := os.Getenv("SLOW_EXIT_DIRECTORY")
	switch os.Getenv("SLOW_EXIT_ROLE") {
	case "leader":
		command := exec.Command(os.Args[0], "-test.run=^TestOwnedProcessWaitsForASlowDescendantExit$")
		command.Env = append(os.Environ(), "SLOW_EXIT_ROLE=descendant")
		command.Stdout, command.Stderr = os.Stdout, os.Stderr
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		waitForFile(t, filepath.Join(directory, "exit"))
		fmt.Print("answered")
		os.Exit(0)
	case "descendant":
		if err := os.WriteFile(filepath.Join(directory, "ready"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	directory = t.TempDir()
	var output bytes.Buffer
	command := exec.Command(os.Args[0], "-test.run=^TestOwnedProcessWaitsForASlowDescendantExit$")
	command.Env = append(os.Environ(), "SLOW_EXIT_ROLE=leader", "SLOW_EXIT_DIRECTORY="+directory)
	command.Stdout = &output
	owner, err := processowner.StartOwnedProcess(command)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Stop() })
	exited := slowExit(t, writtenPID(t, filepath.Join(directory, "ready")), 7*time.Second)
	if err := os.WriteFile(filepath.Join(directory, "exit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := owner.Join(); err != nil || output.String() != "answered" {
		t.Fatalf("the command that succeeded was reported as failed: %q %v", output.String(), err)
	}
	exited()
}

// A browser keeps its own processes in a job that ends with it. The system then
// lists them no more while it still closes their files, and the owner waits for
// their end all the same.
func TestOwnedProcessWaitsForDescendantsOfAnInnerJob(t *testing.T) {
	t.Parallel()
	directory := os.Getenv("INNER_JOB_DIRECTORY")
	switch os.Getenv("INNER_JOB_ROLE") {
	case "leader":
		command := exec.Command(os.Args[0], "-test.run=^TestOwnedProcessWaitsForDescendantsOfAnInnerJob$")
		command.Env = append(os.Environ(), "INNER_JOB_ROLE=descendant")
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE}}
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
			t.Fatal(err)
		}
		process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(command.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.AssignProcessToJobObject(job, process); err != nil {
			t.Fatal(err)
		}
		waitForFile(t, filepath.Join(directory, "exit"))
		os.Exit(0)
	case "descendant":
		// The system needs some time to close this many files.
		for index := range 2000 {
			name, err := windows.UTF16PtrFromString(filepath.Join(directory, strconv.Itoa(index)))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := windows.CreateFile(name, windows.GENERIC_WRITE|windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, nil, windows.CREATE_NEW, windows.FILE_FLAG_DELETE_ON_CLOSE, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(directory, "ready"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	directory = t.TempDir()
	command := exec.Command(os.Args[0], "-test.run=^TestOwnedProcessWaitsForDescendantsOfAnInnerJob$")
	command.Env = append(os.Environ(), "INNER_JOB_ROLE=leader", "INNER_JOB_DIRECTORY="+directory)
	owner, err := processowner.StartOwnedProcess(command)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Stop() })
	descendant, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(writtenPID(t, filepath.Join(directory, "ready"))))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(descendant)
	if err := os.WriteFile(filepath.Join(directory, "exit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := owner.Join(); err != nil {
		t.Fatal(err)
	}
	if status, err := windows.WaitForSingleObject(descendant, 0); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("the owner returned before its descendant ended: status=%d %v", status, err)
	}
}

// writtenPID waits for the process ID that a helper writes to path.
func writtenPID(t *testing.T, path string) int {
	t.Helper()
	waitForFile(t, path)
	for {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if pid, err := strconv.Atoi(string(body)); err == nil {
			return pid
		}
	}
}

func runFileHoldingDescendant(t *testing.T, role string) {
	directory := os.Getenv("OWNED_FILE_DIRECTORY")
	if role == "parent" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for index := 0; index < 8; index++ {
			command := exec.Command(executable, "-test.run=^TestOwnedProcessSettlesFileHoldingDescendants$")
			command.Env = append(os.Environ(), "OWNED_FILE_ROLE=holder", fmt.Sprint("OWNED_FILE_INDEX=", index))
			// Nil output sinks are native null handles, not inherited Go pipes.
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			defer command.Process.Release()
		}
		for index := 0; index < 8; index++ {
			waitForFile(t, filepath.Join(directory, "ready-"+fmt.Sprint(index)))
		}
		if err := os.WriteFile(filepath.Join(directory, "ready"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		waitForFile(t, filepath.Join(directory, "exit"))
		return
	}
	if role == "inherited" {
		if err := os.WriteFile(filepath.Join(directory, "ready-"+os.Getenv("OWNED_FILE_INDEX")), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	if role != "holder" {
		t.Fatal("unknown file holder role", role)
	}
	index := os.Getenv("OWNED_FILE_INDEX")
	name, err := windows.UTF16PtrFromString(filepath.Join(directory, "held", index))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.CREATE_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	if err := os.WriteFile(filepath.Join(directory, "ready-"+index), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	if index == "7" {
		waitForFile(t, filepath.Join(directory, "spawn"))
		if err := windows.SetHandleInformation(handle, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			t.Fatal(err)
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for generation := 0; generation < 16; generation++ {
			name := "late-" + strconv.Itoa(generation)
			command := exec.Command(executable, "-test.run=^TestOwnedProcessSettlesFileHoldingDescendants$")
			command.Env = append(os.Environ(), "OWNED_FILE_ROLE=inherited", "OWNED_FILE_INDEX="+name)
			command.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(handle)}}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			_ = command.Process.Release()
			waitForFile(t, filepath.Join(directory, "ready-"+name))
		}
	}
	for {
		time.Sleep(time.Hour)
	}
}
