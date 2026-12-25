package testservice

import (
	"testing"

	"golang.org/x/sys/windows"
)

func observeProcess(t *testing.T, pid uint32) func() bool {
	t.Helper()
	process, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(process, 1)
		_, _ = windows.WaitForSingleObject(process, windows.INFINITE)
		_ = windows.CloseHandle(process)
	})
	return func() bool {
		status, err := windows.WaitForSingleObject(process, 5000)
		return err == nil && status == windows.WAIT_OBJECT_0
	}
}
