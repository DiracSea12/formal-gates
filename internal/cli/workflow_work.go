package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

// workflowWorkItem is one piece of work the program hands to the main
// conversation. Text is what it judges, edits or shows.
type workflowWorkItem struct {
	Kind    string `json:"kind"`
	Item    string `json:"item"`
	Message string `json:"message"`
	Text    string `json:"text,omitempty"`
	// Request is the question a DECISION hands over.
	Request string `json:"request,omitempty"`
}

func (item workflowWorkItem) text() string {
	text := "工作项 " + item.Kind + "：" + item.Message + "\nitem = " + item.Item
	switch {
	case item.Text == "":
		return text
	case item.Kind == app.WorkShow:
		return text + "\n" + workflowQuotedText(item.Text)
	}
	return text + "\n\n" + item.Text
}

// workflowQuotedText marks where text to forward to the user begins and ends.
func workflowQuotedText(text string) string {
	return "----- 正文开始 -----\n" + text + "\n----- 正文结束 -----"
}

// workflowSeverityDefinition is where the installed package defines the levels.
const workflowSeverityDefinition = "prompts/reviewer-base.md“严重度”"

// workflowReviewWork hands over a review result to verify. It gives no work
// while the user decides whether to discard that result.
func workflowReviewWork(run app.Run, result *workflow.WorkerResult, invalidations map[string]string) (message, text string) {
	message = "整份无效时只填 invalidReason，说明问题、影响和具体改法，由用户在专用窗口决定是否作废；窗口打不开时，可在交互终端继续或改交正常核实结果。"
	if action, requested := invalidations[result.Digest]; requested {
		if action != "decline" {
			return "", ""
		}
		message = "用户不同意作废这份审查结果，请继续核实原报告。"
	}
	r := result.Review
	message = "核实「" + definition.DutyName(string(r.Action)) + "」这份审查结果。" + message +
		"核对原审查与材料。verification 按这个顺序各写一句依据：" + strings.Join(review.RequiredVerificationChecks(), "、") + "。"
	if len(r.Findings) != 0 {
		message += "findings 按下面意见的顺序填写，每条给出 valid 和 reason，等级不符合 " + workflowSeverityDefinition + "时另填 severity、severityRationale。"
	}
	sections := []string{"审查结论：" + r.Message}
	add := func(label string, values []string) {
		if len(values) != 0 {
			sections = append(sections, label+"："+strings.Join(values, "、"))
		}
	}
	context := run.ReviewVerificationContexts[result.ActionID]
	var materials []workflow.IntakeMaterial
	var points []string
	var approved, draft *developmentplan.GranularityReview
	if input := context.Input; input != nil {
		materials, points = input.Materials, requirement.PointIDs(input.RequirementPoints)
		approved, draft = input.ApprovedPlan, input.RouteDraft
		if input.Scope != nil {
			add("本次审查的范围", workflowScopeOwners(*input.Scope))
		}
	} else if intake := context.Intake; intake != nil {
		materials = intake.Materials
		if document := intake.RequirementDocument; document != nil {
			projected, _ := requirement.ProjectPoints(*document)
			points = requirement.PointIDs(projected)
		}
	}
	var files []string
	for _, material := range materials {
		files = append(files, material.Path)
	}
	add("需求与方案原文", files)
	add("验收条件", points)
	if r.GranularityReview != nil {
		base, name := approved, "已确认的计划"
		if base == nil {
			base, name = draft, "需求文件里的草案"
		}
		work, descriptions := developmentplan.PlanDifferences(base, r.GranularityReview)
		changes := workflowPlanChangesText(r.GranularityReview, work, descriptions)
		switch {
		case base == nil:
			sections = append(sections, "提出的开发计划：\n"+changes)
		case changes == "":
			sections = append(sections, "提出的开发计划与"+name+"相同。")
		default:
			sections = append(sections, "提出的开发计划，相对"+name+"改动如下：\n"+changes)
		}
	}
	if len(r.Findings) == 0 {
		sections = append(sections, "报告没有意见，findings 填空列表。")
	}
	for index, finding := range r.Findings {
		sections = append(sections, fmt.Sprintf("意见 %d %s", index+1, workflowFindingDetails(finding, finding.Severity)))
	}
	return message, strings.Join(sections, "\n\n")
}

func workflowScopeOwners(scope workflow.WorkerScope) []string {
	var owned []string
	for _, point := range slices.Sorted(maps.Keys(scope.AcceptanceOwners)) {
		if scope.AcceptanceOwners[point] == scope.Owner {
			owned = append(owned, point)
		}
	}
	return owned
}

// workflowFindingDetails writes out a finding for the one who judges it or
// carries it out.
func workflowFindingDetails(finding review.Finding, severity string) string {
	lines := []string{"[" + severity + "]" + finding.Title}
	for _, field := range []struct{ label, value string }{
		{"说明", finding.Message}, {"实际问题", finding.ActualError}, {"对应要求", finding.Requirement},
		{"正常使用路径", finding.NormalPath}, {"不修的影响", finding.DeferralImpact}, {"建议改法", finding.SuggestedChange},
		{"定级理由", finding.SeverityRationale}, {"类别", finding.Category}, {"位置", strings.Join(finding.Locations, "\n")},
		{"范围依据", finding.Verification.Scope}, {"等级依据", finding.Verification.Severity}, {"因果依据", finding.Verification.Causality},
		{"复现依据", finding.Verification.Reproduction}, {"归类依据", finding.Verification.Classification},
	} {
		if value := strings.TrimSpace(field.value); value != "" {
			lines = append(lines, field.label+"："+value)
		}
	}
	return strings.Join(lines, "\n")
}

// workflowJudgeWork hands over the findings of one validation round with the
// decisions and fields that apply to them. A gate review finding has a
// severity; a failed execution has none. Of those only a complete check that also
// failed before the delivery can be deferred.
func workflowJudgeWork(run app.Run, input *workflow.AdjudicationInput) (message, text string) {
	message = "裁决门审与 QA 的发现。核对原报告，按下面待裁发现的顺序填写 findings。每条给出 decision 和 reason，reason 写明核实依据。"
	decisions := "\ndecision 从下面选：\n- " + workflow.FindingNew + "：成立的新问题，交开发者返修。"
	var gates, cases, checks, failedBefore bool
	for _, finding := range input.Findings {
		switch {
		case finding.Finding.ExecutionFailure == nil:
			gates = true
		case finding.Finding.ExecutionFailure.Place == "":
			checks = true
			failedBefore = failedBefore || finding.AtStart != nil && !finding.AtStart.Passed
		default:
			cases = true
		}
	}
	creating := workflow.FindingNew
	if gates || failedBefore {
		creating += " 或 " + workflow.FindingDeferred
	}
	message += "判为 " + creating + " 时另填 rootCause，写明问题的原因。"
	if gates {
		message += "门审发现除判为 DISMISSED 外还要填 severity，等级按 " + workflowSeverityDefinition + "核定，与原等级不同时在 reason 说明。"
		decisions += "\n- " + workflow.FindingDismissed + "（门审发现）：核实不成立。"
		decisions += "\n- " + workflow.FindingDeferred + "（门审发现）：成立但本次不修。等级高于 P3 时交付不作保证。"
	}
	if cases || checks {
		message += "执行失败不填等级。"
	}
	if cases {
		decisions += "\n- " + workflow.FindingDismissed + "（用例执行失败）：产品符合需求，是用例写错了。程序把这一处退回设计者，修订并复审后重新验证。reason 写明错在哪里，会原样交给设计者和用户。"
	}
	if checks && len(input.CheckCases) != 0 {
		decisions += "\n- " + workflow.FindingDismissed + "（完整检查失败）：失败由独立白盒用例加入的测试文件引起。case 填下面列出的白盒用例编号，只退回这一条，reason 写明错在哪里。开发者自己写的测试出错判 NEW。"
	} else if checks {
		decisions += "\n本次引起的完整检查失败判 NEW，包括开发者自己写的测试出错。"
	}
	if failedBefore {
		decisions += "\n- " + workflow.FindingDeferred + "（完整检查失败）：改动前就有，与本次需求无关，本次不修。" + workflowCompareStart + "完成时列为不作保证。"
	}
	if len(input.Problems)+len(input.Findings) > 1 {
		decisions += "\n- " + workflow.FindingSameAs + "：与一个候选根因相同，换了说法也算，影响被本次改动加重则判 NEW。sameAs 填该候选的编号。"
		if gates {
			decisions += "门审发现归并到待裁发现时，后者须判为 NEW 或 DEFERRED。"
		}
		if cases || checks {
			decisions += "执行失败只能归并到判为 NEW 的候选。"
		}
		if failedBefore {
			decisions += "改动前就有的完整检查失败各自判 DEFERRED。"
		}
	}
	message += decisions
	var sections []string
	for _, problem := range input.Problems {
		lines := []string{fmt.Sprintf("候选 %d，已有问题：", problem.Candidate)}
		for _, finding := range problem.Findings {
			lines = append(lines, workflowJudgedFinding(run, input, finding))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	if checks && len(input.CheckCases) != 0 {
		lines := []string{"独立白盒用例："}
		for index, item := range input.CheckCases {
			lines = append(lines, fmt.Sprintf("%d. %s（%s）", index+1, item.TestRef, item.CaseID))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	for index, finding := range input.Findings {
		sections = append(sections, fmt.Sprintf("待裁发现 %d（候选 %d）：\n%s", index+1, finding.Candidate, workflowJudgedFinding(run, input, finding)))
	}
	return message, strings.Join(sections, "\n\n")
}

func workflowJudgedFinding(run app.Run, input *workflow.AdjudicationInput, finding workflow.ObservationFinding) string {
	lines := []string{"来自「" + run.DutyNames[finding.Target.Task] + "」"}
	if raw := finding.Finding.Raw; raw != nil {
		lines = append(lines, workflowFindingDetails(*raw, raw.Severity))
	}
	if finding.Finding.ExecutionFailure != nil {
		lines[0] += "的执行失败"
		records := input.Reports[finding.Target.ResultAction].Records
		if len(records) == 0 {
			if validation := input.Results[finding.Target.ResultAction].Validation; validation != nil && validation.Execution != nil {
				records = validation.Execution.Records
			}
		}
		for _, position := range finding.FailedRecords {
			record := records[position-1]
			text := workflowExecutionRecordText(run, record, finding.Run)
			first := finding.Finding.ExecutionFailure.Cases[0]
			if record.CaseID != first {
				// The failed preparation is already shown with the first case.
				name, _, _ := strings.Cut(text, "\n")
				text = name + "，因同一项准备失败"
			}
			lines = append(lines, text)
		}
		if finding.AtStart != nil {
			lines = append(lines, workflowAtStartText(*finding.AtStart))
		}
	}
	if history := finding.Finding.History; len(history) != 0 {
		last := history[len(history)-1]
		judged := fmt.Sprintf("此前裁决：%s，%s。", last.Decision, last.Reason)
		if last.RootCause != "" {
			judged += "根因：" + last.RootCause
		}
		lines = append(lines, judged)
	}
	return strings.Join(lines, "\n")
}

func workflowExecutionRecordText(run app.Run, record qa.ExecutionRecord, executed string) string {
	name, oracle := "用例 "+record.CaseID, ""
	if run.Validation != nil && run.Validation.Sets[record.ReviewKind] != nil {
		for index, item := range run.Validation.Sets[record.ReviewKind].Manifest.Cases {
			if item.CaseID == record.CaseID {
				name, oracle = workflowQACaseName(index+1), item.Oracle
			}
		}
	}
	if record.PointID == "" {
		name = "批准的检查 " + record.CaseID
	} else {
		name += "（验收条件 " + record.PointID + "）"
	}
	lines := []string{name + "：" + string(record.Result)}
	for _, field := range []struct{ label, value string }{
		{"通过标准", oracle}, {"执行记录", executed}, {"对照结论", record.Comparison},
	} {
		if value := strings.TrimSpace(field.value); value != "" {
			lines = append(lines, field.label+"："+value)
		}
	}
	return strings.Join(lines, "\n")
}

// workflowRevisionWork hands the main agent the whole pending revision: what
// it has to carry out and the files to edit.
func workflowRevisionWork(f *app.Application, run app.Run, declined bool) (message, text string, err error) {
	const meaning = "meaningChanged 说明需求含义是否改变，改变时再填 meaning（怎么变）和 points（涉及的验收条件编号）。重做范围由程序推导，需要用户确认时程序会自行询问。"
	prompt, err := f.RevisionPrompt()
	if err != nil {
		return "", "", err
	}
	intake := run.IntakeConfirmationReceipt
	files := intake.RequirementSource
	if intake.SolutionSource != "" {
		files += "、" + intake.SolutionSource
	}
	sections := []string{prompt, "需求与方案文件：" + files}
	for index, correction := range run.ReviewCorrections {
		sections = append(sections, fmt.Sprintf("意见 %d %s", index+1, workflowFindingDetails(correction.Evidence, correction.Severity)))
	}
	if len(run.ReviewCorrections) != 0 {
		message = "改完后按意见的顺序在 reply.findings 逐条填写 change，写明改了哪里、改成什么。P0、P1 只填 change，其余每条还要填 meaningChanged。用户不想改某条时，用 workflow_next 准备 REVIEW_FINDING_DECISION，再用 confirm_control 提交，由用户改为不采纳。" + meaning
	}
	if plan := run.Review.PlanRevision; plan != nil {
		lines := []string{fmt.Sprintf("意见 %d 开发计划（plan）", len(run.ReviewCorrections)+1)}
		body, err := json.MarshalIndent(plan.Adopted, "", " ")
		if err != nil {
			return "", "", err
		}
		lines = append(lines, "采用的计划（adopted），formal-gates-plan 草案块按这个格式写：", string(body))
		if plan.Declined != nil {
			work, descriptions := developmentplan.PlanDifferences(plan.Adopted, plan.Declined)
			lines = append(lines, "用户没有选的计划（declined），与 adopted 的差别：", workflowPlanChangesText(plan.Declined, work, descriptions))
		}
		sections = append(sections, strings.Join(lines, "\n"))
		message += "最后一条是开发计划，只填 planChanged 和 change。用户在 notes 里对计划的异议须照办。采纳的意见和 notes 都不要求改计划时填 false，程序采用 adopted（declined 是用户没有选的那份）。要求改计划时填 true，先把需求文件里的开发计划草案改成用户要的整份计划，并在 change 写明改了什么；草案已经是用户要的计划时不必改文件。"
	}
	requested, stated := message == "" || run.RevisionDisposition != nil, true
	if requested {
		var request string
		request, stated = workflowRevisionRequest(run)
		sections = append(sections, "用户的要求（request）："+request)
	}
	if message == "" {
		message = "改完后在 reply.findings 填写一条，写明 change（改了哪里、改成什么）和 meaningChanged。用户改为保留当前需求时，reply.choice 填 abort。" + meaning
	}
	if notes := run.RevisionNotes; notes != nil {
		sections = append(sections, "用户的说明（notes）："+notes.Message+"\n"+strings.Join(notes.Notes, "\n"))
	}
	switch {
	case declined:
		message = "用户没有同意上次交回的修订。按用户写明的要求再改，没有写明就先问用户要改什么，写法见下文。" + message
	case !stated:
		message = "先看用户在对话中有没有说明要改什么，没有就先问用户。问清后修改受影响的需求与方案正文，写法见下文。" + message
	case requested || len(run.ReviewCorrections) != 0:
		message = "直接修改受影响的需求与方案正文，不必先问用户，写法见下文。" + message
	}
	return message, strings.Join(sections, "\n\n"), nil
}

// workflowRevisionRequest is what a revision has to change besides the review
// findings, and whether the program holds that text. Otherwise the main agent
// takes it from the user.
func workflowRevisionRequest(run app.Run) (request string, stated bool) {
	if run.RevisionDisposition != nil {
		problem := "\n\n用户处理下面的问题时选择了修订需求：\n" + workflowValidationProblem(run, *run.RevisionDisposition).text()
		if run.RevisionRequest == "" {
			return "用户没有写要改什么。" + problem, false
		}
		return run.RevisionRequest + problem, true
	}
	ruled := slices.DeleteFunc(slices.Clone(run.Review.RuledCases), func(ruled workflow.RuledCase) bool {
		return run.PendingRequirementAsk == nil || ruled.Request != string(run.PendingRequirementAsk.RequestID)
	})
	if len(ruled) != 0 {
		return workflowRulingsText(ruled), true
	}
	return "按用户在对话中说明的内容修订需求。", false
}

// workflowPreparedRevision asks for the user's decision in conversation when
// the current host has no window for it.
func workflowPreparedRevision(f *app.Application, revision app.ControlCandidate) (message, text string, err error) {
	eligible, err := f.ConversationControlEligible(revision)
	if err != nil {
		return "", "", err
	}
	message = workflowWindowUnavailable
	if eligible {
		message = "请转告用户，用户同意后以 choice = " + app.RevisionProceed + " 交回，可附 reason。"
	}
	return message + "用户不同意时，按用户的说明再改需求文件，然后重新调用 drive。", workflowControlPresentation(revision, false).text(), nil
}

type workflowReplyInput struct {
	Item          string          `json:"item"`
	Fix           string          `json:"fix,omitempty"`
	Verification  json.RawMessage `json:"verification,omitempty"`
	Findings      json.RawMessage `json:"findings,omitempty"`
	InvalidReason string          `json:"invalidReason,omitempty"`
	Choice        string          `json:"choice,omitempty"`
	Targets       []int           `json:"targets,omitempty"`
	Reason        string          `json:"reason,omitempty"`
}

func workflowReplySchema() map[string]any {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	list := func(description string) map[string]any {
		return map[string]any{"type": "array", "description": description, "items": map[string]any{"type": "string"}}
	}
	return map[string]any{
		"type": "object", "description": "The answer to one work item: its item and the fields its kind uses. Leave out run and continuation; the item identifies the run.",
		"required": []string{"item"}, "additionalProperties": false,
		"properties": map[string]any{
			"item":          text("The item value of the work item, unchanged. For SHOW it is the whole answer once the text has been sent to the user verbatim."),
			"fix":           text("SHOW, only when the item asks for the concrete change that is missing."),
			"verification":  list("VERIFY: what was checked and found, one entry per check in the order the item gives."),
			"invalidReason": text("VERIFY, instead of all other fields, when the whole report is invalid or incomplete: the problem, its effect and the change needed. The user decides whether to discard the report."),
			"findings":      map[string]any{"type": "array", "description": "VERIFY, JUDGE and REVISE: one object per listed finding, in the listed order, with the fields the item's message names.", "items": map[string]any{"type": "object"}},
			"choice":        text("DECISION: the option the user chose. reopen shows a closed form again when the user asks for it. For a REVISE the user started, abort keeps the current requirement."),
			"targets":       map[string]any{"type": "array", "description": "DECISION, when the chosen option lists targets: the numbers of the ones the user chose.", "items": map[string]any{"type": "integer", "minimum": 1}},
			"reason":        text("DECISION: the user's reason, if given. When the user chose to revise the requirement, what the user wants changed, in the user's own words."),
		},
	}
}

func workflowReplyProblem(err error) string {
	var rejected *workflow.RejectedError
	if errors.As(err, &rejected) && rejected.Code == workflow.CodeStaleFreshness {
		return "这项工作已处理或依据已变化，答复未提交。请按当前 work 中的 item 重新作答"
	}
	return fmt.Sprintf("答复未提交，%v", err)
}

func (reply workflowReplyInput) submit(streams *IO, f *app.Application, kind string) (*workflow.Acceptance, error) {
	if kind == app.WorkRevise && reply.Choice != "" {
		kind = app.WorkDecision
	}
	switch kind {
	case app.WorkShow:
		if told, err := f.AcknowledgeRulings(reply.Item); told || err != nil {
			return nil, err
		}
		if digest, ok := f.ReplyDeliveryDigest(reply.Item); ok {
			return nil, acknowledgeWorkflowReply(*streams, f, digest)
		}
		streams.show = reply
		return nil, nil
	case app.WorkDecision:
		return replyWorkflowDecision(streams, f, reply)
	}
	answer, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	candidate, err := f.PrepareWorkAnswer(reply.Item, answer)
	if err != nil {
		return nil, err
	}
	// The user's own decision is asked for from the saved answer.
	protected, err := f.UserControlRequired(candidate)
	if err != nil {
		return nil, err
	}
	if protected {
		return nil, f.SaveWorkCandidate(candidate)
	}
	caller, _ := workflowCaller(*streams)
	accepted, _, err := f.SubmitControl(caller, candidate, nil)
	return &accepted, err
}

func workflowWork(streams IO, f *app.Application, runs []app.Run) ([]workflowWorkItem, error) {
	var work []workflowWorkItem
	for _, run := range runs {
		owner := f
		if run.RunID != f.RunID() {
			var err error
			owner, err = streams.Application.Open(f.Root(), run.RunID)
			if err != nil {
				return nil, err
			}
		}
		items, err := workflowRunWork(streams, owner, run)
		if err != nil {
			return nil, err
		}
		work = append(work, items...)
	}
	return work, nil
}

func workflowRunWork(streams IO, owner *app.Application, run app.Run) ([]workflowWorkItem, error) {
	group, err := pendingWorkflowDecisions(streams, owner, run)
	if err != nil {
		return nil, err
	}
	forms, dismissed, err := dismissedWorkflowQuestions(owner)
	if err != nil {
		return nil, err
	}
	var work []workflowWorkItem
	for _, choice := range group.ReopenWork(run, dismissed) {
		work = append(work, workflowReopenWork(run, group, choice, forms))
	}
	revision := group.Revision
	if revision != nil && group.Channel == app.DecisionConversation {
		item := group.RevisionWork(run)
		task := workflowWorkItem{Kind: item.Kind, Item: item.Item}
		if task.Message, task.Text, err = workflowPreparedRevision(owner, *revision); err != nil {
			return nil, err
		}
		work = append(work, task)
	}
	invalidations := group.InvalidationActions()
	for _, item := range run.WorkItems() {
		task := workflowWorkItem{Kind: item.Kind, Item: item.Item}
		switch item.Kind {
		case app.WorkVerify:
			task.Message, task.Text = workflowReviewWork(run, item.Review, invalidations)
		case app.WorkJudge:
			switch input := item.Adjudication; {
			case len(input.Disputes) != 0:
				task.Message, task.Text = workflowDisputeWork(input.Disputes)
			case len(input.Work) != 0:
				task.Message, task.Text = workflowUnfinishedWork(input.Work)
			default:
				task.Message, task.Text = workflowJudgeWork(run, input)
			}
		case app.WorkShow:
			task = workflowShowText(item, workflowRulingsText(run.Review.UntoldRulings))
		case app.WorkRevise:
			if declined := group.RevisionDeclined(); revision == nil || declined {
				task.Message, task.Text, err = workflowRevisionWork(owner, run, declined)
			}
		case app.WorkDecision:
			if group.Offered(item.Decision.Event.Decide.Request) {
				continue
			}
			task.Request = string(item.Decision.Event.Decide.Request)
			task.Message, task.Text, err = workflowDecisionWork(owner, *item.Decision)
		}
		if err != nil {
			return nil, err
		}
		if task.Message != "" {
			work = append(work, task)
		}
	}
	return work, nil
}
