package prompts

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/coordination"
	"formal-gates/internal/settings"
)

// GateLockPaths owns the exact coordination artifacts, including before their
// creation. Existing ancestors resolve aliases and Windows case spelling shares
// one sorted identity.
func GateLockPaths(packageRoot, projectRoot, home string) ([]string, error) {
	packageLock, err := PackageGateLockPath(packageRoot)
	if err != nil {
		return nil, err
	}
	user, project := settings.GateDirs(projectRoot, home)
	paths := []string{packageLock}
	for _, directory := range []string{user, project} {
		path, err := canonicalGatePath(filepath.Join(directory, ".edit.lock"))
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// PackageGateLockPath keeps coordination in the user's program directory, so
// its lock identity survives a directory switch of the published tree and
// stays out of the project that holds the tree.
func PackageGateLockPath(packageRoot string) (string, error) {
	root, err := canonicalGatePath(packageRoot)
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(root))
	return canonicalGatePath(filepath.Join(filepath.Dir(settings.UserPath(home)), "package-locks", hex.EncodeToString(sum[:])+".lock"))
}

// ReadLockPackageGate protects a standalone read of an installed tree.
func ReadLockPackageGate(packageRoot string) (func(), error) {
	path, err := PackageGateLockPath(packageRoot)
	if err != nil {
		return nil, err
	}
	return coordination.AcquirePathSharedWaiting(path, "gate edit")
}

func canonicalGatePath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for parent := absolute; ; {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			suffix, err := filepath.Rel(parent, absolute)
			if err != nil {
				return "", err
			}
			absolute = filepath.Join(resolved, suffix)
			break
		}
		if !os.IsNotExist(err) {
			return "", err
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
	return absolute, nil
}

// LockGateFiles acquires physical source-publication paths in lexical order
// and releases them in reverse, before callers enter native execution windows.
func LockGateFiles(packageRoot, projectRoot, home string) (func(), error) {
	return lockGateFiles(packageRoot, projectRoot, home, coordination.AcquirePathWaiting)
}

// ReadLockGateFiles preserves source publication exclusion while allowing
// concurrent consumers of the same gate sources.
func ReadLockGateFiles(packageRoot, projectRoot, home string) (func(), error) {
	return lockGateFiles(packageRoot, projectRoot, home, coordination.AcquirePathSharedWaiting)
}

func lockGateFiles(packageRoot, projectRoot, home string, acquire func(string, string) (func(), error)) (func(), error) {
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
		unlock, err := acquire(path, "gate edit")
		if err != nil {
			release()
			return nil, err
		}
		releases = append(releases, unlock)
	}
	return release, nil
}
