package validate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
}

// withCandidateDriver supplies the target with its host driver as the
// installer reads it from the candidate package.
func withCandidateDriver(t *testing.T, target installTarget) installTarget {
	t.Helper()
	driver, ok, err := hostDriverFor(target)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return target
	}
	body, err := os.ReadFile(filepath.Join(repoRootValidateTest(t), filepath.FromSlash(driver.source)))
	if err != nil {
		t.Fatal(err)
	}
	target.driverPayload = body
	return target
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

func TestInstallHookWritesHostDriverFromCandidatePayload(t *testing.T) {
	t.Parallel()
	for _, tc := range hostDriverCases {
		t.Run(tc.host, func(t *testing.T) {
			root := t.TempDir()
			target := installTarget{host: tc.host, targetPath: filepath.Join(root, "skills", "formal-gates"), launcherPath: filepath.Join(root, nativeBinaryName()), hookConfig: filepath.Join(root, "hooks.json")}
			if tc.host == host.DeepSeek {
				target.hookConfig = filepath.Join(root, dshPatchFileName)
			}
			installed := filepath.Join(target.targetPath, filepath.FromSlash(tc.driver.target))
			if _, err := configureInstallHook(target); err == nil || !strings.Contains(err.Error(), "payload is required") {
				t.Fatalf("hook installation proceeded without a candidate driver: %v", err)
			}
			if _, err := os.Stat(installed); !os.IsNotExist(err) {
				t.Fatalf("hook installation wrote a driver without a candidate payload: %v", err)
			}
			target.driverPayload = []byte("candidate " + tc.host + " driver\n")
			if _, err := configureInstallHook(target); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(installed)
			if err != nil || !bytes.Equal(body, target.driverPayload) {
				t.Fatalf("installed driver differs from candidate payload: %q %v", body, err)
			}
			files, err := installHookPackageFiles(target)
			if err != nil {
				t.Fatal(err)
			}
			want := hookPackageEntry(tc.driver.target, body)
			found := false
			for _, entry := range files {
				if entry.Path == tc.driver.target {
					found = entry == want
				}
			}
			if !found {
				t.Fatalf("hook package files lost the installed driver identity: %+v", files)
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
			options := InstallOptions{Source: source, Host: tc.host, Scope: tc.scope, Project: t.TempDir(), RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "launcher", nativeBinaryName()), Force: true}
			var target string
			var before []byte
			for index, body := range []string{"candidate driver one\n", "candidate driver two\n", "candidate driver two\n"} {
				mustWriteValidateTest(t, path, body)
				report, err := Install(options)
				if err != nil {
					t.Fatal(err)
				}
				target = report.Targets[0].TargetPath
				installed, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(tc.driver.target)))
				if err != nil || string(installed) != body {
					t.Fatalf("installed driver does not belong to the candidate: %q %v", installed, err)
				}
				copied, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(tc.driver.source)))
				if err != nil || !bytes.Equal(copied, installed) {
					t.Fatalf("installed candidate source does not preserve the driver contract: %q %v", copied, err)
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
			launcher := filepath.Join(home, "launcher", nativeBinaryName())
			_, err = Install(InstallOptions{Source: source, Host: tc.host, Scope: tc.scope, Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true})
			if err == nil || !strings.Contains(err.Error(), "missing from immutable source package: "+tc.driver.source) {
				t.Fatalf("installer accepted a candidate without its host driver: %v", err)
			}
			targets, err := resolveInstallTargets(tc.host, tc.scope, project)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{registry, launcher, targets[0].targetPath, targets[0].hookConfig} {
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
