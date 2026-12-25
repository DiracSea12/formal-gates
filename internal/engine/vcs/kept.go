package vcs

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

// keptChanges names the change list stored with kept files outside Git.
const keptChanges = "changes.json"

// KeepEdits keeps this workspace's differences from base on paths at a
// run-owned location; a location once written is final. Git keeps a snapshot
// commit of the staged working files under the location ref. Other VCSs copy
// the changed files into the location directory with their change list.
func (p *Provider) KeepEdits(location, base string, paths []string, message string) error {
	if _, _, found, err := p.KeptEdits(location, base); err != nil || found {
		return err
	}
	if p.name == "git" {
		if err := p.Track(paths); err != nil {
			return err
		}
		identity, err := p.runner.Run(p.root, "git", "stash", "create", message)
		if err != nil {
			return err
		}
		if identity == "" {
			if identity, err = p.Resolve(); err != nil {
				return err
			}
		}
		return p.Pin(location, identity)
	}
	partial := location + ".partial"
	if err := os.RemoveAll(partial); err != nil {
		return err
	}
	changes := []Change{}
	for _, path := range paths {
		source := filepath.Join(p.root, filepath.FromSlash(path))
		info, err := os.Stat(source)
		if errors.Is(err, os.ErrNotExist) {
			changes = append(changes, Change{Path: path, Kind: "D"})
			continue
		}
		if err != nil {
			return err
		}
		entry, err := p.Entry(base, path)
		if err != nil {
			return err
		}
		kind := "M"
		if entry == "" {
			kind = "A"
		}
		changes = append(changes, Change{Path: path, Kind: kind})
		target := filepath.Join(partial, "files", filepath.FromSlash(path))
		if info.IsDir() {
			err = os.CopyFS(target, os.DirFS(source))
		} else if err = os.MkdirAll(filepath.Dir(target), 0755); err == nil {
			var body []byte
			if body, err = os.ReadFile(source); err == nil {
				err = os.WriteFile(target, body, 0644)
			}
		}
		if err != nil {
			return err
		}
	}
	list, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(partial, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(partial, keptChanges), list, 0644); err != nil {
		return err
	}
	return os.Rename(partial, location)
}

// KeptEdits reads what KeepEdits stored: the Git snapshot identity and its
// changes from base, or the stored change list.
func (p *Provider) KeptEdits(location, base string) (string, []Change, bool, error) {
	if p.name == "git" {
		identity, err := p.Ref(location)
		if err != nil || identity == "" {
			return "", nil, false, err
		}
		changes, err := p.Changes(base, identity)
		return identity, slices.DeleteFunc(changes, func(c Change) bool { return p.recordPath(c.Path) }), err == nil, err
	}
	list, err := os.ReadFile(filepath.Join(location, keptChanges))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	var changes []Change
	if err := json.Unmarshal(list, &changes); err != nil {
		return "", nil, false, err
	}
	return "", changes, true, nil
}

// ReleaseEdits removes kept edits; an absent location is already released.
func (p *Provider) ReleaseEdits(location string) error {
	if p.name != "git" {
		return os.RemoveAll(location)
	}
	identity, err := p.Ref(location)
	if err != nil || identity == "" {
		return err
	}
	return p.RemoveRef(location)
}
