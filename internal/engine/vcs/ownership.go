package vcs

import (
	"fmt"
	"os"
	"slices"
)

// WithRecords preserves independently edited project records outside the declared delivery.
// The returned provider shares native identity but never owns those pending entries.
func (p *Provider) WithRecords(paths ...string) *Provider {
	q := *p
	q.preserveRecords = true
	q.recordPaths = slices.Clone(paths)
	return &q
}
func (p *Provider) WithDeliveryPaths(paths []string) *Provider {
	q := *p
	q.deliveryPaths = slices.Clone(paths)
	return &q
}
func (p *Provider) recordPath(path string) bool {
	if !p.preserveRecords || slices.Contains(p.deliveryPaths, path) || p.isRelativeRuntimePath(path) {
		return false
	}
	return slices.Contains(p.recordPaths, path)
}

// CommitPaths commits the declared values without absorbing other staged records.
func (p *Provider) CommitPaths(message, source string, paths []string) error {
	if !p.preserveRecords {
		return p.Commit(message, source)
	}
	changed, err := p.ChangedPaths()
	if err != nil {
		return err
	}
	paths = slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return !slices.Contains(changed, path) })
	if len(paths) == 0 {
		return nil
	}
	if p.name != "git" {
		return p.nativeCommit(message, paths)
	}
	args := append([]string{"--only", "-m", message, "--"}, paths...)
	if err := p.gitCommit([]string{"--literal-pathspecs"}, args...); err != nil {
		return fmt.Errorf("cannot commit declared delivery: %w", err)
	}
	return nil
}

// PrepareEditing makes borrowed P4 files writable without changing the user's client specification.
// Reconcile still opens only actual declared changes when the candidate is frozen.
func (p *Provider) PrepareEditing(mayWrite bool) (bool, error) {
	if p.name != "p4" || !p.preserveRecords {
		return true, nil
	}
	head, err := p.Resolve()
	if err != nil {
		return false, err
	}
	entries, err := p.TreeEntries(head)
	if err != nil {
		return false, err
	}
	for path := range entries {
		target := materialPath(p.root, path)
		info, err := os.Lstat(target)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0200 != 0 {
			continue
		}
		if !mayWrite {
			return false, nil
		}
		if err := os.Chmod(target, info.Mode().Perm()|0200); err != nil {
			return false, err
		}
	}
	return true, nil
}
