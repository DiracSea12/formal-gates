package panel

import "formal-gates/internal/engine/facade"

// ReviewDocument is derived from the same original review projection as the CLI.
type ReviewDocument struct {
	RunID                 string                            `json:"runId"`
	Revision              uint64                            `json:"revision"`
	Review                facade.ReviewFace                 `json:"review"`
	PendingRequirementAsk *facade.PendingRequirementAskFace `json:"pendingRequirementAsk,omitempty"`
}

func (b Backend) Reviews(runID string) (ReviewDocument, error) {
	run, err := openRun(b.Root, runID)
	if err != nil {
		return ReviewDocument{}, err
	}
	return ReviewDocument{RunID: run.RunID, Revision: run.Revision, Review: run.Review, PendingRequirementAsk: run.PendingRequirementAsk}, nil
}
