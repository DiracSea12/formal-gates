package cli

import (
	"fmt"
	"slices"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func workflowReviewFindingPrompt(run app.Run, finding app.ReviewFindingFace) string {
	for _, action := range run.Review.Actions {
		for report, candidate := range action.Candidates {
			for _, item := range candidate.Findings {
				if item.ID == finding.ID {
					return fmt.Sprintf("%s · 报告 %d", definition.DutyName(action.Action), report+1)
				}
			}
		}
	}
	return "处理当前审查意见"
}

// Original finding Asks own disposition, freshness and recovery. The current
// host supplies semantic form content independently of its permission mode.
func presentWorkflowReviewConfirmations(streams IO, f *app.Application, root string) error {
	streams = workflowReviewOutput(streams)
	streams.replyRoot = root
	runs, err := f.ControlRunStates()
	if err != nil {
		return err
	}
	for _, run := range runs {
		current, err := streams.Application.Open(root, run.RunID)
		if err != nil {
			return err
		}
		if _, err := confirmPendingWorkflowDecisions(streams, current, run); err != nil {
			return err
		}
	}
	return nil
}

func (streams IO) decisionChannel() (app.DecisionChannel, host.Call) {
	caller, _, main := workflowConfirmationHost(streams)
	if streams.nativeForm != nil && main {
		return app.DecisionNativeForm, caller
	}
	if streams.nativeForm == nil && interactiveTerminal(streams) {
		return app.DecisionTerminal, caller
	}
	return app.DecisionConversation, caller
}

func confirmPendingWorkflowDecisions(streams IO, f *app.Application, run app.Run) (bool, error) {
	pendingGroup, err := pendingWorkflowDecisions(streams, f, run)
	if err != nil {
		return false, err
	}
	var proposal *app.ControlCandidate
	proposal, streams.groupDigest, streams.reopened = pendingGroup.Next(run, streams.reopen)
	if proposal != nil {
		if streams.userReply == nil {
			streams.userReply = &workflowUserReply{}
		}
		accepted, _, err := submitSavedControl(streams, f, *proposal, "", false)
		if err == errUserControlCancelled && streams.userReply.Action == "decline" {
			return false, nil
		}
		return accepted.EventID != "", err
	}
	if pendingGroup.Closed() && !streams.reopened {
		return false, nil
	}
	group := pendingGroup.Offers
	terminal := pendingGroup.Channel == app.DecisionTerminal
	windowRequired := pendingGroup.Channel == app.DecisionConversation && streams.feedbackInChat()
	switch {
	case len(group) > 1, len(group) == 1 && windowRequired,
		len(group) == 1 && group[0].Control == workflow.ControlReviewFindingDecision && pendingGroup.Channel == app.DecisionNativeForm:
		acceptance, _, _, err := confirmPreparedWorkflowDecisions(streams, f, f.Root(), run, nil, group)
		return acceptance.EventID != "", err
	case len(group) == 1 && group[0].Control != workflow.ControlReviewFindingDecision && (!terminal || len(run.PendingAsks) == 1 || group[0].Control == workflow.ControlValidation):
		return confirmWorkflowPendingAsk(streams, f, group[0])
	case terminal:
		return confirmTerminalReviewFindings(streams, f, run)
	case len(group) == 1 && streams.reviewOutput != nil:
		// A pipe can display the pending finding but cannot answer it.
		feedback, _ := workflowReviewDecisionText(run)
		return false, streams.reviewOutput(feedback)
	}
	if run.PendingRequirementAsk != nil && run.PendingRequirementAsk.Package != nil {
		_, _, err := workflowPendingRequirementFeedback(streams, f, f.Root())
		return false, err
	}
	return false, nil
}

// workflowPendingFinding is one undisposed review finding, rejected place of a
// QA case set, or the proposed plan.
type workflowPendingFinding struct {
	ask          int
	finding      app.ReviewFindingFace
	plan         bool
	presentation workflowConfirmationItem
	// number is the position the conversation text shows for this item.
	number  int
	summary string
}

func (item workflowPendingFinding) adoptedByDefault() bool {
	return workflowAdoptedByDefault(item.finding.Verification)
}

// title names the item in the form by its number in the conversation text and
// a summary short enough to read on one line.
func (item workflowPendingFinding) title() string {
	return fmt.Sprintf("第%d项：%s", item.number, item.summary)
}

// workflowReviewAskReport is the position of the report a review Ask decides.
func workflowReviewAskReport(reports []workflowReviewReport, ask app.PendingAskFace) int {
	return slices.IndexFunc(reports, func(report workflowReviewReport) bool {
		if report.request != "" {
			return ask.RequestID == report.request
		}
		return report.finding != nil && (ask.ReviewResultDigest == "" || report.source["resultDigest"] == ask.ReviewResultDigest) &&
			slices.ContainsFunc(ask.Options, func(option workflow.AskOption) bool {
				return string(option.ID) == "confirm:"+report.finding.ID
			})
	})
}

// The window uses the same numbering and order as the original review.
func pendingReviewFindings(run app.Run, reports []workflowReviewReport) ([]workflowPendingFinding, error) {
	var pending []workflowPendingFinding
	for index, ask := range run.PendingAsks {
		if ask.Control != workflow.ControlReviewFindingDecision {
			continue
		}
		position := workflowReviewAskReport(reports, ask)
		if position < 0 {
			return nil, fmt.Errorf("pending review Ask has no original finding or proposed plan")
		}
		report := reports[position]
		item := workflowPendingFinding{ask: index, plan: report.plan, presentation: report.workflowConfirmationItem, number: report.number, summary: report.name}
		if report.finding != nil {
			item.finding = *report.finding
			item.summary = report.finding.Evidence.Title
			if item.summary == "" {
				item.summary = workflowReviewFindingPrompt(run, item.finding) + " · " + item.finding.Severity + " 意见"
			}
		}
		pending = append(pending, item)
	}
	slices.SortStableFunc(pending, func(a, b workflowPendingFinding) int {
		return a.number - b.number
	})
	return pending, nil
}
