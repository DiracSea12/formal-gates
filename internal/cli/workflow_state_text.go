package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
)

// workflowStateText describes a run and, after it, its child runs. Asks and
// business nodes are numbered across all of them, as workflow next selects them.
func workflowStateText(runs []app.Run) string {
	var parts []string
	asks, nodes := 0, 0
	for index, run := range runs {
		name := "流程"
		if index != 0 {
			name = fmt.Sprintf("子流程 %d", index)
		}
		lines := []string{name + "：" + run.RunID + "\n" + workflowRunStatusText(run) + workflowOutcomeText(run)}
		if index == 0 {
			if run.Configuration.Name != "" {
				lines = append(lines, "配置："+run.Configuration.Name)
			}
			// A finished run lists its batches with what it delivered.
			if run.Status != "COMPLETE" && run.Status != "ABORTED" {
				lines = append(lines, workflowPlanProgressText(runs))
			}
		}
		if explained, _ := workflowReviewDecisionText(run); explained != "" {
			lines = append(lines, explained)
		}
		for _, ask := range run.PendingAsks {
			asks++
			lines = append(lines, workflowPendingAskText(run, ask, asks))
		}
		lines = append(lines, (workflowConsumption{Run: run, Blocked: run.Blocked}).stops()...)
		for _, outage := range run.ExecutionOutages {
			lines = append(lines, workflowOutageText(run, outage))
		}
		var labels, waiting []string
		for _, node := range run.BusinessNodes {
			nodes++
			label := fmt.Sprintf("%d. %s", nodes, node.Label)
			if len(node.Missing) == 0 {
				labels = append(labels, label)
			} else if node.Unavailable == "" {
				waiting = append(waiting, label)
			}
		}
		if len(waiting) != 0 {
			labels = append(labels, "前置完成后才进入："+strings.Join(waiting, "、"))
		}
		lines = append(lines, workflowNumberedText("可以回到或跳到的节点（node）", labels))
		if run.PendingRequirementAsk != nil {
			labels = nil
			for _, work := range run.RequirementWork {
				labels = append(labels, fmt.Sprintf("%d. 「%s」", len(labels)+1, run.DutyNames[work.Task]))
			}
			lines = append(lines, workflowNumberedText("需求修订涉及的工作（work）", labels))
		}
		if index == 0 && !workflowFinished(run.Status) {
			lines = append(lines, workflowDecidedFindingsText(run.Review), workflowWorkersText(run))
		}
		parts = append(parts, strings.Join(slices.DeleteFunc(lines, func(line string) bool { return line == "" }), "\n\n"))
	}
	return strings.Join(parts, "\n\n")
}

// workflowStartedText names a run that has only been created. Nodes to go back
// or jump to belong to the state a caller asks for.
func workflowStartedText(run app.Run) string {
	return "流程：" + run.RunID + "\n流程已启动。\n\n配置：" + run.Configuration.Name
}

func workflowNumberedText(title string, items []string) string {
	if len(items) == 0 {
		return ""
	}
	return title + "：\n" + strings.Join(items, "\n")
}

// workflowRunStatusText says where a run stands.
func workflowRunStatusText(run app.Run) string {
	switch run.Status {
	case "COMPLETE":
		return "流程已完成。"
	case "ABORTED":
		return "流程已终止。"
	case "SLICE_READY":
		return "当前工作区已就绪，等待合并后继续。"
	}
	var duties []string
	for _, pending := range run.PendingActions {
		duties = append(duties, "「"+run.DutyNames[pending.Task]+"」")
	}
	slices.Sort(duties)
	text := "流程进行中。"
	if len(duties) != 0 {
		text += "正在进行：" + strings.Join(slices.Compact(duties), "、") + "。"
	}
	return text
}

// workflowPlanProgressText lists the batches of the first run's plan with what
// each delivers and where it stands. The child run that owns a batch reports it.
func workflowPlanProgressText(runs []app.Run) string {
	flow := runs[0].FlowProgress
	if len(flow.DevelopmentBatches) == 0 {
		return ""
	}
	source := "草案，尚未确认"
	switch flow.PlanSource {
	case "confirmed":
		source = "已确认"
	case "proposal":
		source = "已提出，等待确认"
	}
	lines := []string{fmt.Sprintf("开发计划（%s）：", source)}
	for index, batch := range flow.DevelopmentBatches {
		var details []string
		if len(batch.RequirementPoints) != 0 {
			details = append(details, "验收条件 "+strings.Join(batch.RequirementPoints, "、"))
		}
		if !batch.Required {
			details = append(details, "工作区 "+batch.OwnerDisplayName)
		}
		line := fmt.Sprintf("%d. %s", index+1, batch.Deliverable)
		if len(details) != 0 {
			line += "（" + strings.Join(details, "；") + "）"
		}
		if flow.PlanConfirmed {
			line += "：" + workflowBatchStatus(workflowOwnedBatch(runs, batch))
		}
		lines = append(lines, line)
	}
	if len(flow.RouteChanges) != 0 {
		lines = append(lines, "相对当前计划的变化：")
		for _, change := range flow.RouteChanges {
			lines = append(lines, "- "+change)
		}
	}
	return strings.Join(lines, "\n")
}

func workflowOwnedBatch(runs []app.Run, batch workflow.DevelopmentBatchProgress) workflow.DevelopmentBatchProgress {
	for _, run := range runs {
		if run.RunID != runs[0].RunID && !workflowCurrentChild(runs[0], run) {
			continue
		}
		for _, owned := range run.FlowProgress.DevelopmentBatches {
			if owned.ID == batch.ID && owned.Required {
				return owned
			}
		}
	}
	return batch
}

// workflowCurrentChild tells a parent's current slice child from one that a
// redesigned plan replaced.
func workflowCurrentChild(parent, child app.Run) bool {
	for _, id := range parent.SliceChildren {
		if id == child.RunID {
			return true
		}
	}
	return false
}

func workflowBatchStatus(batch workflow.DevelopmentBatchProgress) string {
	switch {
	case batch.Status == workflow.TaskTerminal && batch.Gate != nil && (batch.Gate.Status == "RUNNING" || batch.Gate.Status == "QUEUED"):
		return "开发已完成，等待质量门"
	case batch.Status == workflow.TaskTerminal:
		return "已完成"
	case batch.Running:
		return "正在开发"
	case batch.WaitingReason != "":
		return "等待，" + batch.WaitingReason
	}
	return "尚未开始"
}

// workflowPendingAskText shows a pending question with the values workflow
// next takes for it.
func workflowPendingAskText(run app.Run, ask app.PendingAskFace, number int) string {
	lines := []string{fmt.Sprintf("待决定的问题 %d（ask）：%s", number, workflowControlTitle(ask.Control))}
	switch {
	case ask.Control == workflow.ControlReviewFindingDecision:
		lines = append(lines, workflowReviewAskPosition(run.Review, ask))
	case ask.Control == workflow.ControlRequestRequirementChange && ask.Package == nil:
		lines = append(lines, "需求修订还没有写好，调用 drive 领取修订工作。")
	default:
		lines = append(lines, workflowAskProblem(run, ask))
	}
	return strings.Join(append(lines, workflowChoiceLines(ask, ask.Options)...), "\n")
}

// workflowAskProblem is the question as the user reads it, without its options.
func workflowAskProblem(run app.Run, ask app.PendingAskFace) string {
	pending := app.ControlCandidate{Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID)}}}
	item := workflowControlPresentation(pending, false)
	item.options = nil
	return item.text()
}

// workflowChoiceLines lists options with the value that selects each and what
// it leads to. The question above them numbers the targets an option takes.
func workflowChoiceLines(ask app.PendingAskFace, options []workflow.AskOption) []string {
	var lines []string
	for _, option := range options {
		choice := string(option.ID)
		if ask.Control == workflow.ControlReviewFindingDecision {
			choice, _, _ = strings.Cut(choice, ":")
		}
		line := "- choice = " + choice + "，" + option.Label + "：" + workflowOptionEffect(ask, option.ID)
		if len(ask.Targets[option.ID]) != 0 {
			line += "targets 填上面为它列出的检查项编号。"
		}
		lines = append(lines, line)
	}
	return lines
}

// workflowReviewAskPosition locates the finding, rejected case or plan an Ask
// decides in the review text above it.
func workflowReviewAskPosition(review app.ReviewFace, ask app.PendingAskFace) string {
	if review.PlanProposal != nil && ask.RequestID == review.PlanProposal.Request {
		return workflowPlanTitle
	}
	for actionIndex, action := range review.Actions {
		for candidateIndex, candidate := range action.Candidates {
			if candidate.Excluded || candidate.AdvisoryOnly || ask.ReviewResultDigest != "" && candidate.ResultDigest != ask.ReviewResultDigest {
				continue
			}
			for findingIndex, finding := range candidate.Findings {
				if finding.EffectiveDecision == "" && slices.ContainsFunc(ask.Options, func(option workflow.AskOption) bool {
					return string(option.ID) == "confirm:"+finding.ID
				}) {
					return fmt.Sprintf("review = %d，candidate = %d，finding = %d：%s", actionIndex+1, candidateIndex+1, findingIndex+1,
						workflowFindingHeading(action.Action, candidateIndex+1, findingIndex+1, finding.Severity, finding.Evidence.Title))
				}
			}
		}
	}
	return ""
}

// workflowDecidedFindingsText numbers the findings whose disposition the user
// can still change, as a REVIEW_FINDING_DECISION request selects them.
func workflowDecidedFindingsText(review app.ReviewFace) string {
	var findings []string
	for actionIndex, action := range review.Actions {
		for candidateIndex, candidate := range action.Candidates {
			if !candidate.Correctable {
				continue
			}
			for findingIndex, finding := range candidate.Findings {
				if finding.EffectiveDecision == "" {
					continue
				}
				findings = append(findings, fmt.Sprintf("- review = %d，candidate = %d，finding = %d：%s。当前处置：%s", actionIndex+1, candidateIndex+1, findingIndex+1,
					workflowFindingHeading(action.Action, candidateIndex+1, findingIndex+1, finding.Severity, finding.Evidence.Title),
					workflowFindingDisposition(finding.EffectiveDecision, finding.Severity)))
			}
		}
	}
	return workflowNumberedText("已处置、仍可改变的审查意见", findings)
}

// workflowWorkersText numbers the current workers and the messages queued for
// them, as the message and handoff commands select them.
func workflowWorkersText(run app.Run) string {
	var workers, messages []string
	numbers := map[string]int{}
	for index, id := range slices.Sorted(maps.Keys(run.WorkerMaterials)) {
		numbers[id] = index + 1
		workers = append(workers, fmt.Sprintf("%d. 「%s」", index+1, run.DutyNames[run.PendingActions[id].Task]))
	}
	ordered := slices.SortedFunc(maps.Values(run.TaskMessages), func(a, b workflow.TaskMessage) int { return int(a.Revision) - int(b.Revision) })
	for index, message := range ordered {
		text := fmt.Sprintf("%d. %s（%s）", index+1, message.Text, message.Status)
		if number := numbers[message.ActionID]; number != 0 {
			text = fmt.Sprintf("%d. 给执行者 %d：%s（%s）", index+1, number, message.Text, message.Status)
		}
		messages = append(messages, text)
	}
	text := workflowNumberedText("当前执行者（worker）", workers)
	if len(messages) != 0 {
		text += "\n" + workflowNumberedText("给执行者的留言（message）", messages)
	}
	return text
}

// workflowGuaranteeText lists what a finished run leaves open: each reason its
// delivery is not guaranteed, then the suggestions it did not follow.
func workflowGuaranteeText(run app.Run) string {
	var suggestions []string
	for _, problem := range run.DeferredProblems {
		if problem.Advisory() {
			suggestions = append(suggestions, problem.Text())
		}
	}
	text := ""
	for _, list := range []struct {
		title string
		items []string
	}{{"本次交付不作保证，请逐条告诉用户", run.NotGuaranteed}, {"没有采用的建议，不影响保证", suggestions}} {
		if len(list.items) != 0 {
			text += "\n" + list.title + "：\n- " + strings.Join(list.items, "\n- ")
		}
	}
	return text
}

// printWorkflowCandidate shows a prepared change, what it leads to and how to
// submit it. A candidate saved to a named file has no position.
func printWorkflowCandidate(streams IO, f *app.Application, candidate app.ControlCandidate, position int) (int, error) {
	owner := f
	if candidate.Run.RunID != f.RunID() {
		var err error
		if owner, err = streams.Application.Open(f.Root(), candidate.Run.RunID); err != nil {
			return 1, err
		}
	}
	window, err := owner.UserControlRequired(candidate)
	if window {
		var conversation bool
		conversation, err = owner.ConversationControlEligible(candidate)
		window = !conversation
	}
	if err != nil {
		return 1, err
	}
	prepared, submit := fmt.Sprintf("已准备好候选 %d，尚未提交。", position), fmt.Sprintf("提交：workflow submit --confirmation-candidate %d --confirm", position)
	switch {
	case position == 0:
		prepared, submit = "已准备好候选，尚未提交。", "提交：workflow submit --confirmation 加上保存的文件。"
	case streams.nativeTool != "" && window:
		submit = fmt.Sprintf("这项决定由用户在专用窗口确认，用 confirm_control 提交，candidate = %d。", position)
	case streams.nativeTool != "":
		submit = fmt.Sprintf("用户已在对话中决定后，用 confirm_conversation 提交，candidate = %d。", position)
	}
	fmt.Fprintf(streams.Stdout, "%s\n\n%s\n\n%s\n", prepared, workflowControlPresentation(candidate, false).text(), submit)
	return 0, nil
}
