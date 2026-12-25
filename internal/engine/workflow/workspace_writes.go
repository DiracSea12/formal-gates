package workflow

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/settings"
)

// WorkspaceWriter identifies a session admitted to write a workspace path.
// Developer ownership survives subsequent writes by a controlling conversation.
type WorkspaceWriter struct {
	Session   string `json:"session"`
	ActionID  string `json:"actionId,omitempty"`
	Developer bool   `json:"developer,omitempty"`
}

// WorkspaceWriteAuthority selects the current owner of frozen materials and
// the writer's workspace root before the application qualifies the paths.
func (e *Evaluation) WorkspaceWriteAuthority(developer bool) (*State, string, error) {
	state := e.before.State
	if state == nil {
		return nil, "", fmt.Errorf("workspace write has no run state")
	}
	if state.Phase == PhaseTerminal {
		return nil, "", nil
	}
	if developer {
		if err := state.errWriteBarrier("workspace writes"); err != nil {
			return nil, "", err
		}
	}
	materialOwner := state
	if state.SliceChild != nil {
		if !e.controlFacts().Sources.Parent {
			return nil, "", fmt.Errorf("workspace write requires its parent material authority")
		}
		parent, err := e.readParent(state.SliceChild.MasterRunID)
		if err != nil {
			return nil, "", err
		}
		materialOwner = parent.State
	}
	return materialOwner, state.NativeRoot, nil
}

// RecordWorkspaceWrites records the application-qualified canonical paths.
func (e *Evaluation) RecordWorkspaceWrites(writer WorkspaceWriter, root string, paths []string) error {
	revision, state := e.before.Revision, e.before.State
	changed := false
	for _, path := range paths {
		if root != "" {
			rel, err := filepath.Rel(root, path)
			if err == nil && settings.RuntimePath(filepath.ToSlash(rel)) {
				continue
			}
		}
		if slices.Contains(state.WorkspaceWrites[path], writer) {
			continue
		}
		if state.WorkspaceWrites == nil {
			state.WorkspaceWrites = map[string][]WorkspaceWriter{}
		}
		state.WorkspaceWrites[path] = append(state.WorkspaceWrites[path], writer)
		changed = true
	}
	if !changed {
		return nil
	}
	_, err := e.commit(state, revision)
	return err
}

// WorkspaceRecords projects conversation writes relative to the canonical root.
// A path written by any developer remains a candidate input.
func (s *State) WorkspaceRecords(root string) []string {
	var paths []string
	for path, writers := range s.WorkspaceWrites {
		if len(writers) == 0 || slices.ContainsFunc(writers, func(w WorkspaceWriter) bool { return w.Developer }) {
			continue
		}
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			paths = append(paths, filepath.ToSlash(rel))
		}
	}
	slices.Sort(paths)
	return paths
}
