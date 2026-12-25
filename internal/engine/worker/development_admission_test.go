package worker

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

func TestDevelopmentSemanticAdmissionUsesIssuedEvidence(t *testing.T) {
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(handler, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: handler, Provider: "host", Pending: workflow.PendingAction{ActionID: "original-action"}, RequirementPoints: []requirement.Point{{ID: "behavior"}}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "command", DoD: []plan.DevelopmentCriterion{{ID: "output"}}, RequirementPoints: []string{"behavior"}}}, Repair: &workflow.RepairInput{}}}
			before, _ := json.Marshal(input)
			for _, test := range []struct {
				name string
				raw  string
				pass bool
			}{
				{"complete", `{"summary":"Implemented the public command","completion":{"dod":["The command produced the required output"],"handoff":"Ready for approved checks","requirements":["The original required behavior is implemented"]}}`, true},
				{"continue", `{"summary":"Inspected the command","remainingWork":"Implement the required output"}`, true},
				{"inability", `{"interruptionReason":"The issued source is unavailable"}`, true},
				{"missing-completion", `{"summary":"Prepared the command; not submitting a completion candidate"}`, false},
				{"null-completion", `{"summary":"Implemented","completion":null}`, false},
				{"missing-dod", `{"summary":"Implemented","completion":{"handoff":"Ready","requirements":["Implemented"]}}`, false},
				{"extra-dod", `{"summary":"Implemented","completion":{"dod":["Implemented","Unissued"],"handoff":"Ready","requirements":["Implemented"]}}`, false},
				{"blank-dod", `{"summary":"Implemented","completion":{"dod":["  "],"handoff":"Ready","requirements":["Implemented"]}}`, false},
				{"blank-handoff", `{"summary":"Implemented","completion":{"dod":["Implemented"],"handoff":"  ","requirements":["Implemented"]}}`, false},
				{"missing-point", `{"summary":"Implemented","completion":{"dod":["Implemented"],"handoff":"Ready"}}`, false},
				{"blank-point", `{"summary":"Implemented","completion":{"dod":["Implemented"],"handoff":"Ready","requirements":["  "]}}`, false},
				{"blank-summary", `{"summary":"  ","completion":{"dod":["Implemented"],"handoff":"Ready","requirements":["Implemented"]}}`, false},
				{"blank-remaining-work", `{"summary":"Inspected","remainingWork":"  "}`, false},
			} {
				t.Run(test.name, func(t *testing.T) {
					err := submissionError(input, []byte(test.raw), []string{"command.go"}, nil)
					if (err == nil) != test.pass {
						t.Fatalf("prepublication semantic result: %v", err)
					}
					_, err = DecodeResultWithFacts(input, "original-result", []byte(test.raw), "verified-source", []string{"command.go"}, nil)
					if (err == nil) != test.pass {
						t.Fatalf("decoded semantic result disagrees with prepublication: %v", err)
					}
					after, _ := json.Marshal(input)
					if !bytes.Equal(before, after) {
						t.Fatal("semantic validation rewrote its original input")
					}
				})
			}
		})
	}
}

func TestDevelopmentRejectionNamesEveryMissingPartOfTheChosenDelivery(t *testing.T) {
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: handler, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "command"}}, Repair: &workflow.RepairInput{}}}
		for raw, missing := range map[string][]string{
			`{"completion":{"dod":[]}}`:       {"summary：缺少。", "completion.handoff：缺少。"},
			`{"remainingWork":"The command"}`: {"summary：缺少。"},
			`{}`:                              {"summary：缺少。", "completion：缺少。"},
		} {
			err := submissionError(input, []byte(raw), nil, nil)
			if err == nil {
				t.Fatalf("%s accepted an incomplete delivery %s", handler, raw)
			}
			for _, defect := range missing {
				if !strings.Contains(err.Error(), defect) {
					t.Fatalf("%s rejection of %s omits %s: %v", handler, raw, defect, err)
				}
			}
		}
	}
}
