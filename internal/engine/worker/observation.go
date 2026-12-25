package worker

import (
	"fmt"
	"slices"

	"formal-gates/internal/engine/workflow"
)

type ObservationJudgments struct {
	Scopes      []ScopeJudgment  `json:"scopes"`
	GateImpacts []ImpactJudgment `json:"gateImpacts"`
}
type ScopeJudgment struct {
	Cases  []int  `json:"cases"`
	Reason string `json:"reason"`
}
type ImpactJudgment struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func assembleObservations(input *workflow.ObservationInput, judgments *ObservationJudgments) ([]workflow.OperatorObservationPayload, error) {
	if input == nil {
		return nil, fmt.Errorf("semantic worker lacks current issued duties")
	}
	scopes, impacts := []string{}, []string{}
	for _, scope := range input.Scopes {
		scopes = append(scopes, string(scope.Mode))
	}
	for _, impact := range input.GateImpacts {
		impacts = append(impacts, impact.Gate)
	}
	defects := []string{}
	for _, answer := range []struct {
		field     string
		submitted int
		issued    []string
	}{{"scopes", len(judgments.Scopes), scopes}, {"gateImpacts", len(judgments.GateImpacts), impacts}} {
		if err := followsIssued(answer.field, answer.submitted, answer.issued); err != nil {
			defects = append(defects, err.Error())
		}
	}
	if err := rejection(defects); err != nil {
		return nil, err
	}
	observations := []workflow.OperatorObservationPayload{}
	appendObservation := func(value workflow.ValidationObservation) {
		observations = append(observations, workflow.OperatorObservationPayload{Subject: input.WaveID, Validation: &value})
	}
	for index, source := range input.Scopes {
		value := judgments.Scopes[index]
		cases, err := selectIDs(entryPath("scopes", index, 0)+".cases", value.Cases, source.ApprovedCases)
		if err != nil {
			return nil, err
		}
		for _, id := range source.MustExecute {
			if !slices.Contains(cases, id) {
				cases = append(cases, id)
			}
		}
		appendObservation(workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: source.Mode, AffectedCases: cases, Reason: value.Reason})
	}
	for index, source := range input.GateImpacts {
		value := judgments.GateImpacts[index]
		appendObservation(workflow.ValidationObservation{Kind: "GATE_IMPACT", Gate: source.Gate, Decision: value.Decision, Reason: value.Reason})
	}
	return observations, nil
}
