package worker

import (
	"testing"

	"formal-gates/internal/engine/workflow"
)

func DecodeResult(input workflow.WorkerInput, eventID workflow.EventID, raw []byte, digest string) (workflow.Event, error) {
	return DecodeResultWithFacts(input, eventID, raw, digest, nil, nil)
}
func DecodeResultWithPaths(input workflow.WorkerInput, eventID workflow.EventID, raw []byte, digest string, paths []string) (workflow.Event, error) {
	return DecodeResultWithFacts(input, eventID, raw, digest, paths, nil)
}

// submissionError returns the defect that a live submission is told to correct.
func submissionError(input workflow.WorkerInput, raw []byte, paths []string, facts []LocationFact) error {
	_, err := DecodeSubmission(input, raw, paths, facts)
	return err
}

// publishedFields returns the root fields of the format published to a duty.
func publishedFields(t *testing.T, input workflow.WorkerInput) map[string]any {
	t.Helper()
	format, err := ResultSchema(input)
	if err != nil {
		t.Fatal(err)
	}
	return format["properties"].(map[string]any)
}

// itemFields returns the fields of the objects in a published list.
func itemFields(list any) map[string]any {
	return list.(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
}

// Interruption reports a duty that could not be completed.
type Interruption struct {
	InterruptionReason string `json:"interruptionReason"`
	BlockingFact       string `json:"blockingFact,omitempty"`
}

// repairBatch is a complete new unit for a repair that restores one behavior.
func repairBatch(checks ...Check) Batch {
	return Batch{
		ExecutionRequirements: []string{"WORKSPACE"}, Subtasks: []Subtask{{Description: "Restore behavior"}}, DoD: []Criterion{{Description: "Behavior restored"}},
		Deliverable: "Public behavior", PublicEntry: "Product command", Interfaces: "Command output", StateBoundary: "Project files", Risk: "Local change",
		Rollback: "Restore base", Recovery: "Resume the repair", Handoff: "Ready for checks", ContextCost: "One duty", Checks: checks,
	}
}
