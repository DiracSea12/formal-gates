package worker

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func TestDevelopmentResultOwnsOnlyIssuedBatchEvidence(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.development.batch.v6", Provider: "host", Pending: workflow.PendingAction{ActionID: "edit"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "command", DoD: []plan.DevelopmentCriterion{{ID: "behavior", Description: "Public behavior"}}}}}}
	raw := []byte(`{"summary":"Implemented public behavior","completion":{"dod":["Public behavior implemented"],"handoff":"Ready for program checks"}}`)
	for _, resumed := range []bool{false, true} {
		if resumed {
			input.Validation.Development.Result = &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Validation: &workflow.ValidationResult{Development: &workflow.DevelopmentEvidence{Paths: []string{"library.txt"}, RemainingWork: "Implement the public command"}}}, Digest: "accepted-progress"}
		}
		original, err := DecodeResultWithPaths(input, "result", raw, "original-output", []string{"command.txt"})
		if err != nil {
			t.Fatal(err)
		}
		stored, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		var recovered workflow.WorkerInput
		if err := json.Unmarshal(stored, &recovered); err != nil {
			t.Fatal(err)
		}
		replay, err := DecodeResultWithPaths(recovered, "result", raw, "original-output", []string{"command.txt"})
		if err != nil || !reflect.DeepEqual(original, replay) {
			t.Fatalf("recovery changed original acceptance: %v", err)
		}
		result := original.Result
		development := result.Validation.Development
		if result.ActionID != input.Pending.ActionID || result.PayloadDigest != "original-output" || development.Completion.DoD["behavior"] != "Public behavior implemented" || len(development.AffectedCases) != 0 {
			t.Fatalf("issued batch or original source changed: %+v", result)
		}
		if resumed && (result.SourceResult != "accepted-progress" || !reflect.DeepEqual(development.Paths, []string{"command.txt", "library.txt"})) {
			t.Fatal("continuation lost original source or delivered paths")
		}
		mixed := append(append([]byte{}, raw[:len(raw)-1]...), []byte(`,"affectedCases":[1,2,3]}`)...)
		if _, err := DecodeResultWithPaths(recovered, "invalid", mixed, "original-invalid-output", []string{}); err == nil || !strings.Contains(err.Error(), "affectedCases：这里没有这个字段") {
			t.Fatalf("development accepted repair-only evidence: %v", err)
		}
	}
}

func TestRepairAffectedCasesUseOriginalContractChoices(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.v7", Provider: "host", Pending: workflow.PendingAction{ActionID: "repair"}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}, Contract: &qa.CoverageContract{Manifests: []qa.AcceptanceManifest{{Cases: []qa.AcceptanceCase{{CaseID: "first"}, {CaseID: "second"}}}, {Cases: []qa.AcceptanceCase{{CaseID: "first"}, {CaseID: "third"}}}}}}}
	raw := []byte(`{"summary":"Repaired public behavior","affectedCases":[3,1]}`)
	stored, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var recovered workflow.WorkerInput
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	original, err := DecodeResultWithPaths(input, "result", raw, "original-output", []string{"command.txt"})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := DecodeResultWithPaths(recovered, "result", raw, "original-output", []string{"command.txt"})
	if err != nil || !reflect.DeepEqual(original, replay) || !reflect.DeepEqual(original.Result.Validation.Development.AffectedCases, []string{"third", "first"}) {
		t.Fatalf("repair impact or original recovery acceptance changed: %v %+v", err, replay)
	}
	for _, invalid := range []string{`{"summary":"Repaired","affectedCases":[4]}`, `{"summary":"Repaired","affectedCases":[1,1]}`} {
		if _, err := DecodeResultWithPaths(input, "invalid", []byte(invalid), "invalid-output", []string{}); err == nil {
			t.Fatalf("repair admitted an unissued or repeated choice: %s", invalid)
		}
	}
	input.Validation.Contract = nil
	if _, err := DecodeResultWithPaths(input, "invalid", []byte(`{"summary":"Repaired","affectedCases":[1]}`), "invalid-output", []string{}); err == nil || !strings.Contains(err.Error(), "affectedCases：这里没有这个字段") {
		t.Fatalf("repair accepted evidence outside its duties: %v", err)
	}
	if _, err := DecodeResultWithPaths(input, "result", []byte(`{"summary":"Repaired"}`), "original-output", []string{}); err != nil {
		t.Fatal(err)
	}
}

func TestCompletedRepairPlanUsesNativeArtifactsAndApprovedChecks(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.v7", Provider: "host", Pending: workflow.PendingAction{ActionID: "repair"}, ApprovedChecks: []plan.DevelopmentCheck{{ID: "build", Purpose: plan.CheckFullBuild, Command: "project-build"}, {ID: "tests", Purpose: plan.CheckFullTests, Command: "project-tests"}, {ID: "local", Command: "local-oracle"}}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
	input.RepairChecks = input.ApprovedChecks[:2]
	value := Repair{Summary: "Repaired the original behavior", Completion: &Completion{DoD: []string{"Behavior restored"}, Handoff: "Ready for program checks"}, GranularityReview: &Granularity{Reason: "One cohesive repair", VerificationTier: "FINAL", Batches: []Batch{repairBatch(Check{Reuse: 3}, Check{Command: "go env GOMOD"})}}}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"language/source.ext"}
	if err := submissionError(input, raw, paths, nil); err != nil {
		t.Fatal("completed repair could not submit its native artifacts", err)
	}
	value.Completion.Handoff = "  "
	invalidEvidence, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := submissionError(input, invalidEvidence, paths, nil); err == nil || !strings.Contains(err.Error(), "handoff") {
		t.Fatal("completed repair published blank evidence", err)
	}
	value.Completion.Handoff = "Ready for program checks"
	value.GranularityReview.Batches[0].Checks[1].Command = "formal-gates-unavailable-repair-check"
	unavailable, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeResultWithFacts(input, "unavailable", unavailable, "unavailable-output", paths, nil)
	if err != nil || decoded.Result.Validation.GranularityReview.Batches[0].Checks[3].Command != "formal-gates-unavailable-repair-check" {
		t.Fatal("repair decoder did not preserve the call for protocol admission", err)
	}
	value.GranularityReview.Batches[0].Checks[1].Command = "go env GOMOD"
	original, err := DecodeResultWithFacts(input, "result", raw, "verified-source", paths, nil)
	if err != nil {
		t.Fatal(err)
	}
	batch := original.Result.Validation.GranularityReview.Batches[0]
	if !reflect.DeepEqual(batch.Artifacts, paths) || !reflect.DeepEqual(batch.Checks[:3], input.ApprovedChecks) || batch.Checks[3].Command != "go env GOMOD" || batch.Checks[3].Purpose != "" {
		t.Fatalf("native artifacts or approved command identities were changed: %+v", batch)
	}
	stored, _ := json.Marshal(input)
	var recovered workflow.WorkerInput
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	replay, err := DecodeResultWithFacts(recovered, "result", raw, "verified-source", paths, nil)
	if err != nil || !reflect.DeepEqual(original, replay) {
		t.Fatalf("recovery changed original repair facts: %v", err)
	}
	input.ApprovedChecks = append(input.ApprovedChecks, plan.DevelopmentCheck{ID: "independent:local", Command: "independent-local-oracle"})
	value.GranularityReview.Batches[0].Checks = []Check{{Reuse: 3}, {Reuse: 4}}
	selected, _ := json.Marshal(value)
	joined, err := DecodeResultWithFacts(input, "joined", selected, "verified-source", paths, nil)
	if err != nil || !reflect.DeepEqual(joined.Result.Validation.GranularityReview.Batches[0].Checks, input.ApprovedChecks) {
		t.Fatalf("single repair lost independent original local checks: %v", err)
	}
	value.GranularityReview.Batches[0].Checks = []Check{{Reuse: 3}, {Command: "go env GOMOD"}}
	for _, field := range []string{"artifacts", "newArtifacts"} {
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		body["granularityReview"].(map[string]any)["batches"].([]any)[0].(map[string]any)[field] = []any{}
		mixed, _ := json.Marshal(body)
		if _, err := DecodeResultWithFacts(input, "invalid", mixed, "verified-source", paths, nil); err == nil {
			t.Fatalf("completed repair accepted an artifact declaration: %s", field)
		}
	}
	value.GranularityReview.Batches[0].Checks = []Check{{Command: "project-build", Purpose: plan.CheckFullBuild}}
	raw, _ = json.Marshal(value)
	if _, err := DecodeResultWithFacts(input, "invalid", raw, "verified-source", paths, nil); err == nil {
		t.Fatal("copied approved command was accepted as original authorship")
	}
}

func TestDevelopmentResultRejectsExecutionClaims(t *testing.T) {
	batch := plan.DevelopmentBatch{ID: "command", DoD: []plan.DevelopmentCriterion{{ID: "behavior", Description: "Public behavior"}}, Checks: []plan.DevelopmentCheck{{ID: "actual", Command: "false"}}}
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: role, Provider: "host", Pending: workflow.PendingAction{ActionID: "edit"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: batch}}}
		for _, claim := range []string{"none", "build", "tests", "checks", "caseRuns"} {
			development := map[string]any{"summary": "Implemented public behavior", "completion": map[string]any{"dod": []string{"Public behavior implemented"}, "handoff": "Ready for program checks"}}
			if claim == "checks" {
				development["completion"].(map[string]any)[claim] = map[string]string{"actual": "passed"}
			} else if claim != "none" {
				development[claim] = []string{"passed"}
			}
			raw, err := json.Marshal(development)
			if err != nil {
				t.Fatal(err)
			}
			event, err := DecodeResultWithPaths(input, "result", raw, "sha256:original", []string{})
			if claim == "none" {
				if err != nil || event.Result.Validation.Development.Completion.DoD["behavior"] != "Public behavior implemented" || event.Result.Validation.Binding != input.Validation.Binding {
					t.Fatalf("semantic DoD/handoff/binding was lost %v %#v", err, event)
				}
			} else if err == nil {
				t.Fatalf("model %s claim was admitted for %s", claim, role)
			}
		}
	}
}

func TestRepairComparisonDerivesExecutionFactsAndStatus(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.verify.v2", Provider: "host", Pending: workflow.PendingAction{ActionID: "compare"}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{FinalCandidate: &qa.ValidationCandidate{Identity: "exact-source"}, VerificationPaths: []string{"app.txt"}, VerificationCases: []string{"case-a", "case-b"}}, Contract: &qa.CoverageContract{Manifests: []qa.AcceptanceManifest{{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}, Cases: []qa.AcceptanceCase{{CaseID: "case-a"}, {CaseID: "case-b"}}}}}}}
	for _, id := range input.Validation.Repair.VerificationCases {
		input.Validation.ExecutionFacts = append(input.Validation.ExecutionFacts, workflow.ExecutionFact{CaseID: id, Operations: []workflow.ExecutionOperationFact{{ActionID: "operation:" + id, Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case:" + id, Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"fixture-tool", id}}}}, Evidence: workflow.CheckEvidence{StdoutText: id, Tool: "fixture-tool", Environment: "fixture-environment"}}}})
	}
	slices.Reverse(input.Validation.ExecutionFacts)
	rawInput, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var restored workflow.WorkerInput
	if err := json.Unmarshal(rawInput, &restored); err != nil {
		t.Fatal(err)
	}
	_, sections := contextBytes(t, restored)
	for i, id := range restored.Validation.Repair.VerificationCases {
		fact := sections["facts"][i].(map[string]any)
		operations := fact["operations"].([]any)
		stream := operations[0].(map[string]any)["evidence"].(map[string]any)["stdoutText"].(map[string]any)
		if stream["entry"] != i+1 || stream["record"] != 1 ||
			sections[stream["section"].(string)][i].(ContextStreams)[1] != id {
			t.Fatal("comparison context did not follow the approved case numbers")
		}
	}
	for _, scenario := range []string{"all-pass", "case-fail", "status-claim", "missing-case", "incomplete-object"} {
		t.Run(scenario, func(t *testing.T) {
			records := []Observation{{Case: 1, Result: qa.ExecutedPass, Comparison: "output matches case-a"}, {Case: 2, Result: qa.ExecutedPass, Comparison: "output matches case-b"}}
			switch scenario {
			case "case-fail":
				records[1] = Observation{Case: 2, Result: qa.ExecutedFail, Comparison: "actual output differs from oracle"}
			case "missing-case":
				records = records[:1]
			case "incomplete-object":
				records[1] = Observation{Case: 2, Comparison: "comparison is unfinished"}
			}
			value := Execution{Records: records}

			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "status-claim" {
				raw = append(raw[:len(raw)-1], []byte(`,"status":"PASS"}`)...)
			}
			event, err := DecodeResultWithPaths(restored, "result", raw, "sha256:semantic", []string{})
			validationErr := submissionError(restored, raw, nil, nil)
			if scenario == "status-claim" || scenario == "missing-case" || scenario == "incomplete-object" {
				if err == nil || validationErr == nil || err.Error() != validationErr.Error() {
					t.Fatalf("publication and result decoding must reject the same repair comparison: %v, %v", validationErr, err)
				}
				return
			}
			if validationErr != nil {
				t.Fatal(validationErr)
			}
			expected := workflow.OutcomePass
			if scenario == "case-fail" {
				expected = workflow.OutcomeFail
			}
			if err != nil || event.Result.Validation.Status != expected || len(event.Result.Validation.Development.CaseRuns) != 2 {
				t.Fatalf("comparison projection lost semantic/factual values: %v %+v", err, event)
			}
			for i, id := range restored.Validation.Repair.VerificationCases {
				fact := restored.Validation.ExecutionFacts[len(records)-i-1]
				procedure, observation, err := fact.Render()
				if err != nil {
					t.Fatal(err)
				}
				row := event.Result.Validation.Development.CaseRuns[i]
				if row.CaseID != id || row.Procedure != procedure || row.Observation != observation ||
					row.Result != records[i].Result || row.Comparison != records[i].Comparison {
					t.Fatal("persisted verification case no longer joins its original fact and comparison")
				}
			}
		})
	}
}

func TestDeveloperSuppliesOnlyUnfinishedVerificationGoals(t *testing.T) {
	batch := plan.DevelopmentBatch{ID: "command", DoD: []plan.DevelopmentCriterion{{ID: "command", Description: "Prepare the project command"}}, Checks: []plan.DevelopmentCheck{
		{ID: "edit", Purpose: plan.CheckEdit, Command: "original-format"},
		{ID: "build", Purpose: plan.CheckFullBuild, Goal: "Build every production input"},
		{ID: "tests", Purpose: plan.CheckFullTests, Goal: "Run the complete project suite"},
	}}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.development.batch.v6", Provider: "host", Pending: workflow.PendingAction{ActionID: "edit"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: batch}}}
	const completion = `,"completion":{"dod":["Project command is implemented"],"handoff":"Ready for project verification"}`
	partial, err := DecodeResultWithPaths(input, "progress", []byte(`{"summary":"Prepared project source","remainingWork":"Prepare the complete test calls"}`), "progress-output", []string{"app.ext"})
	if err != nil || len(partial.Result.Validation.Development.Commands) != 0 {
		t.Fatalf("unfinished goals invented command slots: %v", err)
	}
	input.Validation.Development.Result = &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Validation: partial.Result.Validation}, Digest: "progress"}
	if _, err := DecodeResultWithPaths(input, "missing-calls", []byte(`{"summary":"Completed without calls"`+completion+`}`), "missing-calls-output", []string{"app.ext"}); err == nil {
		t.Fatal("partial source completed without preparing its calls")
	}
	continued, err := DecodeResultWithPaths(input, "more-progress", []byte(`{"summary":"Prepared test source","remainingWork":"Prepare the complete test calls"}`), "more-progress-output", []string{"tests.ext"})
	if err != nil || len(continued.Result.Validation.Development.Commands) != 0 {
		t.Fatalf("continuation invented command slots: %v", err)
	}
	input.Validation.Development.Result = nil
	facts := []LocationFact{{Kind: "read", Content: []byte("go build -o '原文'\r\n")}}
	for _, raw := range []string{
		`{"summary":"Copied","commands":[{"read":1,"from":1,"to":1},"project-tests"]` + completion + `}`,
		`{"summary":"Copied","commands":[{"read":1,"from":1,"to":1,"fromColumn":1,"toColumn":4},"project-tests"]` + completion + `}`,
		`{"summary":"Copied","commands":[{"parts":[{"read":1,"from":1,"to":1}]},"project-tests"]` + completion + `}`,
	} {
		if _, err := DecodeResultWithFacts(input, "copied", []byte(raw), "copied-output", []string{"app.ext"}, facts); err == nil {
			t.Fatal("developer selected command bytes through mechanical source fields")
		}
	}
	raw := []byte(`{"summary":"Implemented","commands":["go build -o '原文'\r\n","go test ./..."]` + completion + `}`)
	event, err := DecodeResultWithFacts(input, "result", raw, "native-output", []string{"app.ext"}, facts)
	if err != nil {
		t.Fatal(err)
	}
	expected := []string{"go build -o '原文'\r\n", "go test ./..."}
	if !reflect.DeepEqual(event.Result.Validation.Development.Commands, expected) {
		t.Fatal("prepared command bytes or goal order changed")
	}
	original := workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: input.Pending.ActionID, Validation: event.Result.Validation}, Digest: "accepted"}
	input.Validation.Development.Result = &original
	input.Validation.Development.Checks = []*workflow.CheckEvidence{{ParametersDigest: "edit", ExitCode: 0}, {ParametersDigest: "build", ExitCode: 0}, {ParametersDigest: "tests", ExitCode: 127}}
	correctedResult := []byte(`{"summary":"Prepared the missing test call","commands":["go test -count=1 ./..."]` + completion + `}`)
	corrected, err := DecodeResultWithFacts(input, "corrected", correctedResult, "corrected-output", []string{"tests.ext"}, facts)
	if err != nil || !reflect.DeepEqual(corrected.Result.Validation.Development.Commands, []string{expected[0], "go test -count=1 ./..."}) {
		t.Fatalf("failed call cannot be corrected without rewriting passed calls: %v", err)
	}
	carried, err := DecodeResultWithFacts(input, "carried", []byte(`{"summary":"Continued implementation"`+completion+`}`), "continued-output", []string{"app.ext"}, facts)
	if err != nil || !reflect.DeepEqual(carried.Result.Validation.Development.Commands, expected) {
		t.Fatalf("original calls require model repetition: %v", err)
	}
	stored, _ := json.Marshal(input)
	var reopened workflow.WorkerInput
	if err := json.Unmarshal(stored, &reopened); err != nil {
		t.Fatal(err)
	}
	replay, err := DecodeResultWithFacts(reopened, "corrected", correctedResult, "corrected-output", []string{"tests.ext"}, facts)
	if err != nil || !reflect.DeepEqual(replay, corrected) {
		t.Fatalf("normal and recovered command binding diverged: %v", err)
	}
	if _, err := DecodeResultWithFacts(input, "invalid", []byte(`{"summary":"Wrong","commands":["replace-build","replace-tests"]`+completion+`}`), "wrong-output", []string{"app.ext"}, facts); err == nil {
		t.Fatal("passed check could be overwritten")
	}
	input.Validation.Development.Checks[2].ExitCode = 0
	if err := submissionError(input, []byte(`{"summary":"Repeated","commands":["go test ./..."]`+completion+`}`), []string{"app.ext"}, facts); err == nil || !strings.Contains(err.Error(), "commands：这里没有这个字段") {
		t.Fatal("finished goals still take command authorship", err)
	}
	input.Validation.Development.Checks[1] = nil
	gap, err := DecodeResultWithFacts(input, "shared", []byte(`{"summary":"Prepared the unexecuted build","commands":["go build -trimpath ./..."]`+completion+`}`), "shared-output", []string{"app.ext"}, facts)
	if err != nil || !reflect.DeepEqual(gap.Result.Validation.Development.Commands, []string{"go build -trimpath ./...", expected[1]}) {
		t.Fatal("later shared receipt locked an earlier unexecuted call", err)
	}
}

func TestDevelopmentPreparesEditCallsBeforeWriting(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.development.batch.v6", Provider: "host", Pending: workflow.PendingAction{ActionID: "development", AttemptID: "original-attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "Implement the confirmed command"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "command", Checks: []plan.DevelopmentCheck{
		{ID: "edit", Purpose: plan.CheckEdit, Goal: "Check the declared source after every edit"},
		{ID: "build", Purpose: plan.CheckFullBuild, Goal: "Build the complete command"},
		{ID: "tests", Purpose: plan.CheckFullTests, Goal: "Test the complete command"},
	}}}}}
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "development-worker"}}}
	initial, err := renderFixture(input, catalog)
	if err != nil || !initial.ReadOnly {
		t.Fatal("unprepared EDIT call offered production write capability", err)
	}
	if _, err := DecodeResultWithPaths(input, "premature", []byte(`{"summary":"Implemented","commands":["go vet ./...","go build ./...","go test ./..."],"completion":{"dod":[],"handoff":"done"}}`), "premature-source", nil); err == nil {
		t.Fatal("preparation accepted premature implementation completion")
	}
	originalPending := input.Pending
	invalid := []byte(`{"summary":"Prepare calls","remainingWork":"Implement the command","commands":["formal-gates-unavailable-verification-call","go build ./...","go test ./..."]}`)
	decoded, err := DecodeResultWithPaths(input, "unavailable", invalid, "unavailable-source", []string{})
	if err != nil || decoded.Result.Validation.Development.Commands[0] != "formal-gates-unavailable-verification-call" || input.Pending != originalPending {
		t.Fatal("decoder did not preserve the call for protocol admission", err)
	}
	prepared, err := DecodeResultWithPaths(input, "prepared", []byte(`{"summary":"Prepared declared calls","remainingWork":"Implement the command","commands":["go vet ./...","go build ./...","go test ./..."]}`), "prepared-source", []string{})
	if err != nil || prepared.Result.Validation.Status != "CONTINUE" || prepared.Result.Validation.Development.Completion != nil {
		t.Fatal("command preparation invented implementation completion", err)
	}
	input.Validation.Development.Result = &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: prepared.Result.ActionID, Outcome: prepared.Result.Outcome, Validation: prepared.Result.Validation}, Digest: "accepted-preparation"}
	continued, err := renderFixture(input, catalog)
	if err != nil || continued.ReadOnly || continued.Input.Pending != initial.Input.Pending {
		t.Fatal("prepared calls did not reopen the same issued development action", err)
	}
	carried, err := DecodeResultWithPaths(input, "continued", []byte(`{"summary":"Continue the original implementation","remainingWork":"Complete the command"}`), "continued-source", []string{})
	if err != nil || carried.Result.SourceResult != "accepted-preparation" || !reflect.DeepEqual(carried.Result.Validation.Development.Commands, prepared.Result.Validation.Development.Commands) {
		t.Fatal("continuation lost the accepted preparation owner", err)
	}
	stored, _ := json.Marshal(input)
	var reopened workflow.WorkerInput
	if err := json.Unmarshal(stored, &reopened); err != nil {
		t.Fatal(err)
	}
	recovered, err := renderFixture(reopened, catalog)
	originalBody, originalErr := json.Marshal(continued)
	recoveredBody, recoveredErr := json.Marshal(recovered)
	if err != nil || originalErr != nil || recoveredErr != nil || string(originalBody) != string(recoveredBody) {
		t.Fatal("recovery changed prepared-call ownership or write capability", err)
	}
}
