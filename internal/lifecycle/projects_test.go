package lifecycle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestProjectLocationsContainOnlyRootsAndRetireAbsentProjects(t *testing.T) {
	root := t.TempDir()
	directory := ProjectLocations(filepath.Join(t.TempDir(), "gates"))
	if err := os.MkdirAll(filepath.Join(root, ".gates", "engine"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := RegisterProjectLocation(directory, root); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("locations = %v, %v", entries, err)
	}
	file := filepath.Join(directory, entries[0].Name())
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]string
	if err := json.Unmarshal(data, &payload); err != nil || len(payload) != 1 || payload["root"] == "" {
		t.Fatalf("location is not a root-only payload: %s, %v", data, err)
	}
	if roots, err := ProjectRoots(directory); err != nil || len(roots) != 1 {
		t.Fatalf("live project = %v, %v", roots, err)
	}
	if !IsProjectLocationFile(directory, file) || IsProjectLocationFile(directory, filepath.Join(directory, "notes.json")) ||
		IsProjectLocationFile(directory, filepath.Join(directory, "nested", entries[0].Name())) {
		t.Fatal("location ownership hides unrelated or nested files")
	}
	if err := os.RemoveAll(filepath.Join(root, ".gates", "engine")); err != nil {
		t.Fatal(err)
	}
	if roots, err := ReadProjectRoots(directory); err != nil || len(roots) != 0 {
		t.Fatalf("read-only discovery = %v, %v", roots, err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("read-only discovery retired the location: %v", err)
	}
	if roots, err := ProjectRoots(directory); err != nil || len(roots) != 0 {
		t.Fatalf("absent project namespace retained: %v, %v", roots, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("stale owned location remains: %v", err)
	}
}
