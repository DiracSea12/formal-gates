package facade

import (
	"fmt"
	"formal-gates/internal/engine/testkit"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	testkit.PinGoCaches()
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
	testkit.IsolateHostEnvironment()
	code := m.Run()
	if err := os.RemoveAll(home); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}
