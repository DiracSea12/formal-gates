package validate

import (
	"os"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestMain(m *testing.M) {
	testkit.IsolateHostEnvironment()
	os.Exit(testkit.RunWithIsolatedHome(m.Run))
}
