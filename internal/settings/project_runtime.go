package settings

import (
	"path/filepath"
	"strings"
)

const ProjectResultsDirectory = ".gates/results"

// runtimeStatusDirs are tool-managed directories, independent of VCS ignore
// rules. User-owned neighbours such as .gates/token-cap.json remain inputs.
var runtimeStatusDirs = []string{
	".gates/host-workers/", ".gates/engine/", ".gates/tmp/", ".gates/run-locks/", ".gates/qa-isolation/", ProjectResultsDirectory + "/",
}

// SettingsPath identifies the fixed program-owned project settings files.
func SettingsPath(path string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	project := filepath.ToSlash(ProjectPath(""))
	return path == project || path == project+".lock"
}

// RuntimePath identifies settings and untracked runtime content.
func RuntimePath(path string) bool {
	return SettingsPath(path) || UntrackedRuntimePath(path)
}

// UntrackedRuntimePath identifies program-owned paths excluded only when untracked.
func UntrackedRuntimePath(path string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	if path == ".gates/gates/.edit.lock" {
		return true
	}
	for _, dir := range runtimeStatusDirs {
		if path == strings.TrimSuffix(dir, "/") || strings.HasPrefix(path, dir) {
			return true
		}
	}
	return false
}
