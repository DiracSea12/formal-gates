package testkit

import (
	"os"
	"strings"

	"formal-gates/internal/lifecycle"
)

// IsolateHostEnvironment keeps a test process independent of the host and the
// user that run it; a fixture that needs a calling host or a host
// configuration sets it itself.
func IsolateHostEnvironment() {
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		os.Unsetenv(key)
	}
}

// HostFilteredEnvironment removes every host identity and configuration variable
// owned by the platform layer from base, so a subprocess under test observes the
// default provider; extra entries are appended after filtering.
func HostFilteredEnvironment(base []string, extra ...string) []string {
	hostKeys := map[string]bool{}
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		hostKeys[key] = true
	}
	filtered := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		if key, _, _ := strings.Cut(entry, "="); !hostKeys[key] {
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, extra...)
}
