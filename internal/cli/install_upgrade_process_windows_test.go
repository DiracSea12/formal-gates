//go:build windows

package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Capture the actual child process handle while its continuation is fenced by
// the promotion lock. The wait checks that instance even if the PID is reused.
func observeUpgradeServeChild(t *testing.T, parentPID int) func() {
	t.Helper()
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(snapshot)
	var process windows.ProcessEntry32
	process.Size = uint32(unsafe.Sizeof(process))
	for err = windows.Process32First(snapshot, &process); err == nil; err = windows.Process32Next(snapshot, &process) {
		name := windows.UTF16ToString(process.ExeFile[:])
		if process.ParentProcessID != uint32(parentPID) || !strings.EqualFold(filepath.Base(name), installTestBinaryName()) {
			continue
		}
		handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, process.ProcessID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = windows.CloseHandle(handle) })
		return func() {
			if state, err := windows.WaitForSingleObject(handle, 0); err != nil || state != windows.WAIT_OBJECT_0 {
				t.Fatal("installed continuation remained active after service EOF", state, err)
			}
		}
	}
	return nil
}
