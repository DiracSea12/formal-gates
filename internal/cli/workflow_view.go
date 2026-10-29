package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"formal-gates/internal/engine/decision"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/harness"
)

// Workflow views present current semantic duties; engine projections remain
// complete for program consumers and saved confirmation candidates.
func workflowRunView(run facade.Run) map[string]any {
	next := map[string]any{"kind": run.Next.Kind}
	if run.Next.Kind == decision.KindReady || run.Next.Kind == decision.KindHostAction || run.Next.Kind == decision.KindOperator {
		next["action"] = "drive"
	}
	if run.Next.Wait != nil {
		next["reason"] = run.Next.Wait.Reason
		if run.Next.Wait.Detail != "" {
			next["detail"] = run.Next.Wait.Detail
		}
	}
	view := map[string]any{"runId": run.RunID, "status": run.Status, "revision": run.Revision, "next": next}
	if feedback := workflowReviewConversationText(run); feedback != "" {
		view["reviewFeedback"] = feedback
	}
	if checks := facade.FullTestChecks(run); len(checks) > 0 {
		choices := []map[string]any{}
		for index, intent := range checks {
			choices = append(choices, map[string]any{"target": index + 1, "invocation": intent.Adapter.Params, "approvalRequired": slices.Contains(run.FullTestApprovalRequired, intent.ActionID)})
		}
		view["fullTestChecks"] = choices
	}
	view["nodeStates"] = run.NodeStates
	view["flow"] = run.FlowProgress
	if run.SummaryPath != "" {
		view["summaryPath"] = run.SummaryPath
	}
	view["availableActions"] = run.AvailableActions
	if len(run.FlowNodes) != 0 {
		nodes := []map[string]any{}
		for index, node := range run.FlowNodes {
			nodes = append(nodes, map[string]any{"node": index + 1, "description": node.Description, "enabled": node.Enabled})
		}
		view["configuration"] = run.Configuration
		view["flowNodes"] = nodes
	}
	if len(run.ExecutionNodes) != 0 {
		nodes := []map[string]any{}
		for index, node := range run.ExecutionNodes {
			nodes = append(nodes, map[string]any{"node": index + 1, "id": node.ID, "description": node.Description, "execution": node.Execution})
		}
		view["executionNodes"] = nodes
	}
	if len(run.BusinessNodes) != 0 {
		nodes := []map[string]any{}
		for i, n := range run.BusinessNodes {
			nodes = append(nodes, map[string]any{"node": i + 1, "kind": n.Kind, "mode": n.Mode, "gate": n.Gate, "batch": n.Batch, "label": n.Label, "missing": n.Missing, "unavailable": n.Unavailable})
		}
		view["businessNodes"] = nodes
	}
	if run.NodeContinuation != nil {
		v := run.NodeContinuation
		view["continuation"] = map[string]any{"from": v.Preview.FromPhase, "to": v.Preview.To, "status": v.Status, "reason": v.Receipt.Continuation.Reason}
	}
	workers := []map[string]any{}
	ids := []string{}
	for id := range run.WorkerMaterials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for index, id := range ids {
		pending := run.PendingActions[id]
		workers = append(workers, map[string]any{"worker": index + 1, "step": pending.Step, "task": pending.Task})
	}
	view["workers"] = workers
	if len(run.TaskMessages) != 0 {
		ordered := make([]protocol.TaskMessage, 0, len(run.TaskMessages))
		for _, message := range run.TaskMessages {
			ordered = append(ordered, message)
		}
		sort.Slice(ordered, func(i, j int) bool { return ordered[i].Revision < ordered[j].Revision })
		messages := []map[string]any{}
		for index, message := range ordered {
			item := map[string]any{"message": index + 1, "status": message.Status}
			for worker, action := range ids {
				if action == message.ActionID {
					item["worker"] = worker + 1
				}
			}
			messages = append(messages, item)
		}
		view["messages"] = messages
	}
	if run.Settings != nil {
		view["settings"] = run.Settings
	}
	questions := []map[string]any{}
	for index, ask := range run.PendingAsks {
		options := []map[string]any{}
		for _, option := range ask.Options {
			choice := string(option.ID)
			if ask.Control == protocol.ControlReviewFindingDecision {
				choice, _, _ = strings.Cut(choice, ":")
			}
			options = append(options, map[string]any{"choice": choice, "label": option.Label})
		}
		question := map[string]any{"ask": index + 1, "control": ask.Control, "options": options}
		if ask.Continuation != nil {
			p := ask.Continuation
			question["continuation"] = map[string]any{"from": p.FromPhase, "to": p.To, "missing": p.To.Missing, "work": p.Work, "effects": p.Effects}
		}
		if len(ask.RouteGates) != 0 {
			question["gates"] = numberedChoices(ask.RouteGates)
		}
		if ask.Validation != nil {
			v := ask.Validation
			question["validation"] = map[string]any{"kind": v.Kind, "mode": v.Mode, "category": v.Category, "affectedCases": v.AffectedCases, "obligations": numberedChoices(v.Obligations), "remedies": v.Remedies, "summary": v.Summary}
		}
		if ask.RoundGrant != nil {
			question["review"] = map[string]any{"action": ask.RoundGrant.Action, "completed": ask.RoundGrant.Completed, "automaticLimit": ask.RoundGrant.AutomaticLimit}
		}
		if ask.Control == protocol.ControlReviewFindingDecision {
			question["reviews"] = workflowReviewChoices(run.Review)
		}
		if ask.Control == protocol.ControlConfirmTopology {
			question["proposal"] = run.Review.ReadinessProposal
		}
		if ask.Control == protocol.ControlRecovery {
			for _, record := range run.RecoveryRecords {
				if record.Action == protocol.RecoveryAsk && record.RequestID == ask.RequestID {
					question["recovery"] = map[string]any{"actionId": record.ActionID, "attemptId": record.AttemptID, "task": record.Task, "interruptionReason": record.InterruptionReason, "detail": record.Detail}
					break
				}
			}
		}
		questions = append(questions, question)
	}
	view["questions"] = questions
	corrections := []map[string]any{}
	for actionIndex, action := range run.Review.Actions {
		for candidateIndex, candidate := range action.Candidates {
			if candidate.Excluded {
				continue
			}
			for findingIndex, finding := range candidate.Findings {
				if (finding.EffectiveDecision == "CONFIRM" || finding.EffectiveDecision == "RESEVERITIZE") && !finding.Revised {
					corrections = append(corrections, map[string]any{"review": actionIndex + 1, "candidate": candidateIndex + 1, "finding": findingIndex + 1, "action": action.Action, "message": finding.Message, "severity": finding.Severity})
				}
			}
		}
	}
	if len(corrections) > 0 {
		view["reviewCorrections"] = corrections
	}
	if len(run.ReviewVerifications) != 0 {
		verifications := []map[string]any{}
		for index, result := range run.ReviewVerifications {
			r := result.Review
			verification := map[string]any{"result": index + 1, "action": r.Action, "requirementRevision": r.RequirementRevision, "message": r.Message, "findings": r.Findings, "checks": review.RequiredVerificationChecks()}
			context := run.ReviewVerificationContexts[result.ActionID]
			verification["granularityReview"] = r.GranularityReview
			if context.Input != nil {
				input := context.Input
				verification["requirement"] = input.RequirementDocument.Content
				verification["materials"] = input.Materials
				verification["requirementPoints"] = input.RequirementPoints
				verification["scope"] = input.Scope
				verification["approvedPlan"] = input.ApprovedPlan
			}
			if context.Intake != nil {
				verification["materials"] = context.Intake.Materials
				verification["requirement"] = context.Intake.Content
				if context.Intake.RequirementDocument != nil {
					verification["requirementPoints"] = context.Intake.RequirementDocument.Requirements
				}
			}
			verifications = append(verifications, verification)
		}
		view["reviewVerifications"] = verifications
		if run.Next.Kind == decision.KindOperator {
			next["action"] = "next --review-result"
		}
	}
	if run.PendingRequirementAsk != nil {
		work := []map[string]any{}
		for index, item := range run.RequirementWork {
			work = append(work, map[string]any{"work": index + 1, "task": item.Task, "requirementRevision": item.RequirementRevision})
		}
		view["requirementWork"] = work
	}
	return view
}

func workflowControlRunViews(runs []facade.Run) map[string]map[string]any {
	views := make(map[string]map[string]any, len(runs))
	number := 0
	nodeNumber := 0
	reviewNumber := 0
	for _, run := range runs {
		view := workflowRunView(run)
		for _, question := range view["questions"].([]map[string]any) {
			number++
			question["ask"] = number
		}
		if nodes, ok := view["businessNodes"].([]map[string]any); ok {
			for _, node := range nodes {
				nodeNumber++
				node["node"] = nodeNumber
			}
		}
		if verifications, ok := view["reviewVerifications"].([]map[string]any); ok {
			for _, verification := range verifications {
				reviewNumber++
				verification["result"] = reviewNumber
			}
		}
		views[run.RunID] = view
	}
	return views
}

func printCurrentWorkflowRun(streams IO, f *facade.Facade, executionErr error) (int, error) {
	if executionErr != nil {
		return 1, executionErr
	}
	runs, err := f.ControlRuns()
	if err != nil {
		return 1, err
	}
	views := workflowControlRunViews(runs)
	view := views[runs[0].RunID]
	children := []map[string]any{}
	for index, run := range runs[1:] {
		children = append(children, map[string]any{"child": index + 1, "run": views[run.RunID]})
	}
	view["children"] = children
	progress, err := f.ProgressSince(runs[0].Revision, harness.NativeJobAlive)
	if err != nil {
		return 1, err
	}
	view["progress"] = workflowProgressView(progress, runs[0])
	if err := writeTerminalReviewFeedback(streams, runs); err != nil {
		return 1, err
	}
	return printJSON(streams.Stdout, view)
}

func numberedChoices(values []string) []map[string]any {
	choices := []map[string]any{}
	for index, value := range values {
		choices = append(choices, map[string]any{"number": index + 1, "label": value})
	}
	return choices
}

func workflowReviewChoices(review facade.ReviewFace) []map[string]any {
	choices := []map[string]any{}
	for actionIndex, action := range review.Actions {
		for candidateIndex, candidate := range action.Candidates {
			if candidate.Excluded {
				continue
			}
			findings := []map[string]any{}
			for findingIndex, finding := range candidate.Findings {
				if finding.EffectiveDecision != "" {
					continue
				}
				f := finding.Evidence
				findings = append(findings, map[string]any{"finding": findingIndex + 1, "severity": finding.Severity, "message": finding.Message, "severityRationale": f.SeverityRationale, "category": f.Category, "requirement": f.Requirement, "normalPath": f.NormalPath, "actualError": f.ActualError, "deferralImpact": f.DeferralImpact, "locations": f.Locations, "verification": f.Verification})
			}
			if len(findings) != 0 {
				choices = append(choices, map[string]any{"review": actionIndex + 1, "action": action.Action, "candidate": candidateIndex + 1, "requirementRevision": candidate.RequirementRevision, "findings": findings})
			}
		}
	}
	return choices
}

func workflowReviewConversationText(run facade.Run) string {
	text, _ := workflowReviewDecisionText(run)
	return text
}

func workflowConfirmationView(candidate facade.ControlCandidate) map[string]any {
	current := workflowRunView(candidate.Run)
	run := map[string]any{}
	for _, key := range []string{"runId", "revision", "status"} {
		run[key] = current[key]
	}
	questions := []map[string]any{}
	request := ""
	if candidate.Event.Decide != nil {
		request = string(candidate.Event.Decide.Request)
	} else if candidate.Event.Request != nil {
		request = string(candidate.Event.Request.Request)
	}
	if request != "" {
		for index, ask := range candidate.Run.PendingAsks {
			if ask.RequestID == request {
				question := current["questions"].([]map[string]any)[index]
				question["ask"] = candidate.Input.Ask
				questions = append(questions, question)
				break
			}
		}
	}
	run["questions"] = questions
	view := map[string]any{"root": candidate.Root, "input": candidate.Input, "run": run}
	if feedback, ok := current["reviewFeedback"].(string); ok {
		view["reviewFeedback"] = feedback
	}
	if candidate.Event.Request != nil && len(candidate.Event.Request.RouteGates) != 0 {
		view["gates"] = numberedChoices(candidate.Event.Request.RouteGates)
	}
	if candidate.Event.Decide != nil && candidate.Event.Decide.Review != nil && candidate.Event.Decide.Review.Route != nil {
		route := candidate.Event.Decide.Review.Route
		view["selectedGates"] = route.Selected
	}
	if candidate.ReviewDelta != nil {
		view["reviewDelta"] = candidate.ReviewDelta
	}
	if pkg := workflowRequirementPackage(candidate); pkg != nil {
		view["requirementPackage"] = pkg
	}
	if candidate.DevelopmentPlan != nil {
		view["proposal"] = candidate.DevelopmentPlan.Proposal
		view["planDigest"] = candidate.DevelopmentPlan.Confirmation.Digest
	}
	if candidate.Intake != nil {
		view["materials"], view["revision"] = candidate.Intake.Materials, candidate.Intake.Revision
	}
	if candidate.Reset != nil {
		view["reset"] = candidate.Reset
	}
	if candidate.Continuation != nil {
		preview := candidate.Continuation
		view["continuation"] = map[string]any{"from": preview.From, "to": preview.To, "work": preview.Work, "effects": preview.Effects, "reviewActions": preview.ReviewActions, "enteredMainline": preview.EnteredMainline, "parentClaims": preview.ParentClaims}
	}
	return view
}

func workflowConsumptionView(value workflowConsumption, runs map[string]map[string]any) map[string]any {
	run := runs[value.Run.RunID]
	view := map[string]any{"run": run, "boundary": value.Boundary, "progress": value.Progress}
	if value.UserReply != nil {
		view["userReply"] = value.UserReply
	}
	if value.Feedback != "" {
		view["feedback"] = value.Feedback
	}
	if len(value.FeedbackSources) != 0 {
		view["feedbackSources"] = value.FeedbackSources
	}
	if len(value.HostConfirmations) != 0 {
		view["hostConfirmations"] = value.HostConfirmations
	}
	if len(value.HostWorkers) != 0 {
		keys := make([]string, 0, len(value.HostWorkers))
		for key := range value.HostWorkers {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		workers := make([]workflowHostWorker, 0, len(keys))
		for _, key := range keys {
			workers = append(workers, value.HostWorkers[key])
		}
		view["hostWorkers"] = workers
		for _, worker := range workers {
			if worker.Native == nil {
				view["capability"] = "HOST_SUBAGENT_UNAVAILABLE: no program-callable native child creation or continuation API is available; original material and execution identities remain recoverable"
				break
			}
		}
	}
	if value.Acceptance != nil {
		view["acceptance"] = map[string]any{"status": value.Acceptance.Status, "revision": value.Acceptance.Revision}
	}
	if len(value.HostActions) != 0 {
		view["hostActions"] = value.HostActions
		for _, action := range value.HostActions {
			if action.Native == nil {
				view["capability"] = "HOST_SUBAGENT_UNAVAILABLE: no program-callable native child interruption API is available; original execution and terminal receipt identities remain recoverable"
				break
			}
		}
	}
	keys := []string{}
	for key := range value.Blocked {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	blocked := []string{}
	for _, key := range keys {
		blocked = append(blocked, value.Blocked[key])
	}
	view["blocked"] = blocked
	children := []map[string]any{}
	keys = keys[:0]
	for key := range value.Children {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for index, key := range keys {
		child := workflowConsumptionView(value.Children[key], runs)
		child["child"] = index + 1
		children = append(children, child)
	}
	view["children"] = children
	return view
}

func workflowConsumptionText(view map[string]any) string {
	var out strings.Builder
	var run struct {
		RunID     string `json:"runId"`
		Questions []struct {
			Control protocol.ControlKind `json:"control"`
			Options []struct {
				Choice string `json:"choice"`
				Label  string `json:"label"`
			} `json:"options"`
			Review *protocol.ReviewGrantRequest `json:"review"`
		} `json:"questions"`
	}
	if body, err := json.Marshal(view["run"]); err == nil {
		_ = json.Unmarshal(body, &run)
	}
	if run.RunID != "" {
		fmt.Fprintf(&out, "流程：%s\n", run.RunID)
	}
	boundary, _ := view["boundary"].(string)
	text := "已返回当前流程状态。"
	switch boundary {
	case "ASK":
		text = "有待决定事项，请根据已展示的材料选择。"
	case "HOST_CONFIRMATION":
		text = "正在等待宿主确认本次操作权限。"
	case "HOST_WORKER":
		text = "已到达受管执行入口，将按原路线继续。"
	case "HOST_ACTION":
		text = "已到达当前宿主操作入口。"
	case "USER_REPLY":
		text = "已返回本次用户回复，请核对其接纳状态。"
		var reply workflowUserReply
		if body, err := json.Marshal(view["userReply"]); err == nil && json.Unmarshal(body, &reply) == nil && reply.RunID != "" {
			if reply.Accepted {
				text = "已接纳本次用户决定，请根据本次补充继续处理。"
			} else {
				text = "已找回本次原生回复，但决定尚未接纳；原待办保留。"
			}
			if reply.Delivery == "unknown" {
				text += " 原会话是否已收到这条回复尚不明确。"
			}
		}
	case "BLOCKED", "WAIT":
		text = "流程正在等待当前依赖或待办；已接纳的结果保留。"
	case "COMPLETE", "COMPLETED":
		text = "流程已完成。"
	}
	fmt.Fprintln(&out, text)
	causes, _ := view["blocked"].([]string)
	if values, ok := view["blocked"].([]any); ok {
		for _, value := range values {
			if cause, ok := value.(string); ok {
				causes = append(causes, cause)
			}
		}
	}
	for _, cause := range causes {
		if cause != "" {
			fmt.Fprintf(&out, "当前原因：%s\n", cause)
		}
	}
	if capability, _ := view["capability"].(string); capability != "" {
		fmt.Fprintf(&out, "能力说明：%s\n", capability)
	}
	for _, question := range run.Questions {
		fmt.Fprintln(&out, "待决定："+workflowControlTitle(question.Control))
		for _, option := range question.Options {
			fmt.Fprintln(&out, "- "+option.Label)
		}
	}
	return strings.TrimSpace(out.String())
}

func printCurrentWorkflowConsumption(streams IO, f *facade.Facade, value workflowConsumption, machine bool, executionErr error) (int, error) {
	runs, err := f.ControlRuns()
	if err != nil {
		return 1, errors.Join(executionErr, err)
	}
	refresh := func(current *workflowConsumption, run facade.Run) {
		current.Run = run
		current.Progress.Decisions = len(run.PendingAsks)
		if current.Boundary == string(decision.KindAsk) && len(run.PendingAsks) == 0 && run.Next.Kind != decision.KindAsk {
			current.Boundary = string(run.Next.Kind)
		}
	}
	refresh(&value, runs[0])
	children := make(map[string]workflowConsumption, len(runs)-1)
	for _, run := range runs[1:] {
		child := value.Children[run.RunID]
		refresh(&child, run)
		children[run.RunID] = child
		if len(run.PendingAsks) != 0 || run.Next.Kind == decision.KindAsk {
			value.Boundary = string(decision.KindAsk)
		}
	}
	value.Children = children
	if reply := acceptedWorkflowUserReply(streams); reply != nil && value.UserReply == nil {
		value.UserReply = reply
	}
	if executionErr == nil && workflowConsumptionUserReply(value) {
		value.Boundary = "USER_REPLY"
	}
	attachWorkflowReplySources(streams, &value)
	if machine {
		return printWorkflowConsumption(streams, value, executionErr)
	}
	if executionErr == nil && !workflowConsumptionUserReply(value) && value.Feedback == "" && (workflowCodeModeConfirmation(streams) || streams.nativeSource == nil && workflowCodeModeFeedbackCaller(streams)) {
		var missing *workflowReviewFeedbackRequired
		if err := requireWorkflowReviewFeedback(streams, value.Run); errors.As(err, &missing) {
			value.Feedback, value.Boundary = missing.feedback, "REVIEW_FEEDBACK"
		} else if err != nil {
			return 1, err
		}
	}
	views := workflowControlRunViews(runs)
	if err := writeTerminalReviewFeedback(streams, runs); err != nil {
		return 1, errors.Join(executionErr, err)
	}
	return printWorkflowConsumption(streams, workflowConsumptionView(value, views), executionErr)
}

func workflowProgressView(progress facade.Progress, run facade.Run) map[string]any {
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
