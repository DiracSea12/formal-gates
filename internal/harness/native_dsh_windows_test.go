//go:build windows

package harness

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// The desktop shell runs the CLI inside its bound archive in Node mode.
func TestDSHResolvePathsBindsDesktopInstall(t *testing.T) {
	fixtureRoot := resolveNativePath(t.TempDir())
	t.Setenv("LOCALAPPDATA", fixtureRoot)
	fixtureExecutable := filepath.Join(fixtureRoot, "Programs", "DSH Desktop", "DSH Desktop.exe")
	fixtureArchive := filepath.Join(filepath.Dir(fixtureExecutable), "resources", "app.asar")
	for _, path := range []string{fixtureExecutable, fixtureArchive} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("bundled"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DSH_HOME", "")
	expectedExecutable, expectedArchive := fixtureExecutable, fixtureArchive
	if registered := nativeInstalledExecutable("DSH Desktop", "DSH Desktop.exe"); registered != "" {
		expectedExecutable = registered
		expectedArchive = filepath.Join(filepath.Dir(registered), "resources", "app.asar")
	}
	native, sources := loadedNativeValues(t).Native, map[string]string{}
	if err := dshPaths.resolve(native, sources); err != nil {
		t.Fatal(err)
	}
	if native["dshExecutable"] != expectedExecutable || native["dshArchive"] != expectedArchive {
		t.Fatalf("resolved = %q + %q, want %q + %q", native["dshExecutable"], native["dshArchive"], expectedExecutable, expectedArchive)
	}
	if sources["dshExecutable"] != "bundle" || sources["dshArchive"] != "bundle" {
		t.Fatalf("sources = %v, want bundle", sources)
	}
}

func TestDSHConfiguredDesktopProofRejectsChangedArchive(t *testing.T) {
	fixtureRoot := resolveNativePath(t.TempDir())
	fixtureExecutable := filepath.Join(fixtureRoot, "DSH Desktop.exe")
	fixtureArchive := filepath.Join(fixtureRoot, "resources", "app.asar")
	if err := os.MkdirAll(filepath.Dir(fixtureArchive), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fixtureExecutable, fixtureArchive} {
		if err := os.WriteFile(path, []byte("bundled"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	config := settings.Values{Native: map[string]string{"dshExecutable": fixtureExecutable, "dshArchive": fixtureArchive, "dshHome": fixtureRoot, "dshConfigRoot": filepath.Join(fixtureRoot, ".dsh")}}
	binding, err := dshPaths.binding(config)
	if err != nil {
		t.Fatal(err)
	}
	launch := jsondoc.Object(binding["launch"])
	if launch["executable"] != fixtureExecutable || launch["archive"] != fixtureArchive {
		t.Fatal("configured launch escaped its fixture", launch)
	}
	if jsondoc.Get(binding["environment"], "ELECTRON_RUN_AS_NODE") != "1" {
		t.Fatal(binding["environment"])
	}
	proof, err := fileProofOf(fixtureArchive)
	if err != nil || !jsondoc.ValuesEqual(jsondoc.Get(binding["files"], fixtureArchive), proof) {
		t.Fatal("configured archive proof differs", err)
	}
	argv := dshArgv(launch, "patch.json")
	want := []string{fixtureExecutable, filepath.Join(fixtureArchive, "node_modules", "@deepseek-ai", "dsh", "lib", "bin.js"), "--profile", "acp", "--patch", "patch.json"}
	if !slices.Equal(argv, want) {
		t.Fatalf("session argv = %v, want %v", argv, want)
	}
	if err := os.WriteFile(fixtureArchive, []byte("different native package"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := registeredNativeImplementation(t, "dsh").validateBinding(binding); err == nil || !strings.Contains(err.Error(), "HOST_CHANGED") {
		t.Fatalf("changed configured archive accepted: %v", err)
	}
}

// A desktop shell without its native archive cannot serve ACP.
func TestDSHConfiguredDesktopRequiresArchive(t *testing.T) {
	base := resolveNativePath(t.TempDir())
	t.Setenv("LOCALAPPDATA", base)
	install := filepath.Join(base, "Programs", "DSH Desktop")
	exe := filepath.Join(install, "DSH Desktop.exe")
	resources := filepath.Join(install, "resources")
	if err := os.MkdirAll(resources, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("shell"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DSH_HOME", "")
	_, err := dshPaths.binding(settings.Values{Native: map[string]string{"dshExecutable": exe, "dshArchive": filepath.Join(resources, "app.asar"), "dshHome": home, "dshConfigRoot": filepath.Join(home, ".dsh")}})
	if err == nil || !strings.Contains(err.Error(), "EVIDENCE_MISSING") {
		t.Fatalf("configured missing archive = %v, want EVIDENCE_MISSING", err)
	}
}

func TestDSHPreferCLIAndRespectExplicitProfile(t *testing.T) {
	base := resolveNativePath(t.TempDir())
	t.Setenv("HOME", base)
	t.Setenv("USERPROFILE", base)
	t.Setenv("APPDATA", filepath.Join(base, "configuration"))
	t.Setenv("DSH_HOME", "")
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(config, "dsh-desktop", "harness")
	patch := filepath.Join(home, "profiles", "web", "cordis.patch.yml")
	t.Setenv("LOCALAPPDATA", base)
	desktop := filepath.Join(base, "Programs", "DSH Desktop", "DSH Desktop.exe")
	archive := filepath.Join(filepath.Dir(desktop), "resources", "app.asar")
	for _, file := range []string{patch, filepath.Join(filepath.Dir(patch), "package.json"), desktop, archive} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("native profile fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cliDirectory := t.TempDir()
	cli := writeDSHLookupTarget(t, cliDirectory)
	t.Setenv("PATH", cliDirectory)
	freshConfig := filepath.Join(base, "fresh-configuration")
	if registered := nativeInstalledExecutable("DSH Desktop", "DSH Desktop.exe"); registered != "" {
		desktop = registered
	}
	for _, tc := range []struct {
		name, executable, explicitHome, wantExecutable, wantHome, wantPatch string
		unavailableCLI, freshProfile                                        bool
	}{
		{"CLI and desktop", "", "", cli, filepath.Join(base, ".dsh"), "", false, false},
		{"desktop fallback", "", "", desktop, home, patch, true, false},
		{"desktop fallback without a web profile", "", "", desktop, filepath.Join(freshConfig, "dsh-desktop", "harness"), "", true, true},
		{"explicit desktop home", "", home, cli, home, patch, false, false},
		{"explicit executable", cli, "", cli, filepath.Join(base, ".dsh"), "", false, false},
		{"explicit CLI with desktop home", cli, home, cli, home, patch, false, false},
		{"explicit home", "", filepath.Join(base, "separate"), cli, filepath.Join(base, "separate"), "", false, false},
		{"desktop fallback with explicit home", "", filepath.Join(base, "separate"), desktop, filepath.Join(base, "separate"), "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.freshProfile {
				t.Setenv("APPDATA", freshConfig)
			}
			if tc.unavailableCLI {
				t.Setenv("PATH", t.TempDir())
			}
			values := loadedNativeValues(t).Native
			if tc.executable != "" {
				values["dshExecutable"] = tc.executable
			}
			if tc.explicitHome != "" {
				t.Setenv("DSH_HOME", tc.explicitHome)
			}
			sources := map[string]string{}
			if err := dshPaths.resolve(values, sources); err != nil {
				t.Fatal(err)
			}
			if values["dshExecutable"] != resolveNativePath(tc.wantExecutable) || values["dshConfigRoot"] != resolveNativePath(tc.wantHome) || values["dshProfilePatch"] != tc.wantPatch {
				t.Fatalf("selection crossed native profile: %#v", values)
			}
			binding, err := dshPaths.binding(settings.Values{Native: values})
			if err != nil {
				t.Fatal(err)
			}
			if nativeSelectionString(binding["profilePatch"]) != tc.wantPatch || jsondoc.Get(binding["environment"], "DSH_HOME") != resolveNativePath(tc.wantHome) {
				t.Fatalf("profile origin was not carried: %#v", binding)
			}
			if tc.wantExecutable == cli && (values["dshArchive"] != "" || jsondoc.Get(binding["environment"], "ELECTRON_RUN_AS_NODE") != nil) {
				t.Fatalf("CLI launch uses desktop shell: %v", binding)
			}
			if tc.unavailableCLI && (values["dshArchive"] == "" || jsondoc.Get(binding["environment"], "ELECTRON_RUN_AS_NODE") != "1") {
				t.Fatalf("desktop fallback lost its archive: %v", binding)
			}
			if tc.unavailableCLI && tc.explicitHome == "" && sources["dshConfigRoot"] != "desktop profile" {
				t.Fatalf("desktop profile source: %v", sources)
			}
			if tc.wantPatch != "" {
				argv := dshArgv(jsondoc.Object(binding["launch"]), "issued-profile.json", tc.wantPatch)
				if !slices.Equal(argv[len(argv)-4:], []string{"--patch", patch, "--patch", "issued-profile.json"}) {
					t.Fatalf("native user patch order: %v", argv)
				}
			}
		})
	}
	if got := readTestFile(t, patch); got != "native profile fixture" {
		t.Fatal("native user profile was rewritten")
	}
	missing := map[string]string{"dshExecutable": filepath.Join(base, "missing", "dsh.exe")}
	if err := dshPaths.resolve(missing, map[string]string{}); err == nil || !strings.Contains(err.Error(), "DSH_UNAVAILABLE") {
		t.Fatalf("missing explicit CLI was replaced by a discovered program: %v %v", missing, err)
	}
}
