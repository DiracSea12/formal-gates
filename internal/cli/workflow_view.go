package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sort"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

// workflowConversation is what one reply tells the conversation, with the text
// its host shows beside it.
type workflowConversation struct {
	parts      []string
	work       []workflowWorkItem
	deliveries []workflowFeedbackDelivery
	answers    []string
}

func (reply *workflowConversation) say(text string) {
	if text != "" && !slices.Contains(reply.parts, text) && !reply.shows(text) {
		reply.parts = append(reply.parts, text)
	}
}

// answer says what the user decided.
func (reply *workflowConversation) answer(text string) {
	if text != "" {
		reply.answers = append(reply.answers, text)
	}
	reply.say(text)
}

// quote says text the caller forwards to the user word for word.
func (reply *workflowConversation) quote(text string) {
	if !reply.shows(text) {
		reply.say(workflowQuotedText(text))
	}
}

func (reply *workflowConversation) shows(text string) bool {
	return slices.ContainsFunc(reply.work, func(item workflowWorkItem) bool { return item.Text == text })
}

// join adds what another run tells the same conversation.
func (reply *workflowConversation) join(other workflowConversation) {
	reply.work = append(reply.work, other.work...)
	for _, part := range other.parts {
		reply.say(part)
	}
	reply.deliveries = append(reply.deliveries, other.deliveries...)
	reply.answers = append(reply.answers, other.answers...)
}

// text puts the open work after everything else the caller reads. Items that
// do not fit whole are only counted: the work is read from the run again when
// drive is called after these.
func (reply workflowConversation) text() string {
	parts := slices.Clone(reply.parts)
	if len(reply.work) != 0 {
		var items []string
		for _, item := range reply.work {
			items = append(items, item.text())
		}
		shown := harness.FitResult(len(strings.Join(parts, "\n\n")), items)
		parts = append(parts, items[:shown]...)
		if rest := len(items) - shown; rest != 0 {
			parts = append(parts, fmt.Sprintf("还有 %d 项工作没有列在这里。处理完以上各项后再调用 drive，会给出其余各项。", rest))
		}
	}
	return strings.Join(parts, "\n\n")
}

// conversation explains a consumed run. attached holds the runs that answer
// for themselves beside it, and resumeRunID the run a displayed question
// continues.
func (value workflowConsumption) conversation(attached map[string]workflowConsumption, resumeRunID string) workflowConversation {
	attachWorkflowExecutionFeedback(&value)
	var reply workflowConversation
	var collect func(workflowConsumption, bool)
	collect = func(current workflowConsumption, visible bool) {
		reply.work = append(reply.work, current.Work...)
		if visible {
			reply.say(current.FeedbackProblem)
		}
		if current.Feedback != "" {
			item := workflowFeedbackDelivery{Feedback: current.Feedback, FeedbackSources: current.FeedbackSources}
			// A run is resumed only for the first displayed question.
			if marker := workflowConfirmationMarker(current.Boundary, current.FeedbackSources); marker != "" {
				item.ConfirmationMarker, item.ResumeRunID, resumeRunID = marker, resumeRunID, ""
			}
			reply.deliveries = append(reply.deliveries, item)
			switch {
			case !visible || current.programShows && item.ConfirmationMarker != "":
			case current.FeedbackProblem != "":
				reply.quote(current.Feedback)
			default:
				reply.say(current.Feedback)
			}
		}
		for _, answer := range current.replies() {
			reply.answer(answer.choiceText())
			reply.answer(cmp.Or(answer.SubmissionError, answer.deliveryText()))
		}
		if current.Boundary == workflowUserReplyBoundary && current.Feedback != "" && !current.UserReply.hasPendingControl() {
			reply.say(workflowReopenText(workflowDriveAgain))
		}
		foreground := current.Feedback != "" && (current.Boundary == workflowHostFeedback || current.Boundary == workflowUserReplyBoundary)
		if current.Boundary == workflowAsk {
			reply.ask(current, visible)
		}
		if visible && !foreground {
			for _, stop := range current.stops() {
				reply.say(stop)
			}
		} else if reason := current.Blocked[current.Run.RunID]; visible && reason != "" {
			// A question leaves out what else waits, but not why its run cannot go on.
			reply.say(workflowStopText(current.Run, current.Run.RunID, reason))
		}
		// A parent can inherit a child's HOST_FEEDBACK boundary while its
		// own feedback only reports an execution observation.
		if foreground {
			visible = visible && current.Boundary == workflowHostFeedback && current.onlyExecutionFeedback()
		}
		number := 0
		for _, id := range slices.Sorted(maps.Keys(current.Children)) {
			child := current.Children[id]
			member := workflowCurrentChild(current.Run, child.Run)
			if member {
				number++
			}
			// An independently attached child has its own current receiver.
			if _, independent := attached[child.Run.RunID]; independent {
				continue
			}
			said := len(reply.parts)
			collect(child, visible)
			// The name stands above what the child says.
			if visible && member && child.Boundary == workflowAsk && len(reply.parts) > said {
				reply.parts = slices.Insert(reply.parts, said, fmt.Sprintf("子流程 %d", number))
			}
		}
	}
	collect(value, true)
	if value.Boundary != "" && value.Feedback == "" && (value.Boundary != workflowHostFeedback || len(reply.parts)+len(reply.work) == 0) {
		reply.parts = append([]string{value.boundaryText()}, reply.parts...)
	}
	if value.Acceptance != nil && value.Acceptance.Confirmation == string(host.ConfirmationAdoptedFindings) {
		adopted := "已沿用用户对这些审查意见的采纳，无须再次确认；本次需求修订已直接采用。"
		reply.parts = append([]string{adopted}, reply.parts...)
		reply.answers = append(reply.answers, adopted)
	}
	return reply
}

// workflowRunsConversation explains the runs one conversation receives together.
func workflowRunsConversation(runs map[string]workflowConsumption) workflowConversation {
	var reply workflowConversation
	for _, id := range slices.Sorted(maps.Keys(runs)) {
		if value := runs[id]; !value.Silent {
			reply.join(value.conversation(runs, id))
		}
	}
	return reply
}

// ask explains the pending decisions of a run. Review findings explain
// themselves in the review feedback, and a revision still being written leaves
// nothing to decide.
func (reply *workflowConversation) ask(current workflowConsumption, visible bool) {
	run := current.Run
	for _, question := range workflowQuestions(run) {
		finding := question.Control == workflow.ControlReviewFindingDecision
		if question.Text == "" && !finding {
			continue
		}
		// A decision item already explains the question it hands over, and only
		// its own item opens a closed window again.
		explain := visible && !slices.ContainsFunc(reply.work, func(item workflowWorkItem) bool {
			return item.Request == question.RequestID ||
				current.programShows && item.Request == "" && strings.HasPrefix(item.Item, run.ReopenItem("").Item)
		})
		switch {
		case !explain:
		case current.programShows:
			reply.say(workflowUndisplayedText("再次调用 drive"))
		case finding:
			reply.say("请在专用确认窗口中处置审查意见。")
		default:
			reply.say(question.Text)
		}
		if finding {
			continue
		}
		if question.RequestID != "" && run.RunID != "" {
			reply.deliveries = append(reply.deliveries, workflowFeedbackDelivery{
				Feedback:        question.Text,
				FeedbackSources: []map[string]string{{"kind": "pending-ask", "runId": run.RunID, "requestId": question.RequestID}},
			})
		}
	}
}

func (value workflowConsumption) replies() []workflowUserReply {
	if value.UserReply == nil {
		return value.UserReplies
	}
	return append([]workflowUserReply{*value.UserReply}, value.UserReplies...)
}

func (value workflowConsumption) onlyExecutionFeedback() bool {
	observed := false
	for _, source := range value.FeedbackSources {
		switch source["kind"] {
		case "execution-observation":
			observed = true
		case "native-reply":
			continue
		default:
			return false
		}
	}
	return observed
}

func (value workflowConsumption) boundaryText() string {
	text := "已返回当前流程状态。"
	switch value.Boundary {
	case workflowAsk:
		text = "流程正在等待决定。"
		if questions := workflowQuestions(value.Run); len(questions) == 1 && questions[0].Control == workflow.ControlRequestRequirementChange && questions[0].Text == "" {
			text = "流程正在等待需求修订；已接纳的结果保留。"
		}
	case workflowHostConfirmationBoundary:
		text = "正在等待宿主确认本次操作权限。"
	case workflowHostActionBoundary:
		text = "流程正在自行推进，没有要你做的事。本次调用结束后，再次调用 drive 等待结果。"
	case workflowUserReplyBoundary:
		text = "已找回原生回复，但决定尚未接纳；原待办保留。"
	case workflowBlocked, string(workflow.KindWait):
		text = "流程正在等待当前依赖或待办；已接纳的结果保留。"
	case workflowInterrupted:
		text = "本次等待已中断，可继续观察原执行。"
	case workflowHostFeedback:
		text = "请先阅读当前问题和具体改法，再作决定。"
	case workflowMCPEntryBoundary:
		text = "已接纳本次输入；当前 shell 在宿主沙箱内，不执行宿主操作，请经 MCP 入口继续。\n" + value.MCPEntry
	case "COMPLETE", "ABORTED", "SLICE_READY":
		text = workflowRunStatusText(value.Run) + workflowOutcomeText(value.Run)
		if len(value.WorkerAnswers) != 0 {
			text += "\n用户已经回答过执行者的提问，不必再确认：\n- " + strings.Join(value.WorkerAnswers, "\n- ")
		}
	}
	if value.Run.RunID != "" {
		text = "流程：" + value.Run.RunID + "\n" + text
	}
	return text
}

// stops explains what keeps the run from continuing. Its questions,
// unreachable executions and children explain themselves.
func (value workflowConsumption) stops() []string {
	stops := []string{}
	for _, source := range slices.Sorted(maps.Keys(value.Blocked)) {
		owner, _, _ := strings.Cut(source, ":")
		if _, child := value.Children[owner]; child || slices.ContainsFunc(value.Run.ExecutionOutages, func(outage app.ExecutionOutage) bool {
			return outage.Execution.ExecutionID == source
		}) {
			continue
		}
		stops = append(stops, workflowStopText(value.Run, source, value.Blocked[source]))
	}
	if wait := value.Run.Next.Wait; wait != nil && wait.Detail != "" {
		stops = append(stops, workflowStopText(value.Run, value.Run.RunID, wait.Detail))
	}
	if value.Boundary == workflowBlocked && len(value.Work) == 0 && len(stops) == 0 {
		for _, fact := range value.Run.Stops() {
			if kept := value.Run.ValidationRequests[fact.Key].Validation; kept != nil {
				item := workflowValidationProblem(value.Run, *kept)
				item.action = "用户已选择保留这个问题，流程停在这里。" + workflowKeptChoices
				stops = append(stops, item.text())
			} else {
				stops = append(stops, workflowStopText(value.Run, fact.Key, fact.Value))
			}
		}
	}
	return stops
}

// workflowStopText explains one failure that keeps work waiting. Its source is
// the issued action, the execution or the run that failed.
func workflowStopText(run app.Run, source, reason string) string {
	work := "流程"
	for task, attempt := range run.Attempts {
		if execution, current := attempt.CurrentExecution(); attempt.ActionID == source || current && execution.ID == source {
			work = "「" + run.DutyNames[task] + "」"
		}
	}
	message, native := harness.OriginalError(reason)
	origin := "程序检查原文："
	if native {
		origin = "宿主原文："
	}
	return work + "停在下面的问题，处理后继续；原文给出入口时按该入口操作。\n" + origin + message
}

// workflowQuestion is one pending decision and what the user reads about it.
type workflowQuestion struct {
	Control   workflow.ControlKind
	RequestID string
	Text      string
}

func workflowQuestions(run app.Run) []workflowQuestion {
	questions := make([]workflowQuestion, len(run.PendingAsks))
	for index, ask := range run.PendingAsks {
		questions[index] = workflowQuestion{Control: ask.Control, RequestID: ask.RequestID}
		if ask.Control == workflow.ControlReviewFindingDecision || ask.Control == workflow.ControlRequestRequirementChange && ask.Package == nil {
			continue
		}
		pending := app.ControlCandidate{Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID)}}}
		questions[index].Text = workflowControlPresentation(pending, false).text()
	}
	return questions
}

func (value workflowConsumption) controlRuns() []app.Run {
	runs := []app.Run{value.Run}
	for _, id := range slices.Sorted(maps.Keys(value.Children)) {
		runs = append(runs, value.Children[id].controlRuns()...)
	}
	return runs
}

// childRuns names the runs a reply answers beside its own.
func (value workflowConsumption) childRuns() []string {
	return append([]string{}, slices.Sorted(maps.Keys(value.Children))...)
}

// adds reports whether a script's reply replaces what the conversation reads
// about its run. A silent reply about a run that needs its parent leaves the
// earlier text in place.
func (value workflowConsumption) adds() bool {
	return !value.Silent || value.Boundary == workflowHostActionBoundary || value.Boundary == string(workflow.KindWait)
}

func printCurrentWorkflowConsumption(streams IO, f *app.Application, value workflowConsumption, machine bool, executionErr error) (int, error) {
	value.NativeContinuation = workflowNativeContinuationFor(streams, f.Root(), value.Operations, value)
	if inline := streams.inlineConfirmation; inline != nil {
		inline.display = value.confirmationDisplay()
		if inline.callback != nil {
			inline.failure = value.failedInteraction(inline.callback.run.id)
		}
	}
	if machine {
		if code, err := printJSON(streams.Stdout, value); err != nil {
			return code, err
		}
		return workflowExecutionCode(streams, executionErr), nil
	}
	runs := value.controlRuns()
	if err := writeTerminalReviewFeedback(streams, runs); err != nil {
		return 1, errors.Join(executionErr, err)
	}
	reply := value.conversation(nil, value.Run.RunID)
	if value.Run.FlowProgress.PlanConfirmed && !workflowFinished(value.Run.Status) {
		reply.say(workflowPlanProgressText(runs))
	}
	if streams.nativeTool == "" && !workflowFinished(value.Run.Status) {
		reply.say("订阅异常与状态变化：" + workflowEventsCommand(f.Root(), value.Run.RunID))
	}
	if streams.hostFacts != nil {
		operations, err := workflowHostOperations(value.Operations)
		if err != nil {
			return 1, errors.Join(executionErr, err)
		}
		*streams.hostFacts = workflowHostFacts{Runs: map[string][]string{value.Run.RunID: value.childRuns()}, Operations: operations, NativeContinuation: value.NativeContinuation, FeedbackDeliveries: reply.deliveries, Answers: reply.answers}
	}
	fmt.Fprintln(streams.Stdout, reply.text())
	// The host that showed a confirmation reads the reply to its receipt; the
	// conversation reads what the user chose from its next call.
	receiptReply := streams.inlineConfirmation != nil && streams.inlineConfirmation.callback != nil
	if executionErr == nil && !receiptReply {
		if err := recordToldWorkflowReplies(f.Root(), value); err != nil {
			return 1, err
		}
	}
	return workflowExecutionCode(streams, executionErr), nil
}

func printCurrentWorkflowRun(streams IO, f *app.Application, executionErr error) (int, error) {
	if executionErr != nil {
		return 1, executionErr
	}
	runs, err := f.ControlRuns()
	if err != nil {
		return 1, err
	}
	if err := writeTerminalReviewFeedback(streams, runs); err != nil {
		return 1, err
	}
	runs[0] = f.ReadOutcome(runs[0])
	fmt.Fprintln(streams.Stdout, workflowStateText(runs))
	return 0, nil
}

func workflowExecutionCode(streams IO, err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(streams.Stderr, err)
	if errors.Is(err, context.Canceled) {
		return 130
	}
	return 1
}

func workflowEventsCommand(root, runID string) string {
	quoted := "'" + strings.ReplaceAll(root, "'", "'\"'\"'") + "'"
	if runtime.GOOS == "windows" {
		quoted = "'" + strings.ReplaceAll(root, "'", "''") + "'"
	}
	return "formal-gates workflow events --root " + quoted + " --run-id " + runID + " --follow"
}

func workflowProgressView(progress app.Progress, run app.Run) map[string]any {
	current := []map[string]any{}
	for _, operation := range progress.Current {
		item := map[string]any{"stage": operation.Stage, "status": operation.Status, "durationMillis": operation.DurationMillis, "evidence": operation.Evidence}
		if pending, ok := run.PendingActions[operation.ActionID]; ok {
			item["step"] = pending.Step
		}
		current = append(current, item)
	}
	blocked := []string{}
	for _, reason := range progress.Blocked {
		blocked = append(blocked, reason)
	}
	sort.Strings(blocked)
	return map[string]any{"root": progress.Root, "runId": progress.RunID, "elapsedMillis": progress.ElapsedMillis, "timeSource": progress.TimeSource, "revision": progress.Revision, "completed": progress.Completed, "failed": progress.Failed, "retired": progress.Retired, "running": progress.Running, "notStarted": progress.NotStarted, "blocked": blocked, "current": current, "newResults": progress.NewResults, "preparationReused": progress.PreparationReused, "preparationExecuted": progress.PreparationExecuted, "observedNativeCalls": progress.NativeCalls, "nativeCallSource": progress.NativeCallSource, "materials": progress.Materials, "invocations": progress.Invocations, "timingAvailability": progress.TimingAvailability, "recordedNativeMillis": progress.RecordedNativeMillis, "recordedCheckMillis": progress.RecordedCheckMillis}
}
