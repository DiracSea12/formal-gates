package vcs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCoordinationInventoryOwnsOnlyDeclaredArtifactsAndKeepsTrackedChanges(t *testing.T) {
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			var p *Provider
			if name == "git" {
				p = realRepo(t)
			} else {
				p, _ = nativeFixture(t, name)
			}
			lock := ".config/formal-gates/package-locks/owned.lock"
			locator := ".config/formal-gates/projects/owned.json"
			directory := CanonicalPath(filepath.Dir(filepath.Join(p.root, locator)))
			registered := RuntimeFiles{Files: []string{CanonicalPath(filepath.Join(p.root, lock))}, ProjectLocations: []string{directory}}
			p.WithRuntimeFiles(registered.WithPathExclusions(nil, nil, func(dir, path string) bool {
				return path == filepath.Join(dir, "owned.json")
			}))
			writeRuntimeStatusFile(t, p.root, lock, "")
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			if changes, err := p.ChangedPaths(); err != nil || len(changes) != 0 {
				t.Fatalf("empty owned metadata namespace leaked: %v, %v", changes, err)
			}
			writeRuntimeStatusFile(t, p.root, locator, "locator")
			notes := []string{".codex/skills/user-notes.md", ".config/formal-gates/projects/notes.json", ".config/formal-gates/projects/nested/notes.md"}
			for _, path := range notes {
				writeRuntimeStatusFile(t, p.root, path, "user note\n")
			}
			changes, err := p.ChangedPaths()
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(changes, lock) || slices.Contains(changes, locator) {
				t.Fatalf("owned coordination files leaked: %v", changes)
			}
			for _, path := range notes {
				if !slices.Contains(changes, path) {
					t.Fatalf("adjacent user file hidden: %s changes=%v", path, changes)
				}
			}
			if err := p.Track(append(notes, lock)); err != nil {
				t.Fatal(err)
			}
			if err := p.Commit("declared user and tracked coordination files", "HEAD"); err != nil {
				t.Fatal(err)
			}
			if name == "p4" {
				if _, err := p.p4Raw(nil, "edit", lock); err != nil {
					t.Fatal(err)
				}
			}
			writeRuntimeStatusFile(t, p.root, lock, "tracked edit\n")
			if name == "p4" {
				if err := p.Track([]string{lock}); err != nil {
					t.Fatal(err)
				}
			}
			if changes, err := p.ChangedPaths(); err != nil || !slices.Contains(changes, lock) {
				t.Fatalf("tracked change hidden: %v, %v", changes, err)
			}
		})
	}
}
