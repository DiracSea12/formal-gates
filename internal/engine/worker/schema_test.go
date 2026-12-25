package worker

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func TestResultFormatPublishesOnlyTheFieldsOfItsDuty(t *testing.T) {
	duties := map[string][]string{
		"engine.development.batch.v6": {"summary", "completion", "commands", "remainingWork"}, "engine.repair.v7": {"summary", "completion", "granularityReview", "requirements", "affectedCases", "remainingWork"}, "engine.merge.resolve.v3": {"summary"}, "engine.qa.design.v6": {"cases", "coverage", "sharedSteps", "replace", "removeCases", "removeSharedSteps", "checkpoint", "answers"}, "engine.qa.review.rationale.v2": {"sourceDecisions", "pointDecisions", "caseDecisions", "sharedStepDecisions"}, "engine.qa.execution.v4": {"commands", "records", "findings", "commandIssues"}, "engine.gate.v3": {"findings", "requirements"},
	}
	for handler, names := range duties {
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: handler, Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued"}, Validation: &workflow.ValidationInput{}}
		format, err := ResultSchema(input)
		if err != nil {
			t.Fatal(err)
		}
		if format["type"] != "object" || format["additionalProperties"] != false || format["anyOf"] != nil {
			t.Fatal("the format is not a single closed object", handler)
		}
		want := append(names, "interruptionReason", "blockingFact")
		slices.Sort(want)
		if got := sortedKeys(format["properties"].(map[string]any)); !slices.Equal(got, want) {
			t.Fatalf("%s publishes %v, want %v", handler, got, want)
		}
	}
}

func TestFindingFormatRequiresSeverityAndReadableContent(t *testing.T) {
	for _, input := range []workflow.WorkerInput{
		{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.review.worker.v3", Review: &workflow.WorkerReviewInput{Action: review.ProductReview}},
		{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.gate.v3", Validation: &workflow.ValidationInput{}},
		{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.qa.execution.v4", Validation: &workflow.ValidationInput{}},
	} {
		t.Run(input.Handler, func(t *testing.T) {
			finding := publishedFields(t, input)["findings"].(map[string]any)["items"].(map[string]any)
			properties, required := finding["properties"].(map[string]any), finding["required"].([]string)
			if properties["title"].(map[string]any)["maxLength"] != FindingTitleLimit || !slices.Contains(required, "title") {
				t.Fatal("finding title is not required and bounded", finding)
			}
			for _, name := range []string{"actualError", "deferralImpact", "suggestedChange"} {
				field := properties[name].(map[string]any)
				if field["minLength"] != 1 || field["description"] == "" || !slices.Contains(required, name) {
					t.Fatal("finding lacks a required readable problem, impact or remedy", name, field)
				}
			}
			if !slices.Equal(properties["severity"].(map[string]any)["enum"].([]string), []string{"P0", "P1", "P2", "P3"}) || !slices.Contains(required, "severity") {
				t.Fatal("finding severity is not a required choice among P0-P3", properties["severity"])
			}
		})
	}
}

func TestDesignFormatPublishesScenarioChoices(t *testing.T) {
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		input := semanticInput()
		input.Validation.Manifest.Binding.ReviewKind = kind
		scenario := itemFields(publishedFields(t, input)["cases"])["scenario"].(map[string]any)
		if !slices.Equal(scenario["enum"].([]string), qa.Scenarios()) {
			t.Fatal("scenario choices differ from acceptance coverage", kind, scenario)
		}
	}
}

func TestDesignFormatStatesTheCoverageEachPointNeeds(t *testing.T) {
	description := publishedFields(t, semanticInput())["coverage"].(map[string]any)["description"].(string)
	for _, want := range []string{"至少有一条 FAILURE、MISUSE 或 BOUNDARY 场景的用例", "[] 表示还没有设计"} {
		if !strings.Contains(description, want) {
			t.Fatalf("coverage guidance omits %q: %s", want, description)
		}
	}
}

func TestReviewMaterialCannotAuthorizeIndependentVerification(t *testing.T) {
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "product-review"}, {ID: "start-readiness"}, {ID: "development-plan"}}}
	for _, action := range []review.Action{review.ProductReview, review.StartReadiness} {
		handler := "engine.review.worker.v3"
		if action == review.StartReadiness {
			handler = "engine.readiness.plan.v6"
		}
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Handler: handler, Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "requirement"}, Review: &workflow.WorkerReviewInput{Action: action, RequirementRevision: "revision"}}
		material, err := renderFixture(input, catalog)
		if err != nil {
			t.Fatal(err)
		}
		for _, internal := range []string{"inputCodec", "outputCodec"} {
			if strings.Contains(material.Prompt, internal) {
				t.Fatalf("model prompt exposes internal I/O binding %s", internal)
			}
		}
		fields := publishedFields(t, input)
		for _, key := range []string{"action", "dispatchId", "requirementRevision", "authorizationId"} {
			if fields[key] != nil {
				t.Fatalf("model owns %s", key)
			}
		}
		if fields["verification"] != nil {
			t.Fatal("reviewer owns independent Operator verification")
		}
		value := Review{Findings: []Finding{}}
		body, _ := json.Marshal(value)
		if action == review.StartReadiness {
			input.ApprovedPlan = nativePlanForInheritance()
			body = withUnchangedPlan(body)
		}
		event, err := DecodeResultWithPaths(input, "event", body, "original", []string{})
		if err != nil {
			t.Fatal(err)
		}
		if event.Result.Review.RequirementRevision != "revision" {
			t.Fatal("reviewer authorized independent verification or lost the original binding")
		}
		forged := append(body[:len(body)-1], []byte(`,"verification":["reviewer self-approval"]}`)...)
		if _, err := DecodeResultWithPaths(input, "event", forged, "original", []string{}); err == nil {
			t.Fatal("reviewer self-approval field was accepted")
		}

	}
}

func TestAuthorMaterialRequiresCleanArtifactDelivery(t *testing.T) {
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []struct {
		handler string
		kind    qa.ReviewKind
		author  bool
	}{
		{"engine.development.batch.v6", "", true},
		{"engine.repair.v7", "", true},
		{"engine.merge.resolve.v3", "", true},
		{"engine.qa.design.v6", qa.ReviewWhitebox, true},
		{"engine.qa.design.v6", qa.ReviewBlackbox, false},
		{"engine.qa.execution.v4", "", false},
		{"engine.qa.review.rationale.v2", "", false},
	} {
		t.Run(role.handler+string(role.kind), func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: role.handler, Provider: "zcode", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: role.kind}}}}
			material, err := renderFixture(input, catalog)
			if err != nil {
				t.Fatal(err)
			}
			if material.ReadOnly == role.author {
				t.Fatal("authoring qualification differs from current issued role")
			}
			if role.author && !strings.Contains(material.Prompt, "临时") {
				t.Fatal("editable duty lacks temporary artifact handling")
			}
			if role.handler == "engine.qa.design.v6" {
				fields := publishedFields(t, input)
				if fields["paths"] != nil {
					t.Fatal("QA schema asks the model to duplicate native file authority")
				}
			}
			if role.handler == "engine.merge.resolve.v3" {
				fields := publishedFields(t, input)
				if fields["paths"] != nil || fields["summary"] == nil {
					t.Fatal("merge result lost its exact semantic-only duty")
				}
			}

		})
	}
}

func TestQAFormatExcludesIssuedFacts(t *testing.T) {
	for _, handler := range []string{"engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4"} {
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: handler, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}, Sources: []string{"source"}, Points: []qa.AcceptancePoint{{PointID: "point"}}, Cases: []qa.AcceptanceCase{{CaseID: "case"}}}, PendingCases: []string{"case"}, RequiredCases: []string{"case"}}}
		input.Validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "case"}}
		fields := publishedFields(t, input)
		if handler == "engine.qa.design.v6" {
			m := fields
			for _, key := range []string{"binding", "sources", "points", "edges"} {
				if m[key] != nil {
					t.Fatalf("manifest owns %s", key)
				}
			}
			c := itemFields(m["cases"])
			if c["mode"] != nil || !reflect.DeepEqual(c["scenario"].(map[string]any)["enum"], qa.Scenarios()) {
				t.Fatal("case semantics differ")
			}
		}
		if handler == "engine.qa.review.rationale.v2" {
			r := fields
			for _, key := range []string{"binding", "scope", "setStatus", "unboundSources"} {
				if r[key] != nil {
					t.Fatalf("review owns %s", key)
				}
			}
		}
		if handler == "engine.qa.execution.v4" {
			e := fields
			if e["binding"] != nil || e["notExecuted"] != nil {
				t.Fatal("model owns execution facts")
			}
			r := comparisonFormat()["properties"].(map[string]any)
			for _, key := range []string{"caseId", "reviewKind", "sourceId", "pointId", "provenance", "reuseEvidence", "inheritedFromCandidate", "procedure", "observation", "tool", "environment"} {
				if r[key] != nil {
					t.Fatalf("model owns %s", key)
				}
			}
		}
	}
}

func TestCompletionFollowsTheIssuedBatchCriteria(t *testing.T) {
	batch := developmentplan.DevelopmentBatch{ID: "owned", DoD: []developmentplan.DevelopmentCriterion{{ID: "behavior", Description: "declared behavior"}, {ID: "interface", Description: "declared interface"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "build", Command: "go build ./..."}, {ID: "behavior-test", Command: "go test ./..."}}}
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "development-worker", Content: "Develop the issued duty"}, {ID: "repair-worker", Content: "Repair the issued duty"}}}
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(role, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Handler: role, Provider: "host", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: batch}}}
			before, _ := json.Marshal(input)
			if _, err := renderFixture(input, catalog); err != nil {
				t.Fatal(err)
			}
			result, err := DecodeResultWithPaths(input, "actual", []byte(`{"summary":"Actual implementation","completion":{"dod":["behavior evidence","interface evidence"],"handoff":"Ready for program checks"}}`), "native-source", []string{})
			if err != nil || result.Result.Validation.Development.Completion.DoD["behavior"] != "behavior evidence" || result.Result.Validation.Development.Completion.DoD["interface"] != "interface evidence" {
				t.Fatal("completion evidence lost its original criteria", err)
			}
			if _, err := DecodeResultWithPaths(input, "invalid", []byte(`{"summary":"Actual implementation","completion":{"dod":["only one"],"handoff":"Ready"}}`), "native-source", []string{}); err == nil {
				t.Fatal("missing criterion evidence admitted")
			}

			after, _ := json.Marshal(input)
			if string(before) != string(after) {
				t.Fatal("rendering or decoding changed the issued input")
			}
		})
	}
	for _, name := range []string{"no-batch", "empty-batch", "unfrozen-repair", "final-verification"} {
		t.Run(name, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Handler: "engine.repair.v7", Provider: "host", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}, Validation: &workflow.ValidationInput{}}
			switch name {
			case "empty-batch":
				input.Validation.Development = &workflow.DevelopmentInput{}
			case "unfrozen-repair":
				input.Validation.Repair = &workflow.RepairInput{}
				material, err := renderFixture(input, catalog)
				if err != nil {
					t.Fatal(err)
				}
				if len(material.Prompts.Actions) != 1 || material.Prompts.Actions[0].ID != "repair-worker" {
					t.Fatal("repair lacks its own editable duty")
				}
			case "final-verification":
				input.Validation.Development = &workflow.DevelopmentInput{Batch: batch}
				input.Validation.Repair = &workflow.RepairInput{FinalCandidate: &qa.ValidationCandidate{Identity: "final"}}
			}
			raw := []byte(`{"summary":"Actual repair","completion":{"dod":["behavior evidence","interface evidence"],"handoff":"Ready"}}`)
			if err := submissionError(input, raw, []string{}, nil); err == nil || !strings.Contains(err.Error(), "granularityReview：缺少。") {
				t.Fatal("completion was accepted without an issued or proposed batch", err)
			}
		})
	}
}

func TestUnplannedRepairCompletionRequiresSingleProposal(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.v7", Provider: "host", Pending: workflow.PendingAction{ActionID: "repair"}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}, Contract: &qa.CoverageContract{Manifests: []qa.AcceptanceManifest{{Cases: []qa.AcceptanceCase{{CaseID: "normal-input"}}}}}}}
	err := submissionError(input, []byte(`{"completion":{"dod":["Implemented"]}}`), nil, nil)
	for _, missing := range []string{"summary：缺少。", "granularityReview：缺少。", "completion.handoff：缺少。"} {
		if err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("rejection omits %s: %v", missing, err)
		}
	}
	batch := repairBatch()
	for _, scenario := range []string{"small-repair", "single-proposal", "split-plan", "unplanned-completion", "split-completion"} {
		t.Run(scenario, func(t *testing.T) {
			result := Repair{Summary: "Implemented the confirmed command", AffectedCases: []int{1}}
			if scenario != "small-repair" && scenario != "unplanned-completion" {
				result.GranularityReview = &Granularity{Reason: "One command boundary", VerificationTier: "FINAL", Batches: []Batch{batch}}
			}
			if scenario == "split-plan" || scenario == "split-completion" {
				result.GranularityReview.Batches = append(result.GranularityReview.Batches, repairBatch())
			}
			if scenario == "split-plan" {
				result.Summary, result.AffectedCases = "", nil
			} else if scenario != "small-repair" {
				result.Completion = &Completion{DoD: []string{"Implemented"}, Handoff: "Ready for approved checks"}
			}
			raw, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			event, err := DecodeResultWithPaths(input, "result", raw, "original-native-output", []string{})
			invalid := scenario == "unplanned-completion" || scenario == "split-completion"
			if (err != nil) != invalid {
				t.Fatalf("repair completion boundary changed: %v", err)
			}
			if !invalid && (event.Result.PayloadDigest != "original-native-output" || event.Result.Validation.Binding != input.Validation.Binding) {
				t.Fatal("repair lost its original source or issued identity")
			}
		})
	}
}

func TestRepairPlanSelectsApprovedChecksOrAuthorsLocalOnes(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.v7", Pending: workflow.PendingAction{ActionID: "repair"}, Provider: "host", Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}, ApprovedChecks: []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "approved-build"}, {ID: "regression", Command: "approved-regression"}}}
	for _, sample := range []struct{ check, defect string }{
		{`{"reuse":2}`, ""},
		{`{"command":"local-check"}`, ""},
		{`{"reuse":2,"command":"local-check"}`, "只填 reuse"},
		{`{"command":"approved-regression"}`, "请改填 reuse=2"},
		{`{"command":"local-check","purpose":"FULL_BUILD"}`, "不填 purpose"},
		{`{"goal":"Verify locally"}`, "goal：这里没有这个字段"},
		{`{"purpose":"EDIT"}`, "checks 第 1 项：缺少内容"},
		{`{"reuse":3}`, "3 超出可选范围 1–2"},
	} {
		raw := `{"granularityReview":{"reason":"One cohesive repair","verificationTier":"FINAL","batches":[{"executionRequirements":["WORKSPACE"],"subtasks":[{"description":"Restore public behavior"}],"dod":[{"description":"Public behavior holds"}],"deliverable":"Public behavior","publicEntry":"Product command","newArtifacts":["created.py"],"interfaces":"Command output","stateBoundary":"Project files","risk":"Local change","rollback":"Restore base","recovery":"Resume original duty","handoff":"Ready for validation","contextCost":"One cohesive duty","checks":[` + sample.check + `]}]}}`
		err := submissionError(input, []byte(raw), nil, nil)
		if sample.defect == "" && err != nil || sample.defect != "" && (err == nil || !strings.Contains(err.Error(), sample.defect)) {
			t.Fatalf("check %s: %v", sample.check, err)
		}
	}
}

func TestPlanFormatExcludesUnitGateSelections(t *testing.T) {
	for _, handler := range []string{"engine.readiness.plan.v6", "engine.repair.v7"} {
		t.Run(handler, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: handler, AvailableRouteCandidates: []string{"quality", "complexity"}}
			if handler == "engine.readiness.plan.v6" {
				input.Review = &workflow.WorkerReviewInput{Action: review.StartReadiness}
			} else {
				input.Validation = &workflow.ValidationInput{Repair: &workflow.RepairInput{}}
			}
			plan := publishedFields(t, input)["granularityReview"].(map[string]any)["properties"].(map[string]any)
			if itemFields(plan["batches"])["route"] != nil {
				t.Fatal("a unit proposal can select gates outside the saved configuration")
			}
			err := submissionError(input, []byte(`{"granularityReview":{"batches":[{"route":{"selected":[1]}}]}}`), nil, nil)
			if err == nil || !strings.Contains(err.Error(), "granularityReview.batches 第 1 项.route：这里没有这个字段") {
				t.Fatal("authored unit gate selection was accepted", err)
			}
		})
	}
}

func TestValidationDutiesLeaveDerivedStatusToTheProgram(t *testing.T) {
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	catalog.Gates = []prompts.PromptDefinition{{ID: "quality", Content: "Judge"}}
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7", "engine.merge.resolve.v3", "engine.qa.design.v6", "engine.gate.v3", "engine.qa.review.rationale.v2", "engine.qa.execution.v4"} {
		t.Run(handler, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Handler: handler, Provider: "host", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed"}, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}}, Gate: &workflow.GateInput{Gate: "quality"}}}
			material, err := renderFixture(input, catalog)
			if err != nil {
				t.Fatal(err)
			}
			if publishedFields(t, input)["status"] != nil {
				t.Fatal("model owns a derived status")
			}
			encoded, _ := json.Marshal(material)
			if strings.Contains(string(encoded), "resultTemplate") {
				t.Fatal("mechanical template retained")
			}
			if !material.ReadOnly && !strings.Contains(material.Prompt, "不执行 VCS 写操作") {
				t.Fatal("writable role lost adapter ownership or read-only inspection")
			}
			if strings.Contains(material.Prompt, "Do not stage, commit, submit or push") {
				t.Fatal("partial VCS prohibition remained")
			}
		})
	}
	t.Run("whitebox-design-vcs-owner", func(t *testing.T) {
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, RunID: "run", Handler: "engine.qa.design.v6", Provider: "host", Pending: workflow.PendingAction{ActionID: "issued", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed"}, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}}}}
		material, err := renderFixture(input, catalog)
		if err != nil {
			t.Fatal(err)
		}
		if material.ReadOnly || !strings.Contains(material.Prompt, "不执行 VCS 写操作") {
			t.Fatal("test authoring acquired VCS write ownership")
		}
	})
}

func TestExecutionMaterialRequestsOnlyRemainingComparisons(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.qa.execution.v4"
	input.RequirementDocument.Content = "confirmed requirement"
	input.Validation.Execution = &qa.ExecutionBinding{Candidate: qa.ValidationCandidate{Identity: "candidate"}}
	input.Validation.RequiredCases = []string{"new", "prior"}
	input.Validation.PendingCases = []string{"new"}
	input.Validation.Completed = []qa.ExecutionRecord{
		{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "prior", Result: qa.ExecutedFail},
	}
	input.Validation.Whitelist = &qa.ApprovedWhitelist{Entries: []qa.WhitelistEntry{
		{ReviewKind: qa.ReviewBlackbox, SourceID: "alpha", PointID: "one", CaseID: "new"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "prior"},
	}}
	input.Validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "new", Operations: []workflow.ExecutionOperationFact{{Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Execution: *input.Validation.Execution, CaseID: "new", Source: "case:new", Ordinal: 1, Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"actual-tool", "--negative"}}, Directory: "."}}, Evidence: workflow.CheckEvidence{Tool: "actual-tool", Environment: "actual-environment"}}}}}
	before, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	material, err := renderFixture(input, catalog)
	if err != nil {
		t.Fatal(err)
	}
	_, sections := contextBytes(t, input)
	if !material.ReadOnly || len(sections["facts"]) != 2 || sections["facts"][1] != nil {
		t.Fatal("completed comparison was asked to edit or recompare original completed facts")
	}
	if err := submissionError(input, []byte(`{"records":[{"case":1,"result":"EXECUTED_PASS","comparison":"remaining"},{"case":2,"result":"EXECUTED_PASS","comparison":"already completed"}]}`), nil, nil); err == nil {
		t.Fatal("completed judgments were requested again")
	}
	body := decodeSemantic(t, input, ExecutionJudgments{Execution: Execution{Records: []Observation{{Case: 1, Result: qa.ExecutedPass, Comparison: "The native result matched its approved oracle"}}}}).Validation
	if body.Status != "FAIL" || body.Checkpoint || len(body.Execution.Records) != 1 || body.Execution.Records[0].CaseID != "new" || len(body.Execution.NotExecuted) != 0 {
		t.Fatal("completed facts were resubmitted or their FAIL lost")
	}
	after, err := json.Marshal(material.Input)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("render changed the issued input")
	}
}

// A worker keeps the format of its first prompt, so neither the size of the
// work nor its progress can change what the duty publishes.
func TestResultFormatStaysTheSameThroughoutADuty(t *testing.T) {
	issued := func(handler string, validation *workflow.ValidationInput) workflow.WorkerInput {
		return workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: handler, Validation: validation}
	}
	design := func(cases int, affected ...string) workflow.WorkerInput {
		input := semanticInput()
		input.Validation.Manifest.Cases = nil
		for index := range cases {
			input.Validation.Manifest.Cases = append(input.Validation.Manifest.Cases, qa.AcceptanceCase{CaseID: fmt.Sprint(index + 1), Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"tool"}}}})
		}
		input.Validation.AffectedCases = affected
		return input
	}
	review := func(cases int) workflow.WorkerInput {
		input := design(cases)
		input.Handler = definition.HandlerQAReview
		return input
	}
	batch := &workflow.DevelopmentInput{Batch: developmentplan.DevelopmentBatch{ID: "batch", DoD: []developmentplan.DevelopmentCriterion{{ID: "behavior", Description: "behavior"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check each edit"}}}}
	for name, inputs := range map[string][]workflow.WorkerInput{
		"design":      {design(0), design(15), design(60), design(60, "1", "9"), design(60, "60")},
		"review":      {review(1), review(15), review(60)},
		"execution":   {issued(definition.HandlerQAExecution, &workflow.ValidationInput{CommandCases: []string{"first"}}), issued(definition.HandlerQAExecution, &workflow.ValidationInput{PendingCases: []string{"first", "second"}})},
		"development": {issued(definition.HandlerDevelopmentBatch, &workflow.ValidationInput{}), issued(definition.HandlerDevelopmentBatch, &workflow.ValidationInput{Development: batch})},
		"repair":      {issued(definition.HandlerRepair, &workflow.ValidationInput{Repair: &workflow.RepairInput{}}), issued(definition.HandlerRepair, &workflow.ValidationInput{Development: batch}), issued(definition.HandlerRepair, &workflow.ValidationInput{Repair: &workflow.RepairInput{RequiredPoints: []requirement.Point{{ID: "AC-001"}}}})},
	} {
		t.Run(name, func(t *testing.T) {
			first, err := ResultSchema(inputs[0])
			if err != nil {
				t.Fatal(err)
			}
			for index, input := range inputs[1:] {
				if next, err := ResultSchema(input); err != nil || !reflect.DeepEqual(first, next) {
					t.Fatalf("invocation %d replaced the format of the duty: %v", index+2, err)
				}
			}
		})
	}
}

func TestReadinessExposesOnlyApprovedReuseAndVerificationGoals(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.readiness.plan.v6", Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}, ApprovedChecks: []developmentplan.DevelopmentCheck{{ID: "edit", Purpose: developmentplan.CheckEdit, Command: "project-edit"}}}
	plan := publishedFields(t, input)["granularityReview"].(map[string]any)["properties"].(map[string]any)
	check := itemFields(itemFields(plan["batches"])["checks"])
	if !slices.Equal(sortedKeys(check), []string{"goal", "purpose", "reuse"}) || !slices.Equal(check["purpose"].(map[string]any)["enum"].([]string), developmentplan.DevelopmentCheckPurposes()) {
		t.Fatal("review check choices must be approved reuse and a verification goal", check)
	}
}

func TestQAExecutionTakesOnlyTheCurrentPartOfItsFormat(t *testing.T) {
	preparing := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: definition.HandlerQAExecution, Validation: &workflow.ValidationInput{CommandCases: []string{"case"}}}
	comparing := preparing
	comparing.Validation = &workflow.ValidationInput{PendingCases: []string{"case"}}
	for _, sample := range []struct {
		input       workflow.WorkerInput
		raw, defect string
	}{
		{preparing, `{"records":[null]}`, "records：这里没有这个字段"},
		{preparing, `{"records":[null]}`, "commands：缺少。"},
		{comparing, `{"commands":[{"case":1,"operations":[{"kind":"ARGV","argv":["tool"]}]}]}`, "commands：这里没有这个字段"},
		{comparing, `{"interruptionReason":"The tool is unavailable"}`, "records：缺少。"},
	} {
		if err := submissionError(sample.input, []byte(sample.raw), nil, nil); err == nil || !strings.Contains(err.Error(), sample.defect) {
			t.Fatalf("submission %s: %v", sample.raw, err)
		}
	}
}

func TestQACommandInterruptionPublishesBlockingFacts(t *testing.T) {
	catalog := materialCatalog(t)
	input := roleMaterialInput(definition.HandlerQAExecution, qa.ReviewBlackbox)
	input.Validation.CommandCases = []string{"new", "prior"}
	issued, err := renderFixture(input, catalog)
	if err != nil {
		t.Fatal(err)
	}
	original := reopenDuty(t, issued)
	ref := workflow.WorkerMaterial{ActionID: input.Pending.ActionID, AttemptID: input.Pending.AttemptID}
	pending := input
	restored := original.Context(pending)
	if _, err := FrozenRoleContext(&pending, map[workflow.WorkerMaterial]Material{ref: original}); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"interruptionReason":"The approved invocation is unavailable"}`)
	for _, duty := range []workflow.WorkerInput{pending, restored} {
		if err := submissionError(duty, raw, nil, nil); err == nil {
			t.Fatal("the preparation contract changed on recovery", err)
		}
	}
	facts := []string{"MATERIAL_CONTAMINATION", "MISSING_CONFIRMED_DECISION", "TOOL_UNAVAILABLE", workflow.BlockingHostPermissionDenied}
	if !slices.Equal(publishedFields(t, restored)["blockingFact"].(map[string]any)["enum"].([]string), facts) {
		t.Fatal("published interruption causes differ from the issued contract")
	}
}

func TestNewBatchNamesEveryMissingPartOfItsContract(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.readiness.plan.v6", Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}}
	err := submissionError(input, []byte(`{"findings":[],"granularityReview":{"reason":"One behavior","verificationTier":"FINAL","batches":[{"deliverable":"Public behavior","subtasks":[]}]}}`), nil, nil)
	if err == nil {
		t.Fatal("an unfinished batch was accepted")
	}
	for _, defect := range []string{"executionRequirements：缺少。", "subtasks：不能为空。", "dod：缺少。", "publicEntry：缺少。", "contextCost：缺少。"} {
		if !strings.Contains(err.Error(), "batches 第 1 项."+defect) {
			t.Fatalf("rejection omits %s: %v", defect, err)
		}
	}
}

func TestNewBatchDeliverySourcesSatisfyGranularity(t *testing.T) {
	input := workflow.WorkerInput{Handler: "engine.readiness.plan.v6", Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}}
	facts := []LocationFact{{Kind: "read", Paths: []string{"existing.py"}}}
	for _, sample := range []struct {
		name         string
		artifacts    []Location
		newArtifacts []string
		want         []string
	}{
		{"original-file", []Location{{Read: 1}}, nil, []string{"existing.py"}},
		{"new-file", nil, []string{"created.py"}, []string{"created.py"}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			proposal := &Granularity{Reason: "One public behavior", VerificationTier: "FINAL", Batches: []Batch{{Subtasks: []Subtask{{Description: "Implement the public behavior"}}, Deliverable: "Public behavior", PublicEntry: "Product command", Artifacts: sample.artifacts, NewArtifacts: sample.newArtifacts, Interfaces: "Command output", StateBoundary: "Project files", Risk: "Local change", DoD: []Criterion{{Description: "Public behavior holds"}}, Checks: []Check{{Goal: "Verify public behavior"}}, Rollback: "Restore base", Recovery: "Resume the duty", Handoff: "Ready for validation", ContextCost: "One cohesive duty"}}}
			plan, err := decodeGranularity(input, proposal, nil, facts, false, &developmentplan.ProposalReferences{})
			if err != nil {
				t.Fatal(err)
			}
			if err := developmentplan.ValidateGranularity(plan); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(plan.Batches[0].Artifacts, sample.want) {
				t.Fatal("delivery selection did not retain the original file or new path", plan.Batches[0].Artifacts)
			}
		})
	}
}

func TestApprovedBatchRetainsOmittedContract(t *testing.T) {
	original := nativePlanForInheritance()
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.readiness.plan.v6", Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}, ApprovedPlan: original}
	var proposal Granularity
	if err := json.Unmarshal([]byte(`{"batches":[{"reuse":1},{"reuse":2}]}`), &proposal); err != nil {
		t.Fatal(err)
	}
	retained, err := decodeGranularity(input, &proposal, nil, nil, false, &developmentplan.ProposalReferences{})
	if err != nil || !reflect.DeepEqual(retained, original) {
		t.Fatal("minimal batch reuse did not retain the approved contract", err)
	}
	if err := developmentplan.ValidateGranularity(retained); err != nil {
		t.Fatal(err)
	}
}

func TestNewBatchNeedsChecksUnlessTheRepairInheritsThem(t *testing.T) {
	build := developmentplan.DevelopmentCheck{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "project-build 'two words'\n"}
	tests := developmentplan.DevelopmentCheck{ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "project-tests --all"}
	edit := developmentplan.DevelopmentCheck{ID: "edit", Purpose: developmentplan.CheckEdit, Command: "project-edit --source"}
	ordinary := developmentplan.DevelopmentCheck{ID: "regression", Command: "project-regression"}
	for _, sample := range []struct {
		name, handler string
		approved      []developmentplan.DevelopmentCheck
		inherited     []developmentplan.DevelopmentCheck
	}{
		{"readiness-approved", "engine.readiness.plan.v6", []developmentplan.DevelopmentCheck{build, tests, edit}, nil},
		{"repair-no-approved", "engine.repair.v7", nil, nil},
		{"repair-approved-only", "engine.repair.v7", []developmentplan.DevelopmentCheck{ordinary, build, tests, edit}, nil},
		{"repair-wave-checks", "engine.repair.v7", []developmentplan.DevelopmentCheck{ordinary, build, tests, edit}, []developmentplan.DevelopmentCheck{build, tests, edit}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: sample.handler, ApprovedChecks: sample.approved, RepairChecks: sample.inherited, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
			if sample.handler == "engine.readiness.plan.v6" {
				input.Review = &workflow.WorkerReviewInput{Action: review.StartReadiness}
			}
			needsChecks := len(sample.inherited) == 0
			for _, checks := range []string{"", `,"checks":[]`} {
				var proposal Granularity
				raw := `{"reason":"One cohesive repair","verificationTier":"FINAL","batches":[{"subtasks":[{"description":"Restore public behavior"}],"dod":[{"description":"Public behavior holds"}],"deliverable":"Public behavior","publicEntry":"Product command","newArtifacts":["created.py"],"interfaces":"Command output","stateBoundary":"Project files","risk":"Local change","rollback":"Restore base","recovery":"Resume original duty","handoff":"Ready for validation","contextCost":"One cohesive duty"` + checks + `}]}`
				if err := json.Unmarshal([]byte(raw), &proposal); err != nil {
					t.Fatal(err)
				}
				plan, err := decodeGranularity(input, &proposal, nil, nil, false, &developmentplan.ProposalReferences{})
				if err != nil || !reflect.DeepEqual(plan.Batches[0].Checks, sample.inherited) {
					t.Fatal("original check IDs, purposes or command bytes changed during inheritance", err)
				}
				if err := developmentplan.ValidateGranularity(plan); (err == nil) != !needsChecks {
					t.Fatalf("check omission does not match the accepted batch invariant: %v", err)
				}
			}
		})
	}
}
