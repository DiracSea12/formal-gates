//go:build windows

package proof

func NativeProcessGroupID(pid int) (int, error) { return pid, nil }
