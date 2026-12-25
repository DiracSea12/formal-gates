package workflow

import (
	"encoding/json"
	"formal-gates/internal/engine/plan"
	"testing"
)

func TestDevelopmentCompletionRequiresExactIssuedEvidence(t *testing.T) {
	t.Parallel()
	batch := plan.DevelopmentBatch{ID: "owned", DoD: []plan.DevelopmentCriterion{{ID: "behavior", Description: "declared behavior"}}, Checks: []plan.DevelopmentCheck{{ID: "build", Command: "go build ./..."}}}
	for _, name := range []string{"exact", "extra-dod", "missing-dod", "blank-dod", "blank-handoff", "blank-summary", "unfinished"} {
		t.Run(name, func(t *testing.T) {
			evidence := &DevelopmentEvidence{Summary: "Implemented the declared behavior", Completion: &plan.DevelopmentCompletion{DoD: map[string]string{"behavior": "verified"}, Handoff: "ready"}}
			switch name {
			case "extra-dod":
				evidence.Completion.DoD["unissued"] = "verified"
			case "missing-dod":
				delete(evidence.Completion.DoD, "behavior")
			case "blank-dod":
				evidence.Completion.DoD["behavior"] = "  "
			case "blank-handoff":
				evidence.Completion.Handoff = "  "
			case "blank-summary":
				evidence.Summary = "  "
			case "unfinished":
				evidence.RemainingWork = "Implement the declared output"
			}
			before, _ := json.Marshal(evidence)
			err := ValidateDevelopmentCompletion(&batch, evidence)
			if (name == "exact") != (err == nil) {
				t.Fatalf("completion %s: %v", name, err)
			}
			after, _ := json.Marshal(evidence)
			if string(before) != string(after) {
				t.Fatal("core rewrote submitted completion")
			}
		})
	}
}

func TestStandaloneRepairCompletionKeepsItsOwnEvidenceContract(t *testing.T) {
	evidence := &DevelopmentEvidence{Summary: "Restored the original public behavior"}
	if err := ValidateDevelopmentCompletion(nil, evidence); err != nil {
		t.Fatal("standalone repair required a batch contract", err)
	}
	evidence.Completion = &plan.DevelopmentCompletion{Handoff: "Ready"}
	if err := ValidateDevelopmentCompletion(nil, evidence); err == nil {
		t.Fatal("standalone repair accepted an unissued batch completion")
	}
	if err := ValidateDevelopmentCompletion(nil, nil); err == nil {
		t.Fatal("completion accepted no actual work")
	}
}
