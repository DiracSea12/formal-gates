package validate

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestInstalledGateCoordinationInHomeProjectPreservesUserFiles(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	init := exec.Command("git", "-C", home, "init", "--quiet")
	if output, err := init.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	commit := exec.Command("git", "-C", home, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--quiet", "--allow-empty", "-m", "initial")
	if output, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v: %s", err, output)
	}
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: home, RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), nativeBinaryName()), Force: true, SkipHooks: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0].TargetPath
	restore := fixtureRegisteredInvocation(options.RegistryPath, target, "")
	defer restore()
	admission, err := ResolveEngineAdmission(home, target, options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	release, err := prompts.LockGateFiles(target, home, home)
	if err != nil {
		t.Fatal(err)
	}
	release()
	user, project := settings.GateDirs(home, home)
	if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(user), home); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "custom.md"), []byte("# Gate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(lifecycle.ProjectLocations(user), "notes.json")
	if err := os.WriteFile(note, []byte("user note"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := vcs.New(home, nil).WithRuntimeFiles(admission.RuntimeFiles)
	changes, err := provider.ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(changes, ".config/formal-gates/projects/notes.json") {
		t.Fatalf("adjacent user file is hidden: %v", changes)
	}
	for _, path := range changes {
		if path == ".gates/gates/custom.md" || path == ".config/formal-gates/gates/.edit.lock" || path == ".claude/skills/formal-gates/.gates/gate-edit.lock" {
			t.Fatalf("gate coordination appeared as a project change: %v", changes)
		}
		if lifecycle.IsProjectLocationFile(lifecycle.ProjectLocations(user), filepath.Join(home, filepath.FromSlash(path))) {
			t.Fatalf("owned project locator appeared as a project change: %v", changes)
		}
	}
}
