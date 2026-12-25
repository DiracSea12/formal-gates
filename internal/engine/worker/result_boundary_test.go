package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func TestCompletedSemanticFailureHasSuccessfulTransport(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.gate.v3"
	result := decodeSemantic(t, input, Gate{Findings: []Finding{{Title: "Source clarification", Severity: "P1", Message: "Actual public contract failure", ActualError: "The command rejects a documented valid input.", DeferralImpact: "Users cannot complete the promised command.", SuggestedChange: "Accept the documented valid input and retain invalid-input rejection."}}})
	if result.Outcome != workflow.OutcomePass || result.FailureClass != "" || result.Validation.Status != "FAIL" || len(result.Validation.Findings) != 1 {
		t.Fatalf("semantic defect became a transport failure: %+v", result)
	}
	input.Handler = "engine.review.worker.v3"
	input.Validation = nil
	input.Review = &workflow.WorkerReviewInput{Action: review.ProductReview}
	body := Review{Findings: []Finding{{Title: "Source clarification", Severity: "P1", Message: "Requirement contradicts public behavior", ActualError: "The requirement gives conflicting command results for the same input.", DeferralImpact: "The implementation cannot satisfy both promised results.", SuggestedChange: "Specify one result for the input in the requirement."}}}
	result = decodeSemantic(t, input, body)
	if result.Outcome != workflow.OutcomePass || result.Review.Status != "FAIL" || result.FailureClass != "" {
		t.Fatal("review verdict controls transport")
	}
}

func TestSemanticInabilityNeedsNoCompletedRolePlaceholders(t *testing.T) {
	for _, handler := range []string{"engine.review.worker.v3", "engine.readiness.plan.v6", "engine.development.batch.v6", "engine.repair.v7", "engine.merge.resolve.v3", "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.repair.verify.v2", "engine.gate.v3"} {
		t.Run(handler, func(t *testing.T) {
			input := semanticInput()
			input.Handler = handler
			if handler == "engine.review.worker.v3" || handler == "engine.readiness.plan.v6" {
				input.Validation = nil
				input.Review = &workflow.WorkerReviewInput{Action: review.ProductReview}
				if handler == "engine.readiness.plan.v6" {
					input.Review.Action = review.StartReadiness
				}
			}
			if handler == "engine.repair.verify.v2" {
				input.Validation.Repair = &workflow.RepairInput{}
			}
			if handler == definition.HandlerQAExecution {
				input.Validation.CommandCases = []string{"new"}
			}
			report := Interruption{InterruptionReason: "The issued source cannot be read, so the duty could not be completed"}
			if handler == definition.HandlerQADesign {
				report.BlockingFact = "MATERIAL_CONTAMINATION"
			}
			result := decodeSemantic(t, input, report)
			if handler == "engine.qa.review.rationale.v2" {
				if result.InvalidReason == "" || result.FailureClass != "" || result.Review != nil || result.Validation != nil {
					t.Fatalf("unfinished case review escaped its original business retry: %+v", result)
				}
			} else if result.Outcome != workflow.OutcomeRuntimeError || result.FailureClass != definition.FailureAgentRecoverable || result.InterruptionReason == "" || result.Review != nil || result.Validation != nil {
				t.Fatalf("inability became a completed judgment: %+v", result)
			}
			fields := publishedFields(t, input)
			if fields["outcome"] != nil || fields["failureClass"] != nil {
				t.Fatal("model classifies native transport")
			}
		})
	}
}

func TestQADesignNeedsEvidenceBeforePublishingAnInterruption(t *testing.T) {
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge} {
		t.Run(string(mode), func(t *testing.T) {
			input := semanticInput()
			input.Validation.Manifest.Binding.ReviewKind = mode
			input.Validation.Manifest.Cases = nil
			item := DesignedCase{Scenario: "SUCCESS", Oracle: "Print version 1.0 with a trailing newline"}
			if mode == qa.ReviewWhitebox {
				item.Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "test", "-run", "^TestVersion$", "."}}}
			} else {
				item.PublicEntry, item.Preconditions, item.Steps = "app --version", "Use the approved release", "Capture output and exit code"
			}
			var corrected any = Design{DesignManifest: DesignManifest{Cases: []DesignedCase{item}, Coverage: [][]int{{1}, {1}}}}
			for _, revision := range []bool{false, true} {
				if revision {
					input.Validation.AffectedCases = []string{input.Validation.Manifest.Cases[0].CaseID}
					input.Validation.Interruption = &workflow.RecoveryRecord{InterruptionReason: "Previous attempt incomplete"}
					item.Oracle += " and exit with code 0"
					corrected = json.RawMessage(`{"cases":[{"case":1,"oracle":"` + item.Oracle + `"}]}`)
				}
				reason := "I cannot verify the observation method without running it"
				raw, _ := json.Marshal(Interruption{InterruptionReason: reason})
				err := submissionError(input, raw, []string{}, nil)
				if err == nil || !strings.Contains(err.Error(), "取证方法") || !strings.Contains(err.Error(), "无需先实跑") {
					t.Fatal("unfinished design did not receive actionable feedback", err)
				}
				result := decodeSemantic(t, input, Interruption{InterruptionReason: reason})
				if result.InvalidReason != err.Error() || !strings.Contains(result.InvalidReason, reason) || result.InterruptionReason != "" || result.FailureClass != "" || result.Validation != nil {
					t.Fatalf("original incomplete design lost its reason or became a runtime failure: %+v", result)
				}
				body, _ := json.Marshal(corrected)
				if err := submissionError(input, body, []string{}, nil); err != nil {
					t.Fatal("the same duty could not correct its result", err)
				}
				accepted := decodeSemantic(t, input, corrected)
				if accepted.Validation == nil || accepted.Validation.Manifest == nil || len(accepted.Validation.Manifest.Cases) != 1 || accepted.Validation.Manifest.Cases[0].Oracle != item.Oracle {
					t.Fatalf("corrected design lost its original oracle: %+v", accepted)
				}
				input.Validation.Manifest = *accepted.Validation.Manifest
			}
		})
	}
}

func TestQADesignInterruptionCausesFollowTheIssuedDuty(t *testing.T) {
	input := semanticInput()
	for _, test := range []struct {
		report Interruption
		class  definition.FailureClass
	}{
		{Interruption{"The issued requirement contains another task's acceptance criteria", "MATERIAL_CONTAMINATION"}, definition.FailureAgentRecoverable},
		{Interruption{"The confirmed requirement omits the decision on conflicting output formats", "MISSING_CONFIRMED_DECISION"}, definition.FailureAgentRecoverable},
		{Interruption{"workspace requirement: CreateFile: Access is denied.", workflow.BlockingHostPermissionDenied}, definition.FailureUserActionRequired},
	} {
		raw, _ := json.Marshal(test.report)
		if err := submissionError(input, raw, nil, nil); err != nil {
			t.Fatal(err)
		}
		result := decodeSemantic(t, input, test.report)
		if result.Outcome != workflow.OutcomeRuntimeError || result.FailureClass != test.class || result.BlockingFact != test.report.BlockingFact || result.InterruptionReason != test.report.InterruptionReason {
			t.Fatalf("lost design blocker: %+v", result)
		}
	}
	for _, cause := range []string{"NO_EXECUTION_TOOLS", "MISSING_NATIVE_COMPARISON"} {
		raw, _ := json.Marshal(Interruption{"Unable to verify an observation method", cause})
		_, err := DecodeResult(input, "invalid", raw, "original-result")
		if err == nil || submissionError(input, raw, nil, nil) == nil {
			t.Fatalf("design accepted an unsupported cause %q", cause)
		}
	}
	input.Validation.CommandCases = []string{"new"}
	report := Interruption{InterruptionReason: "No executable is available for the approved invocation"}
	raw, _ := json.Marshal(report)
	if err := submissionError(input, raw, nil, nil); err != nil {
		t.Fatal(err)
	}
	result := decodeSemantic(t, input, report)
	if result.Outcome != workflow.OutcomeRuntimeError || result.InterruptionReason != report.InterruptionReason || result.FailureClass != definition.FailureAgentRecoverable {
		t.Fatalf("command correction became a case design: %+v", result)
	}
}

func TestQACommandPreparationKeepsUnfinishedWorkInTheIssuedDuty(t *testing.T) {
	input := semanticInput()
	input.Handler = definition.HandlerQAExecution
	input.Validation.SourceResult = "accepted-checkpoint"
	input.Validation.CommandCases = []string{"new", "prior"}
	for _, reason := range []string{"未能准备完整观察器，未执行", "Still preparing the second invocation"} {
		report := Interruption{InterruptionReason: reason}
		raw, _ := json.Marshal(report)
		err := submissionError(input, raw, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "commands") || !strings.Contains(err.Error(), "blockingFact") || !strings.Contains(err.Error(), reason) {
			t.Fatal("unfinished commands did not receive in-place correction guidance", err)
		}
		result := decodeSemantic(t, input, report)
		if result.InvalidReason != "" || result.Outcome != workflow.OutcomeRuntimeError || result.InterruptionReason != reason || result.SourceResult != input.Validation.SourceResult || result.FailureClass != definition.FailureAgentRecoverable || result.Validation != nil {
			t.Fatal("a verified terminal receipt lost its original interruption", result)
		}
	}
	for _, raw := range []string{
		`{"commands":[]}`, `{"commands":[null]}`, `{"commands":[{"case":2,"operations":[]}]}`,
		`{"interruptionReason":"Still preparing","blockingFact":"UNFINISHED"}`,
		`{"interruptionReason":" ","blockingFact":"TOOL_UNAVAILABLE"}`,
		`{"interruptionReason":"Missing tool","blockingFact":"TOOL_UNAVAILABLE","commands":[{"case":2,"operations":[]}]}`,
	} {
		if submissionError(input, []byte(raw), nil, nil) == nil {
			t.Fatal("malformed preparation published a submission", raw)
		}
		if _, err := DecodeResult(input, "invalid", []byte(raw), "original"); err == nil {
			t.Fatal("malformed preparation became a valid result", raw)
		}
	}
	raw := []byte(`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["./app","--version"]}]}]}`)
	assertQARecipeReplay(t, input, raw, nil, func(event workflow.Event) {
		result := event.Result
		if result.SourceResult != input.Validation.SourceResult || !result.Validation.Checkpoint || len(result.Validation.QACommands) != 1 || result.Validation.QACommands[0].CaseID != "prior" {
			t.Fatal("correction did not bind just the prepared invocation", result)
		}
	})
	input.Handler = definition.HandlerQADesign
	if err := submissionError(input, []byte(`{"interruptionReason":"The approved tool is unavailable"}`), nil, nil); err != nil {
		t.Fatal("execution evidence requirements leaked into a design command correction", err)
	}
}

func TestQACommandPreparationPreservesExternalBlockers(t *testing.T) {
	input := semanticInput()
	input.Handler = definition.HandlerQAExecution
	input.Validation.CommandCases = []string{"first", "second"}
	for _, report := range []Interruption{
		{"The issued case describes a different candidate", "MATERIAL_CONTAMINATION"},
		{"The approved steps omit which database version to use", "MISSING_CONFIRMED_DECISION"},
		{`verification executable "required-tool" is unavailable on PATH`, "TOOL_UNAVAILABLE"},
		{"worker operation=workspace: CreateFile: Access is denied.", workflow.BlockingHostPermissionDenied},
	} {
		raw, _ := json.Marshal(report)
		if err := submissionError(input, raw, nil, nil); err != nil {
			t.Fatal(err)
		}
		class := definition.FailureAgentRecoverable
		if report.BlockingFact == workflow.BlockingHostPermissionDenied {
			class = definition.FailureUserActionRequired
		}
		result := decodeSemantic(t, input, report)
		if result.Outcome != workflow.OutcomeRuntimeError || result.FailureClass != class || result.InterruptionReason != report.InterruptionReason || result.BlockingFact != report.BlockingFact || result.Validation != nil {
			t.Fatal("preparation lost its actual blocking fact", result)
		}
	}
}

func TestQAReviewInabilityRetainsOriginalResultForBusinessRetry(t *testing.T) {
	input := semanticInput()
	input.Handler = definition.HandlerQAReview
	for _, reason := range []string{"No CLI or MCP command execution is available to check the environment", "The issued case lacks its required setup description"} {
		raw, err := json.Marshal(Interruption{InterruptionReason: reason})
		if err != nil {
			t.Fatal(err)
		}
		result := decodeSemantic(t, input, Interruption{InterruptionReason: reason})
		if err := submissionError(input, raw, nil, nil); err == nil || err.Error() != result.InvalidReason {
			t.Fatal("incomplete review was not returned to its live reviewer", err)
		}
		if result.InvalidReason == "" || !strings.Contains(result.InvalidReason, reason) || !strings.Contains(result.InvalidReason, "当前职责") || result.FailureClass != "" || result.InterruptionReason != "" {
			t.Fatalf("incomplete review became user recovery or lost its original reason: %+v", result)
		}
	}
}

func TestComparisonCheckpointRetainsActualCompletedComparisons(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.qa.execution.v4"
	input.Validation.Execution = &qa.ExecutionBinding{}
	input.Validation.Whitelist = &qa.ApprovedWhitelist{Entries: []qa.WhitelistEntry{{ReviewKind: qa.ReviewBlackbox, SourceID: "alpha", PointID: "one", CaseID: "new"}, {ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "remaining"}}}
	input.Validation.RequiredCases = []string{"new", "remaining"}
	input.Validation.PendingCases = []string{"new", "remaining"}
	input.Validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "new", Operations: []workflow.ExecutionOperationFact{{ActionID: "original-op", Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case:new"}}, Evidence: workflow.CheckEvidence{Tool: "native-tool", Environment: "native-env", StdoutText: "actual output"}}}}}
	result := decodeSemantic(t, input, ExecutionJudgments{InterruptionReason: "Remaining oracle needs an unavailable fixture", Execution: Execution{Records: []Observation{{Case: 1, Result: qa.ExecutedFail, Comparison: "Actual output does not match the approved oracle"}}}})
	if result.Outcome != workflow.OutcomePass || result.InterruptionReason != "" || !result.Validation.Checkpoint || result.Validation.Status != "FAIL" || len(result.Validation.Execution.Records) != 1 || result.Validation.Execution.Records[0].Provenance != qa.ProvenanceExecuted || len(result.Validation.Execution.NotExecuted) != 1 {
		t.Fatalf("partial evidence lost: %+v", result)
	}
	if result.Validation.Tool != "native-tool" || result.Validation.Environment != "native-env" {
		t.Fatal("native identities were model authored")
	}
	raw, _ := json.Marshal(ExecutionJudgments{Execution: Execution{Records: []Observation{{Case: 1, Result: qa.ExecutedPass, Comparison: "matches"}}}})
	event, err := DecodeResultWithPaths(input, "partial", raw, "raw-digest", []string{})
	if err != nil {
		t.Fatal(err)
	}
	if !event.Result.Validation.Checkpoint || event.Result.Validation.Status == "PASS" {
		t.Fatal("unfinished coverage gained aggregate PASS")
	}
}

func TestQAComparisonProgressNoteDoesNotOverrideEvidence(t *testing.T) {
	input := semanticInput()
	input.Handler = definition.HandlerQAExecution
	input.Validation.Execution = &qa.ExecutionBinding{}
	input.Validation.Whitelist = &qa.ApprovedWhitelist{Entries: []qa.WhitelistEntry{
		{ReviewKind: qa.ReviewBlackbox, SourceID: "alpha", PointID: "one", CaseID: "good"},
		{ReviewKind: qa.ReviewBlackbox, SourceID: "beta", PointID: "two", CaseID: "bad"},
	}}
	input.Validation.RequiredCases = []string{"good", "bad"}
	input.Validation.PendingCases = []string{"good", "bad"}
	input.Validation.Contract.Manifests[0].Cases = []qa.AcceptanceCase{{CaseID: "good"}, {CaseID: "bad"}}
	operation := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"./original-invocation"}}
	for _, id := range input.Validation.RequiredCases {
		fact := workflow.ExecutionOperationFact{ActionID: "original-" + id, Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{CaseID: id, Source: "case:" + id, Operation: operation, Recipe: []qa.Operation{operation}}}, Evidence: workflow.CheckEvidence{Tool: "native-tool", Environment: "native-env", StdoutText: "actual output"}}
		input.Validation.ExecutionFacts = append(input.Validation.ExecutionFacts, workflow.ExecutionFact{CaseID: id, Operations: []workflow.ExecutionOperationFact{fact}})
	}

	for _, example := range []struct {
		name       string
		raw        string
		wantCase   string
		wantIssue  string
		wantError  string
		wantResult qa.ExecutionStatus
	}{
		{name: "completed comparison and note", raw: `{"records":[{"case":1,"result":"EXECUTED_PASS","comparison":"Matches the completed original call"}],"interruptionReason":"Still checking the next original call"}`, wantCase: "good", wantResult: qa.ExecutedPass},
		{name: "command issue and note", raw: `{"records":[],"commandIssues":[{"case":2,"operation":1,"reason":"The wrapper ended before the approved call"}],"interruptionReason":"Still checking the other case"}`, wantIssue: "original-bad"},
		{name: "comparison and issue share the checkpoint", raw: `{"records":[{"case":1,"result":"EXECUTED_FAIL","comparison":"The real public call returned an unexpected value"}],"commandIssues":[{"case":2,"operation":1,"reason":"The wrapper ended before the approved call"}],"interruptionReason":"No other facts"}`, wantCase: "good", wantIssue: "original-bad", wantResult: qa.ExecutedFail},
		{name: "no progress", raw: `{"records":[],"interruptionReason":"Still checking"}`, wantError: "records 没有任何对照结果"},
		{name: "empty progress without note", raw: `{"records":[]}`, wantError: "records 没有任何对照结果"},
		{name: "note only", raw: `{"interruptionReason":"Still checking"}`, wantError: "records：缺少"},
		{name: "unknown property", raw: `{"records":[{"case":1,"result":"EXECUTED_PASS","comparison":"Matches"}],"interruptionReason":"Still checking","action":"redo"}`, wantError: "action：这里没有这个字段"},
	} {
		t.Run(example.name, func(t *testing.T) {
			raw := []byte(example.raw)
			toolErr := submissionError(input, raw, nil, nil)
			event, decodeErr := DecodeResultWithFacts(input, "original-progress", raw, "original-digest", nil, nil)
			if example.wantError != "" {
				if toolErr == nil || decodeErr == nil || !strings.Contains(toolErr.Error(), example.wantError) || !strings.Contains(decodeErr.Error(), example.wantError) {
					t.Fatalf("tool and submission did not reject without publishing a result: %v, %v", toolErr, decodeErr)
				}
				return
			}
			if toolErr != nil || decodeErr != nil {
				t.Fatalf("tool and submission rejected verified progress: %v, %v", toolErr, decodeErr)
			}
			result := event.Result
			if result.Outcome != workflow.OutcomePass || result.FailureClass != "" || result.InterruptionReason != "" || !result.Validation.Checkpoint {
				t.Fatal("optional note changed progress into a global interruption", result)
			}
			actual := ""
			if records := result.Validation.Execution.Records; len(records) != 0 {
				actual = records[0].CaseID
				if len(records) != 1 || records[0].Result != example.wantResult {
					t.Fatal("optional note changed the evidenced product verdict", records)
				}
			}
			issue := ""
			if issues := result.Validation.QACommandIssues; len(issues) != 0 {
				issue = issues[0].ActionID
			}
			if actual != example.wantCase || issue != example.wantIssue {
				t.Fatalf("progress lost original case or receipt identity: %q, %q", actual, issue)
			}
		})
	}
}

func TestSemanticRoleBodyRejectsMechanicalEnvelopeAndMixedInability(t *testing.T) {
	input := semanticInput()
	input.Handler = "engine.gate.v3"
	for _, raw := range []string{`{"outcome":"PASS","validation":{"status":"FAIL","findings":[]}}`, `{"status":"FAIL","findings":[],"failureClass":"BUSINESS_REJECT"}`, `{"status":"FAIL","findings":[],"interruptionReason":"cannot finish"}`, `{"interruptionReason":" "}`, `{"status":"PASS"}`, `{"status":"PASS","findings":[]} {"interruptionReason":"extra"}`} {
		if _, err := DecodeResultWithPaths(input, "result", []byte(raw), "actual-native-digest", []string{}); err == nil {
			t.Fatalf("invalid body accepted: %s", raw)
		}
	}
	input.Handler = "engine.qa.execution.v4"
	input.Validation.Execution = &qa.ExecutionBinding{}
	input.Validation.Whitelist = &qa.ApprovedWhitelist{}
	input.Validation.PendingCases = []string{"new"}
	input.Validation.RequiredCases = []string{"new"}
	input.Validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "new", Operations: []workflow.ExecutionOperationFact{{ActionID: "op", Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case:new"}}, Evidence: workflow.CheckEvidence{Tool: "native", Environment: "native"}}}}}
	if _, err := DecodeResultWithPaths(input, "result", []byte(`{"records":[{"case":1,"result":"UNKNOWN","comparison":"No actual judgment"}]}`), "actual-native-digest", []string{}); err == nil || !strings.Contains(err.Error(), "records 第 1 项（原编号 1）.result：不能填") {
		t.Fatal("unknown result accepted without native facts", err)
	}
}

func TestQAInterruptionFieldsFollowIssuedDuty(t *testing.T) {
	for _, commandDuty := range []bool{false, true} {
		input := semanticInput()
		input.Handler = definition.HandlerQAExecution
		if commandDuty {
			input.Validation.CommandCases = []string{"new"}
		} else {
			input.Validation.Execution = &qa.ExecutionBinding{}
			findingComparison(&input)
		}
		for _, restored := range []bool{false, true} {
			issued := input
			if restored {
				raw, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				issued = workflow.WorkerInput{}
				if err := json.Unmarshal(raw, &issued); err != nil {
					t.Fatal(err)
				}
				issued.Validation.Interruption = &workflow.RecoveryRecord{}
			}
			if commandDuty {
				result := decodeSemantic(t, issued, Interruption{InterruptionReason: "The original tool is unavailable"})
				if result.Outcome != workflow.OutcomeRuntimeError || result.Validation != nil {
					t.Fatalf("preparation interruption became completed evidence: %+v", result)
				}
			}
			for _, raw := range []string{
				`{"interruptionReason":"The original tool is unavailable","records":[]}`,
				`{"interruptionReason":"The original tool is unavailable","findings":[]}`,
				`{"interruptionReason":"The original tool is unavailable","records":null}`,
				`{"interruptionReason":"The original tool is unavailable","findings":null}`,
				`{"interruptionReason":"The original tool is unavailable","records":[null]}`,
				`{"interruptionReason":"The original tool is unavailable","commands":[]}`,
			} {
				if err := submissionError(issued, []byte(raw), nil, nil); err == nil {
					t.Fatalf("command duty=%t restored=%t accepted interruption without original evidence: %s", commandDuty, restored, raw)
				}
			}
		}
	}
}
