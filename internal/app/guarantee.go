package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/workflow"
	"path/filepath"
)

// initialGuarantee freezes activation only at the explicit initial confirmation.
// A structured document observed later cannot create this authority.
func (files intakeFiles) initialGuarantee(root string, receipt IntakeConfirmationReceipt) (*workflow.GuaranteeActivation, error) {
	file, err := files.read(filepath.Join(root, receipt.RequirementSource))
	if err != nil {
		return nil, err
	}
	doc, err := file.document(receipt.RequirementSource)
	if err != nil {
		return nil, err
	}
	return workflow.NewGuaranteeActivation(receipt.RequirementRevision, receipt.SolutionRevision, *doc), nil
}

// materializeSliceGuarantee publishes only evidence, outside the verified VCS
// candidate.
func (f *Application) materializeSliceGuarantee(s *workflow.State) (*TerminalMaterial, error) {
	_, aborted := s.AbortDecision()
	if aborted || s.SliceChild != nil || s.ChildCreation == nil || !s.GuaranteeActive() {
		return nil, nil
	}
	if !s.FinalValidationComplete(f.definition) {
		return nil, fmt.Errorf("active slice guarantee requires complete current validation evidence")
	}
	receipts := make([]workflow.SliceReceipt, 0, len(s.Topology.Slices))
	for _, slice := range s.Topology.Slices {
		r, ok := s.SliceReceipts[s.SliceChildren[slice]]
		if !ok || r.Receipt.Status != "SLICE_READY" || !s.SliceReceiptQualified(r) {
			return nil, fmt.Errorf("active slice guarantee lacks current successful receipt %s", slice)
		}
		receipts = append(receipts, r)
	}
	value := struct {
		RunID      string                        `json:"runId"`
		Activation *workflow.GuaranteeActivation `json:"activation"`
		Receipts   []workflow.SliceReceipt       `json:"receipts"`
		Validation *workflow.Validation          `json:"validation"`
	}{s.RunID, s.RequirementGuarantee, receipts, s.Validation}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(f.stateDir, "slice-guarantee.json")
	if err = f.admission.write(func() error { return writeFileAtomic(path, data, 0600) }); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &TerminalMaterial{Path: path, Digest: hex.EncodeToString(sum[:])}, nil
}
