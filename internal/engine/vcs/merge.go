package vcs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func readMergeHead(root, path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	return strings.TrimSpace(string(body)), err
}

// IndexEntry preserves native mode/blob/stage identity, including all three
// sides of a conflict. The index owns automatically merged content.
type IndexEntry struct {
	Path     string `json:"path"`
	Mode     string `json:"mode"`
	Object   string `json:"object"`
	Stage    int    `json:"stage"`
	Metadata string `json:"metadata,omitempty"`
	Conflict string `json:"conflict,omitempty"`
}

func (p *Provider) IndexEntries() ([]IndexEntry, error) {
	settings := func(entry IndexEntry) bool {
		return p.excludesTrackedPath(entry.Path)
	}
	if p.name != "git" {
		entries, err := p.nativeIndex()
		return slices.DeleteFunc(entries, settings), err
	}
	out, err := p.runner.RunRaw(p.root, "git", nil, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var entries []IndexEntry
	for _, row := range nulPaths(string(out)) {
		metadata, path, ok := strings.Cut(row, "\t")
		fields := strings.Fields(metadata)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("native index entry is incomplete")
		}
		stage, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, err
		}
		entries = append(entries, IndexEntry{Path: path, Mode: fields[0], Object: fields[1], Stage: stage})
	}
	return slices.DeleteFunc(entries, settings), nil
}

func (p *Provider) MergeHead() (string, error) {
	if p.name != "git" {
		return "", fmt.Errorf("%s has native integration facts, not MERGE_HEAD", p.name)
	}
	path, err := p.runner.Run(p.root, "git", "rev-parse", "--git-path", "MERGE_HEAD")
	if err != nil {
		return "", err
	}
	return readMergeHead(p.root, path)
}

// Merge uses Git's three-way operation and stops before commit even when a
// fast-forward is possible. Only an observed unmerged index is content conflict.
func (p *Provider) Merge(incoming string) error {
	if p.name != "git" {
		return p.nativeMerge(incoming)
	}
	_, err := p.runner.Run(p.root, "git", "-c", "merge.conflictStyle=diff3", "merge", "--no-ff", "--no-commit", incoming)
	if err == nil {
		return nil
	}
	entries, inspectErr := p.IndexEntries()
	if inspectErr != nil {
		return inspectErr
	}
	if !slices.ContainsFunc(entries, func(entry IndexEntry) bool {
		return entry.Stage != 0
	}) {
		return err
	}
	head, inspectErr := p.MergeHead()
	if inspectErr != nil {
		return inspectErr
	}
	if head != incoming {
		return err
	}
	return nil
}

func (p *Provider) Parents(identity string) ([]string, error) {
	if p.name != "git" {
		return nil, fmt.Errorf("%s has native scope lineage, not commit parents", p.name)
	}
	out, err := p.runner.Run(p.root, "git", "show", "-s", "--format=%P", identity)
	return strings.Fields(out), err
}

func (p *Provider) WorkingChanges() ([]string, error) {
	if p.name != "git" {
		return p.ChangedPaths()
	}
	return p.gitChangedPaths("", false)
}

// VisiblePaths lists registered file paths and optionally expands native-visible unversioned entries.
func (p *Provider) VisiblePaths(includeUntracked bool) ([]string, error) {
	var paths []string
	if p.name == "svn" {
		var status svnStatus
		if err := p.svnXML(&status, "status", "--xml", "--verbose", svnLiteral(p.root)); err != nil {
			return nil, err
		}
		for _, target := range status.Targets {
			for _, entry := range target.Entries {
				key := p.svnPath(entry.Path)
				if entry.Status.Item == "unversioned" {
					if !includeUntracked || p.isRuntimeStatusPath(key) {
						continue
					}
					leaves, err := p.untrackedPaths(key)
					if err != nil {
						return nil, err
					}
					paths = append(paths, leaves...)
				} else if entry.Status.Item != "deleted" && entry.Status.Item != "missing" {
					info, err := os.Lstat(materialPath(p.root, key))
					if err != nil {
						return nil, err
					}
					if info.Mode().IsRegular() {
						paths = append(paths, key)
					}
				}
			}
		}
	} else {
		entries, err := p.IndexEntries()
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			paths = append(paths, entry.Path)
		}
		if includeUntracked {
			var untracked []string
			if p.name == "git" {
				untracked, err = p.gitUntrackedPaths()
			} else {
				untracked, err = p.nativeChangedPaths()
			}
			if err != nil {
				return nil, err
			}
			paths = append(paths, untracked...)
		}
	}
	paths = p.inputPaths(paths)
	slices.Sort(paths)
	return slices.Compact(paths), nil
}
