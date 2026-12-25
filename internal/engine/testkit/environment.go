package testkit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "formal-gates/internal/engine/testkit/gitenv"
	"formal-gates/internal/lifecycle"
)

// IsolateHostEnvironment clears calling-host identity and native configuration
// variables. Fixtures that need them set their own values.
func IsolateHostEnvironment() {
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		os.Unsetenv(key)
	}
}

// RunWithIsolatedHome runs package tests with disposable user directories.
// Native peers inherit their caller's environment and return before this entry.
func RunWithIsolatedHome(run func() int) (code int) {
	PinGoCaches()
	home, err := os.MkdirTemp("", "formal-gates-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(home); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}()
	if os.Getenv(buildDirectoryEnvironment) == "" {
		if err := os.Setenv(buildDirectoryEnvironment, filepath.Join(home, "builds")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.Unsetenv(buildDirectoryEnvironment)
	}
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		if err := os.Setenv(key, home); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return run()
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
