package installation

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func TestSkipHooksKeepsRegisteredHostPayload(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, host := range []string{"claude", "codex", "dsh"} {
		t.Run(host, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("DSH_HOME", filepath.Join(home, "dsh"))
			options := InstallOptions{
				Source: copyPackageFixture(t), Host: host, Scope: "global",
				RegistryPath: homeRegistryPath(home), BinaryTarget: filepath.Join(home, "stable", NativeBinaryName()),
			}
			report, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			target := report.Targets[0]
			outside := map[string][]byte{
				target.HookConfig:      readInstallTestFile(t, target.HookConfig),
				target.ManagedRulePath: readInstallTestFile(t, target.ManagedRulePath),
			}
			if target.ControlConfig != "" {
				outside[target.ControlConfig] = readInstallTestFile(t, target.ControlConfig)
			}
			adapter, err := platformAdapterFor(host)
			if err != nil || len(adapter.hook.drivers) == 0 {
				t.Fatalf("registered hook payload is missing: %v", err)
			}
			owned := make(map[string][]byte)
			for path := range adapter.hook.generatedFiles {
				owned[path] = readInstallTestFile(t, filepath.Join(target.TargetPath, filepath.FromSlash(path)))
			}
			for _, asset := range adapter.hook.drivers {
				owned[asset.target] = readInstallTestFile(t, filepath.Join(target.TargetPath, filepath.FromSlash(asset.target)))
			}
			if host == "dsh" {
				var launcher string
				if err := json.Unmarshal(readInstallTestFile(t, filepath.Join(target.TargetPath, "plugin", "launcher.json")), &launcher); err != nil || filepath.Clean(launcher) != filepath.Clean(options.BinaryTarget) {
					t.Fatalf("installed DSH launcher = %q, want %q: %v", launcher, options.BinaryTarget, err)
				}
			}
			check := func() {
				t.Helper()
				for path, want := range outside {
					if got := readInstallTestFile(t, path); !bytes.Equal(got, want) {
						t.Fatalf("skip changed external file %s", path)
					}
				}
				for path, want := range owned {
					if got := readInstallTestFile(t, filepath.Join(target.TargetPath, filepath.FromSlash(path))); !bytes.Equal(got, want) {
						t.Fatalf("skip changed candidate payload %s", path)
					}
				}
			}
			options.Force, options.SkipHooks = true, true
			for n := 0; n < 2; n++ {
				if _, err := Install(options); err != nil {
					t.Fatal(err)
				}
				check()
			}
			before := readInstallTestFile(t, options.RegistryPath)
			document, err := LoadRegistry(options.RegistryPath)
			if err != nil || len(document.Records) != 1 || !document.Records[0].SkipHooks {
				t.Fatalf("skip was not retained in the active registration: %+v %v", document, err)
			}
			bootstrap := options
			bootstrap.Bootstrap = true
			if _, err := Install(bootstrap); err != nil {
				t.Fatalf("bootstrap did not accept the retained payload: %v", err)
			}
			if got := readInstallTestFile(t, options.RegistryPath); !bytes.Equal(got, before) {
				t.Fatal("bootstrap changed active registration")
			}
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "pointer")
			if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "pointer") {
				t.Fatalf("expected native transaction fault at launcher publication: %v", err)
			}
			check()
			if got := readInstallTestFile(t, options.RegistryPath); !bytes.Equal(got, before) {
				t.Fatal("rollback changed the active registration")
			}
		})
	}
}

func TestSkipHooksRepairsRegisteredHookWithoutPayload(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, host := range []string{"claude", "codex", "dsh"} {
		t.Run(host, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("DSH_HOME", filepath.Join(home, "dsh"))
			options := InstallOptions{
				Source: copyPackageFixture(t), Host: host, Scope: "global", SkipHooks: true,
				RegistryPath: homeRegistryPath(home), BinaryTarget: filepath.Join(home, "stable", NativeBinaryName()),
			}
			if _, err := Install(options); err != nil {
				t.Fatal(err)
			}
			target, err := resolveInstallTarget(options.Host, options.Scope, options.Project)
			if err != nil {
				t.Fatal(err)
			}
			target.launcherPath = options.BinaryTarget
			adapter, err := platformAdapterFor(target.host)
			if err != nil || len(adapter.hook.drivers) == 0 {
				t.Fatalf("fixture lacks candidate drivers: %v", err)
			}
			drivers := adapter.hook.drivers
			options.Force = true
			if _, err := Install(options); err != nil {
				t.Fatal(err)
			}
			for _, driver := range drivers {
				if path := filepath.Join(target.targetPath, filepath.FromSlash(driver.target)); isFile(path) {
					t.Fatalf("skip without an original host registration created %s", path)
				}
			}
			// Reproduce a registered target whose outer hook still owns a
			// loadable plugin configuration while its package has no driver.
			if changed, err := configureHookConfig(target, target.hookConfig); !changed || err != nil {
				t.Fatalf("register original external hook: changed=%t, %v", changed, err)
			}
			before := readInstallTestFile(t, target.hookConfig)
			if _, err := Install(options); err != nil {
				t.Fatal(err)
			}
			for _, driver := range drivers {
				published := readInstallTestFile(t, filepath.Join(target.targetPath, filepath.FromSlash(driver.target)))
				source := readInstallTestFile(t, filepath.Join(options.Source, filepath.FromSlash(driver.source)))
				if !bytes.Equal(published, source) {
					t.Fatalf("recovered asset does not match candidate %s", driver.source)
				}
			}
			options.Bootstrap = true
			if _, err := Install(options); err != nil {
				t.Fatalf("bootstrap rejected recovered package: %v", err)
			}
			if after := readInstallTestFile(t, target.hookConfig); !bytes.Equal(after, before) {
				t.Fatal("recovery rewrote the original external hook")
			}
		})
	}
}

func readInstallTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
