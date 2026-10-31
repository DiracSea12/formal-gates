//go:build !windows

package cli

import (
	"formal-gates/internal/engine/testkit"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	testkit.PinGoCaches()
	testkit.IsolateHostEnvironment()
	os.Exit(m.Run())
}
