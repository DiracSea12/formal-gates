package settings

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestRemoveGateSelectionsPreservesPhysicalOverlayFields(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	paths := overlayPaths(root, home)
	user := `{"capacity":7,"panelSelection":false,"configurations":{"Same":{"qaModes":["whitebox"],"gates":["custom","keep"],"execution":{"gate":{"model":"chosen"}}},"Hidden":{"qaModes":[],"gates":["custom"]},"Empty":{"qaModes":[],"gates":[]},"All":{"qaModes":[]}}}`
	project := `{"capacity":9,"configuration":"Same","configurations":{"Same":{"qaModes":[],"gates":["custom"],"roundLimits":{"repair":5}},"Hidden":{"qaModes":[]}}}`
	putConfig(t, paths[0], user)
	putConfig(t, paths[1], project)
	revisions, err := Revisions(root, home)
	if err != nil {
		t.Fatal(err)
	}
	check := func(map[string][]string) error { return nil }
	if _, _, err := removeGateSelections(root, home, "custom", map[string]string{"user": "stale", "project": revisions["project"]}, check); err == nil || !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("stale removal = %v", err)
	}
	for i, want := range []string{user, project} {
		if got, err := os.ReadFile(paths[i]); err != nil || string(got) != want {
			t.Fatalf("stale removal changed %s: %s, %v", paths[i], got, err)
		}
	}
	cleaned, committed, err := removeGateSelections(root, home, "custom", revisions, check)
	if err != nil {
		t.Fatal(err)
	}
	wantRefs := []GateReference{{Name: "Hidden", Scope: "user"}, {Name: "Same", Scope: "user"}, {Name: "Same", Scope: "project"}}
	if !reflect.DeepEqual(cleaned, wantRefs) {
		t.Fatalf("cleaned = %+v; want %+v", cleaned, wantRefs)
	}
	current, err := Revisions(root, home)
	if err != nil || !reflect.DeepEqual(committed, current) || reflect.DeepEqual(committed, revisions) {
		t.Fatalf("committed revisions = %v; before = %v, current = %v, %v", committed, revisions, current, err)
	}
	for i, want := range []string{
		`{"capacity":7,"panelSelection":false,"configurations":{"Same":{"qaModes":["whitebox"],"gates":["keep"],"execution":{"gate":{"model":"chosen"}}},"Hidden":{"qaModes":[],"gates":[]},"Empty":{"qaModes":[],"gates":[]},"All":{"qaModes":[]}}}`,
		`{"capacity":9,"configuration":"Same","configurations":{"Same":{"qaModes":[],"gates":[],"roundLimits":{"repair":5}},"Hidden":{"qaModes":[]}}}`,
	} {
		data, err := os.ReadFile(paths[i])
		if err != nil {
			t.Fatal(err)
		}
		var actual, expected any
		if err := json.Unmarshal(data, &actual); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual, expected) {
			t.Fatalf("%s = %s; want %s", paths[i], data, want)
		}
	}
	references, err := GateReferences(root, home)
	if err != nil || len(references["custom"]) != 0 || !reflect.DeepEqual(references["keep"], []GateReference{{Name: "Same", Scope: "user"}}) {
		t.Fatalf("remaining references = %+v, %v", references, err)
	}
	before := make([]string, len(paths))
	for i, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[i] = string(data)
	}
	revisions, err = Revisions(root, home)
	if err != nil {
		t.Fatal(err)
	}
	if cleaned, committed, err := removeGateSelections(root, home, "custom", revisions, check); err != nil || len(cleaned) != 0 || !reflect.DeepEqual(committed, revisions) {
		t.Fatalf("repeated removal = %+v, revisions = %v, %v", cleaned, committed, err)
	}
	for i, path := range paths {
		if got, err := os.ReadFile(path); err != nil || string(got) != before[i] {
			t.Fatalf("unreferenced removal wrote %s: %s, %v", path, got, err)
		}
	}
}

func TestSavedConfigurationsRejectReservedOrdinaryGatesWithoutWrites(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	path := overlayPaths(root, home)[1]
	const original = `{"capacity":7,"configurations":{"Work":{"qaModes":[],"gates":["quality"]}}}`
	putConfig(t, path, original)
	for _, id := range ReservedGateIDs() {
		gates := []string{id}
		value := Configuration{QAModes: []string{}, Gates: &gates}
		if _, err := WriteConfiguration(root, home, "project", "Work", value, true, nil); err == nil || !strings.Contains(err.Error(), "not an ordinary gate") {
			t.Fatalf("save %s = %v", id, err)
		}
		if _, err := EditConfiguration(root, home, "project", "Work", nil, func(value *Configuration) error {
			value.Gates = &gates
			return nil
		}); err == nil {
			t.Fatalf("edit accepted %s", id)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != original {
			t.Fatalf("rejected %s wrote configuration: %s, %v", id, data, err)
		}
	}
	gates := []string{"quality"}
	if _, err := WriteConfiguration(root, home, "project", "Work", Configuration{QAModes: []string{"blackbox", "whitebox"}, Gates: &gates}, true, nil); err != nil {
		t.Fatalf("ordinary gate and route QA modes rejected: %v", err)
	}
}

func removeGateSelections(root, home, id string, expected map[string]string, check func(map[string][]string) error) ([]GateReference, map[string]string, error) {
	release, err := LockConfigurations(root, home)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	return RemoveGateSelectionsLocked(root, home, id, expected, check)
}
