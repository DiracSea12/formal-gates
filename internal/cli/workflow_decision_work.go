package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/mcp"
)

func pendingWorkflowDecisions(streams IO, f *app.Application, run app.Run) (*app.DecisionGroup, error) {
	channel, _ := streams.decisionChannel()
	if len(run.PendingAsks) == 0 && len(run.ReviewVerifications) == 0 {
		return &app.DecisionGroup{Channel: channel}, nil
	}
	actions, err := workflowDecisionActions(f)
	if err != nil {
		return nil, err
	}
	return f.PendingDecisions(run, channel, actions)
}

func workflowDecisionActions(f *app.Application) (map[string]string, error) {
	replies, err := readPendingWorkflowUserReplies(f.Root(), f.RunID(), false)
	if err != nil {
		return nil, err
	}
	// Replies are in submission order. Reopening can turn a cancellation
	// into a decision on the same group.
	actions := make(map[string]string)
	for _, reply := range replies {
		if reply.GroupDigest == "" {
			continue
		}
		if reply.closedGroup() {
			actions[reply.GroupDigest] = reply.Action
		} else {
			delete(actions, reply.GroupDigest)
		}
	}
	return actions, nil
}

// dismissedWorkflowQuestions returns the forms the user closed and the
// questions they identify.
func dismissedWorkflowQuestions(f *app.Application) ([]*mcp.Form, []app.DismissedQuestion, error) {
	forms, err := harness.DismissedNativeForms(filepath.Join(f.Root(), app.EngineNamespace, f.RunID()))
	if err != nil {
		return nil, nil, err
	}
	var questions []app.DismissedQuestion
	for _, form := range forms {
		questions = append(questions, app.DismissedQuestion{Material: form.RequestMaterial, ReopenCount: form.ReopenCount})
	}
	return forms, questions, nil
}

func workflowReopenWork(run app.Run, group *app.DecisionGroup, choice app.WorkItem, forms []*mcp.Form) workflowWorkItem {
	var message string
	if choice.Material != "" {
		closed := slices.IndexFunc(forms, func(form *mcp.Form) bool { return form.RequestMaterial == choice.Material })
		message = "用户已关闭提问表单，问题仍在等用户作答，再次调用 drive 不会重新打开它。原问题：\n" + workflowNativeQuestion(run, forms[closed]).problem + "\n"
	} else {
		title := "流程决定"
		if choice.Decision != nil {
			title = "确认需求修订"
			if reason := workflowReviewInvalidation(*choice.Decision); reason != "" {
				title = "作废审查结果：" + reason
			}
		} else if len(group.Offers) == 1 {
			title = workflowControlTitle(group.Offers[0].Control)
		}
		message = "用户已关闭「" + title + "」窗口。"
		if choice.Action == "decline" {
			message = "用户未同意「" + title + "」。"
		}
	}
	return workflowWorkItem{Kind: choice.Kind, Item: choice.Item, Message: message + "用户要求作答时，调用 drive，将原 item 填入 reply.item，reply.choice 选择 reopen，重新打开原题。"}
}

// workflowDecisionWork hands over a question the user can answer in the
// conversation, with every option that needs no confirmation window.
func workflowDecisionWork(f *app.Application, preview app.ControlCandidate) (message, text string, err error) {
	ask := workflowCandidateAsk(preview)
	choices, err := f.ConversationOptions(preview.Run, ask)
	if err != nil || len(choices) == 0 {
		return "", "", err
	}
	lines := append([]string{workflowAskProblem(preview.Run, ask)}, workflowChoiceLines(ask, choices)...)
	for _, option := range ask.Options {
		if !slices.Contains(choices, option) {
			lines = append(lines, "- "+option.Label+"："+workflowOptionEffect(ask, option.ID)+"（只能由用户在专用确认窗口选择）")
		}
	}
	message = "把问题和选项转告用户，再交回用户选定的 choice、该选项列出的 targets 编号和用户给出的 reason（可省略）。"
	if offersRequirementRevision(choices) {
		message += "用户选修订需求时，问清要改什么，把用户的原话填进 reason。"
	}
	return message, strings.Join(lines, "\n"), nil
}

func replyWorkflowDecision(streams *IO, f *app.Application, reply workflowReplyInput) (*workflow.Acceptance, error) {
	caller, _ := workflowCaller(*streams)
	if reply.Choice != "reopen" {
		input := app.ControlInput{Choice: reply.Choice, Reason: reply.Reason}
		candidate, err := f.PrepareWorkReply(reply.Item, input, reply.Targets)
		if err != nil {
			return nil, fmt.Errorf("请按原选项填写 choice，并按该选项列出的编号填写 targets：%w", err)
		}
		accepted, _, err := f.SubmitConversationControl(caller, candidate)
		return &accepted, err
	}
	return nil, reopenWorkflowDecision(streams, f, reply.Item)
}

func reopenWorkflowDecision(streams *IO, f *app.Application, item string) error {
	_, dismissed, err := dismissedWorkflowQuestions(f)
	if err != nil {
		return err
	}
	actions, err := workflowDecisionActions(f)
	if err != nil {
		return err
	}
	channel, caller := streams.decisionChannel()
	choice, err := f.PrepareReopen(item, channel, actions, dismissed)
	if err != nil {
		return err
	}
	streams.reopen = choice.Item
	if choice.Material != "" {
		return harness.ReopenNativeForm(choice.Material, caller)
	}
	return nil
}
