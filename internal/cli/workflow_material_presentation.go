package cli

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/mcp"
	"formal-gates/internal/settings"
)

func workflowConfirmationValues(run app.Run) settings.Values {
	if run.Settings != nil {
		return run.Settings.Values
	}
	return settings.Values{}
}

// workflowControlPresentation explains one control to the user. Forms take its
// title and summary; the conversation, terminal and tool results take its text.
func workflowControlPresentation(candidate app.ControlCandidate, recovery bool) workflowConfirmationItem {
	item := workflowControlExplanation(candidate, recovery)
	item.source = workflowControlFeedbackSource(candidate, recovery)
	return item
}

func workflowControlForm(candidate app.ControlCandidate) (*mcp.Form, error) {
	message, err := workflowControlPresentation(candidate, false).card()
	if err != nil {
		return nil, err
	}
	form := mcp.ConfirmationForm(message)
	form.RequestedSchema["properties"] = map[string]any{"reason": workflowNoteField(false, workflowOpensRevision(candidate))}
	return &form, nil
}

// workflowOpensRevision reports a candidate that asks for a requirement
// revision still to be written.
func workflowOpensRevision(candidate app.ControlCandidate) bool {
	if request := candidate.Event.Request; request != nil {
		return request.Control == workflow.ControlRequestRequirementChange && request.Package == nil
	}
	return candidate.Event.Decide != nil && candidate.Event.Decide.OptionID().RevisesRequirement()
}

func workflowControlExplanation(candidate app.ControlCandidate, recovery bool) workflowConfirmationItem {
	if recovery {
		return workflowConfirmationItem{
			title: "恢复修订材料", summary: "恢复原候选材料或保留已确认需求，采用修订另行决定。",
			problem: "原修订材料证据不可得。",
			action:  "从原候选文件恢复修订材料，或保留已确认需求。",
			effects: "恢复材料后仍须单独决定是否采用修订。",
		}
	}
	if reason := workflowReviewInvalidation(candidate); reason != "" {
		return workflowConfirmationItem{
			title: "重跑原审查", summary: "作废当前审查结果，重新执行原审查。",
			problem: "主代理核实认为这次审查结果无效：" + reason,
			action:  "作废这次审查结果，重新执行原审查。",
		}
	}
	if candidate.CorrectsFinding() {
		return workflowFindingCorrection(candidate)
	}
	ask, pkg := workflowCandidateAsk(candidate), workflowRequirementPackage(candidate)
	if pkg != nil || ask.Control == workflow.ControlRequestRequirementChange {
		return workflowRequirementPresentation(candidate, pkg)
	}
	return workflowAskPresentation(candidate, ask)
}

// workflowAskPresentation joins what each kind of decision is about with the
// chosen operation, or with every offered one while the user has yet to choose.
func workflowAskPresentation(candidate app.ControlCandidate, ask app.PendingAskFace) workflowConfirmationItem {
	run, title := candidate.Run, workflowControlTitle(ask.Control)
	chosen := workflowChosenOption(candidate, ask)
	item := workflowConfirmationItem{problem: title + "等待决定。"}
	switch ask.Control {
	case workflow.ControlReviewFindingDecision:
		_, reports := workflowReviewDecisionText(run)
		if position := workflowReviewAskReport(reports, ask); position >= 0 {
			item = reports[position].workflowConfirmationItem
		}
	case workflow.ControlRecovery:
		item = workflowRecoveryPresentation(run, ask)
	case workflow.ControlContinueNode:
		title = "确认继续节点"
		item = workflowContinuationPresentation(run, *ask.Continuation)
	case workflow.ControlValidation:
		item = workflowValidationPresentation(candidate, ask, chosen.ID)
	case workflow.ControlReviewRoundGrant:
		grant := ask.RoundGrant
		item.problem = fmt.Sprintf("「%s」已完成 %d 轮，自动上限 %d 轮，还需要再审一轮。", definition.DutyName(string(grant.Action)), grant.Completed, grant.AutomaticLimit)
	case workflow.ControlSelectRoute:
		item.problem = "当前分片计划等待确认。"
		if route := candidate.Event.RouteDecision(); route != nil && route.DevelopmentPlan != nil {
			item.problem = workflowDevelopmentPlanText(run, route.DevelopmentPlan.Proposal)
			item.title, item.summary = title, fmt.Sprintf("确认 %d 个开发单元的安排。", len(route.DevelopmentPlan.Proposal.Batches))
		}
	case workflow.ControlReset:
		item.problem = "重置当前流程。"
		// The question a reset request opens lists the scope.
		if scope := ask.Reset; scope != nil {
			item.effects = "保留：" + strings.Join(scope.Preserve, "；") + "。\n清理：" + strings.Join(scope.Clear, "；") + "。"
		}
	case workflow.ControlAbort:
		item.problem = "终止当前流程。"
		if ask.AbortedSlice != "" {
			item.problem = "分片「" + ask.AbortedSlice + "」已终止，整个流程停下等待决定。\n也可以重置流程重建分片，或修订需求后继续。"
		}
	}
	headline, _, _ := strings.Cut(item.problem, "\n")
	if chosen.ID == "" {
		for _, option := range ask.Options {
			item.options = append(item.options, option.Label+"："+workflowOptionEffect(ask, option.ID))
		}
		if item.title == "" {
			item.title = title
			item.summary = workflowSummary(headline+"请选择处理方式。", "请选择处理方式，各选项的影响见对话。")
		}
		return item
	}
	effect := workflowOptionEffect(ask, chosen.ID)
	if request := candidate.Event.Request; request != nil && request.Adoption == nil {
		// Such a request only opens the question that decides the operation.
		effect = "本次只登记，随后由你决定是否执行。"
	}
	item.action = strings.TrimSuffix(chosen.Label, "。") + "。" + effect
	if item.title == "" {
		item.title = title
		if ask.Control != workflow.ControlContinueNode && utf8.RuneCountInString(chosen.Label) <= workflowConfirmationTitleLimit {
			item.title = chosen.Label
		}
		first, _, _ := strings.Cut(effect, "。")
		item.summary = workflowSummary(headline+effect, headline+first+"。", effect, "按本次选择处理，影响见对话。")
	}
	return item
}

// workflowChosenOption is the option a decision selected, or the operation a
// request performs. An Ask still awaiting a choice has none.
func workflowChosenOption(candidate app.ControlCandidate, ask app.PendingAskFace) workflow.AskOption {
	if candidate.Event.Request != nil {
		return ask.Options[0]
	}
	if decision := candidate.Event.Decide; decision != nil && decision.Choice != "" {
		return workflow.AskOption{ID: decision.OptionID(), Label: decision.OptionLabel(ask.Options)}
	}
	return workflow.AskOption{}
}

// workflowOptionEffect states what one offered option leads to.
func workflowOptionEffect(ask app.PendingAskFace, option workflow.AskOptionID) string {
	switch {
	case ask.Validation != nil:
		return workflowValidationEffect(ask.Validation, option)
	case option == "abort":
		return workflowAbortEffect
	case option == "decline" && ask.Control == workflow.ControlReviewRoundGrant:
		return "流程停在这里，已有的审查结果保留。" + workflowKeptChoices
	case option == "decline":
		return "流程不变，继续当前工作。"
	}
	switch ask.Control {
	case workflow.ControlReviewFindingDecision:
		if strings.HasPrefix(string(option), "confirm:") {
			return "按这一项修订需求、方案或计划。"
		}
		return "保持现在的需求、方案和计划。"
	case workflow.ControlRecovery:
		if ask.Handoff != nil {
			return "同一平台的新开发者接手，已完成的部分保留，失败次数沿用。"
		}
		return "另起一次执行重做这项工作，不计入失败次数。"
	case workflow.ControlContinueNode:
		return "按对话所列影响重做，其余工作保留。"
	case workflow.ControlReviewRoundGrant:
		return "再审一轮当前的需求和方案。"
	case workflow.ControlSelectRoute:
		return "按对话中的开发安排开始执行。"
	case workflow.ControlReset:
		return "清理当前进度，重新确认需求后继续。"
	}
	return ""
}

const (
	workflowAbortEffect = "停止进行中的工作，已记录的结果保留。"
	workflowKeptChoices = "之后可以从业务节点重新开始、修订需求或终止流程。"
)

// workflowRecoveryPresentation states which work stopped, for which time and why.
func workflowRecoveryPresentation(run app.Run, ask app.PendingAskFace) workflowConfirmationItem {
	task := ask.Execution.Task
	var stopped workflow.RecoveryRecord
	interruptions := map[string]bool{}
	for _, record := range run.RecoveryRecords {
		if record.Task != task {
			continue
		}
		if record.RequestID == ask.RequestID || ask.Handoff != nil && record.AttemptID == ask.Execution.AttemptID && record.InterruptionReason != "" {
			stopped = record
		}
		if record.Action == workflow.RecoveryAsk {
			interruptions[record.RequestID] = true
		}
	}
	name := "「" + run.DutyNames[task] + "」"
	item := workflowConfirmationItem{original: workflowOriginal(stopped.InterruptionReason, stopped.Class, stopped.BlockingFact)}
	if ask.Handoff != nil {
		item.problem = name + "等待换新开发者接手。\n交接原因：" + ask.Handoff.Reason
		return item
	}
	attempt, current := run.Attempts[task]
	if !current {
		attempt = run.EndedAttempts[task]
	}
	item.problem = fmt.Sprintf("%s执行中断，这是第 %d 次，需要你决定如何继续。\n已失败 %d/%d 次，中断不计入失败次数。", name, len(interruptions), attempt.BusinessFailures, attempt.MaxAttempts)
	execution, _ := attempt.CurrentExecution()
	switch {
	case execution.InheritedReviewContext:
		item.problem += "\n这次审查读到了主对话的内容，不是独立审查。请先恢复干净的审查环境，再选择「开始新执行」。"
	case stopped.BlockingFact == workflow.BlockingHostPermissionDenied:
		item.problem += "\n宿主的权限或沙箱阻止了必要操作，原样重试仍会失败。请先调整相关权限或换到允许该操作的环境，再选择「开始新执行」。"
	case item.original == "":
		item.problem += "\n没有记录到中断原因。"
	}
	return item
}

// workflowOriginal quotes an interruption with the party that reported it. A
// worker reports its own blocking fact or recoverable failure; the host's
// errors carry their family.
func workflowOriginal(reason string, class definition.FailureClass, blockingFact string) string {
	message, native := harness.OriginalError(strings.TrimSpace(reason))
	switch {
	case message == "":
		return ""
	case blockingFact != "" || class == definition.FailureAgentRecoverable && !native:
		return "执行者原文：" + message
	}
	return "宿主原文：" + message
}

func workflowContinuationPresentation(run app.Run, preview workflow.NodeContinuationPreview) workflowConfirmationItem {
	target := "「" + preview.To.Label + "」"
	item := workflowConfirmationItem{problem: "从" + target + "继续流程。"}
	if len(preview.To.Missing) != 0 {
		item.problem += "\n注意：" + strings.Join(preview.To.Missing, "；") + "。"
	}
	if redo := workflowRedoneWork(run.DutyNames, preview.Work); len(redo) != 0 {
		item.effects += "重做" + strings.Join(redo, "、") + "。"
	}
	if len(preview.ReviewActions) != 0 {
		item.effects += "停止正在进行的" + target + "。"
	}
	if len(preview.Effects) != 0 {
		item.effects += fmt.Sprintf("取消 %d 项尚未完成的宿主操作。", len(preview.Effects))
	}
	item.effects += "其他工作保留。"
	return item
}

// workflowRedoneWork names the dispatched work a decision makes the flow redo.
func workflowRedoneWork(names map[workflow.TaskKey]string, choices []workflow.RequirementWorkDecision) []string {
	var redo []string
	for _, choice := range choices {
		if choice.Work.IssuedRevision == 0 || choice.Disposition != workflow.RequirementWorkRedo {
			continue
		}
		if name := "「" + names[choice.Work.Task] + "」"; !slices.Contains(redo, name) {
			redo = append(redo, name)
		}
	}
	return redo
}

func workflowValidationPresentation(candidate app.ControlCandidate, ask app.PendingAskFace, chosen workflow.AskOptionID) workflowConfirmationItem {
	run, request := candidate.Run, ask.Validation
	item := workflowValidationProblem(run, *request)
	var effects []string
	if obligations := workflowValidationObligations(candidate, request); len(obligations) > 0 {
		label := "本次检查："
		if chosen == "" && slices.ContainsFunc(ask.Options, func(option workflow.AskOption) bool { return option.ID == "waive" }) {
			label = "可选择豁免以下检查，已豁免的检查不记为通过："
		}
		effects = append(effects, label+strings.Join(obligations, "、")+"。")
	}
	if chosen == "" {
		for index, id := range ask.Targets["retry_qa"] {
			effects = append(effects, "可重试："+workflowValidationObligationText(run, id, index+1)+"。")
		}
	}
	if len(request.AffectedCases) > 0 && chosen != "decline" {
		effects = append(effects, "受影响用例："+strings.Join(workflowValidationCaseLabels(run, request), "、")+"。")
	}
	adopts := candidate.Event.Request.AdoptsQAArtifactRepair()
	switch {
	case adopts:
		item.fix, item.needsFix = strings.TrimSpace(candidate.Input.Reason), true
	case candidate.Event.Decide != nil && chosen == "approve":
		item.needsFix = request.Kind == "REPAIR" || request.IsQAArtifactRepair() || request.Kind == "THAW"
	}
	item.effects = strings.Join(effects, "\n")
	return item
}

func workflowCandidateAsk(candidate app.ControlCandidate) app.PendingAskFace {
	if request := candidate.Event.Request; request != nil {
		return app.PendingAskFace{Control: request.Control, Options: request.Options, Continuation: candidate.Continuation, Validation: request.Validation}
	}
	ask, _ := workflowControlDecisionAsk(candidate)
	return ask
}

func workflowRequirementPresentation(candidate app.ControlCandidate, pkg *workflow.RequirementDecisionPackage) workflowConfirmationItem {
	item := workflowConfirmationItem{title: "确认需求修订", summary: "采用本次修订并继续，影响范围见对话正文。", problem: "需求修订已经写好，由你决定是否采用。"}
	pending := candidate.Run.PendingRequirementAsk
	keep := "取消会保留原流程。"
	if pending != nil {
		keep = "关闭窗口会保留本次修订，之后仍可决定。"
	}
	switch {
	case candidate.Event.Decide != nil && candidate.Event.Decide.Choice != "":
		item.action = candidate.Event.Decide.OptionLabel(pending.Options) + "。"
	case pending != nil && pending.Package == nil:
		item.action = "接受即采用并继续，拒绝则退回修改。" + keep
	case pending != nil:
		item.action = "接受即采用并继续，保留当前需求则继续原流程。" + keep
	default:
		item.action = "采用后继续当前流程。" + keep
	}
	if pkg == nil {
		return item
	}
	for _, action := range candidate.Run.Review.Actions {
		for _, report := range action.Candidates {
			for _, finding := range report.Findings {
				if slices.Contains(pkg.FindingDigests, finding.Digest) {
					item.problem += "\n\n" + workflowFindingText(finding.Evidence)
				}
			}
		}
	}
	if pkg.Impact != nil && len(pkg.Impact.ChangedItems) != 0 {
		item.change = strings.Join(pkg.Impact.ChangedItems, "\n")
		item.summary = fmt.Sprintf("采用 %d 项修订，按对话所列范围重做。", len(pkg.Impact.ChangedItems))
	}
	item.effects = workflowRequirementImpact(candidate.Run, pkg)
	return item
}

func workflowRequirementImpact(run app.Run, pkg *workflow.RequirementDecisionPackage) string {
	var effects, redo []string
	add := func(redone bool, duty string) {
		if redone {
			redo = append(redo, "「"+definition.DutyName(duty)+"」")
		}
	}
	if pkg.Impact != nil {
		effects = append(effects, pkg.Impact.TransitiveImpacts...)
	}
	add(pkg.RedoProductReview, "product-review")
	add(pkg.RedoStartReadiness, "start-readiness")
	add(pkg.RedoRoute, "route")
	add(pkg.RedoTopology, "topology")
	redo = append(redo, workflowRedoneWork(run.DutyNames, pkg.WorkDecisions)...)
	if len(redo) != 0 {
		effects = append(effects, "采用后重做"+strings.Join(redo, "、")+"。")
	}
	for _, child := range pkg.Children {
		redo = nil
		add(child.RouteDisposition == workflow.RequirementWorkRedo, "route")
		add(child.CandidateDisposition == workflow.RequirementWorkRedo, "candidate")
		add(child.ReceiptDisposition == workflow.RequirementWorkRedo, "slice-ready")
		redo = append(redo, workflowRedoneWork(run.DutyNames, child.WorkDecisions)...)
		if len(redo) != 0 {
			effects = append(effects, "采用后重做分片「"+child.SliceID+"」的"+strings.Join(redo, "、")+"。")
		}
		if child.EnteredMainline && child.ReceiptDisposition == workflow.RequirementWorkRedo {
			effects = append(effects, "分片「"+child.SliceID+"」已合进主线，重新交付后会再次合入，主线整体重新验证；主线上已完成的返修保留。")
		}
	}
	if len(effects) == 0 {
		return "采用后继续当前流程。"
	}
	return strings.Join(effects, "\n")
}

// Source fields identify the original candidate; they are tool evidence, not
// conversation text or approval. The same package supplies restored previews.
func workflowControlFeedbackSource(candidate app.ControlCandidate, recovery bool) map[string]string {
	pkg := workflowRequirementPackage(candidate)
	if decision := candidate.Event.Decide; decision != nil && pkg == nil {
		return map[string]string{
			"root": candidate.Root, "runId": candidate.Run.RunID, "request": string(decision.Request),
			"revision": candidate.Run.Review.RequirementRevision, "event": candidate.DecisionEffectDigest(),
		}
	}
	request, operation := string(candidate.Event.ID), "request"
	if pending := candidate.Run.PendingRequirementAsk; pending != nil && !candidate.CorrectsFinding() {
		request, operation = pending.RequestID, "pending"
		if pkg == nil {
			pkg = pending.Package
		}
	}
	if candidate.Event.Decide != nil {
		request, operation = string(candidate.Event.Decide.Request), string(candidate.Event.ID)
	}
	if recovery {
		operation = "recover"
	}
	source := map[string]string{"root": candidate.Root, "runId": candidate.Run.RunID, "request": request, "operation": operation}
	if pkg != nil {
		source["revision"], source["deltaDigest"], source["impactDigest"] = pkg.CandidateRevision, pkg.DeltaDigest, pkg.ImpactDigest
		source["packageDigest"] = pkg.EffectDigest()
	}
	return source
}
