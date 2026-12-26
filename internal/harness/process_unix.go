//go:build !windows

package harness

// Process groups isolate supervised children for cancellation. Recorded
// supervisors are identified by PID and creation time.

import (
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/processowner"
)

func startChild(cmd *exec.Cmd, owned bool) (func() error, error) {
	return processowner.StartChild(cmd, owned)
}
func ApplyNativeCommandLine(cmd *exec.Cmd) {}

// childProcessGroup names the group a started child was created in. The system
// is not asked: macOS no longer knows the group of a child that has ended.
func childProcessGroup(cmd *exec.Cmd) any {
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		return cmd.Process.Pid
	}
	return syscall.Getpgrp()
}

func signalSupervisedChild(cmd *exec.Cmd, kill bool) {
	signal := syscall.SIGTERM
	if kill {
		signal = syscall.SIGKILL
	}
	_ = syscall.Kill(-cmd.Process.Pid, signal)
}

// The native wrapper has its own process group. Both recorded groups must
// be gone; a missing wrapper record does not prove its execution stopped.
func nativeProcessTreeStopped(directory string, pgid int) bool {
	process, err := readJSONFile(filepath.Join(directory, "native-process.json"))
	if err != nil {
		return false
	}
	nativePGID := intOf(jsondoc.Get(process, "pgid"))
	return pgid > 0 && nativePGID > 0 && syscall.Kill(-pgid, 0) == syscall.ESRCH && syscall.Kill(-nativePGID, 0) == syscall.ESRCH
}

func nativeEvidenceBusy(err error) bool {
	return errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.ETXTBSY)
}
