package cli

import (
	"encoding/json"

	"formal-gates/internal/engine/workflow"
)

// workflowHostFacts is what a host script or host program acts on after a
// workflow call. What the conversation reads is the reply's text.
type workflowHostFacts struct {
	// Runs names the runs this reply answers, each with its child runs.
	Runs               map[string][]string                   `json:"runs,omitempty"`
	Operations         []workflowHostOperation               `json:"operations,omitempty"`
	Acceptance         string                                `json:"acceptance,omitempty"`
	Binding            *workflow.ExecutionObservationBinding `json:"binding,omitempty"`
	NativeContinuation *workflowNativeContinuation           `json:"nativeContinuation,omitempty"`
	FeedbackDeliveries []workflowFeedbackDelivery            `json:"feedbackDeliveries,omitempty"`
	// Answers are the parts of the text that say what the user decided. They
	// are told once, so a script that shows only the latest text adds them.
	Answers []string `json:"answers,omitempty"`
}

// workflowHostOperation carries the part of the native request a script uses;
// the request itself stays with the execution.
type workflowHostOperation struct {
	workflow.ExecutionOperation
	Request workflowHostRequest `json:"request"`
}

type workflowHostRequest struct {
	Prompt         string `json:"prompt,omitempty"`
	NativeCommands bool   `json:"nativeCommands,omitempty"`
	Engine         struct {
		Root string `json:"root"`
	} `json:"engine"`
}

// workflowFeedbackDelivery is text the host shows beside the reply, with the
// sources that identify it.
type workflowFeedbackDelivery struct {
	Feedback           string              `json:"feedback"`
	FeedbackSources    []map[string]string `json:"feedbackSources"`
	ConfirmationMarker string              `json:"confirmationMarker,omitempty"`
	ResumeRunID        string              `json:"resumeRunId,omitempty"`
}

func workflowHostOperations(operations []workflow.ExecutionOperation) ([]workflowHostOperation, error) {
	issued := make([]workflowHostOperation, 0, len(operations))
	for _, operation := range operations {
		entry := workflowHostOperation{ExecutionOperation: operation}
		if len(operation.Request) != 0 {
			if err := json.Unmarshal(operation.Request, &entry.Request); err != nil {
				return nil, err
			}
		}
		issued = append(issued, entry)
	}
	return issued, nil
}
