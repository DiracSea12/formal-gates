package vcs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"formal-gates/internal/lifecycle"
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
			lock := ".codex/skills/formal-gates/.gates/gate-edit.lock"
			directory := lifecycle.ProjectLocations(filepath.Join(p.root, ".config", "formal-gates", "gates"))
			p.WithRuntimeFiles(RuntimeFiles{Files: []string{canonicalPath(filepath.Join(p.root, lock))}, ProjectLocations: []string{canonicalPath(directory)}})
			writeRuntimeStatusFile(t, p.root, lock, "")
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			if changes, err := p.ChangedPaths(); err != nil || len(changes) != 0 {
				t.Fatalf("empty owned metadata namespace leaked: %v, %v", changes, err)
			}
			if err := lifecycle.RegisterProjectLocation(directory, p.root); err != nil {
				t.Fatal(err)
			}
			notes := []string{".codex/skills/formal-gates/.gates/user-notes.md", ".config/formal-gates/projects/notes.json", ".config/formal-gates/projects/nested/notes.md"}
			for _, path := range notes {
				writeRuntimeStatusFile(t, p.root, path, "user note\n")
			}
			changes, err := p.ChangedPaths()
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(changes, lock) {
				t.Fatalf("owned lock leaked: %v", changes)
			}
			entries, err := os.ReadDir(directory)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				path := filepath.Join(directory, entry.Name())
				relative, err := filepath.Rel(p.root, path)
				if err != nil {
					t.Fatal(err)
				}
				if lifecycle.IsProjectLocationFile(directory, path) && slices.Contains(changes, filepath.ToSlash(relative)) {
					t.Fatalf("owned locator leaked: %v", changes)
				}
			}
			for _, path := range notes {
				if !slices.Contains(changes, path) {
					t.Fatalf("adjacent user file hidden: %s changes=%v", path, changes)
				}
			}
			if err := p.Track(append(notes, lock)); err != nil {
				t.Fatal(err)
			}
			if err := p.Commit("declared user and tracked coordination files"); err != nil {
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
