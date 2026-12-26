//go:build !windows

package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func TestProductionWorkerNativeInputAndCoreResult(t *testing.T) {
	s := newCodexScenario(t)
	home := s.home
	workspace := filepath.Join(home, ".formal-gates-resources", "project")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	s.workspace = workspace
	s.peer.Workspace = workspace
	s.request["workspace"] = workspace
	catalogRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := prompts.LoadPromptCatalog(catalogRoot)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := requirement.ParseRequirementProjection("requirements.md", []byte(canaryRequirementDocument))
	if err != nil {
		t.Fatal(err)
	}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "native-worker", Provider: "codex", VCS: "git", Handler: "engine.review.worker.v3", Pending: workflow.PendingAction{ActionID: "review-action", AttemptID: "review-attempt", Task: workflow.TaskKey{Node: "review", Step: "review.worker"}, ReviewSeries: review.ProductReview}, RequirementDocument: doc, Review: &workflow.WorkerReviewInput{Action: review.ProductReview, RequirementRevision: doc.ContentDigest}}
	material, err := worker.Render(input, catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.request["prompt"], s.request["read_only"] = material.Prompt, true
	payload := worker.Review{Findings: []worker.Finding{}}
	answer, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var domain any
	if err := json.Unmarshal(answer, &domain); err != nil {
		t.Fatal(err)
	}
	s.peer.Answer = codexPlain(t, domain).(map[string]any)
	source, err := s.execute(t)
	if err != nil {
		t.Fatal(err)
	}
	answerBytes, digest, _, err := NativeResultEvidence("codex", s.directory, source, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, "original-native-worker-result", answerBytes, digest, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if event.Result == nil || event.Result.ActionID != input.Pending.ActionID || event.Result.Review.DispatchID != input.Pending.ActionID || event.Result.Review.RequirementRevision != doc.ContentDigest {
		t.Fatal("core native result was converted or rebound")
	}
	callsProof, err := fileProofOf(filepath.Join(s.directory, worker.ToolCallsFile))
	if err != nil {
		t.Fatal(err)
	}
	if event.Result.PayloadDigest != "sha256:"+jsondoc.Text(callsProof["sha256"]) || !bytes.Equal(answerBytes, readTestFileBytes(t, filepath.Join(s.directory, "answer.json"))) {
		t.Fatal("final event lost its original semantic call proof or canonical bytes")
	}
	encoded, err := json.Marshal(event.Result.Review)
	if err != nil || bytes.Contains(encoded, []byte(`"verification"`)) {
		t.Fatal("native reviewer result carries independent Operator authority")
	}

}

func TestReadinessNativeTransportPreservesTierContracts(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.readiness.plan.v6", Provider: "codex", Pending: workflow.PendingAction{ActionID: "readiness", AttemptID: "attempt"}, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness, RequirementRevision: "confirmed"}}
	for _, tier := range []string{"FINAL", "CHECKPOINT"} {
		t.Run(tier, func(t *testing.T) {
			plan := nativeWorkerGranularityFixture()
			plan.Batches[0].Checks = []worker.Check{{Purpose: developmentplan.CheckFullBuild, Goal: "build the complete project"}, {Purpose: developmentplan.CheckFullTests, Goal: "run the complete test suite"}}
			plan.VerificationTier = tier
			plan.CheckpointReason = ""
			plan.CheckpointGroups = nil
			if tier == "CHECKPOINT" {
				second := plan.Batches[0]
				second.Subtasks = []worker.Subtask{{Description: "consume the first artifact"}}
				second.DependsOn = []int{1}
				plan.Batches = append(plan.Batches, second)
				plan.CheckpointReason = "independent batches preserve frozen interfaces"
				plan.CheckpointGroups = [][]int{{1}, {2}}
			}
			payload := worker.Review{GranularityReview: plan, Findings: []worker.Finding{}}
			body, _ := json.Marshal(payload)
			domain, err := jsondoc.Decode(body)
			if err != nil {
				t.Fatal(err)
			}
			wire := codexPlain(t, domain)
			if jsondoc.Get(jsondoc.Get(wire, "granularityReview"), "verificationTier") != tier || len(jsondoc.List(jsondoc.Get(jsondoc.Get(wire, "granularityReview"), "batches"))) != len(plan.Batches) {
				t.Fatal("peer erased native plan fields")
			}
			projected, err := nativeSemanticToolRoundTrip(t, wire)
			if err != nil || !jsondoc.ValuesEqual(projected, domain) {
				t.Fatalf("tier transport changed domain evidence: %v", err)
			}
			raw, _ := json.Marshal(projected)
			event, err := worker.DecodeResultWithFacts(input, "result", raw, "sha256:original", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := developmentplan.ValidateGranularity(event.Result.Review.GranularityReview); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestQANativeTransportPreservesFiniteMachineValues(t *testing.T) {
	for _, handler := range []string{"engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4"} {
		t.Run(handler, func(t *testing.T) {
			binding := qa.ManifestBinding{SourceBinding: qa.SourceBinding{RunID: "run", RequirementRevision: "r", SolutionRevision: "s"}, ReviewKind: qa.ReviewBlackbox, RouteScope: "route", TopologyScope: "topology"}
			manifest := qa.AcceptanceManifest{Binding: binding, Sources: []string{"REQ"}, Points: []qa.AcceptancePoint{{PointID: "AC", ObservableBehavior: "public behavior", Oracle: "outcome"}}, Cases: []qa.AcceptanceCase{{CaseID: "case"}}, Edges: []qa.CoverageEdge{{ReviewKind: qa.ReviewBlackbox, SourceID: "REQ", PointID: "AC", CaseID: "case"}}}
			execution := qa.ExecutionBinding{RequiredSourcesDigest: "sources", ManifestDigest: "manifest", MapDigest: "map", WhitelistDigest: "whitelist", Candidate: qa.ValidationCandidate{Identity: "candidate"}, Scope: qa.ScopeFull, ExpectedCaseIDs: []string{"case"}}
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: handler, Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued"}, Validation: &workflow.ValidationInput{Binding: workflow.WorkBinding{Task: workflow.TaskKey{Node: "qa", Step: "worker"}, RequirementRevision: "r"}, Manifest: manifest, ReviewScope: qa.ScopeFull, SourcePoints: []workflow.SourcePoint{{SourceID: "REQ", PointID: "AC"}}, Execution: &execution, Whitelist: &qa.ApprovedWhitelist{Entries: []qa.WhitelistEntry{{ReviewKind: qa.ReviewBlackbox, SourceID: "REQ", PointID: "AC", CaseID: "case"}}}, RequiredCases: []string{"case"}, PendingCases: []string{"case"}}}
			input.Validation.ExecutionFacts = []workflow.ExecutionFact{{CaseID: "case", Operations: []workflow.ExecutionOperationFact{{ActionID: "original-op", Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case:case", Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"app", ""}}, Directory: "."}}, Evidence: workflow.CheckEvidence{StdoutText: "empty", Tool: "app", Environment: "issued environment"}}}}}
			var payload any
			switch handler {
			case "engine.qa.design.v6":
				payload = &worker.Design{DesignManifest: worker.DesignManifest{Cases: []worker.DesignedCase{{Case: 1, Scenario: "BOUNDARY", PublicEntry: "app ''", Preconditions: "built app", Steps: "run empty word", Oracle: "empty result"}}, Coverage: [][]int{{1}}}}
			case "engine.qa.review.rationale.v2":
				payload = &worker.CaseReview{SourceDecisions: []worker.Decision{{Entry: 1, Status: qa.StatusPass, Reason: "covered"}}, PointDecisions: []worker.Decision{{Entry: 1, Status: qa.StatusPass, Reason: "observed"}}, CaseDecisions: []worker.Decision{{Entry: 1, Status: qa.StatusPass, Reason: "oracle valid"}}}
			case "engine.qa.execution.v4":
				payload = &worker.ExecutionJudgments{Execution: worker.Execution{Records: []worker.Observation{{Case: 1, Result: qa.ExecutedPass, Comparison: "matches"}}}, Findings: []worker.Finding{}}
			}
			expected := workflow.ValidationResult{Binding: input.Validation.Binding, Status: "PASS"}
			switch handler {
			case "engine.qa.design.v6":
				expected.DesignChange = &qa.QADesignChange{RemoveCases: []string{}, RemoveSharedSteps: []string{}, CoveragePoints: []string{"AC"}}
				expected.Manifest = &qa.AcceptanceManifest{Binding: binding, Sources: []string{"REQ"}, Points: manifest.Points, Cases: []qa.AcceptanceCase{{CaseID: "case", Scenario: "BOUNDARY", SharedSteps: manifest.Cases[0].SharedSteps, PublicEntry: "app ''", Preconditions: "built app", Steps: "run empty word", Oracle: "empty result"}}, Edges: manifest.Edges}
			case "engine.qa.review.rationale.v2":
				expected.Review = &qa.ReviewResult{Binding: binding, Scope: qa.ScopeFull, SourceDecisions: []qa.ReviewDecision{{ID: "REQ", Status: qa.StatusPass, Reason: "covered"}}, PointDecisions: []qa.ReviewDecision{{ID: "AC", Status: qa.StatusPass, Reason: "observed"}}, CaseDecisions: []qa.ReviewDecision{{ID: "case", Status: qa.StatusPass, Reason: "oracle valid"}}, SharedStepDecisions: []qa.ReviewDecision{}, SetStatus: qa.StatusPass}
			case "engine.qa.execution.v4":
				expected.Execution = &qa.ExecutionReport{Binding: execution, Records: []qa.ExecutionRecord{{ReviewKind: qa.ReviewBlackbox, SourceID: "REQ", PointID: "AC", CaseID: "case", Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted, Procedure: "run app", Observation: "empty", Comparison: "matches"}}}
				expected.Execution.Binding.ActualCaseIDs = []string{"case"}
				expected.Tool, expected.Environment = "app", "issued environment"
				var renderErr error
				expected.Execution.Records[0].Procedure, expected.Execution.Records[0].Observation, renderErr = input.Validation.ExecutionFacts[0].Render()
				if renderErr != nil {
					t.Fatal(renderErr)
				}
			}
			body, _ := json.Marshal(payload)
			domain, err := jsondoc.Decode(body)
			if err != nil {
				t.Fatal(err)
			}
			wire := codexPlain(t, domain)
			projected, err := nativeSemanticToolRoundTrip(t, wire)
			if err != nil || !jsondoc.ValuesEqual(projected, domain) {
				t.Fatalf("native machine values changed: got=%#v expected=%#v error=%v", projected, domain, err)
			}
			actual, _ := json.Marshal(projected)
			event, err := worker.DecodeResultWithFacts(input, "result", actual, "sha256:original", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if handler == "engine.qa.design.v6" {
				actual := event.Result.Validation.Manifest
				if actual == nil || len(actual.Cases) != 1 || actual.Cases[0].CaseID == "" || actual.Cases[0].CaseID != "case" {
					t.Fatal("substantive design replacement changed its original program identity")
				}
				expected.Manifest.Cases[0].CaseID = actual.Cases[0].CaseID
				expected.Manifest.Edges = append([]qa.CoverageEdge{}, manifest.Edges...)
				expected.Manifest.Edges[0].CaseID = actual.Cases[0].CaseID
			}
			if !reflect.DeepEqual(event.Result.Validation, &expected) {
				t.Fatalf("typed role evidence lost: got=%#v expected=%#v; manifest got=%#v expected=%#v change got=%#v expected=%#v", event.Result.Validation, expected, event.Result.Validation.Manifest, expected.Manifest, event.Result.Validation.DesignChange, expected.DesignChange)
				t.Fatal("typed role/issued binding lost", err)
			}
		})
	}
}

func TestNativeApprovedPlanDeltaUsesOriginalSubmittedFacts(t *testing.T) {
	plan := canaryLocalPlan(false)
	plan.Reason = "original plan rationale"
	plan.Batches[0].Risk = "original risk"
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "run", Provider: "codex", Handler: "engine.readiness.plan.v6", Pending: workflow.PendingAction{ActionID: "readiness", AttemptID: "attempt"}, RequirementDocument: requirement.FrozenRequirementProjection{Content: "confirmed"}, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}, ApprovedPlan: plan}
	domain := map[string]any{"findings": []any{}, "granularityReview": map[string]any{"batches": []any{map[string]any{"reuse": 1, "risk": "new risk"}}}}
	source, err := nativeSemanticToolRoundTrip(t, domain)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, "result", canonical, "sha256:original", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	expected := *plan
	expected.Batches = append([]developmentplan.DevelopmentBatch{}, plan.Batches...)
	expected.Batches[0].Risk = "new risk"
	if !reflect.DeepEqual(event.Result.Review.GranularityReview, &expected) {
		t.Fatal("typed delta lost original approved plan")
	}
}
