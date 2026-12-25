package installation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

// hostDriverCases lists every host whose hook installation loads a driver,
// with the install scope that configures that host's hooks.
var hostDriverCases = []struct {
	host   string
	scope  string
	driver hostDriver
}{
	{host: host.Claude, scope: "project", driver: claudeWorkerDriver},
	{host: host.Codex, scope: "project", driver: codexWorkerDriver},
	{host: host.DeepSeek, scope: "global", driver: dshPluginDriver},
	{host: host.DeepSeek, scope: "global", driver: dshClientDriver},
	{host: host.DeepSeek, scope: "global", driver: dshPluginManifest},
}

func TestHostDriverPayloadBindsFrozenSourceBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range hostDriverCases {
		t.Run(tc.host, func(t *testing.T) {
			source := copyPackageFixture(t)
			receipt, err := PackageReceipt(source)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(source, filepath.FromSlash(tc.driver.source))
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			body, err := readHostDriver(receipt, tc.driver)
			if err != nil || !bytes.Equal(body, want) {
				t.Fatalf("candidate payload does not bind source bytes: %v", err)
			}
			mustWriteValidateTest(t, path, "changed candidate bytes")
			if _, err := readHostDriver(receipt, tc.driver); err == nil || !strings.Contains(err.Error(), "differs from immutable source package") {
				t.Fatalf("payload accepted bytes outside the frozen source: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			receipt, err = PackageReceipt(source)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readHostDriver(receipt, tc.driver); err == nil || !strings.Contains(err.Error(), "missing from immutable source package") {
				t.Fatalf("payload accepted a package without the driver: %v", err)
			}
		})
	}
}

func TestHostDriverInstallationUsesCandidateBytes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, tc := range hostDriverCases {
		t.Run(tc.host, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("DSH_HOME", filepath.Join(home, "dsh"))
			source := copyPackageFixture(t)
			path := filepath.Join(source, filepath.FromSlash(tc.driver.source))
			options := InstallOptions{Source: source, Host: tc.host, Scope: tc.scope, Project: t.TempDir(), RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "launcher", NativeBinaryName()), Force: true}
			var target string
			var before []byte
			driverMode := os.FileMode(0o600)
			if runtime.GOOS == "windows" {
				driverMode = 0o666
			}
			for index, body := range []string{"candidate driver one\n", "candidate driver two\n", "candidate driver two\n"} {
				mustWriteValidateTest(t, path, body)
				report, err := Install(options)
				if err != nil {
					t.Fatal(err)
				}
				target = report.Targets[0].TargetPath
				installedPath := filepath.Join(target, filepath.FromSlash(tc.driver.target))
				installed, err := os.ReadFile(installedPath)
				if err != nil || string(installed) != body {
					t.Fatalf("installed driver does not belong to the candidate: %q %v", installed, err)
				}
				copied, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(tc.driver.source)))
				if err != nil || !bytes.Equal(copied, installed) {
					t.Fatalf("installed candidate source does not preserve the driver contract: %q %v", copied, err)
				}
				if info, err := os.Stat(installedPath); err != nil || info.Mode().Perm() != driverMode {
					t.Fatalf("installed driver mode differs from the publication contract: %v %v", info, err)
				}
				bootstrap := options
				bootstrap.Bootstrap = true
				if _, err := Install(bootstrap); err != nil {
					t.Fatalf("candidate bootstrap disagrees with installation: %v", err)
				}
				self := bootstrap
				self.Source = target
				self.RegistryPath = filepath.Join(home, fmt.Sprintf("self-bootstrap-registry-%d.json", index))
				if _, err := Install(self); err != nil {
					t.Fatalf("installed target bootstrap disagrees with its driver: %v", err)
				}
				before = installed
			}
			registryBefore, err := os.ReadFile(options.RegistryPath)
			if err != nil {
				t.Fatal(err)
			}
			mustWriteValidateTest(t, path, "candidate driver three\n")
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "registry-commit")
			if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "deterministic install fault") {
				t.Fatalf("publication fault did not reject candidate: %v", err)
			}
			installed, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(tc.driver.target)))
			if err != nil || !bytes.Equal(installed, before) {
				t.Fatalf("rollback did not restore admitted driver: %q %v", installed, err)
			}
			registryAfter, err := os.ReadFile(options.RegistryPath)
			if err != nil || !bytes.Equal(registryBefore, registryAfter) {
				t.Fatalf("rollback changed admitted registry: %v", err)
			}
			t.Setenv("FORMAL_GATES_INSTALL_FAULT", "")
			if _, err := Install(options); err != nil {
				t.Fatalf("candidate could not install after rollback: %v", err)
			}
			installed, err = os.ReadFile(filepath.Join(target, filepath.FromSlash(tc.driver.target)))
			if err != nil || string(installed) != "candidate driver three\n" {
				t.Fatalf("recovered installation lost candidate driver: %q %v", installed, err)
			}
		})
	}
}

// A candidate package that does not ship a host's driver is rejected before
// any install namespace is written.
func TestHostDriverMissingFromCandidateRejectsBeforeWrites(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, tc := range hostDriverCases {
		t.Run(tc.host, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("DSH_HOME", filepath.Join(home, "dsh"))
			source := copyPackageFixture(t)
			manifestPath := filepath.Join(source, "formal-gates.manifest.json")
			data, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			parts := []any{}
			for _, part := range doc["package_parts"].([]any) {
				if part != tc.driver.source {
					parts = append(parts, part)
				}
			}
			doc["package_parts"] = parts
			data, err = json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			mustWriteValidateTest(t, manifestPath, string(data))
			if err := os.Remove(filepath.Join(source, filepath.FromSlash(tc.driver.source))); err != nil {
				t.Fatal(err)
			}
			project := t.TempDir()
			registry := filepath.Join(home, "registry.json")
			launcher := filepath.Join(home, "launcher", NativeBinaryName())
			_, err = Install(InstallOptions{Source: source, Host: tc.host, Scope: tc.scope, Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true})
			if err == nil || !strings.Contains(err.Error(), "missing from immutable source package: "+tc.driver.source) {
				t.Fatalf("installer accepted a candidate without its host driver: %v", err)
			}
			targets, err := resolveInstallTarget(tc.host, tc.scope, project)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{registry, launcher, targets.targetPath, targets.hookConfig} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("rejected candidate wrote install namespace %s: %v", path, err)
				}
			}
		})
	}
}

// copyHostDriverSources gives a package fixture every declared host driver
// source with the repository bytes.
func copyHostDriverSources(t *testing.T, root string) {
	t.Helper()
	for _, driver := range []hostDriver{claudeWorkerDriver, codexWorkerDriver, dshPluginDriver} {
		copyValidateTestFile(t, repoRootValidateTest(t), root, driver.source)
	}
}
