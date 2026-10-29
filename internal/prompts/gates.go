package prompts

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/coordination"
	"formal-gates/internal/settings"
)

// GateLockPaths owns the exact coordination artifacts, including before their
// creation. Existing ancestors resolve aliases; Windows case spelling shares
// one sorted identity. The package lock is outside the inventoried gates directory.
func GateLockPaths(packageRoot, projectRoot, home string) ([]string, error) {
	user, project := settings.GateDirs(projectRoot, home)
	paths := []string{
		filepath.Join(packageRoot, ".gates", "gate-edit.lock"),
		filepath.Join(user, ".edit.lock"),
		filepath.Join(project, ".edit.lock"),
	}
	for i, path := range paths {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		for parent := absolute; ; {
			resolved, err := filepath.EvalSymlinks(parent)
			if err == nil {
				suffix, err := filepath.Rel(parent, absolute)
				if err != nil {
					return nil, err
				}
				absolute = filepath.Join(resolved, suffix)
				break
			}
			if !os.IsNotExist(err) {
				return nil, err
			}
			next := filepath.Dir(parent)
			if next == parent {
				break
			}
			parent = next
		}
		if os.PathSeparator == '\\' {
			absolute = strings.ToLower(absolute)
		}
		paths[i] = absolute
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// LockGateFiles acquires physical source-publication paths in lexical order
// and releases them in reverse, before callers enter native execution windows.
func LockGateFiles(packageRoot, projectRoot, home string) (func(), error) {
	paths, err := GateLockPaths(packageRoot, projectRoot, home)
	if err != nil {
		return nil, err
	}
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, path := range paths {
		unlock, err := coordination.AcquirePathWaiting(path, "gate edit")
		if err != nil {
			release()
			return nil, err
		}
		releases = append(releases, unlock)
	}
	return release, nil
}
