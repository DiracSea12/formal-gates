//go:build !windows

package proof

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func ProcessCreationTime(pid int) (time.Time, bool) {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=").Output()
	if err != nil {
		return time.Time{}, false
	}
	created, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", strings.TrimSpace(string(out)), time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return created, true
}

func TerminateJob(cmd *exec.Cmd, pgid int) error {
	if pgid > 0 {
		err := syscall.Kill(-pgid, syscall.SIGTERM)
		if err == syscall.ESRCH {
			return nil
		}
		return err
	}
	if cmd != nil && cmd.Process != nil {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	return nil
}
