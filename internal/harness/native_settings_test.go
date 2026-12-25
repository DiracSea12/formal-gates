package harness

import (
	"testing"

	"formal-gates/internal/settings"
)

// loadedNativeValues supplies the same explicit defaults as a new run.
func loadedNativeValues(t *testing.T) settings.Values {
	t.Helper()
	effective, err := settings.Load(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return effective.Values
}
