package cli

import (
	"fmt"
	"strings"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
)

// shownPendingFiles keeps a long list of leftover files readable.
const shownPendingFiles = 20

// workflowOutcomeText tells the user what a finished run delivered or left.
func workflowOutcomeText(run app.Run) string {
	switch run.Status {
	case "COMPLETE":
		return workflowFactsText(run, workflowDeliveryLines) + workflowGuaranteeText(run)
	case "ABORTED":
		return workflowFactsText(run, workflowLeftoverLines)
	}
	return ""
}

func workflowFactsText(run app.Run, describe func(app.Run) []string) string {
	if run.Outcome == nil {
		return ""
	}
	lines := describe(run)
	if run.Outcome.Unread != "" {
		lines = append(lines, "有些情况没有读到，上面的内容不完整："+run.Outcome.Unread)
	}
	return "\n" + strings.Join(lines, "\n")
}

func workflowDeliveryLines(run app.Run) []string {
	outcome := run.Outcome
	var lines []string
	if outcome.Version != "" {
		lines = append(lines, "交付版本："+outcome.Version)
	}
	if outcome.Unread == "" {
		lines = append(lines, fmt.Sprintf("改动文件：%d 个", len(outcome.Committed)))
	}
	if len(outcome.Batches) != 0 {
		lines = append(lines, "交付内容：")
		for index, deliverable := range outcome.Batches {
			lines = append(lines, fmt.Sprintf("%d. %s", index+1, deliverable))
		}
	}
	if len(outcome.Cases) != 0 {
		lines = append(lines, "用例："+workflowCaseTalliesText(outcome.Cases))
	}
	if outcome.ElapsedMillis != nil {
		lines = append(lines, "用时："+workflowElapsedText(*outcome.ElapsedMillis)+"，包含等待用户决定的时间")
	}
	return append(lines, "用量："+workflowUsageText(run))
}

func workflowCaseTalliesText(tallies []workflow.CaseTally) string {
	var kinds []string
	for _, tally := range tallies {
		text := fmt.Sprintf("%s通过 %d 条", tally.Kind.Name(), tally.Passed)
		for _, part := range []struct {
			label string
			count int
		}{
			{"没有通过", tally.Failed}, {"改由" + tally.Later.Name() + "验证", tally.Reassigned}, {"不验证", tally.Unverified},
		} {
			if part.count != 0 {
				text += fmt.Sprintf("，%s %d 条", part.label, part.count)
			}
		}
		kinds = append(kinds, text)
	}
	return strings.Join(kinds, "；")
}

func workflowElapsedText(millis int64) string {
	elapsed := time.Duration(millis) * time.Millisecond
	hours, minutes := int(elapsed.Hours()), int(elapsed.Minutes())%60
	switch {
	case elapsed < time.Minute:
		return "不到 1 分钟"
	case hours == 0:
		return fmt.Sprintf("%d 分钟", minutes)
	case minutes == 0:
		return fmt.Sprintf("%d 小时", hours)
	}
	return fmt.Sprintf("%d 小时 %d 分钟", hours, minutes)
}

// workflowUsageText states the measured tokens and which work they leave out.
func workflowUsageText(run app.Run) string {
	cost := run.Cost
	if cost == nil || cost.TotalInputTokens == 0 && cost.OutputTokens == 0 {
		return "没有计量到"
	}
	text := fmt.Sprintf("输入 %d token（其中 %d 来自缓存），输出 %d token", cost.TotalInputTokens, cost.InputCacheHitTokens, cost.OutputTokens)
	executions := 0
	for _, dispatch := range cost.Dispatches {
		if dispatch.Source == workflow.CostUnavailable {
			executions++
		}
	}
	var missing []string
	if executions != 0 {
		missing = append(missing, fmt.Sprintf("%d 次执行", executions))
	}
	if !workflowOwnerMeasured(run) {
		missing = append(missing, "主代理")
	}
	if len(missing) != 0 {
		text += "；" + strings.Join(missing, "和") + "的用量没有计量完整，实际更多"
	}
	return text
}

// workflowOwnerMeasured reports whether the main agent's usage is complete in
// the run and in each child run it drove.
func workflowOwnerMeasured(run app.Run) bool {
	costs := []*workflow.RunCost{run.Cost}
	for _, receipt := range run.Termination.SliceReceipts {
		costs = append(costs, receipt.Receipt.Cost)
	}
	for _, cost := range costs {
		if cost == nil || cost.Owner == nil || cost.Owner.Source == workflow.CostUnavailable {
			return false
		}
	}
	return true
}

func workflowLeftoverLines(run app.Run) []string {
	outcome := run.Outcome
	if outcome.Version == "" && len(outcome.Pending) == 0 {
		if outcome.Unread != "" {
			return nil
		}
		return []string{"项目里没有留下改动。"}
	}
	var lines []string
	if count := len(outcome.Pending); count != 0 {
		lines = append(lines, fmt.Sprintf("还留在工作区、没有提交的文件有 %d 个，其中可能有用户自己改的，还原前先核对：", count))
		for index, path := range outcome.Pending {
			if index == shownPendingFiles {
				lines = append(lines, fmt.Sprintf("- 另有 %d 个", count-shownPendingFiles))
				break
			}
			lines = append(lines, "- "+path)
		}
	} else if outcome.Unread == "" {
		lines = append(lines, "工作区里没有未提交的改动。")
	}
	if outcome.Version != "" {
		lines = append(lines, fmt.Sprintf("已经提交的改动到版本 %s 为止，涉及 %d 个文件。", outcome.Version, len(outcome.Committed)))
	} else {
		lines = append(lines, "流程没有提交过改动。")
	}
	if len(outcome.Restore) != 0 {
		lines = append(lines, "想还原时：")
		for index, step := range outcome.Restore {
			lines = append(lines, fmt.Sprintf("%d. %s", index+1, step))
		}
	}
	return lines
}
