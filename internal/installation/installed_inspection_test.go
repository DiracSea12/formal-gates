package installation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
)

func installedScriptRuntimeFixture(t *testing.T) string {
	t.Helper()
	source := copyPackageFixture(t)
	receipt, err := PackageReceipt(source)
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := copyInstallPackageFiles(source, target, receipt.Entries); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestInstalledScriptRuntimeAllowsDeclaredHostAssets(t *testing.T) {
	t.Parallel()
	root := installedScriptRuntimeFixture(t)
	receipt, err := PackageReceipt(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{"internal/harness/native_dsh.mjs", "internal/harness/zcode_credential.mjs", "internal/harness/native_workbuddy.mjs", claudeWorkerDriver.source, codexWorkerDriver.source, dshPluginDriver.source} {
		declared := false
		for _, entry := range receipt.Entries {
			if entry.Path == relative {
				declared = true
				break
			}
		}
		if !declared {
			t.Fatalf("host asset %s is not selected by the manifest owner", relative)
		}
	}
	hook := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.WriteFile(hook, []byte(`{"command":"formal-gates hook decide"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	report := InstallReport{Targets: []InstallTargetReport{{TargetPath: root, HookConfig: hook}}}
	if detail := InstalledRuntimeIssue(report); detail != "" {
		t.Fatalf("declared native host assets were rejected: %s", detail)
	}
}

func TestInstalledScriptRuntimeChecksInstalledHostDriver(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, tc := range []struct {
		host   string
		driver hostDriver
		other  hostDriver
	}{
		{host: "claude", driver: claudeWorkerDriver, other: codexWorkerDriver},
		{host: "codex", driver: codexWorkerDriver, other: claudeWorkerDriver},
	} {
		t.Run(tc.host, func(t *testing.T) {
			source := copyPackageFixture(t)
			options := InstallOptions{Source: source, Host: tc.host, Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true}
			report, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			if detail := InstalledRuntimeIssue(report); detail != "" {
				t.Fatalf("installer-owned driver rejected: %s", detail)
			}
			target := report.Targets[0].TargetPath
			driverPath := filepath.Join(target, filepath.FromSlash(tc.driver.target))
			sourcePath := filepath.Join(target, filepath.FromSlash(tc.driver.source))
			original, err := os.ReadFile(driverPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{driverPath, sourcePath} {
				if err := os.WriteFile(path, []byte("modified driver\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if detail := InstalledRuntimeIssue(report); detail == "" {
					t.Fatalf("modified driver accepted: %s", path)
				}
				if err := os.WriteFile(path, original, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{driverPath, sourcePath} {
				if err := os.WriteFile(path, []byte("matching modified driver\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if detail := InstalledRuntimeIssue(report); detail == "" {
				t.Fatal("matching modifications bypassed the candidate receipt")
			}
			for _, path := range []string{driverPath, sourcePath} {
				if err := os.WriteFile(path, original, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			otherPath := filepath.Join(target, filepath.FromSlash(tc.other.target))
			mustWriteValidateTest(t, otherPath, string(original))
			if detail := InstalledRuntimeIssue(report); !strings.Contains(detail, filepath.ToSlash(otherPath)) {
				t.Fatalf("unexpected host driver was not rejected: %s", detail)
			}
			if err := os.Remove(otherPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(driverPath); err != nil {
				t.Fatal(err)
			}
			if detail := InstalledRuntimeIssue(report); detail == "" {
				t.Fatal("missing installed host driver was accepted")
			}
		})
	}
}

func TestInstalledScriptRuntimeRejectsUndeclaredScripts(t *testing.T) {
	t.Parallel()
	paths := []string{
		"native_dsh.mjs",
		"runtime/native_dsh.mjs",
		"internal/harness/nested/zcode_credential.mjs",
		"internal/harness/Native_dsh.mjs",
	}
	for _, ext := range []string{".ps1", ".psm1", ".psd1", ".py", ".pyc", ".pyo", ".sh", ".bash", ".bat", ".cmd", ".js", ".mjs", ".cjs"} {
		paths = append(paths, "internal/harness/other"+ext, "references/other"+strings.ToUpper(ext))
	}
	for _, rel := range paths {
		t.Run(rel, func(t *testing.T) {
			t.Parallel()
			root := installedScriptRuntimeFixture(t)
			path := filepath.Join(root, filepath.FromSlash(rel))
			if rel == "internal/harness/Native_dsh.mjs" {
				renameDeclaredScript(t, filepath.Join(root, "internal/harness/native_dsh.mjs"), path)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(rel+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			detail := InstalledRuntimeIssue(InstallReport{Targets: []InstallTargetReport{{TargetPath: root}}})
			if detail != "installed script runtime files: "+filepath.ToSlash(path) {
				t.Fatalf("undeclared script was not identified: %q", detail)
			}
		})
	}
}

// renameDeclaredScript gives a declared script another spelling. A file system
// that tells the two names apart keeps the declared file next to it.
func renameDeclaredScript(t *testing.T, declared, renamed string) {
	t.Helper()
	body, err := os.ReadFile(declared)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(declared, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(declared); os.IsNotExist(err) {
		if err := os.WriteFile(declared, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInstalledScriptRuntimeRejectsScriptHookCommands(t *testing.T) {
	t.Parallel()
	for _, marker := range []string{".ps1", "powershell", "pwsh", "python", "node", "bash"} {
		t.Run(marker, func(t *testing.T) {
			t.Parallel()
			root := installedScriptRuntimeFixture(t)
			hook := filepath.Join(t.TempDir(), "hooks.json")
			if err := os.WriteFile(hook, []byte(`{"command":"`+strings.ToUpper(marker)+` helper"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			detail := InstalledRuntimeIssue(InstallReport{Targets: []InstallTargetReport{{TargetPath: root, HookConfig: hook}}})
			if detail != "hook config contains script runtime marker "+marker {
				t.Fatalf("script hook marker was not identified: %q", detail)
			}
		})
	}
}
