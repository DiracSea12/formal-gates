//go:build !windows

package processowner

import (
	"os/exec"
	"syscall"
	"time"
)

// outputWaitDelay bounds the wait for a descendant that holds the inherited
// output open: the process group ends only after the wait, and a descendant can
// leave the group.
const outputWaitDelay = 5 * time.Second

func Attributes() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }
func StartChild(cmd *exec.Cmd, owned bool) (func() error, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if !owned {
		return nil, nil
	}
	return func() error {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return nil
	}, nil
}
