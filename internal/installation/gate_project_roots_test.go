package installation

import (
	"formal-gates/internal/engine/vcs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

func TestRegisteredProjectRootsUsesRecordedInstallationRoots(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := t.TempDir()
	unknown := t.TempDir()
	if err := os.MkdirAll(filepath.Join(unknown, ".gates", "engine", "active"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	options := InstallOptions{Source: copyPackageFixture(t), Host: "codex", Scope: "global", RegistryPath: registry, BinaryTarget: filepath.Join(t.TempDir(), NativeBinaryName()), Force: true, SkipHooks: true}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	options.Scope, options.Project, options.Host = "project", project, "claude"
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	roots, err := RegisteredProjectRoots(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{home, project} {
		if !slices.Contains(roots, vcs.CanonicalPath(root)) {
			t.Fatalf("recorded root %s missing: %v", root, roots)
		}
	}
	if slices.Contains(roots, vcs.CanonicalPath(unknown)) {
		t.Fatalf("global installation fabricated an unrecorded project: %v", roots)
	}
	if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	roots, err = RegisteredProjectRoots(home)
	if err != nil || !slices.Contains(roots, vcs.CanonicalPath(project)) {
		t.Fatalf("retained installation receipt did not locate the removed project: %v, %v", roots, err)
	}
}

func TestUninstallRetainsKnownLegacyProjectLocation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: filepath.Join(t.TempDir(), NativeBinaryName()), Force: true, SkipHooks: true}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	options.Scope, options.Project, options.Host = "global", "", "codex"
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".gates", "engine", "original-run"), 0o700); err != nil {
		t.Fatal(err)
	}
	user, _ := settings.GateDirs(home, home)
	directory := lifecycle.ProjectLocations(user)
	before, err := lifecycle.ProjectRoots(directory)
	if err != nil || slices.Contains(before, project) {
		t.Fatalf("legacy fixture is already indexed: %v, %v", before, err)
	}
	if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
		t.Fatal(err)
	}
	roots, err := lifecycle.ProjectRoots(directory)
	if err != nil || !slices.Contains(roots, project) {
		t.Fatalf("uninstall lost the retained project location: %v, %v", roots, err)
	}
}
