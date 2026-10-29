//go:build windows

package harness

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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
			owner, err := StartOwnedProcess(command)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = owner.Stop() })
			waitFileHolder(t, filepath.Join(directory, "ready"))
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
				waitFileHolder(t, filepath.Join(directory, "ready-late-0"))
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

func waitFileHolder(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("file holder never became ready: %s", path)
		}
		time.Sleep(time.Millisecond)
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
			waitFileHolder(t, filepath.Join(directory, "ready-"+fmt.Sprint(index)))
		}
		if err := os.WriteFile(filepath.Join(directory, "ready"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		waitFileHolder(t, filepath.Join(directory, "exit"))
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
		waitFileHolder(t, filepath.Join(directory, "spawn"))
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
			waitFileHolder(t, filepath.Join(directory, "ready-"+name))
		}
	}
	for {
		time.Sleep(time.Hour)
	}
}
