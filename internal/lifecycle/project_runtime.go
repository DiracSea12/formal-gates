package lifecycle

import (
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/settings"
)

// VCSRuntimeFiles projects project-owned exclusions into a native inventory.
func VCSRuntimeFiles(files vcs.RuntimeFiles) vcs.RuntimeFiles {
	return files.WithPathExclusions(settings.SettingsPath, settings.UntrackedRuntimePath, IsProjectLocationFile)
}
