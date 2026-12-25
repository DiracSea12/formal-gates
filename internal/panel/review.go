package panel

import "formal-gates/internal/app"

// ReviewDocument is derived from the same original review projection as the CLI.
type ReviewDocument struct {
	RunID                 string              `json:"runId"`
	Revision              uint64              `json:"revision"`
	Review                app.ReviewFace      `json:"review"`
	PendingRequirementAsk *app.PendingAskFace `json:"pendingRequirementAsk,omitempty"`
}

func (b Backend) Reviews(runID string) (ReviewDocument, error) {
	run, err := b.openRun(b.Root, runID)
	if err != nil {
		return ReviewDocument{}, err
	}
	return ReviewDocument{RunID: run.RunID, Revision: run.Revision, Review: run.Review, PendingRequirementAsk: run.PendingRequirementAsk}, nil
}
