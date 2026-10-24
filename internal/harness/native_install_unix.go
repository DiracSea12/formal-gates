//go:build !windows

package harness

func nativeInstalledExecutable(_, _ string) string { return "" }
