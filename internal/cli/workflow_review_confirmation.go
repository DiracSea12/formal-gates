package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
)

func workflowReviewFindingPrompt(run facade.Run, finding facade.ReviewFindingFace) string {
	for _, action := range run.Review.Actions {
		for report, candidate := range action.Candidates {
			for number, item := range candidate.Findings {
				if item.ID == finding.ID {
					return fmt.Sprintf("%s · 报告 %d · 意见 %d", workflowReviewActionTitle(action.Action), report+1, number+1)
				}
			}
		}
	}
	return "处理当前审查意见"
}

// Original finding Asks own disposition, freshness and recovery. The current
// host supplies semantic form content independently of its permission mode.
func presentWorkflowReviewConfirmations(streams IO, f *facade.Facade, root string) error {
	streams = workflowReviewOutput(streams)
	streams.replyRoot = root
	runs, err := f.ControlRuns()
	if err != nil {
		return err
	}
	for _, run := range runs {
		if err := requireWorkflowReviewFeedback(streams, run); err != nil {
			return err
		}
		current, err := facade.Open(root, run.RunID)
		if err != nil {
			return err
		}
		if _, err := confirmWorkflowReviewFindings(streams, current, run); err != nil {
			return err
		}
		if acceptedWorkflowUserReply(streams) != nil {
			return nil
		}
	}
	return nil
}

func confirmWorkflowReviewFindings(streams IO, f *facade.Facade, run facade.Run) (bool, error) {
	index, finding, err := pendingReviewFinding(run)
	if err != nil || index < 0 {
		return false, err
	}
	if err := requireWorkflowReviewFeedback(streams, run); err != nil {
		return false, err
	}
	if streams.nativeForm == nil {
		if _, err := terminalControlInput(streams); err == nil {
			return confirmTerminalReviewFindings(streams, f, run)
		}
		return false, fmt.Errorf("USER_CONTROL_REQUIRED: 当前宿主的审查意见表单暂不可用，本次决定未提交；原待办保留，恢复当前宿主的交互能力后可重试")
	}
	changed := false
	for index >= 0 {
		if err := requireWorkflowReviewFeedback(streams, run); err != nil {
			return changed, err
		}
		ask := run.PendingAsks[index]
		form := harness.Form{
			ChoiceText: &harness.FormChoiceText{Choice: "choice", Text: "reason"},
			Message:    workflowReviewFindingPrompt(run, finding),
			RequestedSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"choice": workflowChoiceProperty("如何处理这条意见", []protocol.AskOption{{ID: "CONFIRM", Label: "采纳，准备修订材料"}, {ID: "DISMISS", Label: "驳回这条意见"}, {ID: "DEFER", Label: "暂缓处理，保留问题"}}),
					"reason": map[string]any{"type": "string", "title": "补充说明", "description": "采纳时可留空；驳回或暂缓处理必须说明理由。"},
				},
				"required": []string{"choice"},
			},
		}
		if err := workflowInteractionConfirmation(streams, streams.nativeForm)(&form); err != nil {
			candidate := facade.ControlCandidate{Run: run, Event: protocol.Event{Decide: &protocol.DecidePayload{Request: protocol.RequestID(ask.RequestID)}}}
			if captureErr := captureWorkflowFormResponse(streams, candidate, &form); captureErr != nil {
				err = errors.Join(err, captureErr)
			}
			return changed, fmt.Errorf("USER_CONTROL_REQUIRED: 当前这条意见的决定未提交；可修改后重试，先前已接纳的意见处理仍保留：%w", err)
		}
		if err := captureWorkflowFormResponse(streams, facade.ControlCandidate{Run: run, Event: protocol.Event{Decide: &protocol.DecidePayload{Request: protocol.RequestID(ask.RequestID)}}}, &form); err != nil {
			return changed, err
		}
		var answer struct {
			Choice string `json:"choice"`
			Reason string `json:"reason"`
		}
		if err := harness.StrictDecode(form.Content, &answer); err != nil {
			return changed, fmt.Errorf("审查意见决定未提交：响应不符合本次表单，请重新选择：%w", err)
		}
		originalReason := answer.Reason
		answer.Reason = strings.TrimSpace(answer.Reason)
		if !slices.Contains([]string{"CONFIRM", "DISMISS", "DEFER"}, answer.Choice) {
			return changed, fmt.Errorf("审查意见决定未提交：请选择本次表单实际提供的处理方式")
		}
		if answer.Reason == "" {
			if answer.Choice != "CONFIRM" {
				return changed, form.Reject("审查意见决定未提交：驳回或暂缓处理必须说明理由")
			}
			answer.Reason = facade.AcceptedReviewWithoutComment
		}
		current, err := f.Show()
		if err != nil {
			return changed, err
		}
		if current.Revision != run.Revision {
			return changed, fmt.Errorf("审查意见在确认期间发生变化，本次决定未提交；请阅读更新后的问题和改法再重试")
		}
		originalInput, err := workflowNativeUserInput(streams)
		if err != nil {
			return changed, err
		}
		candidate, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: answer.Choice, Reason: answer.Reason, UserInput: originalInput})
		if err != nil {
			return changed, err
		}
		if candidate.Run.Revision != run.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != ask.RequestID {
			return changed, fmt.Errorf("审查意见的待办已变化，本次响应未提交；请重新选择当前意见")
		}
		_, run, err = f.SubmitUserControl(candidate, func(any) error { return workflowInteractionContextError(streams) })
		if err != nil {
			return changed, err
		}
		changed = true
		recordWorkflowUserReply(streams, candidate, answer.Choice, originalReason)
		if acceptedWorkflowUserReply(streams) != nil {
			return changed, nil
		}
		index, finding, err = pendingReviewFinding(run)
		if err != nil {
			return changed, err
		}
	}
	return changed, nil
}

func pendingReviewFinding(run facade.Run) (int, facade.ReviewFindingFace, error) {
	for index, ask := range run.PendingAsks {
		if ask.Control != protocol.ControlReviewFindingDecision {
			continue
		}
		for _, action := range run.Review.Actions {
			for _, candidate := range action.Candidates {
				if candidate.Excluded {
					continue
				}
				for _, finding := range candidate.Findings {
					if finding.EffectiveDecision == "" && slices.ContainsFunc(ask.Options, func(option protocol.AskOption) bool { return string(option.ID) == "confirm:"+finding.ID }) {
						return index, finding, nil
					}
				}
			}
		}
		return -1, facade.ReviewFindingFace{}, fmt.Errorf("pending review Ask has no original admitted finding")
	}
	return -1, facade.ReviewFindingFace{}, nil
}
