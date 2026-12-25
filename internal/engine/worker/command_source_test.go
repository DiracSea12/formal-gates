package worker

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func TestReadinessReusesApprovedChecksAndProposesVerificationGoals(t *testing.T) {
	command := "./checks/project-check --label \"原命令 two words\" '' \\\n\t--next 'second line'\n"
	facts := []LocationFact{{Kind: "listing", Paths: []string{"README.md"}}, {Kind: "read", Paths: []string{"README.md"}, Content: []byte("Project check:\n" + command + "Other text\n")}}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.readiness.plan.v6", RunID: "project", Provider: "codex", Pending: workflow.PendingAction{ActionID: "readiness", AttemptID: "issued"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "Confirmed behavior"}, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness, RequirementRevision: "confirmed"}}
	input.ApprovedChecks = []developmentplan.DevelopmentCheck{{ID: "project-edit", Purpose: developmentplan.CheckEdit, Command: command}}
	value := Review{Findings: []Finding{}, GranularityReview: &Granularity{Reason: "One cohesive duty", VerificationTier: "FINAL", Batches: []Batch{{ExecutionRequirements: []string{"WORKSPACE"}, Artifacts: []Location{{Read: 2}}, Subtasks: []Subtask{{Description: "Implement public behavior"}}, DoD: []Criterion{{Description: "Public behavior holds"}}, Deliverable: "Confirmed behavior", PublicEntry: "Product entry", Interfaces: "Public interface", StateBoundary: "Project files", Risk: "Local change", Rollback: "Restore base", Recovery: "Resume duty", Handoff: "Ready for validation", ContextCost: "One duty", Checks: []Check{{Reuse: 1}, {Goal: "Complete project build", Purpose: developmentplan.CheckFullBuild}, {Goal: "Complete project tests", Purpose: developmentplan.CheckFullTests}}}}}}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	original, err := DecodeResultWithFacts(input, "result", raw, "verified-native-source", nil, facts)
	if err != nil {
		t.Fatal(err)
	}
	plan := original.Result.Review.GranularityReview
	if err := developmentplan.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan.Batches[0].Checks[0], input.ApprovedChecks[0]) {
		t.Fatalf("original command bytes changed: %q", plan.Batches[0].Checks[0].Command)
	}
	if plan.Batches[0].Checks[1].Command != "" || plan.Batches[0].Checks[1].Goal != "Complete project build" || plan.Batches[0].Checks[2].Command != "" || plan.Batches[0].Checks[2].Goal != "Complete project tests" {
		t.Fatal("review prepared calls instead of preserving verification duties")
	}
	ordinary, err := decodeGranularity(input, &Granularity{Batches: []Batch{{Checks: []Check{{Goal: "Run the project regression"}}}}}, nil, facts, false, &developmentplan.ProposalReferences{})
	if err != nil || ordinary.Batches[0].Checks[0].Purpose != "" || ordinary.Batches[0].Checks[0].Command != "" || ordinary.Batches[0].Checks[0].Goal != "Run the project regression" {
		t.Fatal("ordinary regression goal lost its existing preparation duty", err)
	}
	stored, _ := json.Marshal(struct {
		Input workflow.WorkerInput
		Facts []LocationFact
	}{input, facts})
	var recovered struct {
		Input workflow.WorkerInput
		Facts []LocationFact
	}
	if err := json.Unmarshal(stored, &recovered); err != nil {
		t.Fatal(err)
	}
	replay, err := DecodeResultWithFacts(recovered.Input, "result", raw, "verified-native-source", nil, recovered.Facts)
	if err != nil || !reflect.DeepEqual(original, replay) {
		t.Fatalf("recovery changed approved reuse or verification goals: %v", err)
	}
	input.ApprovedPlan, input.ApprovedChecks = plan, plan.Batches[0].Checks
	for _, update := range []string{`{"batches":[{"reuse":1,"risk":"Changed boundary"}]}`, `{"batches":[{"reuse":1,"checks":[{"reuse":1},{"reuse":2},{"reuse":3}]}]}`} {
		var change Granularity
		if err := json.Unmarshal([]byte(update), &change); err != nil {
			t.Fatal(err)
		}
		selected, err := decodeGranularity(input, &change, nil, facts, false, &developmentplan.ProposalReferences{})
		if err != nil || !reflect.DeepEqual(selected.Batches[0].Checks, plan.Batches[0].Checks) {
			t.Fatalf("partial approved plan lost command identities or bytes: %v", err)
		}
	}
	input.ApprovedChecks = nil
	coordinates := []byte(`{"findings":[],"granularityReview":{"batches":[{"reuse":1,"checks":[{"read":2,"from":2,"to":3,"purpose":"EDIT"}]}]}}`)
	if err := submissionError(input, coordinates, nil, facts); err == nil || !strings.Contains(err.Error(), "checks 第 1 项.read：这里没有这个字段") {
		t.Fatal("approved batch change admitted reviewer command coordinates", err)
	}
}

func TestPlanChecksRejectCommandTextAndSourceCoordinates(t *testing.T) {
	facts := []LocationFact{{Kind: "listing"}, {Kind: "requirement", Content: []byte("Complete build uses project-build; the project tests use project-tests.\n")}}
	planning := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.readiness.plan.v6", Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}}
	repair := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.v7", Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
	for _, sample := range []struct {
		input workflow.WorkerInput
		check string
	}{
		{planning, `{"read":2,"from":1,"to":1,"purpose":"EDIT"}`},
		{planning, `{"read":2,"from":1,"to":1,"fromColumn":1,"toColumn":1,"purpose":"FULL_BUILD"}`},
		{planning, `{"parts":["project-build"]}`},
		{planning, `{"command":"project-build","purpose":"FULL_BUILD"}`},
		{repair, `{"read":2,"from":1,"to":1}`},
		{repair, `{"parts":[{"read":2,"from":1,"to":1},"/new/"]}`},
	} {
		submission := `{"granularityReview":{"reason":"One duty","verificationTier":"FINAL","batches":[{` + strings.Replace(relayProposalBatch, `"checks":[{"goal":"complete build","purpose":"FULL_BUILD"}]`, `"checks":[`+sample.check+`]`, 1) + `}]}`
		if sample.input.Review != nil {
			submission += `,"findings":[]`
		}
		if err := submissionError(sample.input, []byte(submission+`}`), nil, facts); err == nil || !strings.Contains(err.Error(), "checks 第 1 项") || strings.Contains(err.Error(), "第 1 项.checks：") {
			t.Fatalf("a check took command text or its source: %s: %v", sample.check, err)
		}
	}
}

func TestOriginalTextColumnsAndPartsPreservePublishedBytes(t *testing.T) {
	facts := []LocationFact{{Kind: "requirement", Content: []byte("前🙂 命令 尾\r\n甲\r\n末🙂")}}
	for _, sample := range []struct {
		name, raw, want string
	}{
		{"whole-line", `{"read":1,"from":1,"to":1}`, "前🙂 命令 尾\r\n"},
		{"inline", `{"read":1,"from":1,"to":1,"fromColumn":4,"toColumn":5}`, "命令"},
		{"multibyte", `{"read":1,"from":1,"to":1,"fromColumn":1,"toColumn":2}`, "前🙂"},
		{"line-endings", `{"read":1,"from":1,"to":2,"fromColumn":7,"toColumn":2}`, "尾\r\n甲\r"},
		{"no-final-newline", `{"read":1,"from":3,"to":3,"fromColumn":2,"toColumn":2}`, "🙂"},
		{"parts", `{"parts":[{"read":1,"from":1,"to":1,"fromColumn":4,"toColumn":5},"/new/",{"read":1,"from":3,"to":3}]}`, "命令/new/末🙂"},
		{"original-empty-field", `{"parts":[{"reuse":1},{"read":1,"from":3,"to":3}]}`, "末🙂"},
		{"empty-parts", `{"parts":[]}`, ""},
	} {
		t.Run(sample.name, func(t *testing.T) {
			var change StringChange
			if err := json.Unmarshal([]byte(sample.raw), &change); err != nil {
				t.Fatal(err)
			}
			got, err := change.text([]string{""}, facts, false)
			if err != nil || got != sample.want {
				t.Fatalf("original byte selection: %q %v", got, err)
			}
			body, err := json.Marshal(change)
			if err != nil {
				t.Fatal(err)
			}
			var recovered StringChange
			if err := json.Unmarshal(body, &recovered); err != nil {
				t.Fatal(err)
			}
			if replayed, err := recovered.text([]string{""}, facts, false); err != nil || replayed != got {
				t.Fatal("recovery changed original fragment bytes", err)
			}
		})
	}
	for _, raw := range []string{
		`{"read":1,"from":1,"to":1,"fromColumn":4}`,
		`{"read":1,"from":1,"to":1,"fromColumn":0,"toColumn":1}`,
		`{"read":1,"from":1,"to":1,"fromColumn":5,"toColumn":4}`,
		`{"read":1,"from":1,"to":1,"fromColumn":1,"toColumn":99}`,
		`{"read":99,"from":1,"to":1,"fromColumn":1,"toColumn":1}`,
		`{"parts":[{"reuse":2}]}`,
		`{"parts":[],"read":1,"from":1,"to":1}`,
	} {
		var change StringChange
		err := json.Unmarshal([]byte(raw), &change)
		if err == nil {
			_, err = change.text([]string{""}, facts, false)
		}
		if err == nil {
			t.Fatal("invalid original fragment accepted", raw)
		}
	}
}

func TestRepairReusesApprovedChecksAndAuthorsLocalCalls(t *testing.T) {
	approved := []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Command: "build\n"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Command: "tests\n"}, {ID: "edit", Purpose: developmentplan.CheckEdit, Command: "edit ''\n"}, {ID: "local", Command: "approved-local\n"}}
	facts := []LocationFact{{Kind: "read", Content: []byte("Local check:\ngo env '' \"中文\"\n")}, {Kind: "read", Content: []byte(approved[3].Command)}}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.repair.v7", Provider: "codex", Pending: workflow.PendingAction{ActionID: "repair"}, ApprovedChecks: approved, RepairChecks: approved[:3], Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
	continued, err := DecodeResultWithFacts(input, "partial", []byte(`{"summary":"Mapped repair","remainingWork":"Implement the approved change"}`), "verified-partial-source", []string{}, facts)
	if err != nil || continued.Result.Validation.Status != "CONTINUE" {
		t.Fatalf("repair continuation failed: %v", err)
	}
	input.Validation.Repair.Result = &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: "repair", Outcome: workflow.OutcomePass, Validation: continued.Result.Validation}, Digest: "accepted-partial"}
	for _, completed := range []bool{false, true} {
		value := Repair{Summary: "Restored behavior", GranularityReview: &Granularity{Reason: "One cohesive repair", VerificationTier: "FINAL", Batches: []Batch{repairBatch(Check{Reuse: 4}, Check{Command: "go env '' \"中文\"\n"})}}}
		if completed {
			value.Completion = &Completion{DoD: []string{"Behavior restored"}, Handoff: "Ready for checks"}
		} else {
			value.Summary = ""
		}
		raw, _ := json.Marshal(value)
		event, err := DecodeResultWithFacts(input, "result", raw, "verified-source", []string{"source.ext"}, facts)
		if err != nil {
			t.Fatal(err)
		}
		checks := event.Result.Validation.GranularityReview.Batches[0].Checks
		if len(checks) != 5 || !reflect.DeepEqual(checks[:4], approved) || checks[4].Command != "go env '' \"中文\"\n" || checks[4].Purpose != "" {
			t.Fatalf("source selection changed repair inheritance: %+v", checks)
		}
		if event.Result.SourceResult != "accepted-partial" {
			t.Fatal("source selection lost the same repair continuation identity")
		}
		stored, _ := json.Marshal(struct {
			Input workflow.WorkerInput
			Facts []LocationFact
		}{input, facts})
		var recovered struct {
			Input workflow.WorkerInput
			Facts []LocationFact
		}
		if err := json.Unmarshal(stored, &recovered); err != nil {
			t.Fatal(err)
		}
		replay, err := DecodeResultWithFacts(recovered.Input, "result", raw, "verified-source", []string{"source.ext"}, recovered.Facts)
		if err != nil || !reflect.DeepEqual(event, replay) {
			t.Fatalf("repair recovery changed original selected bytes: %v", err)
		}
		for _, check := range []Check{{Command: "go env", Purpose: developmentplan.CheckFullTests}, {Command: "go env", Purpose: developmentplan.CheckEdit}, {Command: approved[3].Command}} {
			value.GranularityReview.Batches[0].Checks = []Check{check}
			raw, _ := json.Marshal(value)
			if _, err := DecodeResultWithFacts(input, "invalid", raw, "verified-source", []string{"source.ext"}, facts); err == nil {
				t.Fatalf("repair policy was relaxed for %+v", check)
			}
		}
	}
}

// Missing shared values use the original read assembly and ordered model wire.
func TestSharedInvocationInputRetainsProceduresAndOriginalValueSelections(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.qa.execution.v4"
	input.RequirementDocument.Content = "Complete confirmed requirement"
	input.Pending.AttemptID = "current-attempt"
	v := input.Validation
	v.CommandCases = []string{"approved", "approved", "approved"}
	v.CommandSources = []string{"shared:first", "shared:second", "case:approved"}
	v.RequiredCases = []string{"approved"}
	v.PendingCases = []string{"approved"}
	v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "approved", Oracle: "approved oracle", SharedSteps: []string{"first", "second"}}}
	v.Manifest.SharedSteps = []qa.SharedStep{{ID: "first", Procedure: "first original procedure"}, {ID: "second", Procedure: "second original procedure"}}
	facts := qaRecipeFacts(t)
	shell := commandfixture.Shell("cat", "[Console]::Write([Console]::In.ReadToEnd())")
	argv := []string{"git", "-c", `fg.recipe=two words "quoted" 中文`, "config", "--get-regexp", ""}
	stdin := json.RawMessage(`{"read":4,"from":2,"to":3}`)
	group := []map[string]any{
		{"kind": qa.OperationShell, "command": shell, "stdin": stdin},
		{"kind": qa.OperationArgv, "argv": argv, "stdin": stdin},
	}
	raw, err := json.Marshal(map[string]any{"commands": []map[string]any{{"sharedStep": 1, "operations": group}, {"sharedStep": 2, "operations": group}, {"case": 1, "operations": group}}})
	if err != nil {
		t.Fatal(err)
	}
	inputText := " first line\nsecond 中文\n"
	expected := []qa.Operation{
		{Kind: qa.OperationShell, Command: shell, Stdin: inputText},
		{Kind: qa.OperationArgv, Argv: argv, Stdin: inputText},
	}
	assertQARecipeReplay(t, input, raw, facts, func(event workflow.Event) {
		got := event.Result.Validation.QACommands
		if len(got) != 3 {
			t.Fatal("duties changed")
		}
		for i, command := range got {
			want := []string{"shared:first", "shared:second", ""}[i]
			if command.CaseID != "approved" || command.Source != want || !reflect.DeepEqual(command.Operations, expected) {
				t.Fatalf("source/read bytes changed %+v", command)
			}
		}
	})
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	material, err := renderFixture(input, catalog)
	if err != nil {
		t.Fatal(err)
	}
	_, sections := contextBytes(t, input)
	if !reflect.DeepEqual(sections["calls"], []any{map[string][]int{"cases": {1}, "sharedSteps": {1, 2}}}) {
		t.Fatal("missing calls lost their approved numbers", sections["calls"])
	}
	if !reflect.DeepEqual(material.Input.Validation.CommandCases, v.CommandCases) || !reflect.DeepEqual(material.Input.Validation.CommandSources, v.CommandSources) || sections["sharedSteps"][0].(map[string]any)["procedure"] != "first original procedure" || sections["sharedSteps"][1].(map[string]any)["procedure"] != "second original procedure" {
		t.Fatal("author cannot read the original approved preparation")
	}

}
