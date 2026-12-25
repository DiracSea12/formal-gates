package definition

import (
	"encoding/json"
	"testing"
)

func TestAgentArtifactUsesBusinessAttemptPolicy(t *testing.T) {
	cd, err := Compile(Workflow(), WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	data, err := Encode(cd)
	if err != nil {
		t.Fatal(err)
	}
	var artifact struct {
		Steps []struct {
			Kind    string
			Payload map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &artifact); err != nil {
		t.Fatal(err)
	}
	for _, step := range artifact.Steps {
		if step.Kind == "AGENT" {
			if _, exists := step.Payload["retry"]; exists {
				t.Fatal("agent artifact declares retry instead of using BusinessAttemptLimit")
			}
		}
	}
}
