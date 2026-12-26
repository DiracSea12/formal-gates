//go:build !windows

package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/jsondoc"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

func TestCodexNativeObservationPreservesSemanticContract(t *testing.T) {
	t.Parallel()
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "run", Provider: "codex", Handler: "engine.validation.observation.v3", Pending: workflow.PendingAction{ActionID: "action", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}, Validation: &workflow.ValidationInput{Observation: &workflow.ObservationInput{WaveID: "wave", Scopes: []workflow.ObservationScope{{Mode: qa.ReviewBlackbox, ApprovedCases: []string{"case"}}}, GateImpacts: []workflow.ObservationGateImpact{{Gate: "quality"}}}}}
	domain := map[string]any{"scopes": []any{map[string]any{"cases": []any{1}, "reason": "The changed public behavior affects the original case"}}, "gateImpacts": []any{map[string]any{"decision": "RERUN", "reason": "The changed implementation affects this gate"}}}
	s := newCodexScenario(t)
	s.peer.Answer = codexPlain(t, domain).(map[string]any)
	source, err := s.execute(t)
	if err != nil {
		t.Fatal(err)
	}
	raw, digest, _, err := NativeResultEvidence("codex", s.directory, source, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	var actual map[string]any
	if err := json.Unmarshal(raw, &actual); err != nil {
		t.Fatal(err)
	}
	if !jsondoc.ValuesEqual(actual, domain) {
		t.Fatalf("native semantic submission changed semantic values: %s", raw)
	}
	event, err := worker.DecodeResultWithFacts(input, "result", raw, digest, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := event.Result.Validation.Observations
	if len(rows) != 2 || rows[0].Validation.Mode != qa.ReviewBlackbox || rows[1].Validation.Gate != "quality" {
		t.Fatal("semantic submission lost the original issued obligations")
	}
	before, err := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NativeJobSource("codex", s.directory, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("source observation repeated the semantic native call")
	}
}

func TestCodexNativeSemanticSubmissionsAndRecovery(t *testing.T) {
	t.Parallel()
	plan := nativeWorkerGranularityFixture()
	plan.Batches[0].Checks = []worker.Check{{Purpose: developmentplan.CheckFullBuild, Goal: "complete project build"}, {Purpose: developmentplan.CheckFullTests, Goal: "complete project tests"}}
	completedPlan := nativeWorkerGranularityFixture()
	completedPlan.Batches[0].NewArtifacts = nil
	batch := developmentplan.DevelopmentBatch{ID: "issued-batch", DoD: []developmentplan.DevelopmentCriterion{{ID: "issued-condition", Description: "declared behavior"}}}
	for _, sample := range []struct {
		name   string
		input  workflow.WorkerInput
		domain any
	}{
		{"readiness", workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.readiness.plan.v6", Provider: "codex", Pending: workflow.PendingAction{ActionID: "readiness", AttemptID: "readiness-attempt"}, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness, RequirementRevision: "confirmed"}}, worker.Review{Findings: []worker.Finding{}, GranularityReview: plan}},
		{"confirmed-batch", workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.development.batch.v6", Provider: "codex", Pending: workflow.PendingAction{ActionID: "development", AttemptID: "development-attempt"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: batch}}}, worker.Development{Summary: "implemented declared behavior", Completion: &worker.Completion{DoD: []string{"complete"}, Handoff: "ready for native integration"}}},
		{"autonomous-repair", workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.repair.v7", Provider: "codex", Pending: workflow.PendingAction{ActionID: "repair", AttemptID: "repair-attempt"}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}, worker.Repair{Summary: "implemented declared behavior", Completion: &worker.Completion{DoD: []string{"complete"}, Handoff: "ready for approved checks"}, GranularityReview: completedPlan}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			domain := codexPlain(t, sample.domain).(map[string]any)
			scenario := newCodexScenario(t)
			if sample.name == "autonomous-repair" {
				scenario.request["read_only"] = false
				scenario.peer.Reverse = []any{
					map[string]any{"method": "item/tool/call", "params": map[string]any{"callId": "list", "tool": "workspace", "arguments": map[string]any{"action": "list"}}},
					map[string]any{"method": "item/tool/call", "params": map[string]any{"callId": "create", "tool": "workspace", "arguments": map[string]any{"action": "create", "name": "app.go", "content": "package app\n"}}},
				}
				scenario.peer.Replies = []any{
					map[string]any{"success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": `{"entries":[],"from":1,"listing":1,"to":0,"total":0}`}}},
					map[string]any{"success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": `{"written":true}`}}},
				}
			}
			scenario.peer.Answer = codexPlain(t, domain).(map[string]any)
			source, err := scenario.execute(t)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := readJSONFile(filepath.Join(scenario.directory, "answer.json"))
			if err != nil || !jsondoc.ValuesEqual(answer, domain) {
				t.Fatalf("domain result = %v %v", answer, err)
			}
			expectedSemantic, _ := json.Marshal(scenario.peer.Answer)
			semantic, err := os.ReadFile(filepath.Join(scenario.directory, "answer.json"))
			if err != nil || !bytes.Equal(semantic, expectedSemantic) {
				t.Fatal("canonical submitted semantics were rewritten")
			}
			normalized, digest, _, err := NativeResultEvidence("codex", scenario.directory, source, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			paths := []string{}
			if sample.name == "autonomous-repair" {
				entries, err := os.ReadDir(scenario.workspace)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if !entry.IsDir() {
						paths = append(paths, entry.Name())
					}
				}
				if !bytes.Equal(readTestFileBytes(t, filepath.Join(scenario.workspace, "app.go")), []byte("package app\n")) {
					t.Fatal("original workspace tool did not create the reported artifact")
				}
			}
			event, err := worker.DecodeResultWithFacts(sample.input, "native-result", normalized, digest, paths, nil)
			if err != nil {
				t.Fatal(err)
			}
			switch sample.name {
			case "readiness":
				if err := developmentplan.ValidateGranularity(event.Result.Review.GranularityReview); err != nil {
					t.Fatal(err)
				}
			case "confirmed-batch":
				if event.Result.Validation.Development.Completion.DoD[batch.DoD[0].ID] != "complete" {
					t.Fatal("completion lost the original issued DoD binding")
				}
			case "autonomous-repair":
				plan := event.Result.Validation.GranularityReview
				if err := developmentplan.ValidateGranularity(plan); err != nil {
					t.Fatal(err)
				}
				if len(plan.Batches) != 1 || plan.Batches[0].Spike || plan.Batches[0].Route != nil {
					t.Fatal("completed repair must retain one deliverable batch and the bound gate selection")
				}
				if event.Result.Validation.Development.Completion.DoD[plan.Batches[0].DoD[0].ID] != "complete" {
					t.Fatal("single repair plan completion lost its program-assigned criterion")
				}
			}
			rpc, err := os.ReadFile(filepath.Join(scenario.config, "rpc.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := codexNative.reconcile(scenario.directory, map[string]any{"exit_code": 0}, ExecutionServices{})
			if err != nil || !jsondoc.ValuesEqual(recovered, source) {
				t.Fatalf("recovered source = %v %v", recovered, err)
			}
			repeated, _ := os.ReadFile(filepath.Join(scenario.config, "rpc.jsonl"))
			repeatedSemantic, _ := os.ReadFile(filepath.Join(scenario.directory, "answer.json"))
			if !bytes.Equal(rpc, repeated) || !bytes.Equal(semantic, repeatedSemantic) {
				t.Fatal("recovery replayed work or changed canonical semantics")
			}
			if jsondoc.Get(source, "usage_evidence") == nil {
				t.Fatal("original native usage evidence missing")
			}
		})
	}
}

func TestCodexNativeRepairCompletionAlternatives(t *testing.T) {
	t.Parallel()
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.repair.v7", Provider: "codex", Pending: workflow.PendingAction{ActionID: "repair"}, ApprovedChecks: []developmentplan.DevelopmentCheck{{ID: "approved-build", Purpose: developmentplan.CheckFullBuild, Command: "go build ./..."}, {ID: "approved-tests", Purpose: developmentplan.CheckFullTests, Command: "go test -timeout=0 ./..."}, {ID: "approved-local", Command: "original-local-oracle"}}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
	input.RepairChecks = input.ApprovedChecks[:2]
	for _, name := range []string{"small-repair", "single-completion", "split-plan"} {
		t.Run(name, func(t *testing.T) {
			result := worker.Repair{Summary: "Implemented the confirmed command"}
			if name != "small-repair" {
				plan := nativeWorkerGranularityFixture()
				plan.Batches[0].Checks = []worker.Check{{Reuse: 3}, {Command: "new-local-oracle"}}
				if name == "split-plan" {
					second := plan.Batches[0]
					second.NewArtifacts = []string{"utility.go"}
					plan.Batches = append(plan.Batches, second)
					result.Summary = ""
				} else {
					plan.Batches[0].NewArtifacts = nil
					result.Completion = &worker.Completion{DoD: []string{"Implemented"}, Handoff: "Ready for approved checks"}
				}
				result.GranularityReview = plan
			}
			domain := codexPlain(t, result).(map[string]any)
			s := newCodexScenario(t)
			s.peer.Answer = codexPlain(t, domain).(map[string]any)
			source, err := s.execute(t)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := readJSONFile(filepath.Join(s.directory, "answer.json"))
			if err != nil || !jsondoc.ValuesEqual(answer, domain) {
				t.Fatalf("native repair altered its semantic branch: %v %v", answer, err)
			}
			normalized, digest, _, err := NativeResultEvidence("codex", s.directory, source, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			event, err := worker.DecodeResultWithFacts(input, "result", normalized, digest, []string{}, nil)
			if err != nil {
				t.Fatalf("normalized repair no longer satisfies the domain contract: %v", err)
			}
			if name != "small-repair" {
				batch := event.Result.Validation.GranularityReview.Batches[0]
				if !reflect.DeepEqual(batch.Checks[:3], input.ApprovedChecks) || batch.Checks[3].Command != "new-local-oracle" {
					t.Fatal("native check union changed original approved or authored values")
				}
				if name == "single-completion" && len(batch.Artifacts) != 0 {
					t.Fatal("native repair invented artifacts outside its supplied original facts")
				}
			}
			if _, err := codexVerifySource(s.directory, source, ExecutionServices{}); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(s.directory, "answer.json"))
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := codexNative.reconcile(s.directory, map[string]any{"exit_code": 0}, ExecutionServices{})
			if err != nil || !jsondoc.ValuesEqual(recovered, source) {
				t.Fatalf("native repair recovery changed source: %v %v", recovered, err)
			}
			after, err := os.ReadFile(filepath.Join(s.directory, "answer.json"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("repair recovery rewrote the native original output")
			}
		})
	}
}

func TestCodexQAEvidenceComparisonFollowsTheCurrentDuty(t *testing.T) {
	t.Parallel()
	s := newCodexScenario(t)
	s.request["read_only"] = true
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.execution.v4", Provider: "codex", Pending: workflow.PendingAction{ActionID: "qa-action", AttemptID: "qa-attempt"}, Validation: &workflow.ValidationInput{CommandCases: []string{"normal"}, Manifest: qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "normal", Steps: "Print accepted", Oracle: "stdout is accepted"}}}}}
	commands := map[string]any{"commands": []any{map[string]any{"case": 1, "operations": []any{map[string]any{"kind": "ARGV", "argv": []any{"printf", "accepted"}}}}}}
	prepare := func(prompt string) {
		t.Helper()
		material := worker.Material{Input: input, ReadOnly: true, Prompt: prompt}
		path := filepath.Join(s.directory, "material.json")
		if err := os.MkdirAll(s.directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeAtomicJSON(path, material); err != nil {
			t.Fatal(err)
		}
		s.request["prompt"] = material.Prompt
		s.request["engine"] = map[string]any{"workerMaterial": map[string]any{"path": path, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID, "readOnly": true}}
	}
	execute := func() map[string]any {
		t.Helper()
		s.save(t)
		originalRequest := codexPlain(t, s.request)
		services := ExecutionServices{AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
			if directory != s.directory || !jsondoc.ValuesEqual(request, originalRequest) {
				return worker.WorkspaceAccess{}, fmt.Errorf("fixture admission differs from the current issued request")
			}
			return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
		}}
		source, err := codexNative.run(s.request, s.directory, services)
		if err != nil {
			stderr, _ := os.ReadFile(filepath.Join(s.directory, "host.stderr"))
			t.Fatalf("%v; peer stderr: %s", err, stderr)
		}
		if _, err := codexVerifySource(s.directory, source, ExecutionServices{}); err != nil {
			t.Fatal(err)
		}
		return source
	}
	prepare("Write the commands of the approved cases")
	s.peer.Answer = codexPlain(t, commands).(map[string]any)
	originalDirectory := s.directory
	original := execute()
	originalEvidence, err := NativeWorkerResultEvidence("codex", originalDirectory, original, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	commandEvent, err := worker.DecodeResultWithFacts(input, "command-result", originalEvidence.Answer, originalEvidence.Digest, nil, nil)
	if err != nil || commandEvent.Result.ActionID != input.Pending.ActionID || len(commandEvent.Result.Validation.QACommands) != 1 {
		t.Fatalf("original command submission lost its issued action: %v %v", commandEvent, err)
	}
	toolPath := filepath.Join(s.config, jsondoc.Text(original["identity"])+".tools.json")
	declaration, err := os.ReadFile(toolPath)
	if err != nil {
		t.Fatal(err)
	}
	format, err := worker.ResultSchema(input)
	if err != nil {
		t.Fatal(err)
	}
	var tools []any
	if err := json.Unmarshal(declaration, &tools); err != nil || len(tools) != 2 || !jsondoc.ValuesEqual(jsondoc.Get(tools[1], "inputSchema"), codexPlain(t, format)) {
		t.Fatalf("original native declaration lost the format of its duty: %s %v", declaration, err)
	}
	s.directory = filepath.Join(filepath.Dir(originalDirectory), "comparison")
	input.Validation.CommandCases = nil
	input.Validation.Execution = &qa.ExecutionBinding{}
	input.Validation.Whitelist = &qa.ApprovedWhitelist{Entries: []qa.WhitelistEntry{{CaseID: "normal"}}}
	input.Validation.RequiredCases, input.Validation.PendingCases = []string{"normal"}, []string{"normal"}
	input.Validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "normal", Operations: []workflow.ExecutionOperationFact{{ActionID: "original-execution", Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{CaseID: "normal", Source: "case:normal", Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"printf", "accepted"}}}}, Evidence: workflow.CheckEvidence{ExitCode: 0, StdoutText: "accepted", Invocation: `["printf","accepted"]`}}}}}
	prepare("Compare only the current approved duty")
	oldBody, _ := json.Marshal(commands)
	_, oldError := worker.DecodeSubmission(input, oldBody, nil, nil)
	if oldError == nil {
		t.Fatal("old command body remained valid in the comparison phase")
	}
	errorBody, _ := json.Marshal(map[string]any{"error": oldError.Error(), "requirementRejected": true})
	s.peer.Reverse = []any{map[string]any{"method": "item/tool/call", "params": map[string]any{"callId": "old-command", "tool": nativeSemanticTool, "arguments": commands}}}
	s.peer.Replies = []any{map[string]any{"success": false, "contentItems": []any{map[string]any{"type": "inputText", "text": string(errorBody)}}}}
	s.peer.Answer = map[string]any{"records": []any{map[string]any{"case": 1, "result": "EXECUTED_PASS", "comparison": "Original stdout accepted and exit zero match the approved oracle"}}}
	comparison := execute()
	if comparison["identity"] == original["identity"] || jsondoc.ValuesEqual(comparison["native_turn"], original["native_turn"]) {
		t.Fatal("the independently opened comparison reused another execution's native identity")
	}
	retained, err := os.ReadFile(toolPath)
	if err != nil || !bytes.Equal(declaration, retained) {
		t.Fatal("the comparison rewrote the original tool declaration", err)
	}
	comparisonTools := filepath.Join(s.config, jsondoc.Text(comparison["identity"])+".tools.json")
	comparisonDeclaration := readBytes(t, comparisonTools)
	if err := json.Unmarshal(comparisonDeclaration, &tools); err != nil || len(tools) != 2 || !jsondoc.ValuesEqual(jsondoc.Get(tools[1], "inputSchema"), codexPlain(t, format)) {
		t.Fatalf("the comparison changed the format of its duty: %s %v", comparisonDeclaration, err)
	}
	evidence, err := NativeWorkerResultEvidence("codex", s.directory, comparison, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, "comparison-result", evidence.Answer, evidence.Digest, nil, nil)
	if err != nil || event.Result.ActionID != input.Pending.ActionID || len(event.Result.Validation.Execution.Records) != 1 || event.Result.Validation.Execution.Records[0].CaseID != "normal" || event.Result.Validation.Execution.Records[0].Result != qa.ExecutedPass {
		t.Fatalf("current semantic result lost its original duty: %+v %v", event, err)
	}
	comparisonTurn := jsondoc.Text(comparison["native_turn"])
	calls := bytes.Split(bytes.TrimSpace(readBytes(t, filepath.Join(s.directory, worker.ToolCallsFile))), []byte{'\n'})
	if len(calls) != 2 {
		t.Fatalf("expected one rejected and one accepted comparison call, got %d", len(calls))
	}
	rejection, err := jsondoc.Decode(calls[0])
	params := jsondoc.Get(jsondoc.Get(rejection, "request"), "params")
	if err != nil || jsondoc.Get(params, "callId") != "old-command" || jsondoc.Get(params, "tool") != nativeSemanticTool ||
		jsondoc.Get(params, "turnId") != comparisonTurn || !jsondoc.ValuesEqual(jsondoc.Get(params, "arguments"), commands) ||
		jsondoc.Get(jsondoc.Get(rejection, "result"), "success") != false {
		t.Fatalf("original comparison call did not reject the previous command: %v %v", rejection, err)
	}
	facts, err := nativeToolFacts(s.directory, readNativeRequest)
	if err != nil || len(facts) != 2 {
		t.Fatalf("expected only the command and comparison results: %v %v", facts, err)
	}
	for index, issued := range []struct {
		directory, turn string
		answer          []byte
	}{
		{originalDirectory, jsondoc.Text(original["native_turn"]), originalEvidence.Answer},
		{s.directory, comparisonTurn, evidence.Answer},
	} {
		fact := facts[index]
		if fact.Kind != "semantics" || fact.Action != input.Pending.ActionID || !vcs.SamePath(fact.Job, issued.directory) ||
			fact.TurnID != issued.turn || !bytes.Equal(fact.Content, issued.answer) {
			t.Fatalf("semantic evidence belongs to a different issued result: %+v", fact)
		}
	}
	before, _ := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
	recovered, err := codexNative.reconcile(s.directory, map[string]any{"exit_code": 0}, ExecutionServices{})
	after, _ := os.ReadFile(filepath.Join(s.config, "rpc.jsonl"))
	if err != nil || !jsondoc.ValuesEqual(comparison, recovered) || !bytes.Equal(before, after) || nativePeerTurns(t, s) != 2 {
		t.Fatal("comparison recovery replayed work or changed its original source", err)
	}
	t.Log("the comparison duty rejected command authoring without another result fact; the declared format and the original source remained unchanged")
}
