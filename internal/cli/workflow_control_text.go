package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
)

func workflowControlDecisionAsk(candidate facade.ControlCandidate) (facade.PendingAskFace, bool) {
	if candidate.Event.Request != nil {
		return facade.PendingAskFace{}, false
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
	return facade.PendingAskFace{}, false
}

// The pending Ask owns the question; the original candidate still owns submission.
func workflowControlDecisionText(candidate facade.ControlCandidate) string {
	ask, ok := workflowControlDecisionAsk(candidate)
	if !ok {
		return ""
	}
	var out strings.Builder
	field := func(label, value string) {
		if value = strings.TrimSpace(value); value != "" {
			fmt.Fprintf(&out, "%s：%s\n\n", label, value)
		}
	}
	field("待决定", workflowControlTitle(ask.Control))
	if decision := candidate.Event.Decide; decision != nil {
		label := string(decision.Choice)
		for _, option := range ask.Options {
			if option.ID == decision.Choice {
				label = option.Label
				break
			}
		}
		field("本次操作", label)
	}
	switch ask.Control {
	case protocol.ControlSelectRoute, protocol.ControlConfirmTopology:
		plan := candidate.Run.Review.ReadinessProposal
		if candidate.DevelopmentPlan != nil {
			plan = &candidate.DevelopmentPlan.Proposal
		}
		if ask.Control == protocol.ControlSelectRoute {
			field("问题", "当前开发计划及路线等待确认。")
		} else if input, determined := reviewedWorkflowTopology(candidate.Run); determined {
			if input.Choice == "no-split" {
				field("问题", "已审查方案建议保持一个流程，统一完成。")
			} else {
				field("问题", "已审查方案建议拆分职责，并按依赖衔接。")
			}
		} else {
			field("问题", "当前任务拆分及职责衔接等待确认。")
		}
		if plan != nil {
			if ask.Control == protocol.ControlConfirmTopology {
				field("安排理由", plan.Reason)
			}
			for index, batch := range plan.Batches {
				dependencies := []string{}
				for _, id := range batch.DependsOn {
					for position, dependency := range plan.Batches {
						if dependency.ID == id {
							dependencies = append(dependencies, fmt.Sprintf("开发批次 %d", position+1))
						}
					}
				}
				arrangement := batch.Deliverable
				if len(dependencies) > 0 {
					arrangement += "；先完成" + strings.Join(dependencies, "、")
				}
				field(fmt.Sprintf("开发批次 %d", index+1), arrangement)
			}
		}
		field("怎么处理", "确认本次展示的计划和安排后继续；取消会保留当前待办。")
	case protocol.ControlRecovery:
		for index, record := range candidate.Run.RecoveryRecords {
			if record.Action != protocol.RecoveryAsk || record.RequestID != ask.RequestID {
				continue
			}
			reason := record.InterruptionReason
			if record.Handoff {
				if strings.TrimSpace(reason) == "" {
					for previous := index - 1; previous >= 0; previous-- {
						original := candidate.Run.RecoveryRecords[previous]
						if !original.Handoff && original.ActionID == record.ActionID && original.AttemptID == record.AttemptID && strings.TrimSpace(original.InterruptionReason) != "" {
							reason = original.InterruptionReason
							break
						}
					}
				}
				if strings.TrimSpace(reason) == "" {
					field("问题", "未完成工作等待决定是否交接。")
				} else {
					field("原中断原因", reason)
				}
				field("交接原因", record.Detail)
				break
			}
			if strings.TrimSpace(reason) == "" {
				reason = "原执行未记录明确的中断原因。"
			}
			field("问题", reason)
			field("当前处理依据", record.Detail)
			break
		}
	case protocol.ControlValidation:
		if ask.Validation != nil {
			switch ask.Validation.Mode {
			case "BLACKBOX":
				field("受影响节点", "黑盒用例")
			case "WHITEBOX":
				field("受影响节点", "白盒用例")
			case "MERGE":
				field("受影响节点", "合并用例")
			}
			problem := workflowValidationRemedyLabel(ask.Validation.Kind)
			field("问题", problem)
			for _, detail := range workflowValidationDecisionDetails(*ask.Validation) {
				field("当前依据", detail)
			}
			for index, obligation := range ask.Validation.Obligations {
				field("本次检查义务", workflowValidationObligationText(candidate.Run, obligation, index+1))
			}
			field("受影响用例", strings.Join(ask.Validation.AffectedCases, "、"))
			for _, remedy := range ask.Validation.Remedies {
				label := workflowValidationRemedyLabel(remedy)
				if label != problem {
					field("可用措施", label)
				}
			}
		}
	case protocol.ControlReviewRoundGrant:
		if ask.RoundGrant != nil {
			field("问题", fmt.Sprintf("%s已完成 %d 轮，自动上限为 %d 轮。", workflowReviewActionTitle(string(ask.RoundGrant.Action)), ask.RoundGrant.Completed, ask.RoundGrant.AutomaticLimit))
		}
	case protocol.ControlContinueNode:
		if preview := ask.Continuation; preview != nil {
			field("继续到", preview.To.Label)
			field("尚缺", strings.Join(preview.To.Missing, "；"))
			field("处理影响", strings.Join(preview.Effects, "；"))
		}
	case protocol.ControlReset:
		if preview := candidate.Reset; preview != nil {
			field("保留", strings.Join(preview.Preserve, "；"))
			field("清理", strings.Join(preview.Clear, "；"))
		}
	}
	if candidate.Event.Decide == nil && ask.Control != protocol.ControlSelectRoute && ask.Control != protocol.ControlConfirmTopology {
		for _, option := range ask.Options {
			field("怎么处理", option.Label)
		}
	}
	return strings.TrimSpace(out.String())
}

func workflowControlConfirmationForm(candidate facade.ControlCandidate) *harness.Form {
	message := "确认当前操作"
	if ask, ok := workflowControlDecisionAsk(candidate); ok {
		message = workflowControlTitle(ask.Control)
		if decision := candidate.Event.Decide; decision != nil {
			for _, option := range ask.Options {
				if option.ID == decision.Choice {
					message = option.Label
					break
				}
			}
		}
	}
	return &harness.Form{Message: message, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}
}

func workflowValidationObligationText(run facade.Run, obligation string, number int) string {
	var messages []string
	if validation := run.Validation; validation != nil {
		ids := []string{obligation}
		if problem := validation.Problems[obligation]; problem != nil {
			ids = problem.FindingIDs
		}
		for _, id := range ids {
			if finding := validation.Findings[id]; finding != nil {
				if finding.Raw != nil {
					messages = append(messages, finding.Raw.Message)
				} else if finding.ExecutionFailure != nil {
					messages = append(messages, "用例 "+finding.ExecutionFailure.CaseID+" 的执行失败")
				}
			}
		}
	}
	for _, node := range run.BusinessNodes {
		if node.Task != nil && node.Task.String() == obligation && node.Label != "" {
			messages = append(messages, node.Label)
		}
	}
	text := fmt.Sprintf("检查项 %d", number)
	if len(messages) > 0 {
		text += "：" + strings.Join(messages, "；")
	}
	return text
}

func workflowValidationRemedyLabel(remedy string) string {
	switch remedy {
	case "RETRY":
		return "当前执行重试额度已用完；可只追加一次当前执行。"
	case "QA_REVIEW", "FRESH_REVIEW":
		return "对当前用例集再审查一次。"
	case "REDESIGN":
		return "重新设计当前用例集并审查一次。"
	case "REPAIR":
		return "按当前问题和检查义务继续返修实现。"
	case "QA_RETRY", "RETRY_QA":
		return "在当前固定候选上重试所选质量检查。"
	case "THAW", "QA_ARTIFACT_REPAIR":
		return "重开受影响用例，修订测试材料；当前验证候选及对应验证将失效。"
	case "VALIDATION_DETAIL_DISPOSITION":
		return "当前校验问题仍有未完成的检查义务，需要选择具体处理措施。"
	case "WAIVE", "DISMISS", "DISPOSE":
		return "豁免本次明确选中的检查义务，不将它们记为验证通过。"
	case "REQUEST_REQUIREMENT_CHANGE":
		return "提出需求修订，另行确认这次修订。"
	case "ABORT":
		return "终止当前流程。"
	case protocol.KindDispatchBudgetDisposition:
		return "当前执行额度不足，需要决定是否为本次受阻操作增加一次重试。"
	}
	return remedy
}

func workflowValidationDecisionDetails(request protocol.ValidationRequest) []string {
	var summary struct {
		Detail          json.RawMessage
		Reason, Message string
	}
	if json.Unmarshal(request.Summary, &summary) != nil {
		return nil
	}
	var detail struct {
		Reason, Message, Summary string
		Rejection                protocol.RejectedResult
		Repair                   *protocol.RepairInput
		Review                   *struct {
			SourceDecisions, PointDecisions, CaseDecisions []struct{ Reason, Status string }
		}
		Attempts, MaxAttempts int
	}
	_ = json.Unmarshal(summary.Detail, &detail)
	var lines []string
	add := func(text string) {
		if text = strings.TrimSpace(text); text != "" && !slices.Contains(lines, text) {
			lines = append(lines, text)
		}
	}
	for _, text := range []string{summary.Reason, summary.Message, detail.Reason, detail.Message, detail.Summary, detail.Rejection.Reason} {
		add(text)
	}
	if detail.MaxAttempts > 0 {
		add(fmt.Sprintf("已执行 %d 次，当前上限 %d 次。", detail.Attempts, detail.MaxAttempts))
	}
	if detail.Repair != nil {
		for _, finding := range detail.Repair.Findings {
			if finding.Raw != nil {
				add(finding.Raw.Message)
				add(finding.Raw.ActualError)
			}
		}
	}
	if detail.Review != nil {
		for _, decisions := range [][]struct{ Reason, Status string }{detail.Review.SourceDecisions, detail.Review.PointDecisions, detail.Review.CaseDecisions} {
			for _, decision := range decisions {
				if decision.Status != "PASS" {
					add(decision.Reason)
				}
			}
		}
	}
	return lines
}

func workflowControlTitle(control protocol.ControlKind) string {
	switch control {
	case protocol.ControlRequestRequirementChange:
		return "需求修订"
	case protocol.ControlReviewFindingDecision:
		return "审查意见处理"
	case protocol.ControlReviewRoundGrant:
		return "追加审查"
	case protocol.ControlSelectRoute:
		return "开发计划及路线确认"
	case protocol.ControlConfirmTopology:
		return "任务拆分确认"
	case protocol.ControlRecovery:
		return "恢复未完成工作"
	case protocol.ControlValidation:
		return "校验待办处理"
	case protocol.ControlContinueNode:
		return "继续流程"
	case protocol.ControlReset:
		return "重置流程"
	case protocol.ControlAbort:
		return "终止流程"
	}
	return "流程决定"
}

func workflowChoiceProperty(title string, options []protocol.AskOption) map[string]any {
	values, labels := []string{}, []string{}
	for _, option := range options {
		values = append(values, string(option.ID))
		labels = append(labels, option.Label)
	}
	return map[string]any{"type": "string", "title": title, "enum": values, "enumNames": labels}
}

func workflowControlQuestion(ask facade.PendingAskFace) string {
	message := workflowControlTitle(ask.Control) + "：请选择本次操作，可填写补充说明。取消输入不会提交本次决定。"
	switch ask.Control {
	case protocol.ControlRequestRequirementChange:
		message = "是否采用这次说明的修订？采用将替换原确认版本；保留原需求则继续原流程。取消输入会保留这项待办。"
	case protocol.ControlAbort:
		message = "是否终止当前流程？请确认终止范围；取消输入会保留当前待办。"
	case protocol.ControlReset:
		message = "是否按已展示的保留与清理范围重置流程？请说明理由。取消输入不会提交重置决定。"
	case protocol.ControlRecovery:
		message = "如何恢复这项未完成工作？请选择本次实际可用的操作；取消会保留待办。"
	case protocol.ControlReviewRoundGrant:
		message = "是否只追加一轮当前审查？追加时请说明理由；取消会保留待办。"
	}
	return message
}
