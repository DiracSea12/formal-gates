package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate/nativefixture"
)

func TestNativeStandaloneCLIPrecedesEditorExtension(t *testing.T) {
	home, extensions := claudeExtensionFixture(t)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATHEXT", ".EXE")
	for _, tc := range []struct{ provider, bundle string }{
		{"claude", filepath.Join(extensions, "anthropic.claude-code-2.10.303", "resources", "native-binary")},
		{"codex", filepath.Join(extensions, "openai.chatgpt-26.1007.21434", "bin", codexExtensionBinDirs[runtime.GOOS+"/"+runtime.GOARCH])},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			name := tc.provider
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			cli := filepath.Join(resolveNativePath(t.TempDir()), name)
			bundled := filepath.Join(tc.bundle, name)
			if err := os.MkdirAll(tc.bundle, 0700); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{cli, bundled} {
				if err := os.WriteFile(file, []byte(file), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", strings.Join([]string{tc.bundle, filepath.Dir(cli)}, string(os.PathListSeparator)))
			config := settings.Effective{Values: loadedNativeValues(t)}
			field := tc.provider + "Executable"
			frozen, err := settings.Freeze(tc.provider, config)
			if err != nil || frozen.Values.Native[field] != cli || frozen.Sources[field] != "PATH" {
				t.Fatalf("standalone selection = %q, %q, %v, want %q", frozen.Values.Native[field], frozen.Sources[field], err, cli)
			}
			t.Setenv("PATH", tc.bundle)
			binding, err := NativeBinding(tc.provider, frozen.Values)
			if err != nil || jsondoc.Get(jsondoc.Get(binding, "launch"), "executable") != cli {
				t.Fatalf("frozen standalone selection = %v, %v", binding, err)
			}
			if err := os.Remove(cli); err != nil {
				t.Fatal(err)
			}
			if _, err := NativeBinding(tc.provider, frozen.Values); err == nil || !strings.Contains(err.Error(), cli) {
				t.Fatalf("missing frozen CLI was replaced by the extension: %v", err)
			}
			config.Values.Native[field] = bundled
			frozen, err = settings.Freeze(tc.provider, config)
			if err != nil || frozen.Values.Native[field] != bundled || frozen.Sources[field] != "configured" {
				t.Fatalf("explicit extension selection = %q, %q, %v", frozen.Values.Native[field], frozen.Sources[field], err)
			}
		})
	}
}

func TestConfiguredPlatformPathsStayScopedToTheirOwnBinding(t *testing.T) {
	t.Parallel()
	native, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	native, err = filepath.EvalSymlinks(native)
	if err != nil {
		t.Fatal(err)
	}
	payload := readBytes(t, native)
	for _, provider := range []string{"claude", "codex", "cursor", "dsh", "zcode"} {
		t.Run(provider, func(t *testing.T) {
			root := resolveNativePath(t.TempDir())
			executable := filepath.Join(root, "native-cli")
			if runtime.GOOS == "windows" {
				executable += ".exe"
			}
			if err := os.WriteFile(executable, payload, 0o700); err != nil {
				t.Fatal(err)
			}
			home := filepath.Join(root, "native-home")
			if err := os.Mkdir(home, 0700); err != nil {
				t.Fatal(err)
			}
			options, err := nativefixture.Paths(provider, nativefixture.Options{Executable: executable, ScriptDir: root, Home: home})
			if err != nil {
				t.Fatal(err)
			}
			originalHome := os.Getenv("HOME")
			frozen, err := settings.Freeze(provider, settings.Effective{Values: settings.Values{Native: options}})
			if err != nil {
				t.Fatal(err)
			}
			binding, err := NativeBinding(provider, frozen.Values)
			if err != nil {
				t.Fatal(err)
			}
			if jsondoc.Get(jsondoc.Get(binding, "launch"), "executable") != executable {
				t.Fatalf("configured executable not bound: %v", binding)
			}
			if provider != "dsh" && jsondoc.Get(jsondoc.Get(binding, "environment"), "HOME") != home {
				t.Fatalf("configured native home not bound: %v", binding)
			}
			if provider == "zcode" && jsondoc.Get(jsondoc.Get(binding, "launch"), "script") != options["zcodeScript"] {
				t.Fatal("configured script ignored")
			}
			if os.Getenv("HOME") != originalHome {
				t.Fatal("configured native binding changed process-global environment")
			}
		})
	}
}
