package vcs

import (
	"fmt"
	"strings"
)

// Status returns native status excluding tool-managed paths and untracked
// installed inventory. Tracked installation content remains a delivery change.
func (p *Provider) Status() (string, error) {
	if p.name != "git" {
		return p.nativeStatus()
	}
	pending, err := p.runner.RunRaw(p.root, "git", nil, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all")
	if err != nil {
		return "", fmt.Errorf("cannot inspect unsubmitted git changes: %w", err)
	}
	status := p.excludeRuntimeChanges(string(pending))
	// Status can report an index stat mismatch after line-ending normalization
	// even when native diffs have no logical changes.
	if status != "" {
		paths, err := p.ChangedPaths()
		if err != nil || len(paths) == 0 {
			return "", err
		}
	}
	return status, nil
}

// VerifyReady 要求工作区无未提交内容（含未跟踪交付文件）；非空即拒绝。
func (p *Provider) VerifyReady() error {
	if p.name == "svn" {
		revisions, err := p.svnWorkingRevisions()
		if err != nil {
			return err
		}
		if len(revisions) > 1 {
			return fmt.Errorf("SVN working copy has mixed revisions; run svn update before recording a snapshot")
		}
	}
	pending, err := p.Status()
	if err != nil {
		return err
	}
	if strings.TrimSpace(pending) != "" {
		return fmt.Errorf("unsubmitted %s changes must be committed or explicitly excluded through VCS ignore rules before recording a snapshot (including untracked files):\n%s", p.name, strings.ReplaceAll(pending, "\x00", "\n"))
	}
	return nil
}

// excludeRuntimeChanges keeps the NUL-terminated `XY path` entries that are
// delivery changes.
func (p *Provider) excludeRuntimeChanges(status string) string {
	var kept []string
	for _, entry := range nulPaths(status) {
		path := entry[3:]
		if p.recordPath(path) || p.excludesTrackedPath(path) || entry[:2] == "??" && p.isRuntimeStatusPath(path) {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, "\x00")
}
