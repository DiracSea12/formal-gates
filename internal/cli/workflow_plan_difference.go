package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
)

// workflowPlanTitle names the one decision on a proposed development plan.
const workflowPlanTitle = "开发计划改动"

// workflowPlanProposalItem explains the proposed plan the user decides as a whole.
func workflowPlanProposalItem(run app.Run) workflowConfirmationItem {
	proposal := run.Review.PlanProposal
	kept := "不采纳就保持原来的计划"
	if proposal.Current == nil {
		kept = "需求文件里还没有开发计划，不采纳时请在说明里写明计划怎么安排"
	}
	return workflowConfirmationItem{
		source: map[string]string{"runId": run.RunID, "planProposal": proposal.Request},
		problem: "采纳就整份换成改动后的计划，" + kept + "。对计划有异议就写在说明里，主代理先按说明改好计划，再直接采用。改动如下：\n" +
			workflowPlanChangesText(proposal.Proposal, proposal.Differences, proposal.Descriptions),
	}
}

// workflowPlanNoticeItems shows a plan adopted without a question.
func workflowPlanNoticeItems(run app.Run) []workflowConfirmationItem {
	notice := run.Review.PlanNotice
	if notice == nil {
		return nil
	}
	text, changes := "开发计划只改了说明文字，已直接采用，不需要决定。", workflowPlanChangesText(notice.Plan, notice.Differences, notice.Descriptions)
	if notice.Revised {
		text = "已按你的决定改好开发计划并直接采用，不需要再决定。与原先提出的计划相比："
		if changes == "" {
			changes = "没有差别。"
		}
	}
	return []workflowConfirmationItem{{
		source:  map[string]string{"runId": run.RunID, "planNotice": notice.Action},
		problem: text + "\n" + changes,
	}}
}

// workflowPlanChangesText lists the changes that lead to a plan by development
// unit, and after them the changed descriptions.
func workflowPlanChangesText(plan *developmentplan.GranularityReview, differences, descriptions []developmentplan.PlanDifference) string {
	names := workflowPlanNames(plan, differences)
	lines := workflowPlanChangeLines(differences, names)
	if len(descriptions) != 0 {
		lines = append(append(lines, "以下只改说明文字："), workflowPlanChangeLines(descriptions, names)...)
	}
	return strings.Join(lines, "\n")
}

// workflowPlanChangeLines groups the consecutive changes of each unit and gives
// the unit's reason once.
func workflowPlanChangeLines(differences []developmentplan.PlanDifference, names map[string]string) []string {
	var lines []string
	for index, difference := range differences {
		text, reason := workflowPlanDifferenceText(difference, names)
		if difference.Unit == "" || difference.Field == developmentplan.PlanUnitField {
			lines = append(lines, "- "+text)
		} else {
			if index == 0 || differences[index-1].Unit != difference.Unit {
				lines = append(lines, "- 开发单元「"+workflowPlanItemLabel(names, difference.Unit)+"」")
			}
			lines = append(lines, "  - "+text)
			if index+1 < len(differences) && differences[index+1].Unit == difference.Unit {
				continue
			}
		}
		if reason != "" {
			lines = append(lines, "  - 理由："+reason)
		}
	}
	return lines
}

// workflowPlanDifferenceText states one change and the reason the proposal gave.
func workflowPlanDifferenceText(difference developmentplan.PlanDifference, names map[string]string) (text, reason string) {
	reason = strings.TrimSpace(difference.Reason)
	before := workflowPlanDifferenceData(difference.Field, difference.Current)
	after := workflowPlanDifferenceData(difference.Field, difference.Proposal)
	switch difference.Field {
	case developmentplan.PlanUnitField:
		name := "开发单元「" + workflowPlanItemLabel(names, difference.Unit) + "」"
		unit, added := after.(developmentplan.DevelopmentBatch)
		if !added {
			return "删除" + name + "。", reason
		}
		text = fmt.Sprintf("新增%s，在%s交付，排第 %d 个。", name, workflowPlanOwner(unit.Owner), difference.Position)
		if len(unit.DependsOn) > 0 {
			text += "等待「" + workflowPlanListText(unit.DependsOn, names, "」、「") + "」完成。"
		}
		if reason == "" {
			reason = strings.TrimSpace(unit.ContextCost)
		}
		return text, reason
	case developmentplan.PlanOrderField:
		return "开发单元的顺序：" + workflowPlanValueChange(before, after, names), reason
	case developmentplan.PlanReasonField:
		return "安排理由：" + workflowPlanValueChange(before, after, nil), reason
	case developmentplan.PlanVerificationField:
		oldPlan, _ := before.(developmentplan.GranularityReview)
		newPlan, _ := after.(developmentplan.GranularityReview)
		oldText, newText := workflowPlanVerificationText(oldPlan, names), workflowPlanVerificationText(newPlan, names)
		if oldText == newText {
			return "检查点分组依据：" + workflowPlanValueChange(oldPlan.CheckpointReason, newPlan.CheckpointReason, nil), reason
		}
		return "验收安排：" + workflowPlanValueChange(oldText, newText, nil), strings.TrimSpace(newPlan.CheckpointReason)
	case "executionRequirements":
		labels := map[string]string{"WORKSPACE": "读写项目文件", "NATIVE_COMMAND": "运行本地命令", "INSTALLATION_READ": "读取安装信息", "WORKFLOW_DRIVE": "运行工作流", "USER_INTERACTION": "向用户提问"}
		return "所需执行能力：" + workflowPlanValueChange(before, after, labels), reason
	case "checks":
		old, _ := before.([]developmentplan.DevelopmentCheck)
		next, _ := after.([]developmentplan.DevelopmentCheck)
		for i := range old {
			old[i].ID = ""
		}
		for i := range next {
			next[i].ID = ""
		}
		first, endOld, endNext := workflowPlanChangedInterval(old, next)
		old, next = old[first:endOld], next[first:endNext]
		text = workflowPlanListChange(first, workflowPlanCheckSummaries(old, next), workflowPlanCheckSummaries(next, old), nil)
	case "dependsOn":
		text = workflowPlanValueChange(before, after, names)
	default:
		text = workflowPlanValueChange(before, after, nil)
	}
	return workflowPlanFieldLabel(difference.Field) + "：" + text, reason
}

func workflowPlanFieldLabel(key string) string {
	for _, field := range workflowPlanFields(developmentplan.DevelopmentBatch{}) {
		if field.key == key {
			return field.label
		}
	}
	return key
}

// workflowPlanNames gives each unit of a plan, and each unit the changes remove
// from it, the name the user reads.
func workflowPlanNames(plan *developmentplan.GranularityReview, differences []developmentplan.PlanDifference) map[string]string {
	names := map[string]string{}
	for _, unit := range plan.Batches {
		names[unit.ID] = unit.Deliverable
	}
	for _, difference := range differences {
		if difference.Field == developmentplan.PlanUnitField && difference.Proposal == nil {
			unit, _ := workflowPlanDifferenceData(difference.Field, difference.Current).(developmentplan.DevelopmentBatch)
			names[unit.ID] = unit.Deliverable
		}
	}
	return names
}

func workflowPlanVerificationText(plan developmentplan.GranularityReview, names map[string]string) string {
	if plan.VerificationTier != "CHECKPOINT" {
		return "完成开发后统一验收"
	}
	groups := []string{"分组验收"}
	for index, group := range plan.CheckpointGroups {
		groups = append(groups, fmt.Sprintf("第 %d 组验收%s", index+1, workflowPlanListText(group, names, "、")))
	}
	return strings.Join(groups, "，")
}

func workflowPlanCheckSummaries(checks, other []developmentplan.DevelopmentCheck) []string {
	summaries := make([]string, 0, len(checks))
	for index, check := range checks {
		summary := check.Goal
		if summary == "" {
			summary = check.Command
		} else if index < len(other) && check.Goal == other[index].Goal && check.Purpose == other[index].Purpose && check.Command != other[index].Command {
			command := check.Command
			if command == "" {
				command = "待确定运行命令"
			}
			summary += "（" + command + "）"
		}
		switch check.Purpose {
		case developmentplan.CheckFullBuild:
			summary += "（构建检查）"
		case developmentplan.CheckFullTests:
			summary += "（运行全部测试）"
		case developmentplan.CheckEdit:
			summary += "（每次编辑后验证）"
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

func workflowPlanItemLabel(labels map[string]string, item string) string {
	if label := labels[item]; label != "" {
		return label
	}
	return item
}

func workflowPlanListText(items []string, labels map[string]string, separator string) string {
	if len(labels) != 0 {
		items = slices.Clone(items)
		for index, item := range items {
			items[index] = workflowPlanItemLabel(labels, item)
		}
	}
	return strings.Join(items, separator)
}

func workflowPlanDifferenceData(field string, raw json.RawMessage) any {
	if raw == nil {
		return nil
	}
	switch field {
	case developmentplan.PlanOrderField:
		var order []string
		_ = json.Unmarshal(raw, &order)
		return order
	case developmentplan.PlanReasonField:
		var reason string
		_ = json.Unmarshal(raw, &reason)
		return reason
	case developmentplan.PlanVerificationField:
		var plan developmentplan.GranularityReview
		_ = json.Unmarshal(raw, &plan)
		return plan
	case developmentplan.PlanUnitField:
		var unit developmentplan.DevelopmentBatch
		_ = json.Unmarshal(raw, &unit)
		return unit
	}
	var unit developmentplan.DevelopmentBatch
	_ = json.Unmarshal([]byte(`{"`+field+`":`+string(raw)+`}`), &unit)
	if field == "executionRequirements" {
		return unit.ExecutionRequirements
	}
	for _, value := range workflowPlanFields(unit) {
		if value.key == field {
			return value.value
		}
	}
	return string(raw)
}

func workflowPlanValueChange(before, after any, labels map[string]string) string {
	old, next := workflowPlanValues(before), workflowPlanValues(after)
	if old == nil && next == nil {
		switch {
		case before == nil:
			return "新增「" + workflowPlanValue(after) + "」。"
		case after == nil:
			return "删去「" + workflowPlanValue(before) + "」。"
		default:
			return "将「" + workflowPlanValue(before) + "」改为「" + workflowPlanValue(after) + "」。"
		}
	}
	first, endOld, endNext := workflowPlanChangedInterval(old, next)
	return workflowPlanListChange(first, old[first:endOld], next[first:endNext], labels)
}

func workflowPlanChangedInterval[T comparable](old, next []T) (first, endOld, endNext int) {
	// Keep the common prefix and suffix out of the description. Use the
	// actual interval instead of identifying moves among equal items.
	endOld, endNext = len(old), len(next)
	for first < min(endOld, endNext) && old[first] == next[first] {
		first++
	}
	for first < min(endOld, endNext) && old[endOld-1] == next[endNext-1] {
		endOld--
		endNext--
	}
	return first, endOld, endNext
}

func workflowPlanListChange(first int, old, next []string, labels map[string]string) string {
	if len(old) == 0 && len(next) == 0 {
		return "保留条目内容，细节见原计划。"
	}
	if len(old) == 0 {
		return fmt.Sprintf("从第 %d 项起加入「%s」。", first+1, workflowPlanListText(next, labels, "」、「"))
	}
	position := fmt.Sprintf("第 %d 项", first+1)
	if len(old) > 1 {
		position = fmt.Sprintf("第 %d 至 %d 项", first+1, first+len(old))
	}
	previous := "原" + position + "「" + workflowPlanListText(old, labels, "」、「") + "」"
	if len(next) == 0 {
		return "删除" + previous + "。"
	}
	return "将" + previous + "改为「" + workflowPlanListText(next, labels, "」、「") + "」。"
}
