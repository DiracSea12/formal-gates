package panel

import (
	"os"
	"testing"

	"formal-gates/internal/lifecycle"
)

// TestMain keeps tests independent of the host that runs them; a fixture that
// needs a calling host sets that host's markers itself.
func TestMain(m *testing.M) {
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		os.Unsetenv(key)
	}
	os.Exit(m.Run())
}
