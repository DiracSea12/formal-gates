package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func workflowControlDecisionAsk(candidate app.ControlCandidate) (app.PendingAskFace, bool) {
	if candidate.Event.Request != nil {
		return app.PendingAskFace{}, false
	}
	request := ""
	if candidate.Event.Decide != nil {
		request = string(candidate.Event.Decide.Request)
	}
	for index, ask := range candidate.Run.PendingAsks {
		if request != "" && ask.RequestID == request || request == "" && index == max(candidate.Input.Ask-1, 0) {
			return ask, true
		}
	}
	return app.PendingAskFace{}, false
}

// workflowDevelopmentPlanText shows the arrangement a plan proposes, or only its
// changes when the slice already has a confirmed plan.
func workflowDevelopmentPlanText(run app.Run, plan *developmentplan.GranularityReview) string {
	var out strings.Builder
	field := func(label, value string) {
		if value = strings.TrimSpace(value); value != "" {
			fmt.Fprintf(&out, "%s：%s\n", label, value)
		}
	}
	prior := run.Review.ReadinessProposal
	flow := workflow.DevelopmentPlanFlow(plan, "proposal")
	segments := developmentplan.WorkspaceSegments(plan)
	dependenciesChanged := prior == nil
	if prior != nil {
		dependenciesChanged = len(plan.Batches) != len(prior.Batches) || slices.ContainsFunc(plan.Batches, func(batch developmentplan.DevelopmentBatch) bool {
			return !slices.ContainsFunc(prior.Batches, func(old developmentplan.DevelopmentBatch) bool {
				return batch.ID == old.ID && batch.Owner == old.Owner && slices.Equal(batch.DependsOn, old.DependsOn)
			})
		})
	}
	if slices.ContainsFunc(flow.DevelopmentBatches, func(batch workflow.DevelopmentBatchProgress) bool {
		return batch.Segment > 1
	}) && dependenciesChanged {
		for segment := 1; ; segment++ {
			var workspaces, units []string
			for index, batch := range flow.DevelopmentBatches {
				if segments[batch.Owner] != segment {
					continue
				}
				if !slices.Contains(workspaces, batch.Owner) {
					workspaces = append(workspaces, batch.Owner)
				}
				units = append(units, fmt.Sprintf("开发单元 %d", index+1))
			}
			if len(workspaces) == 0 {
				break
			}
			field(fmt.Sprintf("工作区第 %d 段", segment), strings.Join(workspaces, "、")+"；"+strings.Join(units, "、"))
		}
		field("段间屏障", "各工作区等待自身依赖的工作区合并并通过所选合并门后，从该合并结果创建；无依赖的工作区独立推进。")
	}
	if prior != nil {
		differences, descriptions := developmentplan.PlanDifferences(prior, plan)
		return "分片已确认的计划有以下变化。\n" + out.String() + workflowPlanChangesText(plan, differences, descriptions)
	}
	field("安排理由", plan.Reason)
	for _, note := range plan.Notes {
		label := "修订开发单元 " + note.Batch
		value := note.Reason
		if note.Removed {
			label = "删减开发单元 " + note.Batch
		}
		if note.Draft != "" {
			label = "删减草案单元 " + note.Draft
			if !note.Removed {
				label = "承接草案单元 " + note.Draft
				for position, unit := range plan.Batches {
					if unit.ID == note.Batch {
						value = fmt.Sprintf("开发单元 %d", position+1)
						if note.Reason != "" {
							value += "；" + note.Reason
						}
						break
					}
				}
			}
		} else {
			for position, unit := range plan.Batches {
				if unit.ID == note.Batch {
					label = fmt.Sprintf("修订开发单元 %d", position+1)
				}
			}
		}
		field(label, value)
	}
	for index, batch := range flow.DevelopmentBatches {
		field(fmt.Sprintf("开发单元 %d", index+1), batch.Deliverable)
		for task, subtask := range batch.Subtasks {
			field(fmt.Sprintf("子任务 %d.%d", index+1, task+1), subtask.Description)
		}
		field("负责验收条件", strings.Join(batch.RequirementPoints, "、"))
		field("工作区", batch.OwnerDisplayName)
		field("工作区依据", batch.ContextCost)
		if checkpoint := batch.Checkpoint; checkpoint != 0 {
			field("检查点分段", fmt.Sprintf("第 %d 段", checkpoint))
		}
		dependencies := []string{}
		parallel := []string{}
		for position, other := range flow.DevelopmentBatches {
			label := fmt.Sprintf("开发单元 %d", position+1)
			if slices.Contains(batch.DependsOn, other.ID) {
				dependencies = append(dependencies, label)
			}
			if slices.Contains(batch.ParallelWith, other.ID) {
				parallel = append(parallel, label)
			}
		}
		if len(dependencies) == 0 {
			field("依赖", "无前置单元")
		} else {
			field("依赖", strings.Join(dependencies, "、"))
		}
		if len(parallel) > 0 {
			parallelText := strings.Join(parallel, "、") + "（仍受容量和工作区约束）"
			if len(plan.CheckpointGroups) != 0 {
				parallelText += "；同时受检查点分段约束"
			}
			field("可并行", parallelText)
		} else {
			field("可并行", "无独立并行单元")
		}
	}
	return "当前分片计划等待确认。\n" + strings.TrimSpace(out.String())
}

func workflowValidationCaseLabels(run app.Run, request *workflow.ValidationRequest) []string {
	if len(request.AffectedCases) == 0 || run.Validation == nil || run.Validation.Sets[request.Mode] == nil {
		return request.AffectedCases
	}
	var labels []string
	for index, item := range run.Validation.Sets[request.Mode].Manifest.Cases {
		if slices.Contains(request.AffectedCases, item.CaseID) {
			labels = append(labels, fmt.Sprintf("第 %d 条", index+1))
		}
	}
	if len(labels) == len(request.AffectedCases) {
		return labels
	}
	return request.AffectedCases
}

func workflowValidationObligations(candidate app.ControlCandidate, request *workflow.ValidationRequest) []string {
	ids := request.Obligations
	var selected, labels []string
	if decision := candidate.Event.Decide; decision != nil && decision.Validation != nil {
		selected = decision.Validation.Obligations
		ask, _ := workflowControlDecisionAsk(candidate)
		if targets := ask.Targets[decision.OptionID()]; len(targets) > 0 {
			ids = targets
		}
	}
	for index, id := range ids {
		if len(selected) == 0 || slices.Contains(selected, id) {
			labels = append(labels, workflowValidationObligationText(candidate.Run, id, index+1))
		}
	}
	return labels
}

func workflowValidationObligationText(run app.Run, obligation string, number int) string {
	var messages []string
	if name := workflowTaskName(run, obligation); name != "" {
		messages = append(messages, name)
	}
	if validation := run.Validation; validation != nil {
		ids := []string{obligation}
		if problem := validation.Problems[obligation]; problem != nil {
			ids = problem.FindingIDs
		}
		for _, id := range ids {
			if finding := validation.Findings[id]; finding != nil {
				if finding.Raw != nil {
					messages = append(messages, cmp.Or(finding.Raw.ActualError, finding.Raw.Title, finding.Raw.Message))
				} else if failure := finding.ExecutionFailure; failure != nil {
					version := run.DispatchBindings[failure.ResultAction].CaseVersion
					var cases []string
					for _, set := range validation.Sets {
						if set != nil && version != "" && set.Version == version {
							cases = set.Manifest.ReviewIDs(qa.ReviewCase)
						}
					}
					var names []string
					for _, id := range failure.Cases {
						name := "用例 " + id
						if version == "" {
							name = "批准的检查 " + id
						}
						if index := slices.Index(cases, id); index >= 0 {
							name = workflowQACaseName(index + 1)
						}
						names = append(names, name)
					}
					messages = append(messages, strings.Join(names, "、")+" 的执行失败")
				}
			}
		}
	}
	text := fmt.Sprintf("检查项 %d", number)
	if len(messages) > 0 {
		text += "：" + strings.Join(messages, "；")
	}
	return text
}

// workflowTaskName names the work a serialized task key identifies.
func workflowTaskName(run app.Run, target string) string {
	var task workflow.TaskKey
	if task.UnmarshalText([]byte(target)) != nil {
		return ""
	}
	return run.DutyNames[task]
}

const workflowQARepairImpact = "本轮验证作废，复审通过后重新验证。"

// workflowValidationEffect states what one option of a validation question leads to.
func workflowValidationEffect(request *workflow.ValidationRequest, option workflow.AskOptionID) string {
	action := string(option)
	if option == "approve" {
		action = request.Kind
	}
	switch action {
	case "RETRY":
		return "再执行这项工作一次。"
	case "REPAIR":
		return "按当前问题和待完成的检查继续返修实现。"
	case "retry_qa", "QA_RETRY":
		return "在当前版本上重试所选质量检查。"
	case "THAW", "QA_ARTIFACT_REPAIR":
		cases := "受影响的用例"
		if count := len(request.AffectedCases); count > 0 {
			cases = fmt.Sprintf("受影响的 %d 条用例", count)
		}
		return "重开" + cases + "并修订测试材料。" + workflowQARepairImpact
	case "DISMISS":
		return "只驳回所选问题，不选则驳回整组。原验证结果保留。"
	case "DISPOSE":
		if request.Mode != "" {
			return "只对当前版本有效，原审查判定保留。"
		}
		return "跳过这项检查，原验证结果保留。"
	case "waive":
		return "豁免所选检查并继续，不记为通过。"
	case "requirement", "REQUEST_REQUIREMENT_CHANGE":
		return "按你写明的要求修改需求，改好后再由你确认。"
	case "continue":
		return "只放行当前就绪的工作一次，失败次数上限不变。"
	case "abort":
		return workflowAbortEffect
	case "decline", "skip":
		return "这项工作停在这里，其他工作继续。" + workflowKeptChoices
	}
	return ""
}

// workflowValidationProblem states which work the question is about, how often
// it was tried and why it stopped, from the facts recorded with the question.
func workflowValidationProblem(run app.Run, request workflow.ValidationRequest) workflowConfirmationItem {
	var recorded struct {
		Detail struct {
			Intent                workflow.HostActionIntent
			Failures              []workflow.HostActionReceipt
			Attempts, MaxAttempts int
			Repair                *workflow.RepairInput
			WavesUsed             int
		}
	}
	name, cases := "「"+workflowTaskName(run, request.Target)+"」", request.Mode.Name()+"用例"
	switch request.Kind {
	case "RETRY":
		_ = json.Unmarshal(request.Summary, &recorded)
		return workflowHostOperationProblem(recorded.Detail.Intent, recorded.Detail.Failures)
	case "REPAIR":
		_ = json.Unmarshal(request.Summary, &recorded)
		item := workflowConfirmationItem{problem: fmt.Sprintf("验证 %d 轮后仍有检查没有通过，自动返修次数已用完。", recorded.Detail.WavesUsed)}
		if repair := recorded.Detail.Repair; repair != nil {
			var findings []string
			for _, finding := range repair.Findings {
				if finding.Raw != nil {
					findings = append(findings, workflowFindingText(*finding.Raw))
				}
			}
			item.problem += "\n" + strings.Join(findings, "\n")
		}
		return item
	case "QA_RETRY":
		return workflowConfirmationItem{problem: "当前版本上的质量检查没有通过，等待决定是否重试。"}
	case "THAW", "QA_ARTIFACT_REPAIR":
		return workflowConfirmationItem{problem: cases + "的测试材料需要修订，等待确认修订范围。"}
	case "DISPOSE":
		if request.Mode != "" {
			return workflowConfirmationItem{problem: cases + "还没有通过审查。"}
		}
		return workflowConfirmationItem{problem: name + "未能完成检查。"}
	case workflow.KindDispatchBudgetDisposition:
		_ = json.Unmarshal(request.Summary, &recorded)
		if recorded.Detail.MaxAttempts == 0 {
			return workflowConfirmationItem{problem: "流程的执行额度已用完，就绪的工作正在等待。"}
		}
		return workflowConfirmationItem{problem: fmt.Sprintf("流程的执行额度已用完，%s正在等待，已失败 %d/%d 次。", name, recorded.Detail.Attempts, recorded.Detail.MaxAttempts)}
	}
	return workflowConfirmationItem{problem: "验证仍有检查没有通过，需要选择处理方式。"}
}

func workflowHostOperationProblem(intent workflow.HostActionIntent, failures []workflow.HostActionReceipt) workflowConfirmationItem {
	last := failures[len(failures)-1]
	item := workflowConfirmationItem{original: workflowOriginal(last.Reason, last.FailureClass, "")}
	name := "「" + definition.DutyName(string(intent.Adapter.Operation)) + "」"
	if last.FailureClass == definition.FailureUserActionRequired {
		item.problem = name + "受宿主环境的问题阻塞，需要先排除问题。"
	} else {
		item.problem = fmt.Sprintf("%s执行 %d 次后仍未成功，已达到自动重试上限。", name, len(failures))
	}
	return item
}

func workflowControlTitle(control workflow.ControlKind) string {
	switch control {
	case workflow.ControlRequestRequirementChange:
		return "需求修订"
	case workflow.ControlReviewFindingDecision:
		return "审查意见处理"
	case workflow.ControlReviewRoundGrant:
		return "追加审查"
	case workflow.ControlSelectRoute:
		return "分片计划确认"
	case workflow.ControlRecovery:
		return "恢复未完成工作"
	case workflow.ControlValidation:
		return "校验待办处理"
	case workflow.ControlContinueNode:
		return "继续流程"
	case workflow.ControlReset:
		return "重置流程"
	case workflow.ControlAbort:
		return definition.DutyName("abort")
	}
	return "流程决定"
}

// workflowDecisionTitle names a decision by the work that it concerns, so that
// the user can tell decisions of one kind apart. A decision on the whole run
// keeps the name of its kind.
func workflowDecisionTitle(run app.Run, control workflow.ControlKind, ask app.PendingAskFace) string {
	verb, work := "", ""
	switch {
	case ask.Execution != nil:
		verb, work = "恢复", run.DutyNames[ask.Execution.Task]
	case ask.RoundGrant != nil:
		verb, work = "追加", definition.DutyName(string(ask.RoundGrant.Action))
	case ask.Validation != nil:
		verb, work = "处理", workflowValidationWork(run, *ask.Validation)
	case ask.AbortedSlice != "":
		verb, work = "处理已终止的分片", ask.AbortedSlice
	}
	if work == "" {
		return workflowControlTitle(control)
	}
	return verb + "「" + work + "」"
}

// workflowValidationWork names the work that a validation question is about,
// empty when it is about the whole round.
func workflowValidationWork(run app.Run, request workflow.ValidationRequest) string {
	switch {
	case request.Kind == "RETRY":
		var recorded struct {
			Detail struct{ Intent workflow.HostActionIntent }
		}
		_ = json.Unmarshal(request.Summary, &recorded)
		return definition.DutyName(string(recorded.Detail.Intent.Adapter.Operation))
	case request.Mode != "":
		return request.Mode.Name() + "用例"
	}
	return workflowTaskName(run, request.Target)
}

// workflowPlanField names a unit field for the user by its plan JSON key.
type workflowPlanField struct {
	key, label string
	value      any
}

func workflowPlanFields(batch developmentplan.DevelopmentBatch) []workflowPlanField {
	return []workflowPlanField{
		{"deliverable", "交付", batch.Deliverable}, {"subtasks", "子任务", batch.Subtasks},
		{"requirementPoints", "验收条件", batch.RequirementPoints}, {"owner", "工作区", workflowPlanOwner(batch.Owner)},
		{"dependsOn", "依赖", batch.DependsOn}, {"publicEntry", "公共入口", batch.PublicEntry},
		{"artifacts", "工件", batch.Artifacts}, {"interfaces", "接口", batch.Interfaces},
		{"stateBoundary", "状态边界", batch.StateBoundary}, {"risk", "风险", batch.Risk},
		{"dod", "完成条件", batch.DoD}, {"checks", "开发检查", batch.Checks},
		{"rollback", "回滚", batch.Rollback}, {"recovery", "恢复", batch.Recovery},
		{"handoff", "交接", batch.Handoff}, {"contextCost", "工作区依据", batch.ContextCost},
		{"spike", "探路", batch.Spike},
	}
}

func workflowPlanOwner(owner string) string {
	if owner == "" || owner == "master-merge" {
		return "主工作区"
	}
	return owner
}

func workflowPlanValue(value any) string {
	switch value := value.(type) {
	case string:
		if value != "" {
			return value
		}
	case bool:
		if value {
			return "是"
		}
		return "否"
	}
	return "无"
}

func workflowPlanValues(value any) []string {
	var items []string
	switch value := value.(type) {
	case []string:
		return value
	case []developmentplan.DevelopmentSubtask:
		for _, item := range value {
			items = append(items, item.Description)
		}
	case []developmentplan.DevelopmentCriterion:
		for _, item := range value {
			items = append(items, item.Description)
		}
	}
	return items
}
