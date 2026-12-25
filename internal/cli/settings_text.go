package cli

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

var qaModeNames = strings.NewReplacer(settings.BlackboxQAID, "黑盒", settings.WhiteboxQAID, "白盒")

// executionChoiceParts states the parts of an execution choice that are set.
func executionChoiceParts(choice settings.ExecutionChoice) []string {
	var parts []string
	for _, part := range []struct{ label, value string }{
		{"平台", choice.Provider}, {"模型", choice.Model}, {"推理强度", choice.ReasoningEffort},
	} {
		if part.value != "" {
			parts = append(parts, part.label+" "+part.value)
		}
	}
	var options []string
	for _, name := range slices.Sorted(maps.Keys(choice.Options)) {
		options = append(options, name+"="+choice.Options[name])
	}
	if len(options) != 0 {
		parts = append(parts, "附加选项 "+strings.Join(options, "、"))
	}
	return parts
}

// inheritedExecutionParts states where the unset model and reasoning effort of
// a choice come from.
func inheritedExecutionParts(choice, defaults settings.ExecutionChoice) []string {
	effective := choice.WithDefaults(defaults)
	var parts, unset []string
	for _, part := range []struct{ label, own, value string }{
		{"模型", choice.Model, effective.Model}, {"推理强度", choice.ReasoningEffort, effective.ReasoningEffort},
	} {
		if part.value == "" {
			unset = append(unset, part.label)
		} else if part.own == "" {
			parts = append(parts, part.label+"用全局设置的 "+part.value)
		}
	}
	if len(unset) == 0 {
		return parts
	}
	source := "沿用主会话"
	if effective.Provider != defaults.Provider {
		source = "用该平台的默认值"
	}
	return append(parts, strings.Join(unset, "和")+source)
}

func executionChoiceText(choice settings.ExecutionChoice) string {
	return cmp.Or(strings.Join(executionChoiceParts(choice), "，"), "沿用运行设置")
}

func configuredGatesText(configured settings.Configuration) string {
	if configured.Gates == nil {
		return "全部已发现的普通门"
	}
	return cmp.Or(strings.Join(*configured.Gates, "、"), "无普通门")
}

func switchText(on bool) string {
	if on {
		return "开"
	}
	return "关"
}

// settingsText shows a saved configuration with the numbers that select its
// parts, beside the other saved configurations.
func settingsText(values settings.Values, saved []settings.ConfigurationOption, selected settings.ConfigurationOption) string {
	configured := selected.Configuration
	var configurations, nodes, modes, execution, rounds []string
	for _, option := range saved {
		line := fmt.Sprintf("%d. %s", option.Position, option.Name)
		if option.Active {
			line += "（当前启用）"
		}
		configurations = append(configurations, line)
	}
	for index, node := range definition.MainFlowNodes() {
		nodes = append(nodes, fmt.Sprintf("%d. %s：%s", index+1, definition.DutyName(node.ID), switchText(configured.FlowNodeRuns(node.ID))))
	}
	for index, mode := range settings.QAModes {
		modes = append(modes, fmt.Sprintf("%d. %s：%s", index+1, qaModeNames.Replace(mode), switchText(configured.QAModeEnabled(mode))))
	}
	for index, node := range definition.ExecutionNodes() {
		execution = append(execution, fmt.Sprintf("%d. %s：%s", index+1, definition.DutyName(node.ID), executionChoiceText(configured.Execution[node.ID])))
	}
	for index, node := range settings.RoundLimitNodes {
		line := fmt.Sprintf("%d. %s：%d 轮", index+1, roundLimitName(node), configured.RoundLimit(node))
		if _, set := configured.RoundLimits[node]; !set {
			line += "（默认）"
		}
		rounds = append(rounds, line)
	}
	inherited := executionChoiceParts(settings.ExecutionChoice{Model: values.Model, ReasoningEffort: values.ReasoningEffort})
	return strings.Join([]string{
		"配置：" + selected.Name,
		workflowNumberedText("已保存的配置（configuration）", configurations),
		workflowNumberedText("流程节点（flow-node）", nodes),
		workflowNumberedText("QA（qa-mode）", modes),
		"质量门：" + configuredGatesText(configured),
		workflowNumberedText("各项工作由谁执行（execution-node）", execution),
		"运行设置：" + cmp.Or(strings.Join(inherited, "，"), "没有指定模型和推理强度，用平台默认值"),
		workflowNumberedText("自动轮数上限（round-limit）", rounds),
	}, "\n\n")
}

// roundLimitName names the work a round limit bounds.
func roundLimitName(limit string) string {
	nodes := definition.ExecutionNodes()
	return definition.DutyName(nodes[slices.IndexFunc(nodes, func(node definition.FlowNode) bool {
		return settings.RoundLimitKey(node.ID) == limit
	})].ID)
}

// settingsFieldsText numbers the scalar settings and gives the revisions that
// guard a write against a file changed since.
func settingsFieldsText(fields []settings.EditableField, revisions map[string]string) string {
	var lines, saved []string
	for _, field := range fields {
		lines = append(lines, fmt.Sprintf("%d. %s = %s（%s）", field.Position, field.Name, field.Value, field.Source))
	}
	for _, scope := range slices.Sorted(maps.Keys(revisions)) {
		saved = append(saved, "--revision "+scope+"="+revisions[scope])
	}
	return workflowNumberedText("其他设置（field）", lines) + "\n\n" + workflowNumberedText("修改时带上当前版本，文件变过就会拒绝写入", saved)
}

func numberedNames(names []string) []string {
	var lines []string
	for index, name := range names {
		lines = append(lines, fmt.Sprintf("%d. %s", index+1, name))
	}
	return lines
}

// executionOptionsText shows who carries out one kind of work and what can be
// chosen for it.
func executionOptionsText(options app.ExecutionOptions) string {
	return strings.Join([]string{
		definition.DutyName(options.Node.ID) + "：" + executionChoiceText(options.Effective),
		workflowNumberedText("可选的平台（platform）", numberedNames(options.Platforms)),
		executionModelsText(options),
	}, "\n\n")
}

// executionModelsText lists the models one platform reports with the numbers
// and values that select them.
func executionModelsText(options app.ExecutionOptions) string {
	if options.Unavailable {
		return options.Platform + " 不能查询可选模型。"
	}
	var lines []string
	for index, model := range options.Catalogue.Models {
		line := fmt.Sprintf("%d. %s", index+1, cmp.Or(model.Label, model.Value))
		if model.Label != "" && model.Label != model.Value {
			line += "（" + model.Value + "）"
		}
		if len(model.Efforts) != 0 {
			line += "：推理强度 " + strings.Join(model.Efforts, "、")
			if model.DefaultEffort != "" {
				line += "，默认 " + model.DefaultEffort
			}
		}
		lines = append(lines, line+selectionOptionsText(model.Options))
	}
	text := cmp.Or(workflowNumberedText(options.Platform+" 可选的模型（model）", lines), options.Platform+" 没有报告可选模型。")
	if options.ModelScoped {
		text += "\n推理强度只列出当前模型的，查其他模型时填写 model。"
	}
	native := options.Catalogue.Default
	if parts := executionChoiceParts(settings.ExecutionChoice{Model: native.Model, ReasoningEffort: native.Effort, Options: native.Options}); len(parts) != 0 {
		text += "\n平台默认：" + strings.Join(parts, "，") + "。"
	}
	return text + selectionOptionsText(options.Catalogue.Options)
}

func selectionOptionsText(options []host.SelectionOption) string {
	text := ""
	for _, option := range options {
		var values []string
		for _, choice := range option.Choices {
			values = append(values, choice.Value)
		}
		text += "\n   附加选项 " + option.ID
		if len(values) != 0 {
			text += "：" + strings.Join(values, "、")
		}
	}
	return text
}
