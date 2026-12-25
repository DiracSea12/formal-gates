package prompts

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/coordination"
	"formal-gates/internal/settings"
)

func TestGateLockPathsUseNativeCaseIdentity(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows case-insensitive path spelling")
	}
	base := t.TempDir()
	pkg, project, home := filepath.Join(base, "bPackage"), filepath.Join(base, "AProject"), filepath.Join(base, "cHome")
	t.Setenv("USERPROFILE", home)
	for _, existing := range []bool{false, true} {
		engine, err := GateLockPaths(pkg, project, home)
		if err != nil {
			t.Fatal(err)
		}
		panel, err := GateLockPaths(pkg, strings.ToLower(project), home)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(engine, panel) {
			t.Fatalf("existing=%t engine order=%q panel order=%q", existing, engine, panel)
		}
		for _, path := range engine {
			if _, err := os.Stat(path); !existing && !os.IsNotExist(err) {
				t.Fatalf("path calculation created a lock: %s, %v", path, err)
			}
			release, err := coordination.AcquirePath(path, "gate identity check")
			if err != nil {
				t.Fatal(err)
			}
			release()
		}
	}
}

func TestGateLockPathsResolveParentAliasesAndDeduplicate(t *testing.T) {
	project, home, pkg := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	parent := filepath.Join(home, ".config", "formal-gates")
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parent, filepath.Join(project, ".gates")); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	user, projectGates := settings.GateDirs(project, home)
	var missing []string
	for _, existing := range []bool{false, true} {
		paths, err := GateLockPaths(pkg, project, home)
		if err != nil {
			t.Fatal(err)
		}
		if len(paths) != 2 {
			t.Fatalf("existing=%t aliases are not deduplicated: %q", existing, paths)
		}
		if !existing {
			missing = paths
		} else if !slices.Equal(paths, missing) {
			t.Fatalf("creating lock leaves changed source order: %q -> %q", missing, paths)
		}
		if !existing {
			if _, err := os.Stat(filepath.Join(user, ".edit.lock")); !os.IsNotExist(err) {
				t.Fatalf("missing lock was created while calculating identity: %v", err)
			}
		}
		release, err := LockGateFiles(pkg, project, home)
		if err != nil {
			t.Fatal(err)
		}
		for _, alias := range []string{filepath.Join(user, ".edit.lock"), filepath.Join(projectGates, ".edit.lock")} {
			unlock, err := coordination.AcquirePath(alias, "alias identity check")
			if err == nil {
				unlock()
				t.Errorf("alias did not share the acquired source lock: %s", alias)
			} else {
				var held *coordination.LockHeldError
				if !errors.As(err, &held) {
					t.Errorf("alias acquisition: %v", err)
				}
			}
		}
		release()
	}
}

func TestGateLockPathsResolveExistingLeafAliases(t *testing.T) {
	project, home, pkg := t.TempDir(), t.TempDir(), t.TempDir()
	user, projectGates := settings.GateDirs(project, home)
	for _, dir := range []string{user, projectGates} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(user, ".edit.lock")
	if err := os.WriteFile(target, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(projectGates, ".edit.lock")); err != nil {
		t.Skipf("file symlink unavailable: %v", err)
	}
	paths, err := GateLockPaths(pkg, project, home)
	if err != nil || len(paths) != 2 {
		t.Fatalf("existing leaf aliases: %q, %v", paths, err)
	}
}

func TestGateLockPathsKeepPOSIXCaseDistinct(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX case-distinct paths")
	}
	base, pkg, home := t.TempDir(), t.TempDir(), t.TempDir()
	upper, err := GateLockPaths(pkg, filepath.Join(base, "Project"), home)
	if err != nil {
		t.Fatal(err)
	}
	lower, err := GateLockPaths(pkg, filepath.Join(base, "project"), home)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Equal(upper, lower) {
		t.Fatalf("case-distinct native paths collapsed: %q", upper)
	}
}
