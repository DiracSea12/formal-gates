package testkit

import (
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/vcs"
)

func TestVCSRunnerRegistrationUsesCleanPath(t *testing.T) {
	root := t.TempDir()
	runner := NewFrozenGitRepo()
	WithVCSRunner(root, runner)
	t.Cleanup(func() { WithVCSRunner(root, nil) })
	alternate := root + string(filepath.Separator) + "."
	for _, path := range []string{alternate, filepath.ToSlash(alternate)} {
		provider := vcs.NewNative(path, "git", VCSRunner(path))
		if _, err := provider.BindIdentity(FrozenSnapshot); err != nil {
			t.Fatalf("registered runner unavailable through %q: %v", path, err)
		}
	}
	WithVCSRunner(filepath.ToSlash(alternate), nil)
	if _, exists := vcsRunners.Load(filepath.Clean(root)); exists {
		t.Fatal("removal through equivalent path retained registered runner")
	}
	WithVCSRunner(alternate, runner)
	if _, err := vcs.NewNative(root, "git", VCSRunner(root)).BindIdentity(FrozenSnapshot); err != nil {
		t.Fatal("equivalent registration not found", err)
	}
}
