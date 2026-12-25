package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func writeTerminalReview(streams IO, feedback string, reports []workflowReviewReport) error {
	if !slices.ContainsFunc(reports, func(report workflowReviewReport) bool { return report.NeedsPresentation }) {
		return nil
	}
	if streams.reviewOutput != nil {
		return streams.reviewOutput(feedback)
	}
	return writeWorkflowReviewText(streams.Stderr, feedback)
}

func workflowReviewOutput(streams IO) IO {
	if streams.reviewOutput == nil && streams.nativeSource == nil && !streams.feedbackInChat() {
		printed := map[string]bool{}
		var mutex sync.Mutex
		streams.reviewOutput = func(text string) error {
			mutex.Lock()
			defer mutex.Unlock()
			if printed[text] {
				return nil
			}
			if err := writeWorkflowReviewText(streams.Stderr, text); err != nil {
				return err
			}
			printed[text] = true
			return nil
		}
	}
	return streams
}

// NeedsPresentation identifies reports the terminal prints before user input.
// Unverified results remain available in the run's readable projection.
type workflowReviewReport struct {
	workflowConfirmationItem
	NeedsPresentation bool
	finding           *app.ReviewFindingFace
	// request is the decision on a rejected place of a QA case set or on the
	// proposed plan, and name is its short title.
	request, name string
	plan          bool
	// number identifies an item awaiting the user's decision, in reading order.
	number int
}

func workflowFindingText(finding review.Finding) string {
	return workflowFindingPresentation(finding).text()
}

func workflowFindingPresentation(finding review.Finding) workflowConfirmationItem {
	problem := strings.TrimSpace(finding.ActualError)
	if problem == "" {
		problem = finding.Message
	}
	return workflowConfirmationItem{problem: "问题：" + problem, fix: finding.SuggestedChange, needsFix: true, reason: finding.SeverityRationale, effects: finding.DeferralImpact}
}

func workflowReviewDecisionText(run app.Run) (string, []workflowReviewReport) {
	var reports []workflowReviewReport
	decisions := 0
	appendFinding := func(action, dispatch, revision, resultDigest, findingDigest string, report, number int, finding review.Finding, severity string, verification *workflow.ReviewFindingVerification, present bool, admitted *app.ReviewFindingFace) {
		decision := 0
		text := workflowFindingHeading(action, report, number, severity, finding.Title)
		if admitted != nil {
			decisions++
			decision = decisions
			text = fmt.Sprintf("第%d项：%s", decision, text)
		}
		item := workflowFindingPresentation(finding)
		text += "\n" + item.problem
		if workflowFindingInvalid(verification) {
			text += "\n核实结论：主代理核实认为这条意见不成立：" + strings.TrimSpace(verification.Reason)
		} else if verification != nil && strings.TrimSpace(verification.Reason) != "" {
			text += "\n核实说明：" + strings.TrimSpace(verification.Reason)
		}
		if admitted != nil && !workflowAdoptedByDefault(verification) {
			text += "\n默认处置：不采纳。要采纳请自行勾选。"
		}
		source := map[string]string{"runId": run.RunID, "action": action, "dispatchId": dispatch, "revision": revision, "resultDigest": resultDigest, "findingDigest": findingDigest, "finding": fmt.Sprint(number)}
		if verification != nil {
			body, _ := json.Marshal(verification)
			source["verificationDigest"] = definition.Digest(body)
		}
		item.problem, item.source = text, source
		reports = append(reports, workflowReviewReport{workflowConfirmationItem: item, NeedsPresentation: present, finding: admitted, number: decision})
	}
	lastAction := -1
	for index, action := range run.Review.Actions {
		if len(action.Candidates) != 0 || len(action.Unadmitted) != 0 {
			lastAction = index
		}
	}
	for actionIndex, action := range run.Review.Actions {
		for index, candidate := range action.Candidates {
			if candidate.Excluded || candidate.AdvisoryOnly {
				continue
			}
			if len(candidate.Findings) == 0 && index == len(action.Candidates)-1 && actionIndex == lastAction {
				text := fmt.Sprintf("%s：%s，没有待处理意见。", definition.DutyName(action.Action), candidate.RawStatus)
				if candidate.RawStatus != "PASS" {
					text = fmt.Sprintf("%s\n问题：审查没有给出可处理的具体意见（%s）。\n影响：当前审查仍未通过，后续工作等待处理。\n建议改法：补齐具体问题、影响和建议后重新提交原审查。", definition.DutyName(action.Action), candidate.RawStatus)
				}
				source := map[string]string{"runId": run.RunID, "action": action.Action, "dispatchId": candidate.DispatchID, "revision": candidate.RequirementRevision, "resultDigest": candidate.ResultDigest, "finding": "0"}
				reports = append(reports, workflowReviewReport{workflowConfirmationItem: workflowConfirmationItem{problem: text, source: source}, NeedsPresentation: candidate.RawStatus != "PASS"})
			}
			for number, finding := range candidate.Findings {
				if finding.EffectiveDecision == "" {
					appendFinding(action.Action, candidate.DispatchID, candidate.RequirementRevision, candidate.ResultDigest, finding.Digest, index+1, number+1, finding.Evidence, finding.Severity, finding.Verification, true, &candidate.Findings[number])
				}
			}
		}
		for _, source := range action.Unadmitted {
			rejected := source.Admission != "PENDING"
			for number, finding := range source.Findings {
				appendFinding(action.Action, source.DispatchID, source.RequirementRevision, source.ResultDigest, finding.Digest, len(action.Candidates)+1, number+1, finding, finding.Severity, nil, rejected, nil)
			}
			if len(source.Findings) == 0 {
				text := fmt.Sprintf("%s：%s，等待独立核实后接纳。", definition.DutyName(action.Action), source.Status)
				if rejected {
					problem, impact, remedy := source.ActualError, source.DeferralImpact, source.SuggestedChange
					if problem == "" {
						problem = source.Reason
					}
					if problem == "" {
						problem = fmt.Sprintf("审查结果尚未接纳（%s），没有可处理的具体意见。", source.Status)
					}
					if impact == "" {
						impact = "本次审查不能作为继续流程的依据。"
					}
					if remedy == "" {
						remedy = "针对上述具体原因核对原审查任务与材料，再由原任务修正后重新提交。"
					}
					text = definition.DutyName(action.Action) + "\n问题：" + problem + "\n影响：" + impact + "\n建议改法：" + remedy
				}
				identity := map[string]string{"runId": run.RunID, "action": action.Action, "dispatchId": source.DispatchID, "revision": source.RequirementRevision, "resultDigest": source.ResultDigest, "admission": source.Admission, "finding": "0"}
				reports = append(reports, workflowReviewReport{workflowConfirmationItem: workflowConfirmationItem{problem: text, source: identity}, NeedsPresentation: rejected})
			}
		}
	}
	if proposal := run.Review.PlanProposal; proposal != nil {
		item := workflowPlanProposalItem(run)
		decisions++
		item.problem = fmt.Sprintf("第%d项：%s\n%s", decisions, workflowPlanTitle, item.problem)
		reports = append(reports, workflowReviewReport{workflowConfirmationItem: item, NeedsPresentation: true, request: proposal.Request, name: workflowPlanTitle, plan: true, number: decisions})
	}
	for _, item := range workflowReviewNoticeItems(run) {
		reports = append(reports, workflowReviewReport{workflowConfirmationItem: item})
	}
	items := make([]workflowConfirmationItem, 0, len(reports))
	for _, report := range reports {
		items = append(items, report.workflowConfirmationItem)
	}
	return workflowConfirmationBody(items), reports
}

// workflowReviewNoticeItems follow the items awaiting a decision.
func workflowReviewNoticeItems(run app.Run) []workflowConfirmationItem {
	return workflowPlanNoticeItems(run)
}

// workflowFindingHeading locates a finding in its report.
func workflowFindingHeading(action string, report, number int, severity, title string) string {
	heading := fmt.Sprintf("%s · 报告 %d · 意见 %d [%s]", definition.DutyName(action), report, number, severity)
	if title != "" {
		heading += "：" + title
	}
	return heading
}

// workflowFindingDisposition names a finding's decision for the user.
func workflowFindingDisposition(decision, severity string) string {
	switch decision {
	case "":
		return "未处置"
	case "CONFIRM":
		return "采纳"
	case "DISMISS":
		return "不采纳"
	case "RESEVERITIZE":
		return "严重级别改为 " + severity
	case "DEFER":
		return "暂不处理"
	case "INVALIDATE_FINDING":
		return "意见作废"
	}
	return "整份审查结果作废"
}

// workflowFindingCorrection explains the disposition a correction changes. A
// whole result has no single finding.
func workflowFindingCorrection(candidate app.ControlCandidate) workflowConfirmationItem {
	input := candidate.Input
	action := candidate.Run.Review.Actions[input.Review-1]
	after := workflowFindingDisposition(input.Choice, input.Severity)
	report := fmt.Sprintf("%s · 报告 %d", definition.DutyName(action.Action), input.Candidate)
	item, name, before := workflowConfirmationItem{problem: report, action: after + "，重新审查。"}, "「"+report+"」", "有效"
	if input.Finding != 0 {
		finding := action.Candidates[input.Candidate-1].Findings[input.Finding-1]
		before, name = workflowFindingDisposition(finding.EffectiveDecision, finding.Severity), "对话所列意见"
		if finding.Evidence.Title != "" {
			name = "「" + finding.Evidence.Title + "」"
		}
		item = workflowFindingPresentation(finding.Evidence)
		heading := workflowFindingHeading(action.Action, input.Candidate, input.Finding, finding.Severity, finding.Evidence.Title)
		item.problem = fmt.Sprintf("%s\n原处置：%s；改为：%s\n%s", heading, before, after, item.problem)
	}
	change := fmt.Sprintf("由%s改为%s。", before, after)
	item.title, item.summary = "改变意见处置", workflowSummary(name+change, "对话所列意见"+change)
	return item
}

// workflowFindingInvalid reports the operator's conclusion that a finding does
// not hold; the finding still awaits the user's disposition.
func workflowFindingInvalid(verification *workflow.ReviewFindingVerification) bool {
	return verification != nil && !verification.Valid
}

// workflowAdoptedByDefault is the disposition a finding gets when the user
// submits without touching it.
func workflowAdoptedByDefault(verification *workflow.ReviewFindingVerification) bool {
	return !workflowFindingInvalid(verification)
}

func writeWorkflowReviewText(out io.Writer, text string) error {
	_, err := io.WriteString(out, text+"\n")
	return err
}

func writeTerminalReviewFeedback(streams IO, runs []app.Run) error {
	terminal, ok := streams.Stderr.(*os.File)
	if !ok || !userTerminal(terminal) {
		return nil
	}
	for _, run := range runs {
		feedback, reports := workflowReviewDecisionText(run)
		if err := writeTerminalReview(streams, feedback, reports); err != nil {
			return err
		}
	}
	return nil
}
