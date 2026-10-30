package panel

import (
	"os"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/lifecycle"
)

// userProfileKeys locate the user's own directories. Tests point them at
// temporary homes to isolate formal-gates; browsers keep the real values,
// since Edge stalls at startup when it cannot resolve the user's folders.
var userProfileKeys = []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME"}

// userProfile holds the real values of userProfileKeys before any test runs.
var userProfile = map[string]string{}

// TestMain keeps tests independent of the host that runs them; a fixture that
// needs a calling host sets that host's markers itself.
func TestMain(m *testing.M) {
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		os.Unsetenv(key)
	}
	for _, key := range userProfileKeys {
		if value, ok := os.LookupEnv(key); ok {
			userProfile[key] = value
		}
	}
	os.Exit(m.Run())
}

// browserEnvironment is the test environment with the user's real directories.
func browserEnvironment() []string {
	var environment []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !slices.ContainsFunc(userProfileKeys, func(key string) bool { return strings.EqualFold(key, name) }) {
			environment = append(environment, entry)
		}
	}
	for key, value := range userProfile {
		environment = append(environment, key+"="+value)
	}
	return environment
}

// browserSlots bounds how many isolated tests drive a browser at once: many
// concurrent headless browsers miss their startup deadlines and interfere.
var browserSlots = make(chan struct{}, 4)
