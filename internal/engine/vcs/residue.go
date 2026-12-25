package vcs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const resourceRefNamespace = "refs/formal-gates/"

// ResourceRef names a run-owned Git reference.
func ResourceRef(runID, name string) string {
	return resourceRefNamespace + runID + "/" + name
}

// ResourceResidue is a native registration or directory without an active owner.
type ResourceResidue struct {
	Source string          `json:"source,omitempty"`
	Handle WorkspaceHandle `json:"handle,omitempty"`
	Path   string          `json:"path,omitempty"`
	Ref    string          `json:"ref,omitempty"`
	Active bool            `json:"active"`

	gitRegistered bool
}

// RefRunID identifies the run namespace of an inventory ref.
func (r ResourceResidue) RefRunID() string {
	name, namespaced := strings.CutPrefix(r.Ref, resourceRefNamespace)
	if run, _, ok := strings.Cut(name, "/"); namespaced && ok {
		return run
	}
	return ""
}

// ResourceInventory returns project resources and the Git worktrees that share its refs.
func (p *Provider) ResourceInventory() ([]ResourceResidue, []Worktree, error) {
	result := []ResourceResidue{}
	directory := filepath.Join(p.root, ".gates", "qa-isolation")
	entries, err := os.ReadDir(directory)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	paths := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() {
			paths[CanonicalPath(filepath.Join(directory, entry.Name()))] = false
		}
	}
	_, gitErr := os.Lstat(filepath.Join(p.root, ".git"))
	if gitErr != nil && !os.IsNotExist(gitErr) {
		return nil, nil, gitErr
	}
	var trees []Worktree
	if p.name == "git" && gitErr == nil {
		if err := p.VerifyRoot(); err != nil {
			return nil, nil, err
		}
		refs, err := p.runner.Run(p.root, "git", "for-each-ref", "--format=%(refname)", resourceRefNamespace)
		if err != nil {
			return nil, nil, err
		}
		for _, ref := range strings.Fields(refs) {
			result = append(result, ResourceResidue{Ref: ref})
		}
		// A checkout exists before a run in it publishes any shared refs.
		// An inventory ref's owner must therefore be in this later list.
		trees, err = p.Worktrees()
		if err != nil {
			return nil, nil, err
		}
		for _, tree := range trees {
			if SamePath(filepath.Dir(tree.Path), directory) {
				paths[CanonicalPath(tree.Path)] = true
			}
		}
	}
	for path, registered := range paths {
		result = append(result, ResourceResidue{Path: path, gitRegistered: registered})
	}
	return result, trees, nil
}

// RecordedResourcePresent checks the original native handle after local loss.
// An active claim protects its path even when the handle cannot be recovered.
func (p *Provider) RecordedResourcePresent(r ResourceResidue) (bool, error) {
	if err := p.validateRecordedResource(r); err != nil {
		if r.Active {
			return true, nil
		}
		return false, err
	}
	absent, err := p.WorkspaceAbsent(r.Path, r.Handle)
	return !absent, err
}

func (p *Provider) validateRecordedResource(r ResourceResidue) error {
	if r.gitRegistered {
		return fmt.Errorf("native resource %s also has a Git worktree registration", r.Path)
	}
	h := r.Handle
	if p.name == "svn" && h.URL != "" {
		return nil
	}
	if p.name == "p4" && h.Client != "" && (h.Branch != "" || h.Stream != "") {
		if id, err := decodeNative(h.Source); err == nil && id.Provider == p.name && id.Address != "" {
			return nil
		}
	}
	return fmt.Errorf("native resource %s without its original handle requires owner recovery", r.Path)
}

// CleanupResidue requires a fresh inventory item; active resources are never retired.
func (p *Provider) CleanupResidue(r ResourceResidue) error {
	if r.Active {
		return fmt.Errorf("resource still has an active owner")
	}
	if r.Ref != "" {
		if !strings.HasPrefix(r.Ref, resourceRefNamespace) {
			return fmt.Errorf("resource ref is outside program ownership")
		}
		return p.RemoveRef(r.Ref)
	}
	directory := filepath.Join(p.root, ".gates", "qa-isolation")
	if !SamePath(filepath.Dir(r.Path), directory) || SamePath(r.Path, p.root) {
		return fmt.Errorf("resource path is outside program ownership")
	}
	if p.name != "git" {
		if p.name == "svn" && r.Handle.Source == "" || p.name == "p4" && r.Handle.Depot == "" {
			return fmt.Errorf("native resource %s without its original handle requires owner recovery", r.Path)
		}
		if err := p.validateRecordedResource(r); err != nil {
			return err
		}
		if err := p.CleanupWorkspace(r.Path, "formal-gates orphan resource cleanup", r.Handle); err != nil {
			return err
		}
		absent, err := p.WorkspaceAbsent(r.Path, r.Handle)
		if err != nil {
			return err
		}
		if !absent {
			return fmt.Errorf("native resource remains after cleanup")
		}
		return nil
	}
	if !r.gitRegistered && r.Source == "" {
		return fmt.Errorf("resource %s without its original registration requires owner recovery", r.Path)
	}
	if err := p.VerifyRoot(); err != nil {
		return err
	}
	exists, err := p.WorkspaceExists(r.Path, WorkspaceHandle{})
	if err != nil {
		return err
	}
	if exists {
		if err := p.RemoveWorktree(r.Path); err != nil {
			return err
		}
	}
	return os.RemoveAll(r.Path)
}
