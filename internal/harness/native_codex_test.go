package harness

// The codex CLI has two bundled install forms besides a PATH install: the
// chatgpt editor extension's platform binary and the desktop app's versioned
// release directory. Both are direct launches sourced "bundle".

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// codexHomeFixture pins a fake home as the extensions root parent and clears
// the ambient configuration inputs a resolve could otherwise adopt.
func codexHomeFixture(t *testing.T) (home, extensions string) {
	t.Helper()
	home = resolveNativePath(t.TempDir())
	extensions = filepath.Join(home, ".vscode", "extensions")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	return home, extensions
}

// The extension's platform binary binds as a direct launch: the glob picks
// the greatest numeric version directory under the editor root.
func TestCodexResolvePathsBindsExtensionBinary(t *testing.T) {
	platform := codexExtensionBinDirs[runtime.GOOS+"/"+runtime.GOARCH]
	if platform == "" {
		t.Skip("the extension bundle ships no binary for this platform")
	}
	if runtime.GOOS+"/"+runtime.GOARCH == "windows/amd64" && platform != "windows-x86_64" {
		t.Fatalf("windows bundle dir = %q, want windows-x86_64", platform)
	}
	home, extensions := codexHomeFixture(t)
	binary := filepath.Join(extensions, "openai.chatgpt-26.1007.21434-win32-x64", "bin", platform)
	for _, version := range []string{"openai.chatgpt-26.1007.21434-win32-x64", "openai.chatgpt-26.721.30844-win32-x64"} {
		dir := filepath.Join(extensions, version, "bin", platform)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"codex", "codex.exe"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(version), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	if _, _, installed := nativeFixedLaunch(codexDesktopCandidates()...); installed {
		t.Skip("desktop exists outside the fixture home")
	}
	native, sources := loadedNativeValues(t).Native, map[string]string{}
	if err := codexPaths.resolve(native, sources); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(binary, "codex")
	if runtime.GOOS == "windows" {
		want += ".exe"
	}
	if native["codexExecutable"] != want {
		t.Fatalf("codexExecutable = %q, want the bundled %q", native["codexExecutable"], want)
	}
	if sources["codexExecutable"] != "bundle" {
		t.Fatalf("codexExecutable source = %q, want bundle", sources["codexExecutable"])
	}
	if native["codexHome"] != home {
		t.Fatalf("codexHome = %q, want %q", native["codexHome"], home)
	}
	binding, err := codexPaths.binding(settings.Values{Native: native})
	if err != nil {
		t.Fatal(err)
	}
	launch := jsondoc.Object(jsondoc.Get(binding, "launch"))
	if jsondoc.Text(jsondoc.Get(launch, "executable")) != want {
		t.Fatalf("binding launch = %v, want the bundled binary", launch)
	}
}

func TestCodexResolvePathsBindsDesktopRelease(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("uses the Windows desktop runtime layout")
	}
	codexHomeFixture(t)
	local := resolveNativePath(t.TempDir())
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("CODEX_APP_RUNTIME_CLI_PATH", "")
	for _, release := range []string{"896a0166b774037a", "ce4759538b7f2f1a"} {
		dir := filepath.Join(local, "OpenAI", "Codex", "bin", release)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "codex.exe"), []byte(release), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path := resolveNativePath(t.TempDir())
	cli := filepath.Join(path, "codex.exe")
	if err := os.WriteFile(cli, []byte("independent CLI"), 0o700); err != nil {
		t.Fatal(err)
	}
	desktop := filepath.Join(local, "OpenAI", "Codex", "bin", "ce4759538b7f2f1a", "codex.exe")
	active := filepath.Join(local, "OpenAI", "Codex", "bin", "896a0166b774037a", "codex.exe")
	shadowed := strings.Join([]string{filepath.Dir(desktop), filepath.Dir(active), path}, string(os.PathListSeparator))
	for _, test := range []struct {
		name, path, configured, running, want, source string
		noDesktop                                     bool
	}{
		{name: "standalone with desktop installed", path: path, want: cli, source: "PATH"},
		{name: "standalone behind desktop releases", path: shadowed, running: active, want: cli, source: "PATH"},
		{name: "running desktop release", path: filepath.Dir(desktop), running: active, want: active, source: "bundle"},
		{name: "ignore non-desktop running path", running: cli, want: desktop, source: "bundle"},
		{name: "explicit command", path: shadowed, configured: "codex", want: desktop, source: "PATH"},
		{name: "explicit path", path: path, configured: active, want: active, source: "configured"},
		{name: "standalone only", path: path, noDesktop: true, want: cli, source: "PATH"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("PATH", test.path)
			t.Setenv("CODEX_APP_RUNTIME_CLI_PATH", test.running)
			if test.noDesktop {
				t.Setenv("LOCALAPPDATA", t.TempDir())
			}
			configured := settings.Effective{Values: loadedNativeValues(t)}
			if test.configured != "" {
				configured.Values.Native["codexExecutable"] = test.configured
			}
			frozen, err := settings.Freeze("codex", configured)
			if err != nil {
				t.Fatal(err)
			}
			if path, source := frozen.Values.Native["codexExecutable"], frozen.Sources["codexExecutable"]; path != test.want || source != test.source {
				t.Fatalf("codexExecutable = %q (%s), want %q (%s)", path, source, test.want, test.source)
			}
			t.Setenv("PATH", t.TempDir())
			t.Setenv("LOCALAPPDATA", t.TempDir())
			binding, err := codexPaths.binding(frozen.Values)
			if err != nil {
				t.Fatal(err)
			}
			if executable := jsondoc.Get(jsondoc.Get(binding, "launch"), "executable"); executable != test.want {
				t.Fatalf("frozen binding executable = %q, want %q", executable, test.want)
			}
		})
	}
}

// Without a CLI on PATH or any bundled install the resolve stays the honest
// unavailable refusal.
func TestCodexResolvePathsWithoutBundles(t *testing.T) {
	codexHomeFixture(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	if _, _, installed := nativeFixedLaunch(codexDesktopCandidates()...); installed {
		t.Skip("desktop exists outside the fixture home")
	}
	err := codexPaths.resolve(loadedNativeValues(t).Native, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "CODEX_UNAVAILABLE") {
		t.Fatalf("resolve = %v, want CODEX_UNAVAILABLE", err)
	}
}
