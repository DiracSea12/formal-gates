package panel

import (
	"os"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/validate/nativefixture"
)

func executionPlatformNames() []string {
	platforms := []string{}
	for _, adapter := range host.RegisteredAdapters() {
		if _, ok := adapter.(host.SelectionAdapter); ok {
			platforms = append(platforms, adapter.HostDescriptor().ID)
		}
	}
	return platforms
}

func TestInstalledExecutablesFollowPATHVerdicts(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	platforms := executionPlatformNames()
	if len(platforms) == 0 {
		t.Fatal("no execution platforms registered")
	}
	// A configured absolute executable path is its own installed proof; a
	// configured name missing from PATH is not.
	native := testkit.NativeFixturePaths(t, "devin", nativefixture.Options{Executable: os.Args[0]})
	for field, value := range testkit.NativeFixturePaths(t, "codex", nativefixture.Options{Executable: "formal-gates-definitely-missing-executable-name"}) {
		native[field] = value
	}
	installed := installedExecutables(native, platforms)
	if !installed["devin"] {
		t.Fatalf("configured absolute executable not honored: %+v", installed)
	}
	if installed["codex"] {
		t.Fatalf("a PATH-missing executable reported installed: %+v", installed)
	}
	for _, name := range platforms {
		if _, present := installed[name]; !present {
			t.Fatalf("platform %q has no verdict: %+v", name, installed)
		}
	}
}

// The unified rule runs each platform's own resolver; ZCode's reaches beyond
// the node binary to the app-server script, so its verdict still follows its
// dispatch resolution rather than a bare PATH lookup.
func TestZCodeInstallationFollowsItsDispatchResolution(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	platforms := executionPlatformNames()
	// The fixture materializes the script dispatch resolution requires,
	// and an absolute stand-in executable keeps the test independent of the
	// machine's own node install.
	scriptDir := t.TempDir()
	native := testkit.NativeFixturePaths(t, "zcode", nativefixture.Options{Executable: os.Args[0], ScriptDir: scriptDir})
	if installed := installedExecutables(native, platforms); !installed["zcode"] {
		t.Fatalf("zcode dispatch resolution was ignored: %+v", installed)
	}
	// The same bound values without the platform's dispatch script: its own
	// resolver reports the platform unavailable.
	if err := os.RemoveAll(scriptDir); err != nil {
		t.Fatal(err)
	}
	if installed := installedExecutables(native, platforms); installed["zcode"] {
		t.Fatal("zcode reported installed while its dispatch script is absent")
	}
}
