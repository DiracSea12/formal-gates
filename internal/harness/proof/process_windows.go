//go:build windows

package proof

import (
	"errors"
	"os/exec"
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getConsoleProcessList = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")

func ProcessCreationTime(pid int) (time.Time, bool) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return time.Time{}, false
	}
	defer windows.CloseHandle(handle)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, created.Nanoseconds()), true
}

func TerminateJob(cmd *exec.Cmd, pgid int) error {
	shared := false
	processes := make([]uint32, 1)
	for {
		count, _, err := getConsoleProcessList.Call(uintptr(unsafe.Pointer(&processes[0])), uintptr(len(processes)))
		if count == 0 {
			if errors.Is(err, windows.ERROR_INVALID_HANDLE) {
				break
			}
			return err
		}
		if count > uintptr(len(processes)) {
			processes = make([]uint32, count)
			continue
		}
		shared = slices.Contains(processes[:count], uint32(pgid))
		break
	}
	if shared {
		err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pgid))
		if !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return err
		}
	}
	return cmd.Process.Kill()
}
