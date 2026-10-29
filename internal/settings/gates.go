package settings

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
)

// ReservedGateIDs are not ordinary selectable or creatable gates. QA modes
// remain route choices; merge-gate is a file gate attached by split topology.
func ReservedGateIDs() []string {
	return []string{"qa", "blackbox", "whitebox", "merge", "merge-qa", "merge-gate"}
}

func IsOrdinaryGateID(id string) bool {
	return strings.TrimSpace(id) != "" && !slices.Contains(ReservedGateIDs(), id)
}

// GateReference identifies a stored explicit gate selection, including entries
// hidden by a same-name configuration in the other overlay.
type GateReference struct {
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

// GateReferences reads explicit gate selections in both physical overlays.
func GateReferences(root, home string) (map[string][]GateReference, error) {
	references := map[string][]GateReference{}
	for i, path := range overlayPaths(root, home) {
		data, err := atomicfile.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, err
		}
		named, err := configurationMap(raw)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(named))
		for name := range named {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			var value struct {
				Gates []string `json:"gates"`
			}
			if err := json.Unmarshal(named[name], &value); err != nil {
				return nil, err
			}
			for _, id := range value.Gates {
				references[id] = append(references[id], GateReference{Name: name, Scope: []string{"user", "project"}[i]})
			}
		}
	}
	return references, nil
}

// RemoveGateSelections drops id from every stored explicit gate list while
// holding both overlay locks. Only the gates field of affected entries changes;
// all-gates configurations and unrelated settings remain untouched. The returned
// revisions identify this mutation's commit while the locks are still held.
// check reads affected runs before any write, under these same locks; its map
// contains only the physical configuration sources/names about to lose id.
func RemoveGateSelections(root, home, id string, expected map[string]string, check func(removed map[string][]string) error) ([]GateReference, map[string]string, error) {
	release, err := LockConfigurations(root, home)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	return RemoveGateSelectionsLocked(root, home, id, expected, check)
}

// RemoveGateSelectionsLocked applies the same transaction when the caller
// already holds the configuration locks across related gate-file changes.
func RemoveGateSelectionsLocked(root, home, id string, expected map[string]string, check func(removed map[string][]string) error) ([]GateReference, map[string]string, error) {
	revisions, err := Revisions(root, home)
	if err != nil {
		return nil, nil, err
	}
	for scope, revision := range expected {
		if revisions[scope] != revision {
			return nil, nil, fmt.Errorf("the %s configuration file changed since it was read; reload the settings and retry", scope)
		}
	}
	references, err := GateReferences(root, home)
	if err != nil {
		return nil, nil, err
	}
	removed := map[string][]string{}
	paths := overlayPaths(root, home)
	for _, ref := range references[id] {
		path := paths[0]
		if ref.Scope == "project" {
			path = paths[1]
		}
		removed[path] = append(removed[path], ref.Name)
	}
	if err := check(removed); err != nil {
		return nil, nil, err
	}
	for _, scope := range []string{"user", "project"} {
		if !slices.ContainsFunc(references[id], func(ref GateReference) bool { return ref.Scope == scope }) {
			continue
		}
		written, err := editOverlayLocked(root, home, scope, revisions, func(raw map[string]json.RawMessage, _ Effective, _ []ConfigurationOption) error {
			named, err := configurationMap(raw)
			if err != nil {
				return err
			}
			for _, ref := range references[id] {
				if ref.Scope != scope {
					continue
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(named[ref.Name], &fields); err != nil {
					return err
				}
				var gates []string
				if err := json.Unmarshal(fields["gates"], &gates); err != nil {
					return err
				}
				gates = slices.DeleteFunc(gates, func(gate string) bool { return gate == id })
				fields["gates"], err = json.Marshal(gates)
				if err != nil {
					return err
				}
				named[ref.Name], err = json.Marshal(fields)
				if err != nil {
					return err
				}
			}
			raw["configurations"], err = json.Marshal(named)
			return err
		})
		if err != nil {
			return nil, nil, err
		}
		revisions = written.Revisions
	}
	return references[id], revisions, nil
}
