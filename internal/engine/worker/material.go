// Package worker renders issued engine inputs and decodes worker evidence.
// It does not schedule work, record completion or decide user/Operator choices.
package worker

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"formal-gates/internal/engine/coverage"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/prompts"
)

type Material struct {
	Input        protocol.WorkerInput  `json:"input"`
	ReadOnly     bool                  `json:"readOnly"`
	Prompt       string                `json:"prompt"`
	ResultSchema map[string]any        `json:"resultSchema"`
	Prompts      prompts.PromptCatalog `json:"prompts"`
}

func Render(input protocol.WorkerInput, catalog prompts.PromptCatalog) (Material, error) {
	if input.Pending.ActionID == "" || input.Pending.AttemptID == "" || input.Provider == "" || input.RequirementDocument.Content == "" {
		return Material{}, fmt.Errorf("worker material requires issued identity and confirmed requirement context")
	}
	if len(input.AvailableRouteCandidates) == 0 && (input.Review != nil && input.Review.Action == review.StartReadiness && !input.DevelopmentDisabled || input.Handler == "engine.development.plan.v1" || input.Handler == "engine.repair.v7") {
		input.AvailableRouteCandidates = catalog.RouteCandidates()
		input.AvailableRouteCandidates = slices.DeleteFunc(input.AvailableRouteCandidates, func(id string) bool { return id == "blackbox" || id == "whitebox" })
	}
	value := Material{Input: input, ReadOnly: true}
	actionID, independent := "", false
	switch input.Handler {
	case "engine.review.worker.v3":
		actionID = "product-review"
		independent = true
	case "engine.readiness.plan.v6":
		actionID = "start-readiness"
		independent = true
	case "engine.development.plan.v1":
		actionID = "development-plan"
	case "engine.development.batch.v6":
		actionID = "development-worker"
		value.ReadOnly = missingEditCalls(input)
	case "engine.repair.v7":
		actionID = "repair-worker"
		value.ReadOnly = false
	case "engine.merge.resolve.v3":
		actionID = "merge-resolution"
		value.ReadOnly = false
	case "engine.repair.verify.v2":
		actionID = "repair-verification"
	case "engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4":
		if input.Validation == nil {
			return Material{}, fmt.Errorf("worker material has no typed QA input")
		}
		mode := "blackbox"
		if input.Validation.Manifest.Binding.ReviewKind == coverage.ReviewWhitebox {
			mode = "whitebox"
		}
		switch input.Handler {
		case "engine.qa.design.v6":
			actionID = "qa-design-" + mode
			value.ReadOnly = mode != "whitebox"
		case "engine.qa.review.rationale.v2":
			actionID = "qa-review-" + mode
			independent = true
		case "engine.qa.execution.v4":
			actionID = "qa-execution-" + mode
		}
	case "engine.validation.observation.v2":
		actionID = "validation-observation"
		independent = true
	case "engine.gate.v3":
		actionID = "gate"
		independent = true
	default:
		return Material{}, fmt.Errorf("unsupported worker role %s", input.Handler)
	}
	if input.Review == nil && input.Validation == nil {
		return Material{}, fmt.Errorf("worker material has no typed role input")
	}
	if input.Review != nil && input.Review.Action != review.ProductReview && input.Review.Action != review.StartReadiness {
		return Material{}, fmt.Errorf("unsupported review role %s", input.Review.Action)
	}
	schema, err := ResultSchema(input)
	if err != nil {
		return Material{}, err
	}
	value.ResultSchema = schema
	action, ok := catalog.Action(actionID)
	if !ok {
		return Material{}, fmt.Errorf("worker action %s has no bound prompt", actionID)
	}
	value.Prompts.Actions = []prompts.PromptDefinition{action}
	blocks := []string{"[职责]\n" + action.Content}
	if independent {
		value.Prompts.Base = catalog.Base
		if catalog.Base != "" {
			blocks = append(blocks, "[公共审查契约]\n"+catalog.Base)
		}
	}
	if input.Handler == "engine.gate.v3" {
		if input.Validation.Gate == nil {
			return Material{}, fmt.Errorf("gate material lacks exact gate duty")
		}
		gate, ok := catalog.Gate(input.Validation.Gate.Gate)
		if !ok {
			return Material{}, fmt.Errorf("gate %s has no bound prompt", input.Validation.Gate.Gate)
		}
		value.Prompts.Gates = []prompts.PromptDefinition{gate}
		blocks = append(blocks, "[门职责]\n"+gate.Content)
	}
	content, err := protocol.RequirementBusinessContent(input.RequirementDocument.Content)
	if err != nil {
		return Material{}, err
	}
	blocks = append(blocks, "[完整需求与业务方案]\n"+content)
	if input.Intake != nil && input.Intake.SolutionSource != "" && input.Intake.SolutionSource != input.RequirementDocument.Path {
		for _, material := range input.Materials {
			if material.Path == input.Intake.SolutionSource {
				solution, err := protocol.RequirementBusinessContent(material.Content)
				if err != nil {
					return Material{}, err
				}
				blocks = append(blocks, "[完整业务方案]\n"+solution)
				break
			}
		}
	}
	sections, err := ContextSections(input)
	if err != nil {
		return Material{}, err
	}
	var task strings.Builder
	if value.ReadOnly {
		task.WriteString("工作区只读。\n")
	} else {
		task.WriteString("工作区允许本职责范围内的编辑。\n")
	}
	if input.Handler == "engine.readiness.plan.v6" && input.DevelopmentDisabled {
		task.WriteString("本次开发已关闭，只完成技术审查。\n")
	}
	if input.Handler == "engine.development.batch.v6" && value.ReadOnly {
		task.WriteString("当前仅准备缺少的编辑检查调用；尚未取得生产编辑资格。\n")
	}
	if input.Scope != nil {
		task.WriteString("当前承担已确认的分片职责；原责任及验收归属见 scope。\n")
	}
	if input.Validation != nil {
		v := input.Validation
		if v.Development != nil {
			fmt.Fprintf(&task, "当前交付：%s\n", v.Development.Batch.Deliverable)
		}
		if len(v.AffectedCases) > 0 {
			fmt.Fprintf(&task, "当前须修订 %d 条既有用例；原理由与影响范围见 revision。\n", len(v.AffectedCases))
		}
		if len(v.CommandCases) > 0 {
			fmt.Fprintf(&task, "当前须准备 %d 项已批准的实际调用；原步骤与判据见 calls、cases 和 sharedSteps。\n", len(v.CommandCases))
		}
		if v.Interruption != nil {
			task.WriteString("存在未处理的执行反馈，原文见 recovery。\n")
		}
		if v.Conflict != nil {
			for _, conflict := range v.Conflict.Evidence.Conflicts {
				fmt.Fprintf(&task, "冲突文件：%s\n", conflict.Path)
			}
		}
	}
	blocks = append(blocks, "[当前任务]\n"+task.String())
	names := make([]string, 0, len(sections))
	for name, entries := range sections {
		if contextEntryRanges(entries) != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var index strings.Builder
	index.WriteString("通过 workspace 的 context 动作按 section 与原 entry 读取业务原文；省略 section 可取得合法索引，from/to 可连续读取完整内容。\n")
	for _, name := range names {
		fmt.Fprintf(&index, "- %s：%s\n", name, contextEntryRanges(sections[name]))
	}
	blocks = append(blocks, "[按需材料索引]\n"+index.String())
	if len(sections["changes"]) > 0 {
		var files strings.Builder
		for _, change := range input.ImplementationChanges {
			fmt.Fprintf(&files, "- %s %s\n", change.Kind, change.Path)
		}
		blocks = append(blocks, "[真实改动文件]\n"+files.String())
	}
	if len(sections["files"]) > 0 {
		locations := testLocations(input.WorkspaceFiles)
		if len(locations) > 0 {
			blocks = append(blocks, "[已有测试候选位置]\n"+strings.Join(locations, "\n"))
		}
	}
	value.Prompt = strings.Join(blocks, "\n\n") + "\n"
	return value, nil
}

func testLocations(files []string) []string {
	locations := []string{}
	for _, file := range files {
		directory, base := path.Dir(file), strings.ToLower(path.Base(file))
		selected := ""
		parts := strings.Split(directory, "/")
		for i, part := range parts {
			if strings.EqualFold(part, "tests") || strings.EqualFold(part, "test") || part == "__tests__" {
				selected = strings.Join(parts[:i+1], "/")
				break
			}
		}
		if selected == "" && (strings.HasPrefix(base, "test_") || strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.")) {
			selected = file
		}
		if selected != "" && !slices.Contains(locations, selected) {
			locations = append(locations, selected)
		}
	}
	slices.Sort(locations)
	return locations
}
