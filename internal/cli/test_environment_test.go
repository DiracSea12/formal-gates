package cli

import (
	"os"

	"formal-gates/internal/lifecycle"
)

// isolateHostEnvironment keeps tests independent of the host that runs them;
// a fixture that needs a calling host sets that host's markers itself.
func isolateHostEnvironment() {
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		os.Unsetenv(key)
	}
}
