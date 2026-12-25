package installation

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

func installRunFixture(t *testing.T, root, id, registry string, record RegistryRecord) string {
	t.Helper()
	directory := filepath.Join(root, ".gates", "engine", id)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	request := app.StartRequest{RunID: id, InstalledTargetIdentity: record.ID, AdmissionRegistryPath: registry, AdmissionTarget: record.Target, AdmissionRoot: root, AdmissionGeneration: record.Generation, AdmissionLease: record.Lease, AdmissionToken: record.Token, PackageDigest: record.PackageDigest}
	for name, body := range map[string]any{"request.json": request, "state.json": map[string]any{"installedTargetIdentity": record.ID, "content": map[string]any{"runId": id, "phase": "DEVELOPMENT"}}} {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(directory, "state.json")
}

func TestInstallProtectsBoundRunAcrossHostsAndScopes(t *testing.T) {
	for _, host := range []string{"claude", "codex", "cursor", "dsh", "zcode", "workbuddy", "devin"} {
		for _, scope := range []string{"project", "global"} {
			t.Run(host+"/"+scope, func(t *testing.T) {
				home, project := t.TempDir(), t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				t.Setenv("APPDATA", filepath.Join(home, "config"))
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
				options := InstallOptions{Source: copyPackageFixture(t), Host: host, Scope: scope, Project: project, RegistryPath: filepath.Join(home, ".formal-gates", "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
				if _, err := Install(options); err != nil {
					t.Fatal(err)
				}
				document, err := LoadRegistry(options.RegistryPath)
				if err != nil {
					t.Fatal(err)
				}
				state := installRunFixture(t, project, "active-owner", options.RegistryPath, document.Records[0])
				userGates, _ := settings.GateDirs(project, home)
				if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), project); err != nil {
					t.Fatal(err)
				}
				beforeState, _ := os.ReadFile(state)
				beforeRegistry, _ := os.ReadFile(options.RegistryPath)
				beforeTarget, err := PackageReceipt(document.Records[0].Target)
				if err != nil {
					t.Fatal(err)
				}
				beforeLauncher, err := os.ReadFile(options.BinaryTarget)
				if err != nil {
					t.Fatal(err)
				}
				for _, force := range []bool{false, true} {
					options.Force = force
					if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "INSTALL_ACTIVE_RUN") || !strings.Contains(err.Error(), state) || !strings.Contains(err.Error(), "需求变更") {
						t.Fatalf("active run not rejected before replacement: %v", err)
					}
				}
				for path, expected := range map[string][]byte{state: beforeState, options.RegistryPath: beforeRegistry, options.BinaryTarget: beforeLauncher} {
					if actual, err := os.ReadFile(path); err != nil || !bytes.Equal(actual, expected) {
						t.Fatalf("rejected install changed %s: %v", path, err)
					}
				}
				afterTarget, err := PackageReceipt(document.Records[0].Target)
				if err != nil || afterTarget.Digest != beforeTarget.Digest {
					t.Fatal("rejected install changed package bytes", err)
				}
				options.Bootstrap = true
				if _, err := Install(options); err != nil {
					t.Fatal("same-identity bootstrap must not revoke the run", err)
				}
				if actual, err := os.ReadFile(options.RegistryPath); err != nil || !bytes.Equal(actual, beforeRegistry) {
					t.Fatal("same-identity bootstrap changed credentials", err)
				}
			})
		}
	}
}

func TestInstallWaitsForOriginalCleanupAndAllowsUnrelatedRun(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: project, RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	state := installRunFixture(t, project, "original", options.RegistryPath, document.Records[0])
	if err := os.Rename(state, filepath.Join(filepath.Dir(state), "terminal-summary.intent.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "INSTALL_ACTIVE_RUN") {
		t.Fatal("unfinished cleanup was revoked", err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(state), "terminal-summary.intent.json")); err != nil {
		t.Fatal(err)
	}
	other := document.Records[0]
	other.ID = "another-installation"
	installRunFixture(t, project, "unrelated", options.RegistryPath, other)
	if _, err := Install(options); err != nil {
		t.Fatal("retired or unrelated run prevented installation", err)
	}
}

func TestInstallProtectsRunSharingLauncher(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "config"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: project, RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	original, err := LoadRegistry(options.RegistryPath)
	if err != nil || len(original.Records) != 1 {
		t.Fatal("original installation", original, err)
	}
	options.Host = "cursor"
	if _, err := Install(options); err != nil {
		t.Fatal("independent target cannot share the registered launcher", err)
	}
	shared, err := LoadRegistry(options.RegistryPath)
	if err != nil || len(shared.Records) != 2 {
		t.Fatal("shared installations", shared, err)
	}
	packages := map[string]string{}
	for _, record := range shared.Records {
		if !vcs.SamePath(record.LauncherPath, options.BinaryTarget) {
			t.Fatal("fixture does not share its launcher", record)
		}
		receipt, err := PackageReceipt(record.Target)
		if err != nil {
			t.Fatal(err)
		}
		packages[record.Target] = receipt.Digest
	}
	if len(packages) != 2 {
		t.Fatal("fixture did not install distinct package targets")
	}
	state := installRunFixture(t, project, "active-owner", options.RegistryPath, original.Records[0])
	originalFiles := map[string][]byte{}
	for _, path := range []string{state, filepath.Join(filepath.Dir(state), "request.json"), options.RegistryPath, options.BinaryTarget} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		originalFiles[path] = body
	}
	// Only a candidate that replaces the shared launcher affects the other
	// package's run; the package fixture accepts trailing bytes.
	binary := filepath.Join(options.Source, "bin", NativeBinaryName())
	launcher, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, append(launcher, []byte("\n# replacement launcher bytes\n")...), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		options.Force = force
		if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "INSTALL_ACTIVE_RUN") || !strings.Contains(err.Error(), state) {
			t.Fatal("replacement ignored the active run in another package sharing its launcher", err)
		}
	}
	for path, original := range originalFiles {
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(original, after) {
			t.Fatalf("refused replacement changed %s: %v", path, err)
		}
	}
	for target, digest := range packages {
		if after, err := PackageReceipt(target); err != nil || after.Digest != digest {
			t.Fatal("refused replacement changed a shared launcher's package", target, err)
		}
	}
}

func TestGlobalInstallProtectsNewRunBeforeItsFirstDrive(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := repairGitProject(t)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", RegistryPath: filepath.Join(home, ".formal-gates", "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	installed, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := installed.Targets[0].TargetPath
	userGates, _ := settings.GateDirs(project, home)
	locations := lifecycle.ProjectLocations(userGates)
	if roots, err := lifecycle.ProjectRoots(locations); err != nil || len(roots) != 0 {
		t.Fatal("new project fixture was already indexed", roots, err)
	}
	_, run, err := repairStartEngine(project, target, options.RegistryPath, "new-global-run")
	if err != nil {
		t.Fatal("public Start failed", err)
	}
	if run.Status != "ACTIVE" || len(run.WorkerMaterials) != 0 {
		t.Fatal("fixture advanced beyond the initial run", run.Status, run.WorkerMaterials)
	}
	if roots, err := lifecycle.ProjectRoots(locations); err != nil || !slices.ContainsFunc(roots, func(root string) bool { return vcs.SamePath(root, project) }) {
		t.Fatal("public Start did not publish the original project before its first Drive", roots, err)
	}
	state := filepath.Join(project, app.EngineNamespace, run.RunID, "state.json")
	beforeState, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	beforeRegistry, err := os.ReadFile(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeLauncher, err := os.ReadFile(options.BinaryTarget)
	if err != nil {
		t.Fatal(err)
	}
	beforePackage, err := PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(options); err == nil || !strings.Contains(err.Error(), "INSTALL_ACTIVE_RUN") || !strings.Contains(err.Error(), state) {
		t.Fatal("global reinstall revoked a new run before its first Drive", err)
	}
	for path, expected := range map[string][]byte{state: beforeState, options.RegistryPath: beforeRegistry, options.BinaryTarget: beforeLauncher} {
		if actual, err := os.ReadFile(path); err != nil || !bytes.Equal(actual, expected) {
			t.Fatalf("rejected install changed %s: %v", path, err)
		}
	}
	afterPackage, err := PackageReceipt(target)
	if err != nil || afterPackage.Digest != beforePackage.Digest {
		t.Fatal("rejected install changed the original package", err)
	}
}

func TestInstallationChangesIgnoreStaleRuns(t *testing.T) {
	for _, field := range []string{"generation", "lease", "token"} {
		t.Run(field, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", Project: project, RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
			if _, err := Install(options); err != nil {
				t.Fatal(err)
			}
			document, err := LoadRegistry(options.RegistryPath)
			if err != nil {
				t.Fatal(err)
			}
			stale := document.Records[0]
			switch field {
			case "generation":
				stale.Generation++
			case "lease":
				stale.Lease += "-expired"
			case "token":
				stale.Token += "-expired"
			}
			state := installRunFixture(t, project, "stale-owner", options.RegistryPath, stale)
			userGates, _ := settings.GateDirs(project, home)
			if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), project); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(state)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Install(options); err != nil {
				t.Fatal("stale credentials must not block replacement", err)
			}
			if after, err := os.ReadFile(state); err != nil || !bytes.Equal(before, after) {
				t.Fatal("stale run changed", err)
			}
			if _, err := Uninstall(UninstallOptions{Host: options.Host, Scope: options.Scope, Project: project, RegistryPath: options.RegistryPath}); err != nil {
				t.Fatal("stale run must not prevent uninstall", err)
			}
			if _, err := Install(options); err != nil {
				t.Fatal("stale run retained after uninstall must not prevent reinstall", err)
			}
			if after, err := os.ReadFile(state); err != nil || !bytes.Equal(before, after) {
				t.Fatal("uninstall and reinstall changed stale run", err)
			}
		})
	}
}

func TestUninstallProtectsBoundRun(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", Project: project, RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	state := installRunFixture(t, project, "active-owner", options.RegistryPath, document.Records[0])
	userGates, _ := settings.GateDirs(project, home)
	if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), project); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(UninstallOptions{Host: options.Host, Scope: options.Scope, Project: project, RegistryPath: options.RegistryPath}); err == nil || !strings.Contains(err.Error(), "INSTALL_ACTIVE_RUN") || !strings.Contains(err.Error(), state) {
		t.Fatal("uninstall revoked an active run", err)
	}
	if after, err := os.ReadFile(options.RegistryPath); err != nil || !bytes.Equal(before, after) {
		t.Fatal("rejected uninstall changed registry", err)
	}
}
