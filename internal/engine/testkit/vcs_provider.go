package testkit

import (
	"os"
	"path/filepath"
	"sync"

	"formal-gates/internal/engine/vcs"
)

var vcsRunners sync.Map

// WithVCSRunner answers the version control commands of root with runner. A
// root without a working copy of its own gets the marker of a Git one.
func WithVCSRunner(root string, runner vcs.Runner) string {
	if runner == nil {
		vcsRunners.Delete(filepath.Clean(root))
	} else {
		vcsRunners.Store(filepath.Clean(root), runner)
		if name, err := vcs.Detect(root, runner); err == nil && name == "" {
			if err := os.MkdirAll(filepath.Join(root, ".git"), 0700); err != nil {
				panic(err)
			}
		}
	}
	return root
}

func VCSRunner(root string) vcs.Runner {
	if configured, ok := vcsRunners.Load(filepath.Clean(root)); ok {
		return configured.(vcs.Runner)
	}
	return nil
}
