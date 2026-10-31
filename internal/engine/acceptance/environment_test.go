package acceptance_test

import (
	"fmt"
	"os"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestMain(m *testing.M) {
	testkit.PinGoCaches()
	directory, err := os.MkdirTemp("", "formal-gates-acceptance-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, name := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		if err := os.Setenv(name, directory); err != nil {
			fmt.Fprintln(os.Stderr, err)
			_ = os.RemoveAll(directory)
			os.Exit(1)
		}
	}
	status := m.Run()
	if err := os.RemoveAll(directory); err != nil {
		fmt.Fprintln(os.Stderr, err)
		status = 1
	}
	os.Exit(status)
}
