package worker

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
)

func TestGateChecksIdentifyTheReviewedSnapshotWithoutExposingBindings(t *testing.T) {
	candidate := qa.ValidationCandidate{Identity: "review-id", Digest: "review-tree"}
	input := workflow.WorkerInput{
		Handler:    definition.HandlerGate,
		Validation: &workflow.ValidationInput{Gate: &workflow.GateInput{Candidate: candidate}},
		CheckResults: []workflow.WorkerCheckResult{
			{Evidence: workflow.CheckEvidence{SourceIdentity: candidate.Identity, SourceDigest: candidate.Digest, StdoutText: "exact output"}},
			{Evidence: workflow.CheckEvidence{SourceIdentity: "child-id", SourceDigest: candidate.Digest, StdoutText: "child output"}},
			{Evidence: workflow.CheckEvidence{SourceIdentity: candidate.Identity, SourceDigest: "other-tree", StdoutText: "other output"}},
		},
	}
	raw, sections := contextBytes(t, input)
	for _, binding := range []string{candidate.Identity, candidate.Digest, "child-id", "other-tree"} {
		if bytes.Contains(raw, []byte(binding)) {
			t.Fatal("gate exposed a snapshot binding", binding)
		}
	}
	for i, expected := range []bool{true, false, false} {
		entry := sections["checkResults"][i].(map[string]any)
		if entry["matchesGateSnapshot"] != expected || sections["checkstdout"][i].(ContextStreams)[1] != input.CheckResults[i].Evidence.StdoutText {
			t.Fatalf("wrong snapshot attribution or output for check %d: %+v", i+1, entry)
		}
	}
	input.Handler = definition.HandlerDevelopmentBatch
	_, sections = contextBytes(t, input)
	if _, present := sections["checkResults"][0].(map[string]any)["matchesGateSnapshot"]; present {
		t.Fatal("gate snapshot metadata reached the developer")
	}
}

func TestRoleMaterialsKeepObservationsWithoutPhysicalWorkspaceBindings(t *testing.T) {
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	const workspace = "/program owned/workspace"
	const receipts = "/program owned/receipts"
	const stdout = "actual output mentions /semantic/path and preserves \"quotes\"\n"
	const command = `printf '%s' '/authored literal/path'`
	evidence := workflow.CheckEvidence{Directory: receipts, WorkingDirectory: workspace, ExitCode: 1, Error: "actual execution error", StdoutText: stdout, StderrText: "actual stderr\n", Tool: "actual executable sha256:tool", Environment: "actual environment", Invocation: "original invocation", Stdout: workflow.CheckStreamProof{SHA256: "stdout proof", Size: 41}}
	fact := workflow.ExecutionFact{CaseID: "failed", Operations: []workflow.ExecutionOperationFact{{Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{WorkspaceRoot: workspace, Operation: qa.Operation{Kind: qa.OperationShell, Command: command}}}, Evidence: evidence}}}
	procedure, observation, err := fact.Render()
	if err != nil {
		t.Fatal(err)
	}
	record := qa.ExecutionRecord{CaseID: fact.CaseID, Procedure: procedure, Observation: observation, Comparison: "actual comparison", Result: qa.ExecutedFail}
	report := &qa.ExecutionReport{Records: []qa.ExecutionRecord{record}}
	evidenceResult := workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Validation: &workflow.ValidationResult{Execution: report}}}
	for _, handler := range []string{"engine.development.batch.v6", "engine.qa.execution.v4", "engine.repair.v7", "engine.repair.verify.v2", "engine.validation.observation.v3", "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.gate.v3"} {
		t.Run(handler, func(t *testing.T) {
			input := semanticInput()
			input.Handler = handler
			input.Pending.AttemptID = "issued attempt"
			input.RequirementDocument.Content = "confirmed requirement"
			if handler == "engine.repair.v7" {
				input.AvailableRouteCandidates = catalog.RouteCandidates()
			}
			v := input.Validation
			v.Workspace = &workflow.NativeResource{Path: workspace}
			input.SourceRefs = []workflow.WorkerSourceRef{{Directory: receipts, RequestDigest: "original mechanical request", ToolCalls: true}}
			v.Development = &workflow.DevelopmentInput{Checks: []*workflow.CheckEvidence{&evidence}}
			if handler == "engine.development.batch.v6" || handler == "engine.repair.v7" || handler == "engine.gate.v3" {
				input.CheckResults = []workflow.WorkerCheckResult{{Evidence: evidence}}
			}
			v.ExecutionFacts = []workflow.ExecutionFact{fact}
			v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: fact.CaseID, Operations: []qa.Operation{fact.Operations[0].Parameters.QA.Operation}}}
			v.RequiredCases, v.PendingCases = []string{fact.CaseID}, []string{fact.CaseID}
			v.Contract.Manifests = []qa.AcceptanceManifest{v.Manifest}
			v.Completed, v.Inherited = []qa.ExecutionRecord{record}, []qa.ExecutionRecord{record}
			v.Repair = &workflow.RepairInput{VerificationCases: []string{fact.CaseID}, ExecutionFailures: []workflow.RepairExecutionFailure{{Records: []qa.ExecutionRecord{record}}}}
			v.Gate = &workflow.GateInput{Gate: catalog.Gates[0].ID}
			v.Observation = &workflow.ObservationInput{
				Scopes:      []workflow.ObservationScope{{Baseline: &workflow.ValidationTarget{Execution: report}}},
				GateImpacts: []workflow.ObservationGateImpact{{Evidence: evidenceResult}},
			}
			before, _ := json.Marshal(input)
			material, err := renderFixture(input, catalog)
			if err != nil {
				t.Fatal(err)
			}
			if handler == "engine.development.batch.v6" || handler == "engine.repair.v7" {
				if strings.Count(material.Prompt, "开发检查复用 QA 的 ARGV/SHELL 模型") != 1 {
					t.Fatal("material must carry the shared invocation rules exactly once")
				}
			}
			context, _ := contextBytes(t, input)
			for _, physical := range []string{workspace, receipts, "workspaceRoot", "workingDirectory", "parametersDigest", "requestDigest"} {
				if strings.Contains(string(context), physical) {
					t.Fatalf("%s actively sent a mechanical binding %q", handler, physical)
				}
			}
			if handler == "engine.development.batch.v6" || handler == "engine.qa.execution.v4" || handler == "engine.repair.v7" || handler == "engine.repair.verify.v2" || handler == "engine.validation.observation.v3" {
				for _, needed := range []string{"actual execution error", "actual stderr", "stdout proof", "actual executable sha256:tool", "actual environment", "original invocation", "actual output mentions /semantic/path"} {
					if !strings.Contains(string(context), needed) {
						t.Fatalf("%s lost actual failure evidence %q", handler, needed)
					}
				}
			}
			if handler == "engine.qa.execution.v4" || handler == "engine.repair.v7" || handler == "engine.repair.verify.v2" || handler == "engine.validation.observation.v3" {
				if !strings.Contains(string(context), command) {
					// JSON escaping does not alter the approved value.
					encoded, _ := json.Marshal(command)
					if !strings.Contains(string(context), string(encoded)) {
						t.Fatal("approved shell text changed")
					}
				}
			}
			after, _ := json.Marshal(input)
			internal, _ := json.Marshal(material.Input)
			if !bytes.Equal(before, after) || !bytes.Equal(before, internal) {
				t.Fatal("model projection changed original program facts")
			}
		})
	}
}

func TestRepairMaterialPreservesPlainSemanticFailureText(t *testing.T) {
	for _, original := range []string{"real error mentions /required/path, not a serialized execution record", `{"message":"actual semantic JSON /required/path","exitCode":1}`} {
		value := promptRecords([]qa.ExecutionRecord{{Observation: original, Procedure: original}}, true)[0].(map[string]any)
		if value["observation"] != original || value["procedure"] != original {
			t.Fatal("plain semantic text was interpreted or rewritten")
		}
	}
}
