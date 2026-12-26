package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

func TestNativeValidationFindingCanBeCorrectedBeforePublication(t *testing.T) {
	for _, handler := range []string{definition.HandlerGate, definition.HandlerQAExecution} {
		t.Run(handler, func(t *testing.T) {
			input := qaComparisonInput(qa.ReviewWhitebox)
			input.Handler = handler
			binding := workflow.WorkBinding{Task: workflow.TaskKey{Node: "validation", Step: definition.StepID(handler), Scope: "wave:quality"}, WaveID: "wave", RequirementRevision: "confirmed", Generation: 1}
			input.Validation.Binding = binding
			input.Validation.SourceResult = "original-predecessor"
			directory := nativeSchemaToolFixture(t, "", "dsh", input)
			workspace := filepath.Join(filepath.Dir(filepath.Dir(directory)), "workspace")
			const original = "invalid input: rejected\nvalid input: queued\n"
			if err := os.WriteFile(filepath.Join(workspace, "result.txt"), []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			body := map[string]any{}
			if handler == definition.HandlerQAExecution {
				body["records"] = []worker.Observation{
					{Case: 2, Comparison: "Invalid input was rejected with the expected error", Result: qa.ExecutedPass},
					{Case: 1, Comparison: "Valid input was queued instead of being processed", Result: qa.ExecutedFail},
				}
			}
			finding := worker.Finding{
				Title: "Valid input queued", Severity: "P1", SeverityRationale: "Normal documented input has no route to a processed result",
				Requirement: "AC-001", NormalPath: "Submit valid input", ActualError: "The command only queues valid input.",
				DeferralImpact: "Users cannot get the promised result.", SuggestedChange: "Process accepted input and return its result.",
				Message: "The result for the valid input was only queued.",
			}
			submit := func() (any, []byte) {
				t.Helper()
				body["findings"] = []worker.Finding{finding}
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				var canonical map[string]any
				if err := json.Unmarshal(raw, &canonical); err != nil {
					t.Fatal(err)
				}
				raw, err = json.Marshal(canonical)
				if err != nil {
					t.Fatal(err)
				}
				return semanticAdmissionCall(t, directory, string(raw)), raw
			}
			finding.Locations = []worker.Location{{Listing: 1, Entry: 1}}
			if reply, _ := submit(); jsondoc.Get(reply, "isError") != true || !strings.Contains(jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text")), "findings 第 1 项.locations 第 1 项：listing 1 不是本次读取或列表得到的编号") {
				t.Fatalf("unpublished location must report its original lookup error: %v", reply)
			}
			if facts := semanticAdmissionFacts(t, directory); len(facts) != 0 {
				t.Errorf("rejected submission published %d facts", len(facts))
			}

			listing, failed := workspaceMCP(t, directory, map[string]any{"action": "list"})
			entries := jsondoc.List(listing["entries"])
			if failed || len(entries) != 1 || jsondoc.Get(entries[0], "name") != "result.txt" {
				t.Fatalf("did not list the original fixture file: %v", listing)
			}
			read, failed := workspaceMCP(t, directory, map[string]any{"action": "read", "listing": listing["listing"], "entry": jsondoc.Get(entries[0], "entry")})
			lines := jsondoc.List(read["lines"])
			if failed || len(lines) != 2 || strings.TrimSpace(jsondoc.Text(lines[1])) != "valid input: queued" {
				t.Fatalf("did not read the original source line: %v", read)
			}
			finding.Locations = []worker.Location{{Read: intOf(read["read"]), Line: 2}}
			var submitted []byte
			for range 2 {
				reply, raw := submit()
				response := jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(reply, "content"))[0], "text"))
				result, err := jsondoc.Decode([]byte(response))
				if jsondoc.Get(reply, "isError") != false || err != nil || jsondoc.Get(result, "submitted") != true || intOf(jsondoc.Get(result, "fact")) != 3 {
					t.Fatalf("same invocation must accept the corrected finding and replay its fact: %v", reply)
				}
				submitted = raw
			}
			tools, err := newNativeWorkspaceTools(directory, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			if len(tools.facts) != 3 || string(tools.facts[1].Content) != original {
				t.Fatalf("listing, read and corrected submission must retain their original evidence: %+v", tools.facts)
			}
			fact := tools.facts[2]
			if fact.Kind != "semantics" || fact.Job != directory || fact.Action != "original-action" || fact.RequestDigest != tools.requestDigest || fact.SourceResult != input.Validation.SourceResult || !bytes.Equal(fact.Content, submitted) {
				t.Fatalf("corrected fact lost its issued identity or original content: %+v", fact)
			}
			restored, err := submittedSemantics(directory, ExecutionServices{})
			if err != nil || !bytes.Equal(restored, submitted) {
				t.Fatalf("could not recover the same accepted body: %s %v", restored, err)
			}
			event, err := worker.DecodeResultWithFacts(tools.material.Input, "validation", restored, "native-source", nil, workerLocationFacts(tools.facts))
			if err != nil {
				t.Fatal(err)
			}
			want := review.Finding{Title: finding.Title, Severity: finding.Severity, SeverityRationale: finding.SeverityRationale, Requirement: finding.Requirement, NormalPath: finding.NormalPath, ActualError: finding.ActualError, DeferralImpact: finding.DeferralImpact, SuggestedChange: finding.SuggestedChange, Message: finding.Message, Locations: []string{"result.txt:2"}}
			result := event.Result
			if result.ActionID != "original-action" || result.Provider != "dsh" || result.Outcome != workflow.OutcomePass || result.SourceResult != fact.SourceResult || result.Validation.Binding != binding || result.Validation.Status != workflow.OutcomeFail || result.Validation.Checkpoint || !reflect.DeepEqual(result.Validation.Findings, []review.Finding{want}) {
				t.Fatalf("corrected submission changed its issued binding, verdict or finding: %+v", result.Validation)
			}
		})
	}
}

func TestNativeValidationFindingAllowsEmptyVerdictsAndQACheckpoints(t *testing.T) {
	const finding = `{"actualError":"Valid input remains queued.","deferralImpact":"Users wait for the result.","message":"The result was only queued.","severity":"P1","suggestedChange":"Process the input.","title":"Result stays queued"}`
	const records = `[{"case":2,"comparison":"Invalid input was rejected as required","result":"EXECUTED_PASS"}]`
	submit := func(t *testing.T, input workflow.WorkerInput, body string) *workflow.WorkerResultPayload {
		t.Helper()
		directory := nativeSchemaToolFixture(t, "", "dsh", input)
		for range 2 {
			if reply := semanticAdmissionCall(t, directory, body); jsondoc.Get(reply, "isError") != false {
				t.Fatalf("legal result or its replay was rejected: %v", reply)
			}
		}
		tools, err := newNativeWorkspaceTools(directory, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		if len(tools.facts) != 1 || tools.facts[0].Kind != "semantics" || string(tools.facts[0].Content) != body {
			t.Fatalf("result or replay changed the original submission: %+v", tools.facts)
		}
		event, err := worker.DecodeResultWithFacts(tools.material.Input, "validation", tools.facts[0].Content, "native-source", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return event.Result
	}

	t.Run("empty-gate", func(t *testing.T) {
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: definition.HandlerGate, Validation: &workflow.ValidationInput{}}
		result := submit(t, input, `{"findings":[]}`)
		if result.Outcome != workflow.OutcomePass || result.Validation == nil || result.Validation.Checkpoint || result.Validation.Status != workflow.OutcomePass || len(result.Validation.Findings) != 0 {
			t.Fatalf("empty gate finding list changed its PASS: %+v", result)
		}
	})

	t.Run("interrupted-qa", func(t *testing.T) {
		input := workflow.WorkerInput{
			InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: definition.HandlerQAExecution,
			Validation: &workflow.ValidationInput{CommandCases: []string{"accept"}, CommandSources: []string{"case:accept"}},
		}
		const reason = "verification executable sample is unavailable on PATH"
		result := submit(t, input, `{"blockingFact":"TOOL_UNAVAILABLE","interruptionReason":"`+reason+`"}`)
		if result.Outcome != workflow.OutcomeRuntimeError || result.FailureClass != definition.FailureAgentRecoverable || result.BlockingFact != "TOOL_UNAVAILABLE" || result.InterruptionReason != reason || result.Validation != nil {
			t.Fatalf("preparation lost its interruption or published a verdict: %+v", result)
		}
	})

	t.Run("partial-qa", func(t *testing.T) {
		input := qaComparisonInput(qa.ReviewWhitebox)
		plain := submit(t, input, `{"findings":[`+finding+`],"records":`+records+`}`)
		noted := submit(t, input, `{"findings":[`+finding+`],"interruptionReason":"Waiting for the other operation","records":`+records+`}`)
		for _, result := range []*workflow.WorkerResultPayload{plain, noted} {
			if result.Outcome != workflow.OutcomePass || result.FailureClass != "" || result.BlockingFact != "" || result.InterruptionReason != "" || result.Validation == nil || !result.Validation.Checkpoint || result.Validation.Status != "" {
				t.Fatalf("comparison progress became an interruption or final verdict: %+v", result)
			}
		}
		if !reflect.DeepEqual(plain.Validation, noted.Validation) {
			t.Fatalf("comparison note changed the checkpoint: %+v vs %+v", plain.Validation, noted.Validation)
		}
		result := plain.Validation
		want := review.Finding{
			Title: "Result stays queued", Severity: "P1", Locations: []string{},
			ActualError: "Valid input remains queued.", DeferralImpact: "Users wait for the result.",
			SuggestedChange: "Process the input.", Message: "The result was only queued.",
		}
		if !reflect.DeepEqual(result.Findings, []review.Finding{want}) {
			t.Fatalf("checkpoint changed the partial finding: %+v", result.Findings)
		}
		report := result.Execution
		edges := input.Validation.Whitelist.Entries
		if report == nil || len(report.Records) != 1 || !reflect.DeepEqual(report.NotExecuted, edges[1:]) {
			t.Fatalf("checkpoint changed completed or unfinished cases: %+v", report)
		}
		completed := report.Records[0]
		if !completed.Matches(edges[0]) || completed.Result != qa.ExecutedPass || completed.Comparison != "Invalid input was rejected as required" || completed.Provenance != qa.ProvenanceExecuted {
			t.Fatalf("checkpoint changed the completed comparison: %+v", completed)
		}
	})
}
