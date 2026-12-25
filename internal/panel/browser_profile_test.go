package panel

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDOMBrowserProfileIsShared(t *testing.T) {
	first := domBrowserProfile(t)
	marker := filepath.Join(first, "fixture-profile-marker")
	if err := os.WriteFile(marker, []byte("shared"), 0600); err != nil {
		domBrowserMutex.Unlock()
		t.Fatal(err)
	}
	domBrowserMutex.Unlock()
	defer os.Remove(marker)
	second := domBrowserProfile(t)
	defer domBrowserMutex.Unlock()
	if second != first {
		t.Fatalf("browser profile changed: %s != %s", second, first)
	}
	if body, err := os.ReadFile(marker); err != nil || string(body) != "shared" {
		t.Fatalf("browser profile was recreated: %q %v", body, err)
	}
	args := domBrowserArguments(second)
	if !slices.Contains(args, "--disable-features=AutofillAiWalletPrivatePasses") || !slices.Contains(args, "--user-data-dir="+first) || !slices.Contains(args, "--profile-directory=FormalGatesDOM") {
		t.Fatalf("browser launch omitted the shared profile, its own profile directory or the reauthentication setting: %v", args)
	}
}
