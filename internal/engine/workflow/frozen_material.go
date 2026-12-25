package workflow

import (
	"fmt"
	"path/filepath"
	"slices"

	"formal-gates/internal/settings"
)

// RequirementChangePath is how an active run's confirmed material changes.
const RequirementChangePath = "确需修改时，先由用户明确提出，用 workflow_next 准备 REQUEST_REQUIREMENT_CHANGE 并用 confirm_conversation 提交，再按 drive 返回的 REVISE 工作项修改该文件并交回"

// FrozenWrite identifies the target a program write guard rejected and the
// confirmed material that owns the protection.
type FrozenWrite struct {
	Target   string `json:"target"`
	RunID    string `json:"runId"`
	Material string `json:"material"`
	Revision string `json:"revision"`
}

func (w *FrozenWrite) Error() string {
	return fmt.Sprintf("FROZEN_MATERIAL: %s 是 run %s 受理时冻结的确认材料（冻结版本 %.12s），没有需求修订待办时不能改动；%s；与本 run 无关的记录请写入未冻结的文件", w.Material, w.RunID, w.Revision, RequirementChangePath)
}

// DevelopmentOutputs lists the files the accepted plans have development write.
// A file handed to development stays its output when a later plan drops it.
func (s *State) DevelopmentOutputs() []string {
	if s.AcceptedPlan == nil {
		return nil
	}
	var outputs []string
	for _, contract := range s.AcceptedPlan.Contracts {
		for _, batch := range contract.Proposal.Batches {
			outputs = append(outputs, batch.Artifacts...)
		}
	}
	return outputs
}

// DevelopmentMaterialPaths projects development-owned files whose intake copies remain evidence.
func (s *State) DevelopmentMaterialPaths(receipt *IntakeConfirmationReceipt) map[string]bool {
	outputs := s.DevelopmentOutputs()
	paths := map[string]bool{}
	for _, artifact := range receipt.Artifacts {
		if artifact.Referenced && slices.ContainsFunc(outputs, func(path string) bool {
			path = filepath.FromSlash(path)
			match, err := filepath.Rel(filepath.FromSlash(artifact.Path), path)
			return filepath.IsLocal(path) && err == nil && match == "."
		}) {
			paths[artifact.Path] = true
		}
	}
	return paths
}

// FrozenMaterials projects the live paths protected from this writer.
func (s *State) FrozenMaterials(developer bool) []IntakeArtifact {
	receipt := s.CurrentIntakeConfirmation()
	if s.Phase == PhaseTerminal || s.SliceChild != nil || receipt == nil || s.RequirementBarrierActive() {
		return nil
	}
	var development map[string]bool
	if developer {
		development = s.DevelopmentMaterialPaths(receipt)
	}
	var frozen []IntakeArtifact
	for _, artifact := range receipt.Artifacts {
		if !settings.RuntimePath(artifact.Path) && !development[artifact.Path] {
			frozen = append(frozen, artifact)
		}
	}
	return frozen
}
