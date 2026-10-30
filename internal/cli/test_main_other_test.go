//go:build !windows

package cli

import (
	"formal-gates/internal/engine/testkit"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	testkit.IsolateHostEnvironment()
	os.Exit(m.Run())
}
