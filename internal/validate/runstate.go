package validate

import (
	"path/filepath"

	"formal-gates/internal/lifecycle"
	"formal-gates/internal/settings"
)

func RunDir(root, runID string) string {
	return filepath.Join(lifecycle.CleanRoot(root), ".gates", "tmp", runID)
}

func RunStatePath(root, runID string) string {
	return filepath.Join(RunDir(root, runID), "state.json")
}

func RunSummaryPath(root, runID string) string {
	return filepath.Join(lifecycle.CleanRoot(root), filepath.FromSlash(settings.ProjectResultsDirectory), runID+".json")
}
