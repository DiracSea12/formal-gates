package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func TestCodexQADeclarationKeepsOriginalThreadToolsAcrossCheckpoint(t *testing.T) {
	input := nativeSchemaRoleInputs()["execution-commands"]
	input.Provider = "codex"
	input.Pending = workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}
	input.RequirementDocument.Content = "Original requirement"
	input.Validation.Manifest = qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}, Cases: []qa.AcceptanceCase{{CaseID: "case"}}}
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "qa-execution-blackbox"}}}
	issued, err := worker.Render(input, catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := &nativeWorkspaceTools{provider: input.Provider, readOnly: true, material: &issued}
	original, err := tools.projectedSchemas(nil)
	if err != nil {
		t.Fatal(err)
	}
	comparison := input
	validation := *input.Validation
	comparison.Validation = &validation
	validation.CommandCases = nil
	validation.RequiredCases, validation.PendingCases = []string{"case"}, []string{"case"}
	validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "case", Operations: []workflow.ExecutionOperationFact{{
		Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case:case", Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"app"}}}},
		Evidence:   workflow.CheckEvidence{ExitCode: 0, StdoutText: "original output"},
	}}}}
	resumed, err := tools.projectedSchemas(&comparison)
	if err != nil || !jsondoc.ValuesEqual(original, resumed) {
		t.Fatalf("QA context progress changed the original Codex declaration: %v", err)
	}
	current, err := worker.ContextSections(tools.material.Input)
	if err != nil || len(current["calls"]) != 0 || len(current["facts"]) != 1 {
		t.Fatalf("resumed workspace did not expose the current comparison facts: %v", err)
	}
}

func TestCodexDesignDeclarationKeepsCheckpointStreamsAndPermissions(t *testing.T) {
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		t.Run(string(kind), func(t *testing.T) {
			input := nativeSchemaRoleInputs()[string(kind)+"-design-affected"]
			input.Provider = "codex"
			input.Pending = workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}
			input.RequirementDocument.Content = "Original requirement"
			catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "qa-design-blackbox"}, {ID: "qa-design-whitebox"}}}
			issued, err := worker.Render(input, catalog, nil)
			if err != nil {
				t.Fatal(err)
			}
			tools := &nativeWorkspaceTools{provider: input.Provider, readOnly: issued.ReadOnly, material: &issued}
			original, err := tools.projectedSchemas(nil)
			if err != nil {
				t.Fatal(err)
			}
			next := input
			v := *input.Validation
			next.Validation = &v
			v.SourceResult = "accepted design"
			v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "case", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"app"}, Stdin: "original input"}}}}
			continued, err := tools.projectedSchemas(&next)
			if err != nil || !jsondoc.ValuesEqual(original, continued) {
				t.Fatal("a new design input stream replaced the registered tools", err)
			}
			sections, err := worker.ContextSections(tools.material.Input)
			if err != nil || len(sections["approvedStdin"]) != 1 || sections["approvedStdin"][0].(worker.ContextStreams)[1] != "original input" {
				t.Fatal("the current design input was not available to the original writer", err)
			}
			writable := slices.Contains(declaredWorkspaceActions(continued[0]), "create")
			if writable != (kind == qa.ReviewWhitebox) || writable == tools.readOnly {
				t.Fatal("a design checkpoint changed the original workspace permissions")
			}
		})
	}
}

// declaredWorkspaceActions lists the actions that a workspace tool declares.
func declaredWorkspaceActions(tool any) []string {
	body, _ := json.Marshal(tool)
	var declared struct {
		InputSchema struct {
			Properties struct {
				Action struct{ Enum []string }
			}
		}
	}
	_ = json.Unmarshal(body, &declared)
	return declared.InputSchema.Properties.Action.Enum
}

func nativeSchemaRoleInputs() map[string]workflow.WorkerInput {
	inputs := map[string]workflow.WorkerInput{}
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7", "engine.merge.resolve.v3", "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.repair.verify.v2", "engine.gate.v3"} {
		input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: handler, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
		inputs[handler] = input
	}
	caseReview := inputs[definition.HandlerQAReview].Validation
	caseReview.ReviewScope = qa.ScopeFull
	caseReview.Manifest = qa.AcceptanceManifest{
		Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox},
		Sources: []string{"invalid-input"}, Points: []qa.AcceptancePoint{{PointID: "diagnostic"}},
		Cases:       []qa.AcceptanceCase{{CaseID: "reject", SharedSteps: []string{"prepare"}}},
		SharedSteps: []qa.SharedStep{{ID: "prepare", Procedure: "Create an input missing a required field"}},
		Edges:       []qa.CoverageEdge{{ReviewKind: qa.ReviewWhitebox, SourceID: "invalid-input", PointID: "diagnostic", CaseID: "reject"}},
	}
	for _, action := range []review.Action{review.ProductReview, review.StartReadiness} {
		inputs[string(action)] = workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.review.worker.v3", Review: &workflow.WorkerReviewInput{Action: action}}
	}
	inputs[string(review.StartReadiness)] = workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.readiness.plan.v6", Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}, ApprovedPlan: &plan.GranularityReview{Batches: []plan.DevelopmentBatch{{ID: "usage"}}}, AvailableRouteCandidates: []string{"quality"}}
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		inputs[handler+"/issued"] = workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: handler, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "owned", DoD: []plan.DevelopmentCriterion{{ID: "behavior", Description: "public behavior"}}}}, Repair: &workflow.RepairInput{}}}
	}
	commands := inputs[definition.HandlerQAExecution]
	commands.Validation = &workflow.ValidationInput{CommandCases: []string{"case"}, Manifest: qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "case"}}}}
	inputs["execution-commands"] = commands
	comparison := inputs[definition.HandlerQAExecution].Validation
	comparison.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "case"}}
	comparison.Execution = &qa.ExecutionBinding{}
	comparison.Whitelist = &qa.ApprovedWhitelist{Entries: []qa.WhitelistEntry{{ReviewKind: qa.ReviewBlackbox, SourceID: "source", PointID: "point", CaseID: "case"}}}
	comparison.RequiredCases, comparison.PendingCases = []string{"case"}, []string{"case"}
	comparison.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "case", Operations: []workflow.ExecutionOperationFact{{ActionID: "original-operation",
		Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case:case", Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"app"}}}},
		Evidence:   workflow.CheckEvidence{ExitCode: 0, StdoutText: "original output"},
	}}}}
	inputs["repair-case-impact"] = workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.repair.v7", ApprovedChecks: []plan.DevelopmentCheck{{ID: "build", Purpose: plan.CheckFullBuild, Command: "project-build"}}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}, Contract: &qa.CoverageContract{Manifests: []qa.AcceptanceManifest{{Cases: []qa.AcceptanceCase{{CaseID: "case"}}}}}}}
	inputs[definition.HandlerValidationObservation] = workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: definition.HandlerValidationObservation, Validation: &workflow.ValidationInput{Observation: &workflow.ObservationInput{Scopes: []workflow.ObservationScope{{Mode: qa.ReviewBlackbox, ApprovedCases: []string{"case"}}}, GateImpacts: []workflow.ObservationGateImpact{{Gate: "quality"}}}}}
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		for _, affected := range []bool{false, true} {
			manifest := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: kind}, Cases: []qa.AcceptanceCase{{CaseID: "case", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"app"}}}}}}
			validation := &workflow.ValidationInput{Manifest: manifest}
			name := string(kind) + "-design"
			if affected {
				name += "-affected"
				validation.AffectedCases = []string{"case"}
			}
			design := inputs[definition.HandlerQADesign]
			design.Validation = validation
			inputs[name] = design
		}
	}
	for name, input := range inputs {
		input.Provider, input.Pending = "zcode", workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}
		inputs[name] = input
	}
	return inputs
}

func nativeSchemaToolFixture(t *testing.T, directory, provider string, input workflow.WorkerInput) string {
	t.Helper()
	if directory == "" {
		directory = filepath.Join(t.TempDir(), "action", "call")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(filepath.Dir(filepath.Dir(directory)), "workspace")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	input.Provider = provider
	input.Pending = workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}
	if provider == "zcode" && input.RunID == "" {
		input.RunID = "run"
	}
	materialPath := filepath.Join(directory, "material.json")
	if err := writeAtomicJSON(materialPath, worker.Material{Input: input, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	engine := map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID}}
	request := map[string]any{"provider": provider, "workspace": workspace, "read_only": true, "engine": engine}
	if provider == "zcode" {
		proof, err := fileProofOf(materialPath)
		if err != nil {
			t.Fatal(err)
		}
		engine["root"], engine["runId"] = workspace, input.RunID
		engine["workerMaterial"] = workflow.WorkerMaterial{Path: materialPath, Digest: "sha256:" + jsondoc.Text(proof["sha256"]), ReadOnly: true,
			ActionID: input.Pending.ActionID, AttemptID: input.Pending.AttemptID}
		engine["execution"] = workflow.ExecutionRef{RunID: input.RunID, Task: workflow.TaskKey{Node: "validation", Step: "worker", Scope: input.Handler},
			Generation: 1, AttemptID: input.Pending.AttemptID, ExecutionID: "execution-" + filepath.Base(directory)}
		const prompt = "Current issued worker input"
		request["prompt"] = prompt
		zcodeSchemaToolTurnFixture(t, directory, prompt)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	return directory
}

const zcodeSchemaSession = "schema-session"

func zcodeSchemaTurnID(directory string) string { return "turn-" + filepath.Base(directory) }

func zcodeSchemaToolTurnFixture(t *testing.T, directory, prompt string) {
	t.Helper()
	input := "formal-gates-" + filepath.Base(directory)
	ack := map[string]any{"sessionId": zcodeSchemaSession, "accepted": true, "stateRevision": 1}
	binding := map[string]any{"sessionId": zcodeSchemaSession, "inputId": input, "sendAcknowledgement": ack}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), binding); err != nil {
		t.Fatal(err)
	}
	var journal bytes.Buffer
	frames := []any{
		map[string]any{"request": map[string]any{"id": "send", "method": "session/send", "params": map[string]any{
			"sessionId": zcodeSchemaSession, "inputId": input, "content": prompt,
		}}},
		map[string]any{"id": "send", "result": ack},
		map[string]any{"method": "session/event", "params": map[string]any{"sessionId": zcodeSchemaSession, "turnId": zcodeSchemaTurnID(directory),
			"type": "turn.started", "seq": 1, "payload": map[string]any{"inputId": input}}},
	}
	for _, frame := range frames {
		if err := json.NewEncoder(&journal).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), journal.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

func nativeSchemaSemanticRequest(t *testing.T, directory string, arguments any) any {
	t.Helper()
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"name": nativeSemanticTool, "arguments": arguments}
	if jsondoc.Get(request, "provider") == "zcode" {
		workspace := jsondoc.Get(request, "workspace")
		params["_meta"] = map[string]any{"session_id": zcodeSchemaSession, "turn_id": zcodeSchemaTurnID(directory),
			"runtime_scope": "main", "workspace_path": workspace, "workspace_key": workspace}
	}
	return nativeSchemaToolRequest(t, directory, "tools/call", params)
}

func nativeSchemaToolRequest(t *testing.T, directory, method string, params any) any {
	t.Helper()
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	services := ExecutionServices{AdmitWorkspace: nativeToolAdmission}
	if code := NativeTools(directory, bytes.NewReader(request), &out, &errout, services); code != 0 {
		t.Fatalf("original MCP exit %d: %s", code, &errout)
	}
	reply, err := jsondoc.Decode(out.Bytes())
	if err != nil || jsondoc.Get(reply, "jsonrpc") != "2.0" || !jsondoc.ValuesEqual(jsondoc.Get(reply, "id"), 1) || jsondoc.Get(reply, "error") != nil {
		t.Fatalf("original MCP response: %s %v", out.Bytes(), err)
	}
	return jsondoc.Get(reply, "result")
}

func TestEveryHostDeclaresTheSameFlatToolsForADuty(t *testing.T) {
	for name, input := range nativeSchemaRoleInputs() {
		t.Run(name, func(t *testing.T) {
			format, err := worker.ResultSchema(input)
			if err != nil {
				t.Fatal(err)
			}
			for _, provider := range []string{"zcode", "codex", "claude", "cursor", "dsh", "workbuddy", "devin", ""} {
				t.Run(provider, func(t *testing.T) {
					directory := nativeSchemaToolFixture(t, "", provider, input)
					materialBefore := readTestFileBytes(t, filepath.Join(directory, "material.json"))
					requestBefore := readTestFileBytes(t, filepath.Join(directory, "native-request.json"))
					declared := jsondoc.List(jsondoc.Get(nativeSchemaToolRequest(t, directory, "tools/list", nil), "tools"))
					if len(declared) != 2 || jsondoc.Get(declared[0], "name") != nativeWorkspaceTool || jsondoc.Get(declared[1], "name") != nativeSemanticTool {
						t.Fatal("original tool surface changed")
					}
					for _, tool := range declared {
						schema := jsondoc.Object(jsondoc.Get(tool, "inputSchema"))
						if jsondoc.Get(schema, "type") != "object" || jsondoc.Get(schema, "additionalProperties") != false {
							t.Fatal("a tool does not declare one closed object", jsondoc.Get(tool, "name"))
						}
						for _, branch := range []string{"anyOf", "oneOf", "allOf", "if", "then"} {
							if schema[branch] != nil {
								t.Fatal("a tool repeats its fields in branches", jsondoc.Get(tool, "name"), branch)
							}
						}
					}
					if !jsondoc.ValuesEqual(jsondoc.Get(declared[1], "inputSchema"), decodeTestJSON(t, string(mustJSON(t, format)))) {
						t.Fatal("a host changed the format of its duty")
					}
					if !bytes.Equal(materialBefore, readTestFileBytes(t, filepath.Join(directory, "material.json"))) || !bytes.Equal(requestBefore, readTestFileBytes(t, filepath.Join(directory, "native-request.json"))) {
						t.Fatal("discovery mutated original material or request")
					}
					if _, err := os.Stat(filepath.Join(directory, worker.ToolCallsFile)); !os.IsNotExist(err) {
						t.Fatal("discovery manufactured a tool-call fact", err)
					}
				})
			}
		})
	}
}

func TestClaudeManagedToolsUseOriginalFlatRoleArguments(t *testing.T) {
	input := workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3",
		Provider: "claude", Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"},
		Validation:        &workflow.ValidationInput{Gate: &workflow.GateInput{Gate: "quality"}},
		RequirementPoints: []requirement.Point{{ID: "original-point", Text: "The public behavior is available"}},
	}
	input.RequirementDocument.Content = "# Issued requirement\nThe public behavior is available.\n"
	directory := nativeSchemaToolFixture(t, "", "claude", input)
	tools := jsondoc.List(jsondoc.Get(nativeSchemaToolRequest(t, directory, "tools/list", nil), "tools"))
	if len(tools) != 2 || jsondoc.Get(tools[0], "name") != nativeWorkspaceTool || jsondoc.Get(tools[1], "name") != nativeSemanticTool {
		t.Fatalf("original tool surface changed: %v", tools)
	}
	workspaceName, submitName := jsondoc.Text(jsondoc.Get(tools[0], "name")), jsondoc.Text(jsondoc.Get(tools[1], "name"))
	t.Logf("MCP discovers tools %q and %q", workspaceName, submitName)
	call := func(tool, arguments string) any {
		t.Helper()
		return nativeSchemaToolRequest(t, directory, "tools/call", map[string]any{"name": tool, "arguments": json.RawMessage(arguments)})
	}
	for _, invalid := range []string{`{"action":"context","entry":1}`, `{"action":"create","name":"unexpected","content":"write"}`, `{"input":{"action":"context"}}`} {
		if result := call(workspaceName, invalid); jsondoc.Get(result, "isError") != true {
			t.Fatalf("original workspace action should reject %s: %v", invalid, result)
		}
	}
	read := call(workspaceName, `{"action":"context","section":"gate","entry":1}`)
	if jsondoc.Get(read, "isError") != false {
		t.Fatalf("original flat workspace action failed: %v", read)
	}
	context := decodeTestJSON(t, jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(read, "content"))[0], "text")))
	if !strings.HasPrefix(nativeContextText(jsondoc.Object(context)), "# gate，共 1 项\n## gate 1\n") {
		t.Fatalf("workspace did not publish the original gate section: %v", context)
	}
	const rejection = `{"findings":[{"title":"Result is missing","severity":"P1","actualError":"The command stops before writing its result","deferralImpact":"The result is missing","suggestedChange":"Write the result before exiting","message":"The documented command leaves no result"}],"requirements":[{"status":"FAIL","evidence":"observed","findings":[1]}]`
	if _, err := worker.DecodeSubmission(input, []byte(rejection+"}"), nil, nil); err != nil {
		t.Fatal("the reported problem is refused without its interruption", err)
	}
	for _, invalid := range []string{`{"findings":[]}`, `{"findings":[],"requirements":[{"status":7,"evidence":"observed"}]}`, rejection + `,"interruptionReason":"mixed branches"}`, `{"input":{"findings":[]}}`} {
		if result := call(submitName, invalid); jsondoc.Get(result, "isError") != true {
			t.Fatalf("original role should reject %s: %v", invalid, result)
		}
	}
	valid := `{"findings":[],"requirements":[{"evidence":"observed","status":"PASS"}]}`
	if result := call("submit", valid); jsondoc.Get(result, "isError") != true || jsondoc.Get(jsondoc.List(jsondoc.Get(result, "content"))[0], "text") != "unknown native tool" {
		t.Fatalf("host operation became an MCP tool: %v", result)
	}
	for range 2 {
		if result := call(submitName, valid); jsondoc.Get(result, "isError") != false {
			t.Fatalf("original flat gate result or replay failed: %v", result)
		}
	}
	stored, err := submittedSemantics(directory, ExecutionServices{})
	if err != nil || string(stored) != valid {
		t.Fatalf("original gate result bytes changed: %s %v", stored, err)
	}
}

func TestZcodeSemanticToolSubmissionKeepsOriginalRoleAcceptance(t *testing.T) {
	for name, input := range nativeSchemaRoleInputs() {
		t.Run(name, func(t *testing.T) {
			directory := nativeSchemaToolFixture(t, "", "zcode", input)
			nativeSchemaToolRequest(t, directory, "tools/list", nil)
			for _, raw := range []string{`{"status":"PASS"}`, `{"interruptionReason":"source unavailable","actionId":"fabricated"}`, `{"interruptionReason":" "}`} {
				var value any
				if err := json.Unmarshal([]byte(raw), &value); err != nil {
					t.Fatal(err)
				}
				if _, err := worker.DecodeSubmission(input, []byte(raw), []string{}, nil); err == nil {
					t.Fatal("negative control is valid in the original role")
				}
				result := nativeSchemaSemanticRequest(t, directory, value)
				if jsondoc.Get(result, "isError") != true {
					t.Fatal("transport bypassed original role rejection")
				}
			}
			value := map[string]any{"interruptionReason": "The issued original source is unavailable"}
			if slices.Contains([]string{definition.HandlerQADesign, definition.HandlerQAReview, definition.HandlerQAExecution}, input.Handler) {
				value["blockingFact"] = worker.BlockingMaterialContamination
			}
			if input.Handler == definition.HandlerQAExecution && len(input.Validation.CommandCases) == 0 {
				value = map[string]any{"records": []map[string]any{{"case": 1, "result": qa.ExecutedPass, "comparison": "Original output matched its oracle"}}}
			}
			body, _ := json.Marshal(value)
			if _, err := worker.DecodeSubmission(input, body, []string{}, nil); err != nil {
				t.Fatal("positive control rejected by original worker", err)
			}
			for range 2 {
				result := nativeSchemaSemanticRequest(t, directory, value)
				if jsondoc.Get(result, "isError") != false {
					t.Fatal("original result or identical replay rejected", result)
				}
			}
			stored, err := submittedSemantics(directory, ExecutionServices{})
			if err != nil || !bytes.Equal(stored, body) {
				t.Fatal("original semantic body bytes changed", err)
			}
			before := readTestFileBytes(t, filepath.Join(directory, worker.ToolCallsFile))
			nativeSchemaToolRequest(t, directory, "tools/list", nil)
			if !bytes.Equal(before, readTestFileBytes(t, filepath.Join(directory, worker.ToolCallsFile))) {
				t.Fatal("discovery changed original accepted call evidence")
			}
		})
	}
}

func TestRepairSubmitsAPlanOrProgressButNoEmptyClaim(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.repair.v7", Provider: "zcode",
		Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Validation: &workflow.ValidationInput{Repair: &workflow.RepairInput{}}}
	plan, err := json.Marshal(worker.Repair{GranularityReview: nativeWorkerGranularityFixture()})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{string(plan), `{"summary":"progress","remainingWork":"complete the original duty"}`} {
		if _, err := worker.DecodeSubmission(input, []byte(body), []string{}, nil); err != nil {
			t.Fatal("original repair summary witness rejected", err)
		}
	}
	if _, err := worker.DecodeSubmission(input, []byte(`{"summary":""}`), []string{}, nil); err == nil {
		t.Fatal("standalone repair accepted an empty completion claim")
	}
}

func TestZcodeSemanticToolContinuationRetainsOriginalFactsAndCompletedBody(t *testing.T) {
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(handler, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "run", Provider: "zcode", Handler: handler, Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "owned"}}, Repair: &workflow.RepairInput{}}}
			directory := nativeSchemaToolFixture(t, "", "zcode", input)
			partial := map[string]any{"summary": "Mapped the public command", "remainingWork": "Complete its original behavior"}
			partialBytes, _ := json.Marshal(partial)
			nativeSchemaToolRequest(t, directory, "tools/list", nil)
			result := nativeSchemaSemanticRequest(t, directory, partial)
			if jsondoc.Get(result, "isError") != false {
				t.Fatal("original continuation rejected", result)
			}
			accepted, err := worker.DecodeResultWithFacts(input, "partial", partialBytes, "original-partial", []string{}, nil)
			if err != nil || accepted.Result.Validation.Status != "CONTINUE" {
				t.Fatal("continuation result changed", err)
			}
			prior := &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Validation: accepted.Result.Validation}, Digest: "original-partial"}
			if handler == "engine.development.batch.v6" {
				input.Validation.Development.Result = prior
			} else {
				input.Validation.Repair.Result = prior
			}
			continued := nativeSchemaToolFixture(t, filepath.Join(filepath.Dir(directory), "continued"), "zcode", input)
			nativeSchemaToolRequest(t, continued, "tools/list", nil)
			final := map[string]any{"summary": "Completed the public command", "completion": map[string]any{"dod": []any{}, "handoff": "Ready for approved checks"}}
			finalBytes, _ := json.Marshal(final)
			result = nativeSchemaSemanticRequest(t, continued, final)
			if jsondoc.Get(result, "isError") != false {
				t.Fatal("completed original continuation rejected", result)
			}
			event, err := worker.DecodeResultWithFacts(input, "final", finalBytes, "original-final", []string{}, nil)
			if err != nil || event.Result.SourceResult != prior.Digest || event.Result.Validation.Status != "PASS" || event.Result.Validation.Development.RemainingWork != "" {
				t.Fatal("completed continuation lost original source or status", err)
			}
			facts, err := newNativeWorkspaceTools(continued, ExecutionServices{})
			if err != nil || len(facts.facts) != 2 || !bytes.Equal(facts.facts[0].Content, partialBytes) || !bytes.Equal(facts.facts[1].Content, finalBytes) {
				t.Fatal("recovery lost original submitted facts", err)
			}
		})
	}
}

// Codex receives the format of an independent execution once, in the tools of its thread.
func TestCodexTurnAndRejectionDoNotRepeatTheDeclaredFormat(t *testing.T) {
	directory := nativeSchemaToolFixture(t, "", "codex", nativeSchemaRoleInputs()[string(review.ProductReview)])
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["prompt"] = "Original task"
	turn, err := codexTurnParameters(request, "worker")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	declared, err := tools.projectedSchemas(nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := codexWorkspaceReply(t.Context(), tools, map[string]any{"threadId": "worker", "turnId": "turn", "callId": "submit", "tool": nativeSemanticTool, "arguments": map[string]any{}}, "worker", "turn")
	if err != nil {
		t.Fatal(err)
	}
	rejection := string(mustJSON(t, reply.payload))
	if !strings.Contains(rejection, "findings：缺少。") {
		t.Fatal("the rejection does not name the missing field", rejection)
	}
	const field = "deferralImpact"
	if strings.Count(string(mustJSON(t, declared)), `"`+field+`":{`) != 1 || strings.Contains(string(mustJSON(t, turn)), field) || strings.Contains(rejection, "additionalProperties") {
		t.Fatal("the turn or the rejection repeats the declared format", turn, rejection)
	}
}
