//go:build !windows

package cli

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	isolateHostEnvironment()
	os.Exit(m.Run())
}
