package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func observationWorkerInput() workflow.WorkerInput {
	return workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Provider: "host", Handler: "engine.validation.observation.v3", Pending: workflow.PendingAction{ActionID: "semantic", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}, Validation: &workflow.ValidationInput{Observation: &workflow.ObservationInput{WaveID: "wave", Candidate: qa.ValidationCandidate{Identity: "candidate"}, Scopes: []workflow.ObservationScope{{Mode: qa.ReviewBlackbox, ApprovedCases: []string{"broken", "stable"}, MustExecute: []string{"broken"}}}, GateImpacts: []workflow.ObservationGateImpact{{Gate: "quality"}}}}}
}

func TestObservationJudgmentAssemblesOrderedIssuedIdentities(t *testing.T) {
	input := observationWorkerInput()
	published := publishedFields(t, input)
	if published["findings"] != nil {
		t.Fatal("the worker is still asked to judge findings")
	}
	for _, name := range []string{"scopes", "gateImpacts"} {
		item := itemFields(published[name])
		for _, mechanical := range []string{"findingId", "kind", "mode", "gate", "subject", "supersedes", "acceptedRevision", "problemId", "status"} {
			if item[mechanical] != nil {
				t.Fatalf("model still copies %s", mechanical)
			}
		}
	}
	value := ObservationJudgments{Scopes: []ScopeJudgment{{Cases: []int{1}, Reason: "changed input behavior"}}, GateImpacts: []ImpactJudgment{{Decision: "RERUN", Reason: "implementation changes this gate range"}}}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	original := string(raw)
	event, err := DecodeResultWithPaths(input, "result", raw, "actual-native-output", []string{})
	if err != nil {
		t.Fatal(err)
	}
	observations := event.Result.Validation.Observations
	if len(observations) != 2 || event.Result.Outcome != workflow.OutcomePass || event.Result.Validation.Status != "PASS" || event.Result.PayloadDigest != "actual-native-output" || string(raw) != original {
		t.Fatal("semantic/raw output was not retained")
	}
	if observations[0].Validation.Kind != "EXECUTION_SCOPE" || observations[0].Validation.Mode != qa.ReviewBlackbox || observations[1].Validation.Kind != "GATE_IMPACT" || observations[1].Validation.Gate != "quality" {
		t.Fatal("semantic worker copied/selects fixed duties")
	}
	value.Scopes = nil
	raw, _ = json.Marshal(value)
	if _, err := DecodeResultWithPaths(input, "missing", raw, "raw", []string{}); err == nil {
		t.Fatal("omitted duty admitted")
	}
	if _, err := DecodeResultWithPaths(input, "copied", []byte(`{"scopes":[],"gateImpacts":[],"kind":"ADJUDICATE"}`), "raw", []string{}); err == nil {
		t.Fatal("copied observation kind admitted")
	}
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "validation-observation", Content: "Judge actual evidence"}}}
	material, err := renderFixture(input, catalog)
	if err != nil || !material.ReadOnly || len(material.Prompts.Actions) != 1 || material.Prompts.Actions[0].Content != "Judge actual evidence" {
		t.Fatalf("material lost duty/permission contract: %v", err)
	}
}

// The engine records these judgments as submitted, so their values are checked
// here, all in one reply.
func TestObservationNamesEveryValueItsDutyDoesNotAllow(t *testing.T) {
	input := observationWorkerInput()
	body := `{"scopes":[{"cases":[],"reason":" "}],"gateImpacts":[{"decision":"PASS","reason":" "}]}`
	_, err := DecodeResultWithPaths(input, "result", []byte(body), "raw", []string{})
	if err == nil {
		t.Fatal("values outside the duty were admitted")
	}
	for _, place := range []string{"scopes 第 1 项.reason：不能为空", `gateImpacts 第 1 项.decision：不能填 "PASS"`, "gateImpacts 第 1 项.reason：不能为空"} {
		if !strings.Contains(err.Error(), place) {
			t.Errorf("the refusal does not name %q: %v", place, err)
		}
	}
}
