//go:build !windows

package cli

import "testing"

func observeUpgradeServeChild(t *testing.T, parentPID int) func() {
	t.Helper()
	return func() {}
}
