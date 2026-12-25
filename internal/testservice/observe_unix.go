//go:build !windows

package testservice

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func observeProcess(t *testing.T, pid uint32) func() bool {
	t.Helper()
	return func() bool {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			if errors.Is(syscall.Kill(int(pid), 0), syscall.ESRCH) {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}
}
