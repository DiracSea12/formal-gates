package worker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
)

func TestIncompleteProposalRetainsParsedContractAndRejection(t *testing.T) {
	for _, scenario := range []struct{ name, proposal, cause string }{
		{"graph", `{"batches":[{"reuse":1,"dependsOn":[1]},{"reuse":2}]}`, "first → first"},
		{"omitted-unit", `{"batches":[{"reuse":1}]}`, "neither reused"},
		{"undeclared-change", `{"batches":[{"reuse":1,"risk":"changed"},{"reuse":2}]}`, "without a reason"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			input := readinessProposalInput(t, nil)
			if scenario.name == "undeclared-change" {
				input.PlanRedo = &workflow.PlanRedo{Revision: "previous", Reason: "localized material change"}
			}
			raw := []byte(`{"findings":[],"granularityReview":` + scenario.proposal + `}`)
			event, err := DecodeResultWithFacts(input, "original-result", raw, "verified-original", nil, nil)
			if err == nil || !strings.Contains(err.Error(), scenario.cause) || event.Result == nil || event.Result.InvalidReason == "" || event.Result.Review == nil || event.Result.Review.GranularityReview == nil {
				t.Fatal("incomplete proposal lost its parsed contract", err, event.Result)
			}
			if err := event.Validate(); err != nil {
				t.Fatal("retained rejected facts violate event transport", err)
			}
			plan := event.Result.Review.GranularityReview
			if plan.Batches[0].ID != "first" {
				t.Fatal("original stable identity lost")
			}
			if scenario.name == "graph" && !reflect.DeepEqual(plan.Batches[0].DependsOn, []string{"first"}) {
				t.Fatal("original dependency changed")
			}
			bytes, _ := json.Marshal(input)
			var restored workflow.WorkerInput
			if err := json.Unmarshal(bytes, &restored); err != nil {
				t.Fatal(err)
			}
			repeated, repeatedErr := DecodeResultWithFacts(restored, "original-result", raw, "verified-original", nil, nil)
			if repeatedErr == nil || repeatedErr.Error() != err.Error() || !reflect.DeepEqual(repeated, event) {
				t.Fatal("recovery changed original incomplete proposal", repeatedErr)
			}
		})
	}
}
