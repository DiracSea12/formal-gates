package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

type resourceOwnerProjection struct {
	RunID           string                             `json:"runId"`
	Phase           string                             `json:"phase"`
	VCSName         string                             `json:"vcsName"`
	NativeResources map[string]workflow.NativeResource `json:"nativeResources"`
	ObsoleteActions json.RawMessage                    `json:"obsoleteActions"`
	PendingActions  json.RawMessage                    `json:"pendingHostActions"`
}

type recordedResource struct {
	provider string
	source   string
	handle   vcs.WorkspaceHandle
	cleaned  bool
}

type resourceOwners struct {
	paths, refs, gitRuns map[string]bool
	recorded             map[string]recordedResource
}

func (owners resourceOwners) protectRetainedEdits(state *resourceOwnerProjection) error {
	type editLocation struct {
		Superseded *struct {
			Location string `json:"location"`
		} `json:"superseded"`
	}
	protect := func(edit editLocation) {
		if edit.Superseded != nil && edit.Superseded.Location != "" {
			owners.paths[vcs.CanonicalPath(edit.Superseded.Location)] = true
		}
	}
	if len(state.ObsoleteActions) != 0 {
		var actions map[string]editLocation
		if err := json.Unmarshal(state.ObsoleteActions, &actions); err != nil {
			return err
		}
		for _, action := range actions {
			protect(action)
		}
	}
	if len(state.PendingActions) == 0 {
		return nil
	}
	var pending map[string]struct {
		Adapter *struct {
			Operation string          `json:"operation"`
			Params    json.RawMessage `json:"params"`
		} `json:"adapter"`
	}
	if err := json.Unmarshal(state.PendingActions, &pending); err != nil {
		return err
	}
	for _, action := range pending {
		if action.Adapter == nil || action.Adapter.Operation != "op.workspace" {
			continue
		}
		var edit editLocation
		if err := json.Unmarshal(action.Adapter.Params, &edit); err != nil {
			return err
		}
		protect(edit)
	}
	return nil
}

func (owners resourceOwners) read(root string, local bool) error {
	inspect := func(file string) error { return owners.readDocument(root, local, file) }
	for _, namespace := range []string{"engine", "tmp"} {
		directory := filepath.Join(root, ".gates", namespace)
		entries, err := os.ReadDir(directory)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			dir := filepath.Join(directory, entry.Name())
			if err := persistence.ObserveState(dir, inspect); err != nil && !os.IsNotExist(err) {
				return err
			}
			if !local {
				continue
			}
			if err := inspect(terminalSummaryPath(dir)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// readDocument registers the resources of one run document. Only a state
// document can keep them active.
func (owners resourceOwners) readDocument(root string, local bool, file string) error {
	body, err := atomicfile.ReadFile(file)
	if err != nil {
		return err
	}
	var envelope struct {
		Content     *resourceOwnerProjection `json:"content"`
		Termination *resourceOwnerProjection `json:"termination"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("cannot inspect resource owner %s: %w", file, err)
	}
	state := envelope.Content
	if state == nil {
		state = envelope.Termination
	}
	if state == nil || state.RunID == "" {
		return fmt.Errorf("resource owner %s has no run identity", file)
	}
	provider := state.VCSName
	active := envelope.Content != nil && state.Phase != "TERMINAL"
	if active {
		owners.paths[root] = true
		if provider == "git" {
			owners.gitRuns[state.RunID] = true
		} else if provider == "svn" || provider == "p4" {
			if err := owners.protectRetainedEdits(state); err != nil {
				return fmt.Errorf("cannot inspect retained edits in %s: %w", file, err)
			}
		}
	}
	// A nonterminal run can recreate a cleaned workspace in the same location.
	for _, r := range state.NativeResources {
		if active && provider == "git" && r.Ref != "" {
			owners.refs[r.Ref] = true
		}
		if r.Path == "" {
			continue
		}
		path := vcs.CanonicalPath(r.Path)
		if active {
			owners.paths[path] = true
		}
		if !local || r.Borrowed {
			continue
		}
		record := recordedResource{provider: provider, source: r.Source, handle: r.Handle, cleaned: r.Status == "CLEANED"}
		if existing, ok := owners.recorded[path]; ok {
			if existing.provider != record.provider || existing.handle != record.handle {
				return fmt.Errorf("conflicting original resource registrations at %s", path)
			}
			record.cleaned = record.cleaned && existing.cleaned
		}
		owners.recorded[path] = record
	}
	return nil
}

// InspectResources reconciles native inventory against active state projections.
// Only unfinished state documents can keep native resources active.
func InspectResources(root string, cleanup bool) ([]vcs.ResourceResidue, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root = vcs.CanonicalPath(root)
	// Workspace intents commit before creating native resources. Read the
	// inventory first so a concurrently published intent protects its resource.
	git := vcs.New(root, nil)
	resources, worktrees, err := git.ResourceInventory()
	if err != nil {
		return nil, err
	}
	owners := resourceOwners{paths: map[string]bool{}, refs: map[string]bool{}, gitRuns: map[string]bool{}, recorded: map[string]recordedResource{}}
	if err := owners.read(root, true); err != nil {
		return nil, err
	}
	for _, tree := range worktrees {
		if vcs.SamePath(root, tree.Path) {
			continue
		}
		if err := owners.read(vcs.CanonicalPath(tree.Path), false); err != nil {
			return nil, err
		}
	}
	listed := map[string]bool{}
	for i, r := range resources {
		if r.Path == "" {
			// A run's kept edits belong to it before their receipt is accepted.
			resources[i].Active = owners.refs[r.Ref] || owners.gitRuns[r.RefRunID()]
			continue
		}
		resources[i].Active = owners.paths[r.Path]
		listed[r.Path] = true
		if original, ok := owners.recorded[r.Path]; ok {
			resources[i].Source, resources[i].Handle = original.source, original.handle
		}
	}
	for path, record := range owners.recorded {
		if record.provider == "git" || listed[path] || record.cleaned {
			continue
		}
		r := vcs.ResourceResidue{Path: path, Source: record.source, Handle: record.handle, Active: owners.paths[path]}
		present, err := vcs.NewNative(root, record.provider, nil).RecordedResourcePresent(r)
		if err != nil {
			return nil, err
		}
		if present {
			resources = append(resources, r)
		}
	}
	slices.SortFunc(resources, func(a, b vcs.ResourceResidue) int { return strings.Compare(a.Path+a.Ref, b.Path+b.Ref) })
	if cleanup {
		for _, r := range resources {
			if r.Active {
				continue
			}
			provider := git
			if original, ok := owners.recorded[r.Path]; ok {
				provider = vcs.NewNative(root, original.provider, nil)
			}
			if err := provider.CleanupResidue(r); err != nil {
				return resources, err
			}
		}
		return InspectResources(root, false)
	}
	return resources, nil
}

func (f *Application) verifyResourceCleanup(s *workflow.State) error {
	if s == nil {
		return fmt.Errorf("terminal resource evidence is missing")
	}
	for _, r := range s.NativeResources {
		if r.Borrowed {
			continue
		}
		absent, err := f.vcs.WorkspaceAbsent(r.Path, r.Handle)
		if err != nil {
			return err
		}
		if !absent {
			return fmt.Errorf("native workspace remains: %s", r.Path)
		}
		if _, err := os.Stat(r.Path); err == nil {
			return fmt.Errorf("resource directory remains: %s", r.Path)
		} else if !os.IsNotExist(err) {
			return err
		}
		if r.Ref != "" {
			ref, err := f.vcs.Ref(r.Ref)
			if err != nil {
				return err
			}
			if ref != "" {
				return fmt.Errorf("native ref remains: %s", r.Ref)
			}
		}
	}
	for _, action := range s.ObsoleteActions {
		if action.Superseded == nil {
			continue
		}
		kept := action.Superseded
		if _, _, found, err := f.vcs.KeptEdits(kept.Location, kept.Base); err != nil {
			return err
		} else if found {
			return fmt.Errorf("superseded edits remain: %s", kept.Location)
		}
	}
	return nil
}
