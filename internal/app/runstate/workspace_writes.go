package runstate

import (
	"fmt"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

// CheckFrozenMaterialWrites includes directory targets that contain confirmed files.
func CheckFrozenMaterialWrites(owner *workflow.State, root string, targets []string, developer bool) error {
	frozen := owner.FrozenMaterials(developer)
	if len(frozen) == 0 {
		return nil
	}
	canonical := make([]string, len(targets))
	for i, target := range targets {
		canonical[i] = vcs.CanonicalPath(target)
	}
	return checkFrozenMaterialWrites(owner.RunID, root, frozen, canonical)
}

func checkFrozenMaterialWrites(runID, root string, frozen []workflow.IntakeArtifact, targets []string) error {
	if len(targets) == 0 {
		return nil
	}
	materials := make([]string, len(frozen))
	for i, artifact := range frozen {
		materials[i] = vcs.CanonicalPath(filepath.Join(root, filepath.FromSlash(artifact.Path)))
	}
	for _, target := range targets {
		for i, material := range materials {
			rel, err := filepath.Rel(target, material)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return &workflow.FrozenWrite{Target: target, RunID: runID, Material: frozen[i].Path, Revision: frozen[i].Revision}
			}
		}
	}
	return nil
}

func (r *Control) RecordWorkspaceWrites(writer workflow.WorkspaceWriter, paths []string) error {
	if writer.Session == "" {
		return nil
	}
	return r.workspaceWrites(writer, paths, true)
}

func (r *Control) CheckWorkspaceWrites(developer bool, paths []string) error {
	return r.workspaceWrites(workflow.WorkspaceWriter{Developer: developer}, paths, false)
}

func (r *Control) workspaceWrites(writer workflow.WorkspaceWriter, paths []string, record bool) error {
	var canonical []string
	var canonicalRoot string
	return r.mutate(Observation{}, func(work *workflow.Evaluation) error {
		owner, root, err := work.WorkspaceWriteAuthority(writer.Developer)
		if err != nil || owner == nil {
			return err
		}
		if canonical == nil {
			canonical = make([]string, len(paths))
			for i, path := range paths {
				canonical[i] = vcs.CanonicalPath(path)
			}
			if err := checkFrozenMaterialWrites(owner.RunID, owner.NativeRoot, owner.FrozenMaterials(writer.Developer), canonical); err != nil {
				return err
			}
			for _, path := range paths {
				if !filepath.IsAbs(path) {
					return fmt.Errorf("workspace write requires an absolute path")
				}
			}
			if root != "" {
				canonicalRoot = vcs.CanonicalPath(root)
			}
		}
		if record {
			return work.RecordWorkspaceWrites(writer, canonicalRoot, canonical)
		}
		return nil
	})
}
