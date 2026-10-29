package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

func materialCatalog(t *testing.T) prompts.PromptCatalog {
	t.Helper()
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}
func roleMaterialInput(handler string, kind coverage.ReviewKind) protocol.WorkerInput {
	input := semanticInput()
	input.Handler = handler
	input.Pending.AttemptID = "private-attempt"
	input.RunID = "private-run"
	input.RequirementDocument.Content = "# Original business requirement\n中文原文与完整验收。\n```json\n{\"runId\":\"business value\"}\n```\n"
	input.Validation.Manifest.Binding.ReviewKind = kind
	switch handler {
	case "engine.review.worker.v3", "engine.readiness.plan.v6":
		input.Validation = nil
		action := review.ProductReview
		if handler == "engine.readiness.plan.v6" {
			action = review.StartReadiness
		}
		input.Review = &protocol.WorkerReviewInput{Action: action}
	case "engine.development.batch.v6":
		input.Validation.Development = &protocol.DevelopmentInput{Batch: protocol.DevelopmentBatch{Deliverable: "Current public behavior"}}
	case "engine.repair.v7", "engine.repair.verify.v2":
		input.Validation.Repair = &protocol.RepairInput{}
	case "engine.merge.resolve.v3":
		input.Validation.Conflict = &protocol.ConflictInput{}
	case "engine.validation.observation.v2":
		input.Validation.Observation = &protocol.ObservationInput{}
	case "engine.gate.v3":
		input.Validation.Gate = &protocol.GateInput{Gate: "implementation-quality-gate"}
	}
	return input
}
func contextBytes(t *testing.T, input protocol.WorkerInput) ([]byte, map[string][]any) {
	t.Helper()
	sections, err := ContextSections(input)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sections)
	if err != nil {
		t.Fatal(err)
	}
	return raw, sections
}
func TestRoleMaterialsPresentOriginalDutyAndRequirementOnce(t *testing.T) {
	catalog := materialCatalog(t)
	for _, handler := range []string{"engine.review.worker.v3", "engine.readiness.plan.v6", "engine.development.plan.v1", "engine.development.batch.v6", "engine.repair.v7", "engine.merge.resolve.v3", "engine.repair.verify.v2", "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.validation.observation.v2", "engine.gate.v3"} {
		kinds := []coverage.ReviewKind{coverage.ReviewBlackbox}
		if strings.Contains(handler, "engine.qa.") {
			kinds = append(kinds, coverage.ReviewWhitebox, coverage.ReviewMerge)
		}
		for _, kind := range kinds {
			t.Run(handler+string(kind), func(t *testing.T) {
				input := roleMaterialInput(handler, kind)
				before, _ := json.Marshal(input)
				material, err := Render(input, catalog)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(material.Prompt, input.RequirementDocument.Content) != 1 {
					t.Fatal("complete business requirement must appear once")
				}
				if len(material.Prompts.Actions) != 1 || strings.Count(material.Prompt, material.Prompts.Actions[0].Content) != 1 {
					t.Fatal("actual editable duty must appear once")
				}
				independent := handler == "engine.review.worker.v3" || handler == "engine.readiness.plan.v6" || handler == "engine.qa.review.rationale.v2" || handler == "engine.validation.observation.v2" || handler == "engine.gate.v3"
				if strings.Contains(material.Prompt, catalog.Base) != independent {
					t.Fatal("shared reviewer contract has the wrong responsibility")
				}
				if len(material.Prompts.Gates) != 0 && (handler != "engine.gate.v3" || len(material.Prompts.Gates) != 1) {
					t.Fatal("snapshot contains unrelated gate prompts")
				}
				for _, absent := range []string{"[Action input]", "[Dispatch]", "[Result contract]", "private-run", "private-attempt", "\"binding\"", "inputCodec", "outputCodec"} {
					if strings.Contains(material.Prompt, absent) {
						t.Fatal("program context leaked", absent)
					}
				}
				after, _ := json.Marshal(input)
				if !bytes.Equal(before, after) {
					t.Fatal("Render changed caller input")
				}
				if handler != "engine.readiness.plan.v6" && handler != "engine.development.plan.v1" && handler != "engine.repair.v7" && !reflect.DeepEqual(material.Input, input) {
					t.Fatal("Render changed issued business input")
				}
				stored, _ := json.Marshal(material)
				var recovered Material
				if err := json.Unmarshal(stored, &recovered); err != nil {
					t.Fatal(err)
				}
				replay, err := Render(recovered.Input, recovered.Prompts)
				if err != nil || replay.Prompt != material.Prompt {
					t.Fatal("frozen prompt replay changed", err)
				}
				got, _ := json.Marshal(replay.ResultSchema)
				want, _ := json.Marshal(material.ResultSchema)
				if !bytes.Equal(got, want) {
					t.Fatal("replay changed schema")
				}
			})
		}
	}
}
func TestReadinessUsesOneOrdinaryGateChoiceOrder(t *testing.T) {
	input := roleMaterialInput("engine.readiness.plan.v6", coverage.ReviewBlackbox)
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "start-readiness", Content: "Review and propose the plan"}}, Gates: []prompts.PromptDefinition{{ID: "quality"}, {ID: "security"}}}
	material, err := Render(input, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(material.Input.AvailableRouteCandidates, []string{"quality", "security"}) {
		t.Fatal("initial ordinary gate choices changed")
	}
	_, sections := contextBytes(t, material.Input)
	if len(sections["routes"]) != 2 || sections["routes"][1].(map[string]any)["gate"] != "security" {
		t.Fatal("readable routes diverge from decoder order")
	}
	replay, err := Render(material.Input, material.Prompts)
	if err != nil || !slices.Equal(replay.Input.AvailableRouteCandidates, material.Input.AvailableRouteCandidates) {
		t.Fatal("selected MD snapshot erased original route choices", err)
	}
}
func TestContextKeepsSettledFactsAndRecoveryFeedbackOutsideInitialPrompt(t *testing.T) {
	input := roleMaterialInput("engine.review.worker.v3", coverage.ReviewBlackbox)
	input.Review.SettledFindings = []review.SettledFinding{{RequirementRevision: "private-revision", Finding: review.Finding{ID: "private-finding", Digest: "private-digest", Requirement: "original acceptance", NormalPath: "original normal path", ActualError: "original actual error", Message: "original finding message", Severity: "P2"}, Decision: "DISMISS", EffectiveSeverity: "P3", Reason: "actual user disposition"}}
	material, err := Render(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	raw, sections := contextBytes(t, input)
	for _, text := range []string{"original acceptance", "original normal path", "original actual error", "original finding message", "actual user disposition", "DISMISS", "P3"} {
		if !bytes.Contains(raw, []byte(text)) {
			t.Fatal("settled semantic fact missing", text)
		}
		if text != "P3" && strings.Contains(material.Prompt, text) {
			t.Fatal("settled detail was sent eagerly", text)
		}
	}
	for _, text := range []string{"private-revision", "private-finding", "private-digest"} {
		if bytes.Contains(raw, []byte(text)) {
			t.Fatal("settled binding leaked", text)
		}
	}
	if len(sections["settled"]) != 1 || !reflect.DeepEqual(material.Input.Review, input.Review) {
		t.Fatal("settled authority changed")
	}
	qa := roleMaterialInput("engine.qa.design.v6", coverage.ReviewWhitebox)
	qa.Validation.Interruption = &protocol.RecoveryRecord{ActionID: "private-action", AttemptID: "private-attempt", RequestID: "private-request", Detail: "current case lacks a boundary", InterruptionReason: "original source exited"}
	raw, sections = contextBytes(t, qa)
	if !bytes.Contains(raw, []byte("current case lacks a boundary")) || !bytes.Contains(raw, []byte("original source exited")) || len(sections["recovery"]) != 1 {
		t.Fatal("semantic execution feedback missing")
	}
	for _, text := range []string{"private-action", "private-attempt", "private-request"} {
		if bytes.Contains(raw, []byte(text)) {
			t.Fatal("execution binding leaked")
		}
	}
}
func TestChildMaterialPreservesFullRequirementAndOriginalResponsibility(t *testing.T) {
	input := roleMaterialInput("engine.development.batch.v6", coverage.ReviewBlackbox)
	input.Scope = &protocol.WorkerScope{Owner: "part", AcceptanceOwners: map[string]string{"AC-001": "part", "AC-002": "other"}}
	material, err := Render(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	_, sections := contextBytes(t, input)
	if !reflect.DeepEqual(sections["scope"], []any{input.Scope}) || strings.Count(material.Prompt, input.RequirementDocument.Content) != 1 || !reflect.DeepEqual(material.Input.Scope, input.Scope) {
		t.Fatal("child responsibility narrowed the requirement or lost its original owner")
	}
}
func TestContextEnforcesRoleIsolation(t *testing.T) {
	for _, handler := range []string{"engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.gate.v3", "engine.qa.execution.v4"} {
		t.Run(handler, func(t *testing.T) {
			input := roleMaterialInput(handler, coverage.ReviewBlackbox)
			v := input.Validation
			v.Development = &protocol.DevelopmentInput{Batch: protocol.DevelopmentBatch{Deliverable: "unrelated implementation"}}
			v.Gate = &protocol.GateInput{Gate: "implementation-quality-gate"}
			input.WorkspaceFiles = []string{"private-production.go"}
			v.Manifest.Cases = []coverage.AcceptanceCase{{CaseID: "current", Oracle: "QA oracle"}}
			v.RequiredCases = []string{"current"}
			v.PendingCases = []string{"current"}
			v.ExecutionFacts = []protocol.ExecutionFact{comparisonMaterialFact("current")}
			raw, sections := contextBytes(t, input)
			if bytes.Contains(raw, []byte("unrelated implementation")) || len(sections["development"]) != 0 {
				t.Fatal("foreign implementation duty leaked")
			}
			if handler == "engine.gate.v3" {
				if len(sections["cases"]) != 0 || len(sections["facts"]) != 0 || bytes.Contains(raw, []byte("QA oracle")) {
					t.Fatal("gate received QA material")
				}
			} else if len(sections["gate"]) != 0 {
				t.Fatal("QA role received gate duty")
			}
			if handler == "engine.qa.design.v6" || handler == "engine.qa.review.rationale.v2" {
				if len(sections["files"]) != 0 || bytes.Contains(raw, []byte("private-production.go")) {
					t.Fatal("blackbox implementation isolation failed")
				}
			}
		})
	}
}
func TestExecutionContextRetainsOnlyCurrentCasesAndActualFacts(t *testing.T) {
	for _, preparing := range []bool{false, true} {
		t.Run(map[bool]string{false: "comparison", true: "invocation"}[preparing], func(t *testing.T) {
			input := roleMaterialInput("engine.qa.execution.v4", coverage.ReviewWhitebox)
			v := input.Validation
			v.Manifest.Cases = []coverage.AcceptanceCase{{CaseID: "done", Oracle: "retained oracle"}, {CaseID: "ready", Oracle: "current oracle", SharedSteps: []string{"current"}}, {CaseID: "missing", Oracle: "invocation oracle", SharedSteps: []string{"missing"}}, {CaseID: "inherited", Oracle: "inherited oracle"}}
			v.Manifest.SharedSteps = []coverage.SharedStep{{ID: "missing", Procedure: "missing original preparation"}, {ID: "current", Procedure: "current original preparation"}, {ID: "other", Procedure: "unrelated preparation"}}
			v.RequiredCases = []string{"done", "ready", "missing"}
			v.PendingCases = []string{"ready", "missing", "inherited"}
			v.ExecutionFacts = []protocol.ExecutionFact{comparisonMaterialFact("done"), comparisonMaterialFact("ready"), comparisonMaterialFact("inherited")}
			index := 1
			if preparing {
				v.CommandCases = []string{"missing"}
				index = 2
			}
			raw, sections := contextBytes(t, input)
			if len(sections["cases"]) != 4 || sections["cases"][index] == nil {
				t.Fatal("current case lost original position")
			}
			for i, item := range sections["cases"] {
				if i != index && item != nil {
					t.Fatal("foreign case was readable")
				}
			}
			if preparing {
				if len(sections["facts"]) != 0 || len(sections["calls"]) != 1 || !bytes.Contains(raw, []byte("missing original preparation")) {
					t.Fatal("invocation preparation received comparison facts or lost its approved preparation")
				}
			} else {
				if len(sections["facts"]) != 1 || !bytes.Contains(raw, []byte("ready native output")) || !bytes.Contains(raw, []byte("current original preparation")) {
					t.Fatal("current original native evidence or preparation missing")
				}
			}
			for _, absent := range []string{"retained oracle", "inherited oracle", "done native output", "inherited native output", "unrelated preparation"} {
				if bytes.Contains(raw, []byte(absent)) {
					t.Fatal("unrelated retained evidence leaked", absent)
				}
			}
			material, err := Render(input, materialCatalog(t))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(material.Prompt, "current oracle") || !reflect.DeepEqual(material.Input, input) {
				t.Fatal("initial prompt repeated case body or mutated facts")
			}
		})
	}
}
func TestRepairContextPreservesModesWithoutUnrelatedMemberHistory(t *testing.T) {
	input := roleMaterialInput("engine.repair.verify.v2", coverage.ReviewWhitebox)
	v := input.Validation
	v.Repair = &protocol.RepairInput{VerificationCases: []string{"current"}, MemberResults: []protocol.WorkerResult{{Validation: &protocol.ValidationResult{Development: &protocol.DevelopmentEvidence{Summary: "unrelated member summary"}}}}}
	v.Contract.Manifests = nil
	for _, kind := range []coverage.ReviewKind{coverage.ReviewBlackbox, coverage.ReviewWhitebox} {
		v.Contract.Manifests = append(v.Contract.Manifests, coverage.AcceptanceManifest{Binding: coverage.ManifestBinding{ReviewKind: kind}, Cases: []coverage.AcceptanceCase{{CaseID: "old", Oracle: "retained oracle"}, {CaseID: "current", Oracle: string(kind) + " current oracle", SharedSteps: []string{"preparation"}}}, SharedSteps: []coverage.SharedStep{{ID: "preparation", Procedure: string(kind) + " current preparation"}, {ID: "unrelated", Procedure: "unrelated preparation"}}})
	}
	v.ExecutionFacts = []protocol.ExecutionFact{comparisonMaterialFact("old"), comparisonMaterialFact("current")}
	raw, sections := contextBytes(t, input)
	if len(sections["cases"]) != 4 || sections["cases"][0] != nil || sections["cases"][2] != nil || sections["cases"][1] == nil || sections["cases"][3] == nil || len(sections["facts"]) != 1 {
		t.Fatal("verification modes or original case positions changed")
	}
	for _, text := range []string{"BLACKBOX current oracle", "WHITEBOX current oracle", "current native output"} {
		if !bytes.Contains(raw, []byte(text)) {
			t.Fatal("required mode evidence missing", text)
		}
	}
	for _, text := range []string{"retained oracle", "unrelated preparation", "unrelated member summary", "old native output"} {
		if bytes.Contains(raw, []byte(text)) {
			t.Fatal("unrelated history leaked", text)
		}
	}
	input.Handler = "engine.repair.v7"
	_, sections = contextBytes(t, input)
	if sections["cases"][0] == nil || sections["cases"][2] == nil {
		t.Fatal("repair author cannot read the complete approved affected-case choice inventory")
	}
}
func TestRevisionContextRetainsReasonCategoryAndSharedOrder(t *testing.T) {
	input := roleMaterialInput("engine.qa.design.v6", coverage.ReviewWhitebox)
	v := input.Validation
	v.Manifest.Cases = []coverage.AcceptanceCase{{CaseID: "untouched", Oracle: "original untouched oracle"}, {CaseID: "changed", Oracle: "original changed oracle", SharedSteps: []string{"setup"}}}
	v.Manifest.SharedSteps = []coverage.SharedStep{{ID: "setup", Procedure: "original shared preparation"}}
	v.AffectedCases = []string{"changed"}
	v.RevisionInstruction = &protocol.QARevisionInstruction{Request: protocol.ValidationRequest{Category: "CASE_EXECUTABILITY", AffectedCases: []string{"changed"}}, Decision: protocol.RecordedDecision{RequestID: "private-request", Validation: &protocol.ValidationDecision{Reason: "current accepted reason", Obligations: []string{"retain exact negative oracle"}}}}
	v.AcceptedSuggestions = []protocol.QASuggestion{{Message: "historical suggestion must not replace current reason"}}
	raw, sections := contextBytes(t, input)
	r := sections["revision"][0].(map[string]any)
	if r["reason"] != "current accepted reason" || r["category"] != "CASE_EXECUTABILITY" || !reflect.DeepEqual(r["affectedCases"], []int{2}) || !reflect.DeepEqual(r["sharedSteps"], []int{1}) || len(sections["cases"]) != 2 || sections["cases"][0] == nil {
		t.Fatal("current revision changed reason, scope or original case inventory")
	}
	if bytes.Contains(raw, []byte("private-request")) {
		t.Fatal("revision control identity leaked")
	}
}
func TestSelectedDutyMDReplacesAllBusinessInstructions(t *testing.T) {
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7", "engine.merge.resolve.v3", "engine.qa.design.v6"} {
		input := roleMaterialInput(handler, coverage.ReviewWhitebox)
		catalog := materialCatalog(t)
		for i := range catalog.Actions {
			catalog.Actions[i].Content = "Editable user duty " + catalog.Actions[i].ID
		}
		material, err := Render(input, catalog)
		if err != nil {
			t.Fatal(err)
		}
		for _, old := range []string{"新增概念按顺序", "先列行为、分支", "completion submits", "Remove temporary build"} {
			if strings.Contains(material.Prompt, old) {
				t.Fatal("hidden compiled duty overrode editable MD", old)
			}
		}
	}
}
func TestSchemaContainsSelectionSemanticsWithoutBusinessPayload(t *testing.T) {
	for _, handler := range []string{"engine.gate.v3", "engine.development.batch.v6", "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.validation.observation.v2"} {
		input := roleMaterialInput(handler, coverage.ReviewWhitebox)
		input.RequirementPoints = []requirement.Point{{ID: "AC-001", Requirement: "unique parent requirement payload", Text: "unique acceptance payload", Oracle: "unique point oracle payload", Source: "unique user source payload"}}
		input.Validation.Manifest.Points = []coverage.AcceptancePoint{{PointID: "AC-001", ObservableBehavior: "unique acceptance payload", Oracle: "unique point oracle payload"}}
		if input.Validation.Development != nil {
			input.Validation.Development.Batch.DoD = []protocol.DevelopmentCriterion{{ID: "criterion", Description: "unique criterion payload"}}
		}
		schema, err := ResultSchema(input)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(schema)
		for _, text := range []string{"unique parent requirement payload", "unique acceptance payload", "unique point oracle payload", "unique user source payload", "unique criterion payload"} {
			if bytes.Contains(raw, []byte(text)) {
				t.Fatal("business body hidden in schema", handler, text)
			}
		}
		if !bytes.Contains(raw, []byte("properties")) {
			t.Fatal("semantic field contract removed")
		}
	}
}
func comparisonMaterialFact(id string) protocol.ExecutionFact {
	return protocol.ExecutionFact{CaseID: id, Operations: []protocol.ExecutionOperationFact{{Parameters: protocol.CheckParameters{QA: &protocol.QACheckParameters{Source: "case", Operation: coverage.Operation{Kind: coverage.OperationArgv, Argv: []string{"fixture-tool", id}}}}, Evidence: protocol.CheckEvidence{StdoutText: id + " native output", Invocation: "fixture-tool " + id}}}}
}

func TestRepairCoverageReferencesSourcesWithinEachMode(t *testing.T) {
	blackbox := coverage.AcceptanceManifest{Binding: coverage.ManifestBinding{ReviewKind: coverage.ReviewBlackbox}, Sources: []string{"REQ-001"}, Points: []coverage.AcceptancePoint{{PointID: "point", Oracle: "blackbox oracle"}}, Cases: []coverage.AcceptanceCase{{CaseID: "case"}}}
	whitebox := coverage.AcceptanceManifest{Binding: coverage.ManifestBinding{ReviewKind: coverage.ReviewWhitebox}, Sources: []string{"REQ-002", "REQ-001"}, Points: []coverage.AcceptancePoint{{PointID: "point", Oracle: "whitebox oracle"}}, Cases: []coverage.AcceptanceCase{{CaseID: "case"}}}
	for _, handler := range []string{"engine.repair.v7", "engine.repair.verify.v2"} {
		for _, manifests := range [][]coverage.AcceptanceManifest{{blackbox}, {whitebox}, {blackbox, whitebox}, {whitebox, blackbox}} {
			t.Run(handler+fmt.Sprint(manifests[0].Binding.ReviewKind, len(manifests)), func(t *testing.T) {
				input := roleMaterialInput(handler, coverage.ReviewBlackbox)
				input.Validation.Contract.Manifests = manifests
				input.Validation.SourcePoints = []protocol.SourcePoint{{SourceID: "REQ-001", PointID: "point"}, {SourceID: "REQ-002", PointID: "point"}, {SourceID: "REQ-001", PointID: "point"}}
				input.Validation.Repair.VerificationCases = []string{"case"}
				before, _ := json.Marshal(input)
				_, sections := contextBytes(t, input)
				if len(sections["coverage"]) != len(manifests) {
					t.Fatal("coverage mode count changed")
				}
				expected := map[coverage.ReviewKind][]string{coverage.ReviewBlackbox: {"REQ-001"}, coverage.ReviewWhitebox: {"REQ-001", "REQ-002"}}
				for _, value := range sections["coverage"] {
					point := value.(map[string]any)
					kind := point["mode"].(coverage.ReviewKind)
					sources := []string{}
					for _, reference := range point["sources"].([]int) {
						if reference < 1 || reference > len(sections["sources"]) {
							t.Fatal("source reference outside readable section", reference)
						}
						source := sections["sources"][reference-1].(map[string]any)
						if source["mode"] != kind {
							t.Fatal("coverage points at another mode's source", kind, reference, source)
						}
						sources = append(sources, source["source"].(string))
					}
					if !reflect.DeepEqual(sources, expected[kind]) {
						t.Fatal("source identity, selection order or duplicate handling changed", kind, sources)
					}
				}
				// Source sections retain the original manifest order and original source order.
				want := []any{}
				for _, manifest := range manifests {
					for _, source := range manifest.Sources {
						want = append(want, map[string]any{"source": source, "mode": manifest.Binding.ReviewKind})
					}
				}
				if !reflect.DeepEqual(sections["sources"], want) {
					t.Fatal("source inventory changed")
				}
				again, err := ContextSections(input)
				if err != nil || !reflect.DeepEqual(again, sections) {
					t.Fatal("repeated context projection changed references", err)
				}
				after, _ := json.Marshal(input)
				if !bytes.Equal(before, after) {
					t.Fatal("context projection mutated original contract")
				}
			})
		}
	}
}
