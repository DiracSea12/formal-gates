//go:build !windows

package proof

import (
	"fmt"
	"syscall"
)

func NativeProcessGroupID(pid int) (int, error) {
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return 0, fmt.Errorf("cannot read the process group of pid %d: %w", pid, err)
	}
	return pgid, nil
}
