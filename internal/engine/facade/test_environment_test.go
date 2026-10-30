package facade

import (
	"fmt"
	"os"
	"testing"

	"formal-gates/internal/lifecycle"
)

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "formal-gates-facade-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		if err := os.Setenv(key, home); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.RemoveAll(home)
			os.Exit(1)
		}
	}
	// Tests stay independent of the host that runs them; a fixture that needs
	// a calling host sets that host's markers itself.
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		os.Unsetenv(key)
	}
	code := m.Run()
	if err := os.RemoveAll(home); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}
