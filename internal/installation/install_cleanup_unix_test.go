//go:build !windows

package installation

import "testing"

func observeInstallCleanup(t *testing.T, root string) func(...string) {
	return func(...string) {}
}
