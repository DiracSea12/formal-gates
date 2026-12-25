package installation

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/host"
)

func TestInstalledIdentitySurvivesHostTypeGeneration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	source := copyPackageFixture(t)
	mustWriteValidateTest(t, filepath.Join(source, "source-note.md"), "complete release input\n")
	sourceReceipt, err := PackageReceipt(source)
	if err != nil {
		t.Fatal(err)
	}
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: homeRegistryPath(home), ReleaseRoot: filepath.Join(home, "release"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Clean(report.Targets[0].TargetPath)
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	document, err := LoadRegistry(options.RegistryPath)
	if err != nil || len(document.Records) != 1 {
		t.Fatalf("registry: %+v (%v)", document, err)
	}
	record := document.Records[0]
	if !filepath.IsAbs(record.LauncherPath) || !vcs.SamePath(record.LauncherPath, options.BinaryTarget) {
		t.Fatal("installation did not register its absolute launcher", record.LauncherPath, options.BinaryTarget)
	}
	releaseReceipt, err := PackageReceipt(options.ReleaseRoot)
	if err != nil || releaseReceipt.Digest != sourceReceipt.Digest || record.PackageDigest != sourceReceipt.Digest {
		t.Fatalf("complete release source identity changed: %+v (%v)", releaseReceipt, err)
	}
	if _, err := os.Stat(filepath.Join(target, "source-note.md")); !os.IsNotExist(err) {
		t.Fatalf("source-only file entered runtime subset: %v", err)
	}
	installedReceipt, err := PackageReceipt(target)
	if err != nil || record.InstalledDigest != installedReceipt.Digest || record.RuntimeDigest != runtimePackageDigest(installedReceipt.Entries) {
		t.Fatalf("installation changed the registered digest format: %+v (%v)", record, err)
	}
	original := app.Admission{Root: options.Project, RegistryPath: options.RegistryPath, LauncherPath: record.LauncherPath, Target: target, InstalledTargetIdentity: record.ID, Provider: host.Claude, PackageDigest: record.PackageDigest, Generation: record.Generation, Lease: record.Lease, Token: record.Token}
	registryBefore, err := os.ReadFile(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	assertAdmitted := func(t *testing.T) {
		t.Helper()
		admission, err := AdmitRegistry(options.RegistryPath, record.ID)
		if err != nil || !admission.Accepted {
			t.Fatalf("registry admission: %+v (%v)", admission, err)
		}
		started, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath)
		if err != nil {
			t.Fatalf("engine admission: %v", err)
		}
		if err := started.VerifyPackage(); err != nil {
			t.Fatalf("package verification for a new run: %v", err)
		}
		recovered, _, err := ResolveRunInstallation(original)
		if err != nil || !reflect.DeepEqual(original, recovered) {
			t.Fatalf("recovery changed installation: %+v (%v)", recovered, err)
		}
		if files, err := ProjectRuntimeFiles(options.Project); err != nil || len(files.Files) == 0 {
			t.Fatalf("project discovery: %+v (%v)", files, err)
		}
	}
	assertAdmitted(t)
	// Claude's documented --plugin-dir loader writes these developer files.
	generated := map[string]string{
		"tsconfig.json":                                     "{\"extends\":\"./.claude-plugin/types/tsconfig.json\"}\n",
		".claude-plugin/types/.gitignore":                   "*\n",
		".claude-plugin/types/tsconfig.json":                "{\"compilerOptions\":{\"noEmit\":true}}\n",
		".claude-plugin/types/claude-code/index.d.ts":       "export interface Agent { id: string }\n",
		".claude-plugin/types/claude-code-tools/index.d.ts": "export interface Read { file_path: string }\n",
		".claude-plugin/types/claude-code-mcp/index.d.ts":   "export interface Tools {}\n",
	}
	for path, body := range generated {
		mustWriteValidateTest(t, filepath.Join(target, filepath.FromSlash(path)), body)
	}
	for range 2 {
		assertAdmitted(t)
	}
	runtimeFiles, err := ProjectRuntimeFiles(options.Project)
	if err != nil {
		t.Fatal(err)
	}
	for path := range generated {
		if !runtimeFiles.ContainsFile(filepath.Join(target, filepath.FromSlash(path))) {
			t.Fatalf("host-generated runtime file omitted: %s", path)
		}
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := ResolveRunInstallation(original)
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("concurrent recovery rejected installation: %v", err)
		}
	}
	registryAfter, err := os.ReadFile(options.RegistryPath)
	if err != nil || !bytes.Equal(registryBefore, registryAfter) {
		t.Fatalf("admission rewrote registration: %v", err)
	}
	for _, relative := range []string{"README.md", "bin/" + NativeBinaryName(), ".mcp.json", ".claude-plugin/plugin.json", "hooks/hooks.json", "hooks/native_worker.js", "gates/helper.js"} {
		t.Run(relative, func(t *testing.T) {
			path := filepath.Join(target, filepath.FromSlash(relative))
			body, readErr := os.ReadFile(path)
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			mustWriteValidateTest(t, path, string(body)+"\nchanged installed program\n")
			admission, err := AdmitRegistry(options.RegistryPath, record.ID)
			if err != nil || admission.Accepted || !strings.Contains(admission.Reason, "stale") {
				t.Fatalf("changed payload admitted: %+v (%v)", admission, err)
			}
			if recovered, _, err := ResolveRunInstallation(original); err != nil || !reflect.DeepEqual(original, recovered) {
				t.Fatalf("a run already on the installation lost it: %+v (%v)", recovered, err)
			}
			started, err := ResolveEngineAdmission(options.Project, target, options.RegistryPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := started.VerifyPackage(); !errors.Is(err, ErrUnregisteredInstall) || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL: candidate target identity cannot be verified: ") || !strings.Contains(err.Error(), "stale") {
				t.Fatalf("a new run accepted changed payload: %v", err)
			}
			if os.IsNotExist(readErr) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
	hook := filepath.Join(target, "hooks", "hooks.json")
	body, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	admission, err := AdmitRegistry(options.RegistryPath, record.ID)
	if err != nil || admission.Accepted || !strings.Contains(admission.Reason, "stale") {
		t.Fatalf("deleted installer payload admitted: %+v (%v)", admission, err)
	}
	if err := os.WriteFile(hook, body, hostDriverFileMode); err != nil {
		t.Fatal(err)
	}
	options.Bootstrap = true
	options.Source = options.ReleaseRoot
	if _, err := Install(options); err != nil {
		t.Fatalf("bootstrap rejected host generation: %v", err)
	}
	afterBootstrap, err := LoadRegistry(options.RegistryPath)
	if err != nil || !reflect.DeepEqual(document.Records, afterBootstrap.Records) {
		t.Fatalf("bootstrap changed installation identity: %+v (%v)", afterBootstrap, err)
	}
	assertAdmitted(t)
	for path, want := range generated {
		if body, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(path))); err != nil || string(body) != want {
			t.Fatalf("host file changed: %s: %q (%v)", path, body, err)
		}
	}
}

func TestInstalledManifestProtectsDeclaredHostMetadata(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	paths := []string{"tsconfig.json", ".claude-plugin/types/owned.d.ts"}
	manifestPath := filepath.Join(source, "formal-gates.manifest.json")
	body, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		document["package_parts"] = append(document["package_parts"].([]any), path)
		mustWriteValidateTest(t, filepath.Join(source, filepath.FromSlash(path)), "published contents\n")
	}
	body, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteValidateTest(t, manifestPath, string(body))
	options := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", NativeBinaryName()), Force: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range paths {
		path := filepath.Join(report.Targets[0].TargetPath, filepath.FromSlash(relative))
		mustWriteValidateTest(t, path, "host overwrite\n")
		admission, err := AdmitRegistry(options.RegistryPath, report.Targets[0].RegistryRecordID)
		if err != nil || admission.Accepted || !strings.Contains(admission.Reason, "stale") {
			t.Fatalf("published metadata lost protection: %s: %+v (%v)", relative, admission, err)
		}
		mustWriteValidateTest(t, path, "published contents\n")
	}
}
