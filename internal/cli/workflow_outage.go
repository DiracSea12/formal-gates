package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

// attachWorkflowExecutionFeedback adds what the user reads about unreachable
// and interrupted executions to the run's feedback.
func attachWorkflowExecutionFeedback(value *workflowConsumption) {
	text := value.diagnosticText()
	var feedback []string
	if *text != "" {
		feedback = append(feedback, *text)
	}
	for _, outage := range value.Run.ExecutionOutages {
		feedback = append(feedback, workflowOutageText(value.Run, outage))
		source := map[string]string{
			"kind": "execution-observation", "runId": outage.Execution.RunID, "executionId": outage.Execution.ExecutionID,
			"eventId": outage.EventID, "source": outage.Source,
		}
		if outage.Since != nil {
			source["since"] = outage.Since.Format(time.RFC3339Nano)
		}
		value.FeedbackSources = append(value.FeedbackSources, source)
	}
	for _, task := range slices.SortedFunc(maps.Keys(value.Run.Attempts), func(a, b workflow.TaskKey) int { return strings.Compare(a.String(), b.String()) }) {
		attempt := value.Run.Attempts[task]
		execution, current := attempt.CurrentExecution()
		if !current || execution.RetiredReason != "" || execution.Stopped() || execution.Observed == nil || execution.Observed.Kind.Unavailable() {
			continue
		}
		retry := execution.TurnRetry
		if retry == nil || retry.StartedTurn != "" || retry.Failure.FailureClass != definition.FailureTransientEngine {
			continue
		}
		failure := retry.Failure
		feedback = append(feedback, fmt.Sprintf("「%s」的这次调用失败，程序保留原会话，具备条件后再试，不计入失败次数。\n%s", value.Run.DutyNames[task], workflowOriginal(failure.Reason, failure.FailureClass, "")))
		value.FeedbackSources = append(value.FeedbackSources, map[string]string{
			"kind": "execution-observation", "runId": failure.Ref.RunID, "executionId": execution.ID,
			"eventId": failure.EventID, "source": failure.Source,
		})
	}
	*text = strings.Join(feedback, "\n\n")
	value.Children = maps.Clone(value.Children)
	for id, child := range value.Children {
		attachWorkflowExecutionFeedback(&child)
		value.Children[id] = child
	}
}

func workflowOutageText(run app.Run, outage app.ExecutionOutage) string {
	problem := "的启动没有得到确认，执行可能还没有开始"
	switch workflow.ExecutionObservationKind(outage.LastConfirmed) {
	case workflow.ExecutionStarted, workflow.ExecutionRunning:
		problem = "的执行失去联系"
	}
	duration := "起始时间未知"
	if outage.DurationMillis != nil {
		duration = "已持续 " + (time.Duration(*outage.DurationMillis) * time.Millisecond).String()
	}
	result := "还没有收到它的结果"
	if outage.ResultRecorded {
		result = "已经收到它的结果"
	}
	next := "恢复原执行环境后，通过 drive 继续观察同一执行。"
	if outage.Parent != "" {
		next = "恢复原父会话的连接后，通过 worker 的 operations 重新领取同一执行的观察操作。"
	}
	message, _ := harness.OriginalError(outage.Reason)
	return fmt.Sprintf("「%s」%s，%s，%s。%s\n宿主原文：%s", run.DutyNames[outage.Execution.Task], problem, duration, result, next, message)
}
