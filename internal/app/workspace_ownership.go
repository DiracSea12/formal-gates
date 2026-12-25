package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func (f *Application) resourceWorkspace(s *workflow.State, r workflow.NativeResource) *vcs.Provider {
	native := f.vcs.At(r.Path, r.Handle)
	if r.Borrowed {
		return native.WithRecords(s.WorkspaceRecords(vcs.CanonicalPath(r.Path))...)
	}
	if r.Role == "candidate" {
		if records := confirmedWorkspaceRecords(s, native, nil); len(records) != 0 {
			return native.WithRecords(records...)
		}
	}
	return native
}

func confirmedWorkspaceRecords(s *workflow.State, native *vcs.Provider, records []string) []string {
	receipt := s.CurrentIntakeConfirmation()
	if receipt == nil {
		return records
	}
	requirement := s.RequirementArtifactPath()
	development := s.DevelopmentMaterialPaths(receipt)
	for _, artifact := range receipt.Artifacts {
		if artifact.Path == requirement || development[artifact.Path] {
			continue
		}
		if index := slices.Index(records, artifact.Path); index >= 0 {
			records = slices.Delete(records, index, index+1)
		}
		path := filepath.Join(native.Root(), filepath.FromSlash(artifact.Path))
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		entry, err := native.Entry("HEAD", artifact.Path)
		if err != nil || entry != "" {
			continue
		}
		if body, err := os.ReadFile(path); err == nil && RequirementContentRevision(body) == artifact.Revision {
			records = append(records, artifact.Path)
		}
	}
	return records
}
func (f *Application) deliveryWorkspace(s *workflow.State) (*vcs.Provider, error) {
	var records []string
	borrowed := false
	for _, r := range s.NativeResources {
		if r.Borrowed && vcs.SamePath(r.Path, f.root) {
			borrowed = true
			records = s.WorkspaceRecords(vcs.CanonicalPath(f.root))
			break
		}
	}
	records = confirmedWorkspaceRecords(s, f.vcs, records)
	if !borrowed && len(records) == 0 {
		return f.vcs, nil
	}
	paths := []string{s.RequirementArtifactPath()}
	if s.Validation != nil && s.Validation.Candidate != nil {
		changes, err := f.vcs.Changes(s.BaseSnapshot, s.Validation.Candidate.Identity)
		if err != nil {
			return nil, err
		}
		for _, change := range changes {
			paths = append(paths, change.Path)
		}
	}
	return f.vcs.WithRecords(records...).WithDeliveryPaths(paths), nil
}

// WorkerWorkspacePaths queries the issued workspace using the run's writer facts.
func (dependencies Dependencies) WorkerWorkspacePaths(request map[string]any) ([]string, error) {
	binding, err := decodeNativeWorkerBinding(request["engine"], false)
	if err != nil {
		return nil, err
	}
	if binding.WorkerMaterial == nil {
		return nil, fmt.Errorf("native terminal requires its issued worker")
	}
	f, err := dependencies.Open(binding.Root, binding.RunID)
	if err != nil {
		return nil, err
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return nil, err
	}
	defer release()
	material, err := readWorkerMaterial(*binding.WorkerMaterial)
	if err != nil {
		return nil, err
	}
	input := material.Input
	workspace, _ := request["workspace"].(string)
	if input.Validation == nil || input.Validation.Workspace == nil || input.VCS == "" || filepath.Clean(input.Validation.Workspace.Path) != filepath.Clean(workspace) {
		return nil, fmt.Errorf("native terminal lacks its issued VCS workspace")
	}
	snap, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	attempt, execution, err := snap.State.Execution(binding.Execution)
	if err != nil {
		return nil, err
	}
	current, ok := snap.State.CurrentAttempt(attempt.Task)
	latest, exists := current.CurrentExecution()
	if !ok || !exists || current.ID != attempt.ID || latest.ID != execution.ID || attempt.Material == nil || *attempt.Material != *binding.WorkerMaterial {
		return nil, fmt.Errorf("native terminal workspace capture requires its current original execution")
	}
	return f.changedWorkerPaths(snap.State, input)
}

// changedWorkerPaths runs inside the run's write window.
func (f *Application) changedWorkerPaths(s *workflow.State, input workflow.WorkerInput) ([]string, error) {
	native := f.resourceWorkspace(s, *input.Validation.Workspace)
	if input.Handler == definition.HandlerQADesign {
		return native.ChangedPathsFrom(input.Validation.ReviewBase)
	}
	return native.ChangedPaths()
}
