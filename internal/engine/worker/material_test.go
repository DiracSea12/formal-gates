package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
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

func renderFixture(input workflow.WorkerInput, catalog prompts.PromptCatalog) (Material, error) {
	var gate *prompts.PromptDefinition
	if input.Handler == definition.HandlerGate && input.Validation != nil && input.Validation.Gate != nil {
		if selected, ok := catalog.Gate(input.Validation.Gate.Gate); ok {
			gate = &selected
		}
	}
	return Render(input, catalog, gate)
}

func roleMaterialInput(handler string, kind qa.ReviewKind) workflow.WorkerInput {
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
		input.Review = &workflow.WorkerReviewInput{Action: action}
	case "engine.development.batch.v6":
		input.Validation.Development = &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{Deliverable: "Current public behavior"}}
	case "engine.repair.v7", "engine.repair.verify.v2":
		input.Validation.Repair = &workflow.RepairInput{}
	case "engine.merge.resolve.v3":
		input.Validation.Conflict = &workflow.ConflictInput{}
	case "engine.validation.observation.v3":
		input.Validation.Observation = &workflow.ObservationInput{}
	case "engine.gate.v3":
		input.Validation.Gate = &workflow.GateInput{Gate: "implementation-quality-gate"}
	}
	return input
}

func TestDeveloperMaterialNamesNativeCommandWorkspace(t *testing.T) {
	input := roleMaterialInput("engine.development.batch.v6", qa.ReviewBlackbox)
	workspace := t.TempDir()
	input.Validation.Workspace = &workflow.NativeResource{Path: workspace}
	material, err := renderFixture(input, materialCatalog(t))
	if err != nil || !strings.Contains(material.Prompt, workspace) {
		t.Fatalf("native commands lack their issued business directory: %v", err)
	}
}

func sharedPrompt(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "..", "prompts", "shared", name+".md"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(body))
}

func reopenDuty(t *testing.T, material Material) Material {
	t.Helper()
	body, err := MarshalMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := DecodeMaterial(body, definition.Digest(body))
	if err != nil || recovered.Prompt != material.Prompt || !reflect.DeepEqual(recovered.Prompts, material.Prompts) {
		t.Fatal("archive changed the original prompt or its sources", err)
	}
	return recovered
}

func TestReadinessFollowsDevelopmentSelectionAcrossRecovery(t *testing.T) {
	catalog := materialCatalog(t)
	plan := sharedPrompt(t, "development-plan-contract")
	input := roleMaterialInput(definition.HandlerReadinessPlan, qa.ReviewBlackbox)
	for _, disabled := range []bool{true, false} {
		input.DevelopmentDisabled = disabled
		issued, err := renderFixture(input, catalog)
		if err != nil {
			t.Fatal(err)
		}
		recovered := reopenDuty(t, issued)
		current := recovered.Input
		current.DevelopmentDisabled = !disabled
		continued, err := recovered.Render(current)
		if err != nil || continued.Input.DevelopmentDisabled != current.DevelopmentDisabled {
			t.Fatal("recovery lost the current development selection", err)
		}
		for _, duty := range []Material{issued, continued} {
			fields := publishedFields(t, duty.Input)
			if fields["findings"] == nil || !strings.Contains(duty.Prompt, "方案判据") || strings.Count(duty.Prompt, catalog.Base) != 1 {
				t.Fatal("development selection changed the technical review")
			}
			if duty.Input.DevelopmentDisabled {
				if fields["granularityReview"] != nil || strings.Contains(duty.Prompt, "granularityReview") || strings.Contains(duty.Prompt, "开发计划提案") {
					t.Fatal("review-only duty requested a development proposal")
				}
			} else if fields["granularityReview"] == nil || strings.Count(duty.Prompt, plan) != 1 {
				t.Fatal("technical review lacks the original complete plan contract")
			}
		}
	}
	standalone, err := renderFixture(roleMaterialInput(definition.HandlerDevelopmentPlan, qa.ReviewBlackbox), catalog)
	if err != nil || strings.Count(standalone.Prompt, plan) != 1 || strings.Contains(standalone.Prompt, catalog.Base) {
		t.Fatal("independent planning must have the complete plan contract without reviewer instructions", err)
	}
	if !strings.Contains(standalone.Prompt, "最终候选只执行 FULL_BUILD/FULL_TESTS，它们的命令要自己装好依赖") {
		t.Fatal("planning does not state what the checks of the final candidate must install themselves")
	}
}

func checkAttachmentGuidance(t *testing.T, duty Material) {
	t.Helper()
	if strings.Contains(duty.Prompt, "from=1、to=1") || !strings.Contains(duty.Prompt, "section=materials") ||
		!strings.Contains(duty.Prompt, "entry") || !strings.Contains(duty.Prompt, "contentDigest") ||
		!strings.Contains(duty.Prompt, "stdin") || !strings.Contains(duty.Prompt, "不读取附件正文") {
		t.Fatal("command author lacks a source selection that does not read the attachment body")
	}
}

func TestQADesignAndReviewUseTheIssuedCommandEnvironment(t *testing.T) {
	catalog := materialCatalog(t)
	commands := sharedPrompt(t, "qa-commands")
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		for _, handler := range []string{definition.HandlerQADesign, definition.HandlerQAReview} {
			t.Run(string(kind)+"/"+handler, func(t *testing.T) {
				reviewing := handler == definition.HandlerQAReview
				input := roleMaterialInput(handler, kind)
				input.Validation.Handler = handler
				input.Validation.Contract.Manifests[0].Binding.ReviewKind = kind
				input.RequirementDocument.Path = "requirements.md"
				input.Materials = []workflow.IntakeMaterial{
					{Path: input.RequirementDocument.Path, Content: input.RequirementDocument.Content},
					{Path: "input.txt", Content: "frozen input\n"},
				}
				current := input
				validation := *input.Validation
				current.Validation = &validation
				if !reviewing {
					input.Validation.Manifest.Cases = nil
					input.Validation.Manifest.SharedSteps = nil
				}
				issued, err := renderFixture(input, catalog)
				if err != nil {
					t.Fatal(err)
				}
				reopened := reopenDuty(t, issued)
				current.Validation.AffectedCases = []string{"prior"}
				current.Validation.RevisionInstruction = &workflow.QARevisionInstruction{Request: &workflow.ValidationRequest{Kind: "THAW", Mode: kind}}
				continued, err := reopened.Render(reopened.Context(current))
				if err != nil {
					t.Fatal(err)
				}
				for _, duty := range []Material{issued, continued} {
					if strings.Count(duty.Prompt, commands) != 1 || duty.ReadOnly != (reviewing || kind == qa.ReviewBlackbox) {
						t.Fatal("case duty lost the command contract or changed the workspace boundary")
					}
					for _, fact := range []string{"FORMAL_GATES_WORKSPACE", "FORMAL_GATES_QA_INPUT_DIR", "FORMAL_GATES_QA_WORK_DIR", "FORMAL_GATES_QA_OUTPUT_DIR", "independent", "同时执行", "副本路径", "标准输入"} {
						if !strings.Contains(duty.Prompt, fact) {
							t.Errorf("case duty omitted %q", fact)
						}
					}
					for _, absent := range []string{"待准备", "本次只准备", "reportedOperation", `{"read":`, "frozen input"} {
						if strings.Contains(duty.Prompt, absent) {
							t.Errorf("case duty exposed command assignment or attachment %q", absent)
						}
					}
					if !reviewing {
						checkAttachmentGuidance(t, duty)
					} else if strings.Contains(duty.Prompt, "section=materials") || strings.Contains(duty.Prompt, "from=1、to=1") {
						t.Fatal("review received instructions for selecting the command input")
					}
					if reviewing && (!strings.Contains(duty.Prompt, catalog.Base) || !strings.Contains(duty.Prompt, "附了命令的用例都先用 `trial` 按原命令试跑一次，再判通过") || strings.Contains(duty.Prompt, "先用 context 读取 revision")) {
						t.Fatal("independent review must prove what cannot run by trying it")
					}
					if strings.Contains(duty.Prompt, "不自行执行 shell") == reviewing {
						t.Fatal("the rule for whoever writes commands did not reach only that duty")
					}
					if reviewing && (!strings.Contains(duty.Prompt, "没附命令的由执行者按步骤写，不算问题") || !strings.Contains(duty.Prompt, "附了命令的，执行时只运行这些")) {
						t.Fatal("independent review cannot tell a case left to the executor from one with commands")
					}
					if !reviewing && kind == qa.ReviewBlackbox && !strings.Contains(duty.Prompt, "可按步骤直接照做的黑盒和合并用例不用附命令") {
						t.Fatal("blackbox case design lost its option to defer an invocation")
					}
				}
			})
		}
	}
}

func TestQACommandMaterialPublishesExecutionInputs(t *testing.T) {
	commands := sharedPrompt(t, "qa-commands")
	judgments := sharedPrompt(t, "qa-execution")
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		t.Run(string(kind), func(t *testing.T) {
			input := roleMaterialInput(definition.HandlerQAExecution, kind)
			input.CandidateFiles = map[string]string{"sample": "file-identity"}
			catalog := materialCatalog(t)
			comparison, err := renderFixture(input, catalog)
			if err != nil {
				t.Fatal(err)
			}
			input.Validation.CommandCases = []string{"new", "prior"}
			input.Validation.CommandSources = []string{"case:new", "case:prior"}
			issued, err := renderFixture(input, catalog)
			if err != nil {
				t.Fatal(err)
			}
			if !issued.ReadOnly || !strings.Contains(issued.Prompt, "工作区只读") {
				t.Fatal("command preparation acquired write access to the candidate")
			}
			for _, fact := range []string{"初始 cwd", "不继承", "不展开变量", "同时执行", "副本路径", "CRLF 统一为 LF", "stdout/stderr", "当前有 2 项已批准的调用待准备"} {
				if !strings.Contains(issued.Prompt, fact) {
					t.Errorf("command preparation omitted %q", fact)
				}
			}
			for _, name := range []string{"FORMAL_GATES_WORKSPACE", "FORMAL_GATES_QA_INPUT_DIR", "FORMAL_GATES_QA_WORK_DIR", "FORMAL_GATES_QA_OUTPUT_DIR", "TMPDIR", "TMP", "TEMP", "independent"} {
				if !strings.Contains(issued.Prompt, "`"+name+"`") {
					t.Errorf("command preparation material omitted %s", name)
				}
			}
			if !strings.Contains(issued.Prompt, `{"read":7,"from":1,"to":12}`) {
				t.Fatal("command preparation material omitted the frozen attachment stdin selector")
			}
			checkAttachmentGuidance(t, issued)
			if strings.Count(issued.Prompt, "FORMAL_GATES_QA_INPUT_DIR") != 1 {
				t.Fatal("command preparation duplicated the case environment")
			}
			if strings.Contains(comparison.Prompt, "FORMAL_GATES_QA_WORK_DIR") {
				t.Fatal("comparison material presented inputs for preparing calls")
			}
			recovered := reopenDuty(t, issued)
			interrupted := recovered.Input
			progress := *interrupted.Validation
			progress.Interruption = &workflow.RecoveryRecord{Class: definition.FailureAgentRecoverable, InterruptionReason: "The prior worker could not prepare both commands"}
			interrupted.Validation = &progress
			resumed, err := recovered.Render(recovered.Context(interrupted))
			if err != nil || !strings.HasPrefix(resumed.Prompt, strings.TrimSuffix(issued.Prompt, "\n")) || !strings.Contains(resumed.Prompt, "recovery") {
				t.Fatal("interruption replaced the issued command inputs instead of adding recovery guidance", err)
			}
			checkAttachmentGuidance(t, resumed)
			retry := roleMaterialInput(definition.HandlerQAExecution, kind)
			retry.Validation.CommandCases = input.Validation.CommandCases[:1]
			retry.Validation.CommandSources = input.Validation.CommandSources[:1]
			retry.Validation.Interruption = progress.Interruption
			single, err := recovered.Render(recovered.Context(retry))
			if err != nil {
				t.Fatal(err)
			}
			for _, guidance := range []string{"本次只准备", "全部有序操作", "程序逐条执行", "stdout、stderr 和退出码", "无需先试跑", "recovery", "本次声明和实际报错"} {
				if !strings.Contains(single.Prompt, guidance) {
					t.Errorf("recovered command omitted %q", guidance)
				}
			}
			if strings.Contains(single.Prompt, "待准备") || !reflect.DeepEqual(recovered.Input.Validation.CommandCases, input.Validation.CommandCases) || recovered.Prompt != issued.Prompt {
				t.Fatal("the focused invocation listed other calls or changed the frozen original")
			}
			originalCommands := []byte(`{"commands":[{"case":2,"operations":[{"kind":"ARGV","argv":["./app","second"]}]}]}`)
			if err := submissionError(recovered.Input, originalCommands, nil, nil); err != nil {
				t.Fatal("the archived multi-call duty lost its original submission contract", err)
			}
			if submissionError(single.Input, originalCommands, nil, nil) == nil {
				t.Fatal("the focused duty accepted a submission for another call")
			}
			current := roleMaterialInput(definition.HandlerQAExecution, kind)
			continued, err := recovered.Render(recovered.Context(current))
			if err != nil || continued.Prompt != comparison.Prompt {
				t.Fatal("preparation did not resume as comparison from the frozen sources", err)
			}
			if strings.Count(issued.Prompt, commands) != 1 || strings.Contains(issued.Prompt, "判据比较") || strings.Contains(issued.Prompt, "commandIssues") {
				t.Fatal("command preparation also requested judgments")
			}
			if strings.Count(continued.Prompt, judgments) != 1 || strings.Contains(continued.Prompt, "命令与环境") {
				t.Fatal("comparison lacks the original judgment duty or still requests command preparation")
			}
			boundary := sharedPrompt(t, "qa-"+strings.ToLower(string(kind)))
			for _, duty := range []Material{issued, continued} {
				if strings.Count(duty.Prompt, boundary) != 1 || !strings.Contains(duty.Prompt, "candidateFiles") {
					t.Fatal("execution lost its QA boundary or issued candidate identities")
				}
				for _, fact := range []string{"已变更且未删除", "缺项", "版本库对象标识", "快照变化", "冻结正文", "检出文件"} {
					if !strings.Contains(duty.Prompt, fact) {
						t.Errorf("candidate comparison omitted %q", fact)
					}
				}
			}
		})
	}
}

func TestQACallCorrectionPreservesBoundariesWithoutDesign(t *testing.T) {
	catalog := materialCatalog(t)
	commands := sharedPrompt(t, "qa-commands")
	design := sharedPrompt(t, "qa-design")
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		t.Run(string(kind), func(t *testing.T) {
			input := roleMaterialInput(definition.HandlerQADesign, kind)
			normal, err := renderFixture(input, catalog)
			if err != nil || strings.Count(normal.Prompt, design) != 1 || strings.Count(normal.Prompt, commands) != 1 {
				t.Fatal("ordinary QA design lacks coverage or command instructions", err)
			}
			input.Validation.CommandCases = []string{"original"}
			input.Validation.Binding.QACommandIssue = "failed-call"
			issued, err := renderFixture(input, catalog)
			if err != nil {
				t.Fatal(err)
			}
			correct := reopenDuty(t, issued)
			boundary := sharedPrompt(t, "qa-"+strings.ToLower(string(kind)))
			if !correct.ReadOnly || !strings.Contains(correct.Prompt, "只更正") ||
				strings.Count(correct.Prompt, boundary) != 1 || strings.Count(correct.Prompt, commands) != 1 {
				t.Fatal("call correction lost its approved scope, invocation guidance or read-only boundary")
			}
			if !strings.Contains(correct.Prompt, "副本路径") || !strings.Contains(correct.Prompt, "CRLF") || strings.Contains(correct.Prompt, "待准备") {
				t.Fatal("call correction lacks the execution inputs or invites an incomplete replacement")
			}
			if !strings.Contains(correct.Prompt, `{"read":7,"from":1,"to":12}`) {
				t.Fatal("call correction lost the frozen attachment stdin selector")
			}
			checkAttachmentGuidance(t, correct)
			for _, unrelated := range []string{"QA 设计", "覆盖什么", "只修改实际测试材料", "commandIssues", "candidateFiles"} {
				if strings.Contains(correct.Prompt, unrelated) {
					t.Fatal("call correction received unrelated duty", unrelated)
				}
			}
		})
	}
}

func contextBytes(t *testing.T, input workflow.WorkerInput) ([]byte, map[string][]any) {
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
func TestRoleMaterialsPresentOriginalDutyAndReferenceFrozenRequirement(t *testing.T) {
	catalog := materialCatalog(t)
	readiness, _ := catalog.ActionSource("start-readiness")
	position := slices.IndexFunc(readiness.Shared, func(block prompts.SharedBlock) bool { return block.Name == "settled-findings" })
	if position < 0 {
		t.Fatal("technical review does not reference the settled finding rule")
	}
	settledRule := readiness.Shared[position].Content
	for _, handler := range []string{"engine.review.worker.v3", "engine.readiness.plan.v6", "engine.development.plan.v1", "engine.development.batch.v6", "engine.repair.v7", "engine.merge.resolve.v3", "engine.repair.verify.v2", "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.validation.observation.v3", "engine.gate.v3"} {
		kinds := []qa.ReviewKind{qa.ReviewBlackbox}
		if strings.Contains(handler, "engine.qa.") {
			kinds = append(kinds, qa.ReviewWhitebox, qa.ReviewMerge)
		}
		for _, kind := range kinds {
			t.Run(handler+string(kind), func(t *testing.T) {
				input := roleMaterialInput(handler, kind)
				before, _ := json.Marshal(input)
				material, err := renderFixture(input, catalog)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(material.Prompt, input.RequirementDocument.Content) ||
					!strings.Contains(material.Prompt, "workspace 的 requirement") ||
					!reflect.DeepEqual(material.Input.RequirementDocument, input.RequirementDocument) {
					t.Fatal("role prompt did not point to the complete frozen requirement")
				}
				if len(material.Prompts.Actions) != 1 || strings.Count(material.Prompt, material.Prompts.Actions[0].Content) != 1 {
					t.Fatal("actual editable duty must appear once")
				}
				independent := handler == "engine.review.worker.v3" || handler == "engine.readiness.plan.v6" || handler == "engine.qa.review.rationale.v2" || handler == "engine.validation.observation.v3" || handler == "engine.gate.v3"
				if strings.Contains(material.Prompt, catalog.Base) != independent {
					t.Fatal("shared reviewer contract has the wrong responsibility")
				}
				settles := 0
				if handler == "engine.review.worker.v3" || handler == "engine.readiness.plan.v6" {
					settles = 1
				}
				if strings.Count(material.Prompt, settledRule) != settles {
					t.Fatalf("settled finding rule appears %d times, want %d", strings.Count(material.Prompt, settledRule), settles)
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
				replay, err := recovered.Render(recovered.Input)
				if err != nil || replay.Prompt != material.Prompt {
					t.Fatal("frozen prompt replay changed", err)
				}
			})
		}
	}
}

func TestMaterialArchiveRestoresTheNumberedSources(t *testing.T) {
	input := roleMaterialInput(definition.HandlerQADesign, qa.ReviewBlackbox)
	input.RequirementDocument.Path = "requirements.md"
	input.RequirementDocument.ContentDigest = "original-requirement"
	input.Materials = []workflow.IntakeMaterial{
		{Path: input.RequirementDocument.Path, Content: input.RequirementDocument.Content, Revision: input.RequirementDocument.ContentDigest},
		{Path: "reference.md", Content: input.RequirementDocument.Content, Revision: input.RequirementDocument.ContentDigest},
	}
	material, err := renderFixture(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := MarshalMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	var wire materialArchive
	if err := json.Unmarshal(stored, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Input.Validation.RequirementDocument != nil || wire.Input.Materials[0].Content != "" || wire.Input.Materials[1] != input.Materials[1] {
		t.Fatal("archived duty duplicates the primary document or changed an independent source")
	}
	want, err := json.Marshal(material)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := DecodeMaterial(stored, definition.Digest(stored))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(reopened)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("reopened duty lost its original sources or changed its prompt", err)
	}
	if _, err := DecodeMaterial(stored, definition.Digest(want)); err == nil {
		t.Fatal("a material from another issued revision was accepted")
	}
}

func TestMaterialArchiveRestoresTheExactIssuedPrompt(t *testing.T) {
	input := roleMaterialInput(definition.HandlerGate, qa.ReviewBlackbox)
	input.BaseSnapshot, input.VCS = "original-submission", "git"
	actionID, _, _, err := workerAction(input.Handler)
	if err != nil {
		t.Fatal(err)
	}
	action := "original role\n[当前任务]\n正文里的同名标题\n"
	base := "original shared review\r\n"
	gate := "original gate rule\n尾行\n"
	catalog := prompts.PromptCatalog{
		Base:    base,
		Actions: []prompts.PromptDefinition{{ID: actionID, Content: action}},
		Gates:   []prompts.PromptDefinition{{ID: input.Validation.Gate.Gate, Content: gate}},
	}
	material, err := renderFixture(input, catalog)
	if err != nil {
		t.Fatal(err)
	}
	tail := "用 workspace 的 requirement 读取本次签发的完整需求，用 context 读取本职责的全部材料。返回里有 next 时，带上其中的 from 继续读，直到没有 next。\n" +
		"提交并被接纳，这项工作才算完成。做不了时按提交格式写明原因提交。提交被退回时，按退回内容一次改完再提交。\n" +
		"本 run 原生基准：original-submission（git）；基准不含未提交改动。\n工作区只读。\n\n"
	want := "[职责]\n" + action + "\n\n[公共审查契约]\n" + base + "\n\n[门职责]\n" + gate + "\n\n[当前任务]\n" + tail
	if material.Prompt != want {
		t.Fatalf("rendered duty changed its signed text: %q", material.Prompt)
	}
	stored, err := MarshalMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	var archive materialArchive
	if err := json.Unmarshal(stored, &archive); err != nil {
		t.Fatal(err)
	}
	if archive.Prompt != nil || archive.TaskPrompt == nil || *archive.TaskPrompt != tail ||
		bytes.Count(stored, []byte("original role")) != 1 || bytes.Count(stored, []byte("original shared review")) != 1 || bytes.Count(stored, []byte("original gate rule")) != 1 {
		t.Fatal("archive did not preserve one instance of each original prompt block and the exact task tail")
	}
	var direct Material
	if err := json.Unmarshal(stored, &direct); err != nil || direct.Prompt != want || direct.ExecutionPrompt("tools") != material.ExecutionPrompt("tools") {
		t.Fatal("reading the archive changed the native launch prompt", err)
	}
	// The complete prompt in a signed archive owns its bytes, even when it
	// differs from the separate role sources or accompanies a task tail.
	for _, legacyPrompt := range []string{"exact signed prompt from another renderer\r\n", ""} {
		archive.Prompt = &legacyPrompt
		legacyBody, err := json.Marshal(archive)
		if err != nil {
			t.Fatal(err)
		}
		legacy, err := DecodeMaterial(legacyBody, definition.Digest(legacyBody))
		if err != nil || legacy.Prompt != legacyPrompt {
			t.Fatal("replay rebuilt an already frozen complete prompt", err)
		}
		if _, err := DecodeMaterial(legacyBody, definition.Digest(stored)); err == nil {
			t.Fatal("a different signed archive was accepted")
		}
	}
	if err := json.Unmarshal([]byte(`{"taskPrompt":"no frozen duty"}`), &direct); err == nil {
		t.Fatal("a task tail without frozen sources was accepted")
	}
}

func TestReadinessUsesOneOrdinaryGateChoiceOrder(t *testing.T) {
	input := roleMaterialInput("engine.readiness.plan.v6", qa.ReviewBlackbox)
	catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "start-readiness", Content: "Review and propose the plan"}}, Gates: []prompts.PromptDefinition{{ID: "quality"}, {ID: "security"}}}
	material, err := renderFixture(input, catalog)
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
	replay, err := material.Render(material.Input)
	if err != nil || !slices.Equal(replay.Input.AvailableRouteCandidates, material.Input.AvailableRouteCandidates) {
		t.Fatal("selected MD snapshot erased original route choices", err)
	}
}
func TestContextKeepsSettledFactsAndRecoveryFeedbackOutsideInitialPrompt(t *testing.T) {
	input := roleMaterialInput("engine.review.worker.v3", qa.ReviewBlackbox)
	input.Review.SettledFindings = []review.SettledFinding{{RequirementRevision: "private-revision", Finding: review.Finding{ID: "private-finding", Digest: "private-digest", Requirement: "original acceptance", NormalPath: "original normal path", ActualError: "original actual error", SuggestedChange: "original suggested change", Message: "original finding message", Severity: "P2"}, Decision: "DISMISS", EffectiveSeverity: "P3"}}
	input.DecisionNotes = &workflow.DecisionNotes{Message: "仅供参考", Notes: []string{"actual user note"}}
	material, err := renderFixture(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	raw, sections := contextBytes(t, input)
	for _, text := range []string{"original acceptance", "original normal path", "original actual error", "original suggested change", "original finding message", "DISMISS", "P3", "actual user note"} {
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
	if !reflect.DeepEqual(sections["notes"], []any{input.DecisionNotes}) {
		t.Fatal("user notes are not their own section", sections["notes"])
	}
	input.DecisionNotes = nil
	if _, sections := contextBytes(t, input); sections["notes"] != nil {
		t.Fatal("a decision without a note still shows one", sections["notes"])
	}
	qa := roleMaterialInput("engine.qa.design.v6", qa.ReviewWhitebox)
	qa.Validation.Interruption = &workflow.RecoveryRecord{ActionID: "private-action", AttemptID: "private-attempt", RequestID: "private-request", Detail: "current case lacks a boundary", InterruptionReason: "original source exited"}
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
func TestSettledContextTellsWhichReviewAndRequirementAFindingJudged(t *testing.T) {
	input := roleMaterialInput("engine.review.worker.v3", qa.ReviewBlackbox)
	input.Review.RequirementRevision = "revised-requirement"
	input.Review.SettledFindings = []review.SettledFinding{
		{Action: review.ProductReview, RequirementRevision: "original-requirement", Finding: review.Finding{Message: "adopted before the revision", Severity: "P1"}, Decision: "CONFIRM", EffectiveSeverity: "P1"},
		{Action: review.StartReadiness, RequirementRevision: "revised-requirement", Finding: review.Finding{Message: "declined on the current text", Severity: "P1"}, Decision: "DISMISS", EffectiveSeverity: "P1"},
	}
	raw, sections := contextBytes(t, input)
	if len(sections["settled"]) != 2 {
		t.Fatalf("settled findings=%v", sections["settled"])
	}
	for index, want := range []struct {
		review            review.Action
		message, decision string
		current           bool
	}{
		{review.ProductReview, "adopted before the revision", "CONFIRM", false},
		{review.StartReadiness, "declined on the current text", "DISMISS", true},
	} {
		entry := sections["settled"][index].(map[string]any)
		if entry["review"] != want.review || entry["currentRequirement"] != want.current || entry["decision"] != want.decision ||
			entry["finding"].(map[string]any)["message"] != want.message {
			t.Errorf("settled finding %d=%v, want %+v", index+1, entry, want)
		}
	}
	if bytes.Contains(raw, []byte("original-requirement")) || bytes.Contains(raw, []byte("revised-requirement")) {
		t.Fatal("settled context exposes a requirement revision")
	}
}
func TestChildMaterialPreservesFullRequirementAndOriginalResponsibility(t *testing.T) {
	input := roleMaterialInput("engine.development.batch.v6", qa.ReviewBlackbox)
	input.Scope = &workflow.WorkerScope{Owner: "part", AcceptanceOwners: map[string]string{"AC-001": "part", "AC-002": "other"}}
	material, err := renderFixture(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	_, sections := contextBytes(t, input)
	if !reflect.DeepEqual(sections["scope"], []any{input.Scope}) || material.Input.RequirementDocument.Content != input.RequirementDocument.Content || !reflect.DeepEqual(material.Input.Scope, input.Scope) {
		t.Fatal("child responsibility narrowed the requirement or lost its original owner")
	}
}
func TestContextEnforcesRoleIsolation(t *testing.T) {
	for _, handler := range []string{"engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.gate.v3", "engine.qa.execution.v4"} {
		t.Run(handler, func(t *testing.T) {
			input := roleMaterialInput(handler, qa.ReviewBlackbox)
			v := input.Validation
			v.Development = &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{Deliverable: "unrelated implementation"}}
			v.Gate = &workflow.GateInput{Gate: "implementation-quality-gate"}
			v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "current", Oracle: "QA oracle"}}
			v.RequiredCases = []string{"current"}
			v.PendingCases = []string{"current"}
			v.ExecutionFacts = []workflow.ExecutionFact{comparisonMaterialFact("current")}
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
			input := roleMaterialInput("engine.qa.execution.v4", qa.ReviewWhitebox)
			v := input.Validation
			v.Contract = nil
			v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "done", Oracle: "retained oracle"}, {CaseID: "ready", Oracle: "current oracle", SharedSteps: []string{"current"}}, {CaseID: "missing", Oracle: "invocation oracle", SharedSteps: []string{"missing"}}, {CaseID: "inherited", Oracle: "inherited oracle"}}
			v.Manifest.SharedSteps = []qa.SharedStep{{ID: "missing", Procedure: "missing original preparation"}, {ID: "current", Procedure: "current original preparation"}, {ID: "other", Procedure: "unrelated preparation"}}
			v.RequiredCases = []string{"done", "ready", "missing"}
			v.PendingCases = []string{"ready", "missing", "inherited"}
			v.ExecutionFacts = []workflow.ExecutionFact{comparisonMaterialFact("done"), comparisonMaterialFact("ready"), comparisonMaterialFact("inherited")}
			if preparing {
				v.CommandCases = []string{"missing"}
			}
			raw, sections := contextBytes(t, input)
			if preparing {
				cases := sections["cases"]
				if len(cases) != 4 || cases[0] != nil || cases[1] != nil || cases[2] == nil || cases[3] != nil {
					t.Fatal("command preparation changed its approved manifest positions")
				}
				if len(sections["facts"]) != 0 || len(sections["calls"]) != 1 || !bytes.Contains(raw, []byte("missing original preparation")) {
					t.Fatal("invocation preparation received comparison facts or lost its approved preparation")
				}
			} else {
				if _, found := sections["cases"]; found || len(sections["facts"]) != 4 || sections["facts"][0] != nil || sections["facts"][3] != nil {
					t.Fatal("comparison should publish only its issued facts under their case numbers")
				}
				fact := sections["facts"][1].(map[string]any)
				cases := fact["approvedCases"].([]any)
				if len(cases) != 1 || cases[0].(map[string]any)["case"] != 2 ||
					cases[0].(map[string]any)["oracle"] != "current oracle" || !bytes.Contains(raw, []byte("ready native output")) ||
					!bytes.Contains(raw, []byte("current original preparation")) {
					t.Fatal("current case, approved preparation or native evidence changed")
				}
			}
			for _, absent := range []string{"retained oracle", "inherited oracle", "done native output", "inherited native output", "unrelated preparation"} {
				if bytes.Contains(raw, []byte(absent)) {
					t.Fatal("unrelated retained evidence leaked", absent)
				}
			}
			material, err := renderFixture(input, materialCatalog(t))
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
	input := roleMaterialInput("engine.repair.verify.v2", qa.ReviewWhitebox)
	v := input.Validation
	v.Repair = &workflow.RepairInput{VerificationCases: []string{"current"}, MemberResults: []workflow.WorkerResult{{WorkerResultPayload: workflow.WorkerResultPayload{Validation: &workflow.ValidationResult{Development: &workflow.DevelopmentEvidence{Summary: "unrelated member summary"}}}}}}
	v.Contract.Manifests = nil
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		v.Contract.Manifests = append(v.Contract.Manifests, qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: kind}, Cases: []qa.AcceptanceCase{{CaseID: "old", Oracle: "retained oracle"}, {CaseID: "current", Oracle: string(kind) + " current oracle", SharedSteps: []string{"preparation"}}}, SharedSteps: []qa.SharedStep{{ID: "preparation", Procedure: string(kind) + " current preparation"}, {ID: "unrelated", Procedure: "unrelated preparation"}}})
	}
	v.ExecutionFacts = []workflow.ExecutionFact{comparisonMaterialFact("old"), comparisonMaterialFact("current")}
	raw, sections := contextBytes(t, input)
	if _, found := sections["cases"]; found || len(sections["facts"]) != 4 || sections["facts"][0] != nil {
		t.Fatal("repair verification should publish only its issued facts under their case numbers")
	}
	fact := sections["facts"][1].(map[string]any)
	cases := fact["approvedCases"].([]any)
	if len(cases) != 2 || cases[0].(map[string]any)["case"] != 2 || cases[1].(map[string]any)["case"] != 4 {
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
func TestRevisionContextRetainsObligationsCategoryAndSharedOrder(t *testing.T) {
	input := roleMaterialInput("engine.qa.design.v6", qa.ReviewWhitebox)
	v := input.Validation
	v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "untouched", Oracle: "original untouched oracle"}, {CaseID: "changed", Oracle: "original changed oracle", SharedSteps: []string{"setup"}}}
	v.Manifest.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "original shared preparation"}}
	v.AffectedCases = []string{"changed"}
	v.RevisionInstruction = &workflow.QARevisionInstruction{Request: &workflow.ValidationRequest{Category: "CASE_EXECUTABILITY", AffectedCases: []string{"changed"}}, Decision: &workflow.RecordedDecision{RequestID: "private-request", Validation: &workflow.ValidationDecision{Reason: "current accepted reason", Obligations: []string{"retain exact negative oracle"}}}}
	raw, sections := contextBytes(t, input)
	r := sections["revision"][0].(map[string]any)
	if !reflect.DeepEqual(r["acceptedObligations"], []string{"retain exact negative oracle"}) || r["category"] != "CASE_EXECUTABILITY" || !reflect.DeepEqual(r["affectedCases"], []int{2}) || !reflect.DeepEqual(r["sharedSteps"], []int{1}) || len(sections["cases"]) != 2 || sections["cases"][0] == nil {
		t.Fatal("current revision changed obligations, scope or original case inventory")
	}
	if bytes.Contains(raw, []byte("private-request")) || bytes.Contains(raw, []byte("current accepted reason")) {
		t.Fatal("revision control identity or audit note leaked")
	}
}

func TestDesignMaterialDistinguishesProgressFromInterruptedCalls(t *testing.T) {
	input := roleMaterialInput(definition.HandlerQADesign, qa.ReviewBlackbox)
	v := input.Validation
	v.AffectedCases = []string{v.Manifest.Cases[0].CaseID}
	v.RevisionInstruction = &workflow.QARevisionInstruction{
		Execution: &workflow.QARevisionExecution{CommandCases: v.AffectedCases, CommandSources: []string{"case:" + v.AffectedCases[0]}},
	}
	issued, err := renderFixture(input, materialCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	original := reopenDuty(t, issued)
	v.Manifest.Cases[0].Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "--version"}}}
	for _, source := range []string{"accepted design checkpoint", ""} {
		v.SourceResult = source
		current, err := original.Render(original.Context(input))
		if err != nil {
			t.Fatal(err)
		}
		_, task, _ := strings.Cut(current.Prompt, "[当前任务]")
		if strings.Contains(task, "上次 checkpoint 已保存") != (source != "") {
			t.Fatal("the continuation must belong to the current submission source")
		}
		for _, text := range []string{"cases", "sharedSteps", "missingCalls", "原中断", "等效", "实际验证", "验收条件", "section、entry、record", "stdin", "失败对照"} {
			if !strings.Contains(task, text) {
				t.Fatalf("the current design omitted %q when a previous operation was present", text)
			}
		}
		if !strings.Contains(current.Prompt, "改动时整段给出，同步更新操作") {
			t.Fatal("the design duty omitted that a change replaces its whole text and operations")
		}
	}
}

func TestQAMaterialDeliversCurrentRevisionAndAttachmentLocations(t *testing.T) {
	input := roleMaterialInput(definition.HandlerQADesign, qa.ReviewBlackbox)
	input.RequirementDocument.Path = "requirements.md"
	input.Materials = []workflow.IntakeMaterial{
		{Path: "requirements.md"},
		{Path: "evidence/observations.md", Content: "frozen observations body"},
		{Path: "evidence/setup.md", Content: "frozen setup body"},
	}
	v := input.Validation
	feedback := &qa.ReviewResult{
		SourceDecisions:     []qa.ReviewDecision{{ID: "alpha", Status: qa.StatusPass, Reason: "old source approval"}, {ID: "beta", Status: qa.StatusFail, Reason: "original source gap"}},
		PointDecisions:      []qa.ReviewDecision{{ID: "one", Status: qa.StatusPass, Reason: "old point approval"}, {ID: "two", Status: qa.StatusFail, Reason: "original point gap"}},
		SharedStepDecisions: []qa.ReviewDecision{{ID: "setup", Status: qa.StatusFail, Reason: "original shared preparation gap"}},
	}
	v.Manifest.Cases = nil
	for i := 1; i <= 11; i++ {
		id := fmt.Sprintf("case-%d", i)
		v.Manifest.Cases = append(v.Manifest.Cases, qa.AcceptanceCase{CaseID: id, SharedSteps: []string{"setup"}})
		decision := qa.ReviewDecision{ID: id, Status: qa.StatusPass, Reason: "old case approval"}
		if i == 9 || i == 10 {
			decision.Status, decision.Reason = qa.StatusFail, fmt.Sprintf("original return for case %d", i)
			v.AffectedCases = append(v.AffectedCases, id)
		}
		feedback.CaseDecisions = append(feedback.CaseDecisions, decision)
	}
	v.CarriedReview = &qa.ReviewResult{CaseDecisions: feedback.CaseDecisions[:1]}
	v.RevisionInstruction = &workflow.QARevisionInstruction{ReviewFeedback: feedback}
	catalog := materialCatalog(t)
	material, err := renderFixture(input, catalog)
	if err != nil {
		t.Fatal(err)
	}
	_, sections := contextBytes(t, material.Input)
	original, err := json.Marshal(sections["revision"][0])
	if err != nil || strings.Contains(material.Prompt, "original return for case 9") {
		t.Fatal("the prompt copied the review feedback", err)
	}
	var revision struct {
		AffectedCases []int
		Feedback      []struct {
			Entry  int
			Kind   string
			Reason string
		}
	}
	if err := json.Unmarshal(original, &revision); err != nil {
		t.Fatal("issued context omitted the current original review feedback", err)
	}
	if !slices.Equal(revision.AffectedCases, []int{9, 10}) || len(revision.Feedback) != 5 {
		t.Fatalf("current review scope changed: %+v", revision)
	}
	for i, expected := range []struct {
		Entry  int
		Kind   string
		Reason string
	}{{2, "source", "original source gap"}, {2, "point", "original point gap"}, {9, "case", "original return for case 9"}, {10, "case", "original return for case 10"}, {1, "sharedStep", "original shared preparation gap"}} {
		if revision.Feedback[i] != expected {
			t.Fatalf("feedback changed original number or wording: %+v", revision.Feedback[i])
		}
	}
	raw, _ := contextBytes(t, material.Input)
	if bytes.Contains(raw, []byte("old case approval")) || strings.Contains(material.Prompt, "old case approval") || len(material.Input.Validation.RevisionInstruction.ReviewFeedback.CaseDecisions) != 11 {
		t.Fatal("revision exposed old PASS reasons or discarded the original record")
	}
	for _, handler := range []string{definition.HandlerQADesign, definition.HandlerQAReview, definition.HandlerQAExecution} {
		input.Handler = handler
		issued, err := renderFixture(input, catalog)
		if err != nil {
			t.Fatal(err)
		}
		_, sections := contextBytes(t, issued.Input)
		materials := sections["materials"]
		if len(materials) != 3 ||
			!reflect.DeepEqual(materials[1], map[string]any{"material": 2, "path": "evidence/observations.md"}) ||
			!reflect.DeepEqual(materials[2], map[string]any{"material": 3, "path": "evidence/setup.md"}) ||
			strings.Contains(issued.Prompt, "frozen observations body") {
			t.Fatal("QA context changed attachment numbering or copied attachment content", handler)
		}
		if handler == definition.HandlerQAReview {
			raw, sections := contextBytes(t, issued.Input)
			if bytes.Contains(raw, []byte("original return for case 9")) || strings.Contains(issued.Prompt, "original return for case 9") || sections["cases"][0].(map[string]any)["review"] != "沿用上次结论，本次不判断" || sections["cases"][8].(map[string]any)["review"] != nil {
				t.Fatal("independent review saw historical reasoning or lost inherited PASS")
			}
		}
	}
}

func TestRevisionContextKeepsRoundGrantScopeWithoutAuditNotes(t *testing.T) {
	const reason = "Use the existing capture procedure; all invocation results already match."
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		t.Run(string(mode), func(t *testing.T) {
			input := roleMaterialInput(definition.HandlerQADesign, mode)
			v := input.Validation
			v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "unchanged"}, {CaseID: "changed", SharedSteps: []string{"setup"}}}
			v.Manifest.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "Prepare the original invocation."}}
			v.AffectedCases = []string{"changed"}
			v.RevisionInstruction = &workflow.QARevisionInstruction{
				Request:  &workflow.ValidationRequest{Kind: "THAW", Mode: mode},
				Decision: &workflow.RecordedDecision{Choice: "approve", Validation: &workflow.ValidationDecision{Reason: reason}},
			}
			for _, handler := range []string{definition.HandlerQADesign, definition.HandlerQAReview} {
				input.Handler = handler
				raw, sections := contextBytes(t, input)
				revision := sections["revision"][0].(map[string]any)
				if _, visible := revision["reason"]; visible || bytes.Contains(raw, []byte(reason)) {
					t.Fatal("worker received the free-text round grant note", handler)
				}
				if revision["kind"] != "THAW" || revision["choice"] != workflow.AskOptionID("approve") || !reflect.DeepEqual(revision["affectedCases"], []int{2}) || !reflect.DeepEqual(revision["sharedSteps"], []int{1}) {
					t.Fatal("worker lost the existing structured revision choice or scope", handler)
				}
			}
		})
	}
}

func TestDesignFeedbackUsesTheCurrentCaseAndStepPositions(t *testing.T) {
	input := roleMaterialInput(definition.HandlerQADesign, qa.ReviewBlackbox)
	v := input.Validation
	v.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "retained"}, {CaseID: "same", SharedSteps: []string{"same"}}}
	v.Manifest.SharedSteps = []qa.SharedStep{{ID: "same"}}
	v.SourcePoints = []workflow.SourcePoint{{SourceID: "alpha", PointID: "one"}, {SourceID: "beta", PointID: "two"}}
	v.Manifest.Edges = []qa.CoverageEdge{
		{SourceID: "alpha", PointID: "one", CaseID: "same"},
		{SourceID: "beta", PointID: "two", CaseID: "retained"},
	}
	v.AffectedCases = []string{"same"}
	v.RevisionInstruction = &workflow.QARevisionInstruction{
		Request: &workflow.ValidationRequest{Kind: "QA_ARTIFACT_REPAIR", Mode: qa.ReviewBlackbox, AffectedCases: v.AffectedCases},
		ReviewFeedback: &qa.ReviewResult{
			SourceDecisions: []qa.ReviewDecision{
				{ID: "alpha", Status: qa.StatusFail, Reason: "exit status not covered"},
				{ID: "beta", Status: qa.StatusFail, Reason: "missing boundary coverage"},
			},
			PointDecisions: []qa.ReviewDecision{
				{ID: "one", Status: qa.StatusFail, Reason: "exit code not checked"},
				{ID: "two", Status: qa.StatusFail, Reason: "missing empty input"},
			},
			CaseDecisions: []qa.ReviewDecision{
				{ID: "retained", Status: qa.StatusPass, Reason: "intact procedure"},
				{ID: "same", Status: qa.StatusFail, Reason: "check the exit code"},
			},
			SharedStepDecisions: []qa.ReviewDecision{
				{ID: "same", Status: qa.StatusFail, Reason: "declare the fixture path"},
			},
		},
	}
	catalog := materialCatalog(t)
	issue := func() workflow.WorkerInput {
		t.Helper()
		material, err := renderFixture(input, catalog)
		if err != nil {
			t.Fatal(err)
		}
		return reopenDuty(t, material).Input
	}
	original := issue()
	design := issue()
	_, sections := contextBytes(t, design)
	required, _, err := RequiredContext(sections)
	if err != nil || !strings.Contains(required, "# revision") {
		t.Fatal("required feedback lost its read obligation", err)
	}
	feedback := sections["revision"][0].(map[string]any)["feedback"].([]any)
	failure := func(group qa.ReviewGroup, entry int, reason string) any {
		return map[string]any{"kind": group, "entry": entry, "status": qa.StatusFail, "inherited": false, "reason": reason, "basis": "", "deferralImpact": ""}
	}
	want := []any{
		failure(qa.ReviewSource, 1, "exit status not covered"),
		failure(qa.ReviewSource, 2, "missing boundary coverage"),
		failure(qa.ReviewPoint, 1, "exit code not checked"),
		failure(qa.ReviewPoint, 2, "missing empty input"),
		failure(qa.ReviewCase, 2, "check the exit code"),
		failure(qa.ReviewSharedStep, 1, "declare the fixture path"),
	}
	if !reflect.DeepEqual(feedback, want) {
		t.Fatalf("feedback was not attached to the same item in the current design: %+v", feedback)
	}
	if prior, _ := contextBytes(t, original); !bytes.Contains(prior, []byte("check the exit code")) {
		t.Fatal("replay lost the finding of a frozen instruction")
	}
	for _, handler := range []string{definition.HandlerQAReview, definition.HandlerQAExecution} {
		design.Handler = handler
		context, _ := contextBytes(t, design)
		if bytes.Contains(context, []byte("check the exit code")) {
			t.Fatal("the non-author context included design feedback", handler)
		}
	}
}

func TestObservationContextPublishesTargetStatusWithoutControlNotes(t *testing.T) {
	input := roleMaterialInput(definition.HandlerValidationObservation, qa.ReviewBlackbox)
	o := input.Validation.Observation
	o.Scopes = []workflow.ObservationScope{{Baseline: &workflow.ValidationTarget{Kind: "QA", Status: "DISPOSED", DispositionReason: "old QA control note"}}}
	raw, sections := contextBytes(t, input)
	baseline := sections["scopes"][0].(map[string]any)["baseline"].(map[string]any)
	if baseline["status"] != "DISPOSED" || bytes.Contains(raw, []byte("control note")) {
		t.Fatal("observation changed the target outcomes or exposed their audit notes")
	}
}

// Whoever writes or reviews code is told where the project keeps its rules, on
// every host alike.
func TestCodeDutiesNameTheProjectRuleFiles(t *testing.T) {
	for _, duty := range []struct {
		handler string
		kind    qa.ReviewKind
	}{
		{definition.HandlerDevelopmentBatch, qa.ReviewWhitebox},
		{definition.HandlerRepair, qa.ReviewWhitebox},
		{definition.HandlerMergeResolve, qa.ReviewWhitebox},
		{definition.HandlerGate, qa.ReviewWhitebox},
		{definition.HandlerQADesign, qa.ReviewWhitebox},
		{definition.HandlerQAReview, qa.ReviewWhitebox},
	} {
		material, err := renderFixture(roleMaterialInput(duty.handler, duty.kind), materialCatalog(t))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(material.Prompt, "先读仓库根目录和所涉目录的 `AGENTS.md`、`CLAUDE.md`") != 1 {
			t.Errorf("%s does not name the rule files once", duty.handler)
		}
	}
}

func TestOnlyWhiteboxReviewBreaksTheImplementation(t *testing.T) {
	for _, kind := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge} {
		material, err := renderFixture(roleMaterialInput(definition.HandlerQAReview, kind), materialCatalog(t))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(material.Prompt, "把实现改成现实中会犯的错并运行原测试") != (kind == qa.ReviewWhitebox) {
			t.Errorf("%s review has the wrong way to check a test", kind)
		}
	}
}

func TestSelectedDutyMDReplacesAllBusinessInstructions(t *testing.T) {
	for _, handler := range []string{"engine.development.batch.v6", "engine.repair.v7", "engine.merge.resolve.v3", "engine.qa.design.v6"} {
		input := roleMaterialInput(handler, qa.ReviewWhitebox)
		catalog := materialCatalog(t)
		for i := range catalog.Actions {
			catalog.Actions[i].Content = "Editable user duty " + catalog.Actions[i].ID
		}
		material, err := renderFixture(input, catalog)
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
func TestResultFormatOmitsBusinessPayload(t *testing.T) {
	for _, handler := range []string{"engine.gate.v3", "engine.development.batch.v6", "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.validation.observation.v3"} {
		input := roleMaterialInput(handler, qa.ReviewWhitebox)
		input.RequirementPoints = []requirement.Point{{ID: "AC-001", Requirement: "unique parent requirement payload", Text: "unique acceptance payload", Oracle: "unique point oracle payload", Source: "unique user source payload"}}
		input.Validation.Manifest.Points = []qa.AcceptancePoint{{PointID: "AC-001", ObservableBehavior: "unique acceptance payload", Oracle: "unique point oracle payload"}}
		if input.Validation.Development != nil {
			input.Validation.Development.Batch.DoD = []plan.DevelopmentCriterion{{ID: "criterion", Description: "unique criterion payload"}}
		}
		schema, err := ResultSchema(input)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(schema)
		for _, text := range []string{"unique parent requirement payload", "unique acceptance payload", "unique point oracle payload", "unique user source payload", "unique criterion payload"} {
			if bytes.Contains(raw, []byte(text)) {
				t.Fatal("business body hidden in the format", handler, text)
			}
		}
		if !bytes.Contains(raw, []byte("properties")) {
			t.Fatal("semantic field contract removed")
		}
	}
}
func comparisonMaterialFact(id string) workflow.ExecutionFact {
	return workflow.ExecutionFact{CaseID: id, Operations: []workflow.ExecutionOperationFact{{Parameters: workflow.CheckParameters{QA: &workflow.QACheckParameters{Source: "case", Operation: qa.Operation{Kind: qa.OperationArgv, Argv: []string{"fixture-tool", id}}}}, Evidence: workflow.CheckEvidence{StdoutText: id + " native output", Invocation: "fixture-tool " + id}}}}
}

func TestRepairCoverageReferencesSourcesWithinEachMode(t *testing.T) {
	blackbox := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}, Sources: []string{"REQ-001"}, Points: []qa.AcceptancePoint{{PointID: "point", Oracle: "blackbox oracle"}}, Cases: []qa.AcceptanceCase{{CaseID: "case"}}}
	whitebox := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}, Sources: []string{"REQ-002", "REQ-001"}, Points: []qa.AcceptancePoint{{PointID: "point", Oracle: "whitebox oracle"}}, Cases: []qa.AcceptanceCase{{CaseID: "case"}}}
	for _, handler := range []string{"engine.repair.v7", "engine.repair.verify.v2"} {
		for _, manifests := range [][]qa.AcceptanceManifest{{blackbox}, {whitebox}, {blackbox, whitebox}, {whitebox, blackbox}} {
			t.Run(handler+fmt.Sprint(manifests[0].Binding.ReviewKind, len(manifests)), func(t *testing.T) {
				input := roleMaterialInput(handler, qa.ReviewBlackbox)
				input.Validation.Contract.Manifests = manifests
				input.Validation.SourcePoints = []workflow.SourcePoint{{SourceID: "REQ-001", PointID: "point"}, {SourceID: "REQ-002", PointID: "point"}, {SourceID: "REQ-001", PointID: "point"}}
				input.Validation.Repair.VerificationCases = []string{"case"}
				before, _ := json.Marshal(input)
				_, sections := contextBytes(t, input)
				if len(sections["coverage"]) != len(manifests) {
					t.Fatal("coverage mode count changed")
				}
				expected := map[qa.ReviewKind][]string{qa.ReviewBlackbox: {"REQ-001"}, qa.ReviewWhitebox: {"REQ-001", "REQ-002"}}
				for _, value := range sections["coverage"] {
					point := value.(map[string]any)
					kind := point["mode"].(qa.ReviewKind)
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
