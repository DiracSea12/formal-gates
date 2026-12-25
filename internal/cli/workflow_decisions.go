package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	readline "github.com/nyaosorg/go-readline-ny"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

type workflowPendingDecision struct {
	preview      app.ControlCandidate
	presentation workflowConfirmationItem
	title        string
	options      []workflow.AskOption
	review       *workflowPendingFinding
}

func confirmWorkflowDecisions(streams IO, f *app.Application, root string, run app.Run, proposed *app.ControlCandidate) (workflow.Acceptance, app.Run, bool, error) {
	if len(run.PendingAsks) < 2 && (proposed == nil || len(run.PendingAsks) == 0) {
		return workflow.Acceptance{}, run, false, nil
	}
	channel, _ := streams.decisionChannel()
	group, err := f.PrepareControlDecisionGroup(run, proposed, channel)
	if err != nil || len(group) < 2 {
		return workflow.Acceptance{}, run, err != nil, err
	}
	return confirmPreparedWorkflowDecisions(streams, f, root, run, proposed, group)
}

func confirmPreparedWorkflowDecisions(streams IO, f *app.Application, root string, run app.Run, proposed *app.ControlCandidate, group []app.PreparedControlDecision) (workflow.Acceptance, app.Run, bool, error) {
	streams.replyRoot = root
	if streams.userReply == nil {
		streams.userReply = &workflowUserReply{}
	}
	reviewByAsk := make(map[int]app.PreparedControlDecision)
	for _, offer := range group {
		if offer.Control == workflow.ControlReviewFindingDecision {
			reviewByAsk[offer.Preview.Input.Ask-1] = offer
		}
	}
	pending := make([]workflowPendingDecision, 0, len(group))
	var items []workflowConfirmationItem
	if len(reviewByAsk) != 0 {
		_, reports := workflowReviewDecisionText(run)
		findings, err := pendingReviewFindings(run, reports)
		if err != nil {
			return workflow.Acceptance{}, run, true, err
		}
		for i := range findings {
			finding := &findings[i]
			offer, exists := reviewByAsk[finding.ask]
			if !exists {
				continue
			}
			if finding.presentation.needsFix && finding.presentation.fix == "" && streams.holdInteraction != nil && streams.nativeForm != nil {
				fix, item, err := f.FindingSuggestion(offer.Preview, streams.show.Item, streams.show.Fix)
				if err != nil {
					return workflow.Acceptance{}, run, true, err
				}
				if fix == "" {
					return workflow.Acceptance{}, run, true, missingWorkflowSuggestion(item, finding.presentation.text())
				}
				finding.presentation.fix = fix
			}
			pending = append(pending, workflowPendingDecision{
				preview: offer.Preview, options: offer.Options, review: finding, title: finding.title(),
			})
			items = append(items, finding.presentation)
		}
		items = append(items, workflowReviewNoticeItems(run)...)
	}
	for _, offer := range group {
		if offer.Control == workflow.ControlReviewFindingDecision {
			continue
		}
		presentation := workflowControlPresentation(offer.Preview, false)
		pending = append(pending, workflowPendingDecision{
			preview: offer.Preview, presentation: presentation, options: offer.Options,
			title: workflowDecisionTitle(run, offer.Control, workflowCandidateAsk(offer.Preview)),
		})
		items = append(items, presentation)
	}
	single := workflowSingleDecision(pending)
	replyChoice := "workflow-decisions"
	if len(pending) == len(reviewByAsk) {
		replyChoice = "review-findings"
	}
	if streams.nativeForm == nil && !interactiveTerminal(streams) {
		if !streams.feedbackInChat() {
			return workflow.Acceptance{}, run, true, nil
		}
		return workflow.Acceptance{}, run, true, workflowFormUnavailable(streams, workflowWindowUnavailable, items...)
	}
	streams, finish, err := workflowTerminalInteraction(streams)
	if err != nil {
		return workflow.Acceptance{}, run, true, err
	}
	defer func() { finish(err) }()
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{root, run.RunID}, workflowConfirmationValues(run), items); err != nil {
		return workflow.Acceptance{}, run, true, err
	}
	form, fields, err := workflowDecisionForm(pending)
	if err != nil {
		return workflow.Acceptance{}, run, true, err
	}
	if streams.nativeForm != nil {
		err = workflowInteractionConfirmation(streams, streams.nativeForm)(&form)
	} else {
		err = readTerminalWorkflowForm(streams, &form, fields)
		if err == nil {
			form.Action = "accept"
		}
	}
	capture := pending[0].preview
	for _, item := range pending {
		if item.preview.Input.Request == "" {
			capture = item.preview
			break
		}
	}
	content := workflowFormReplyContent(&form)
	var values map[string]json.RawMessage
	_ = json.Unmarshal(workflowFormValues(&form), &values)
	var note string
	_ = json.Unmarshal(values[workflowDecisionNote(pending)], &note)
	if single {
		replyChoice = ""
		_ = json.Unmarshal(values[workflowDecisionField(pending, 0)], &replyChoice)
	}
	action := workflowFormHostAction(&form)
	response := streams
	response.userReply = &workflowUserReply{Choice: replyChoice, Reason: note, Action: action}
	userInput, inputErr := workflowNativeUserInput(response)
	if userInput != nil {
		userInput.ContentDigest = definition.Digest(content)
	}
	candidate, candidateErr := prepareWorkflowDecisionResponse(f, run, proposed, pending, &form, userInput)
	reply := workflowUserReply{Choice: replyChoice, Reason: note, Content: string(content), Action: action}
	reply.Answer = workflowFormAnswer(&form, workflowDecisionNote(pending))
	reply.recordInvalidInput(errors.Join(err, inputErr, candidateErr))
	if !single {
		reply.RequestID = workflowReplyRequest(capture)
	}
	received := err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	var archiveOriginal *app.ControlCandidate
	if received && inputErr == nil && candidateErr == nil && userInput != nil && form.Action == "accept" && action == "accept" {
		capture = candidate
		reply.Control = &workflowControlReply{}
		if proposed != nil && proposed.Event.Request != nil {
			archiveOriginal = proposed
		}
	}
	var captureErr error
	if action != "" || len(content) != 0 {
		captureErr = captureWorkflowUserReply(streams, capture, reply, archiveOriginal)
	}
	switch {
	case action == "cancel" || action == "decline" || errors.Is(err, readline.CtrlC) || errors.Is(err, io.EOF):
		return workflow.Acceptance{}, run, true, errors.Join(captureErr, errUserControlCancelled)
	case err != nil || captureErr != nil:
		return workflow.Acceptance{}, run, true, errors.Join(err, captureErr)
	}
	if err := errors.Join(inputErr, candidateErr); err != nil {
		return workflow.Acceptance{}, run, true, err
	}
	if candidate.Event.Request.AdoptsQAArtifactRepair() && streams.nativeForm != nil {
		acceptance, current, err := submitWorkflowNativeControlReply(streams, f, candidate)
		return acceptance, current, true, err
	}
	caller, _ := workflowCaller(streams)
	acceptance, current, err := f.SubmitUserControl(caller, candidate, func(any) error { return workflowInteractionContextError(streams) })
	if acceptance.EventID == "" {
		return acceptance, current, true, recordRejectedWorkflowReply(streams, candidate, err)
	}
	recordWorkflowInlineAdmission(streams, candidate.Run.RunID)
	if err == nil {
		recordWorkflowUserReply(streams, candidate, replyChoice, note)
		if streams.nativeForm == nil {
			err = captureWorkflowUserReply(streams, candidate, *streams.userReply)
		}
	}
	return acceptance, current, true, err
}

func prepareWorkflowDecisionResponse(f *app.Application, run app.Run, proposed *app.ControlCandidate, pending []workflowPendingDecision, form *harness.Form, userInput *workflow.ControlUserInput) (app.ControlCandidate, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(form.Content, &values); err != nil {
		return app.ControlCandidate{}, form.Reject("整组回复必须包含每一项决定")
	}
	noteField := workflowDecisionNote(pending)
	var note string
	if raw, supplied := values[noteField]; supplied && json.Unmarshal(raw, &note) != nil {
		return app.ControlCandidate{}, form.Reject("说明须为文字")
	}
	delete(values, noteField)
	var inputs []app.ControlInput
	adopt := false
	for index, item := range pending {
		field := workflowDecisionField(pending, index)
		if item.review != nil {
			choice, err := workflowReviewAdoption(values, field, item.review.adoptedByDefault())
			if err != nil {
				return app.ControlCandidate{}, form.Reject(fmt.Sprintf("%s：%v，整组未提交", item.title, err))
			}
			input := item.preview.Input
			input.Choice, input.UserInput = choice, userInput
			inputs = append(inputs, input)
			continue
		}
		var choice string
		if json.Unmarshal(values[field], &choice) != nil || !slices.ContainsFunc(item.options, func(o workflow.AskOption) bool { return string(o.ID) == choice }) {
			return app.ControlCandidate{}, form.Reject(fmt.Sprintf("第 %d 项缺少原表单提供的决定，整组未提交", index+1))
		}
		if item.preview.Input.Request != "" {
			adopt = choice == "proceed"
			if !adopt && proposed.Event.Request.Request != "" {
				inputs = append(inputs, app.ControlInput{Ask: proposed.Input.Ask, Choice: "abort", UserInput: userInput})
			}
			continue
		}
		input := item.preview.Input
		input.Choice, input.UserInput = choice, userInput
		if ask, ok := workflowControlDecisionAsk(item.preview); ok && ask.Control == workflow.ControlValidation && item.preview.Input.Choice == "" {
			validation, err := workflowFormValidation(ask, field, choice, values)
			if err != nil {
				return app.ControlCandidate{}, form.Reject(fmt.Sprintf("第 %d 项的目标不完整，请按所选操作勾选对应检查项：%v", index+1, err))
			}
			input.Validation = validation
			input.Reason = note
		}
		inputs = append(inputs, input)
	}
	for index := range pending {
		delete(values, workflowDecisionField(pending, index))
	}
	if len(values) != 0 {
		return app.ControlCandidate{}, form.Reject("回复含原表单没有提供的字段，整组未提交")
	}
	if userInput == nil && note != "" {
		for i := range inputs {
			inputs[i].Reason = note
		}
	}
	if adopt {
		return f.PrepareRequestedDecisions(*proposed, inputs, userInput)
	}
	candidate, err := f.PrepareControlDecisions(run, inputs)
	if err == nil && proposed != nil && proposed.Event.Request != nil {
		candidate.Event.ID = proposed.Event.ID
		candidate.Event, err = candidate.Event.WithOriginalRequest(proposed.Event)
	}
	return candidate, err
}

// workflowDecisionForm asks for each review finding and the proposed plan with a
// checkbox that adopts it, set to its default disposition, and for every other
// decision with its own choice, set to the option marked as its default. The
// field names sort in the order the user reads them.
func workflowDecisionForm(pending []workflowPendingDecision) (harness.Form, []string, error) {
	var hasPlan, hasFinding, hasOther, hasDeclined, hasRevision bool
	for _, item := range pending {
		hasRevision = hasRevision || offersRequirementRevision(item.options)
		hasDeclined = hasDeclined || item.review != nil && !item.review.adoptedByDefault()
		switch {
		case item.review == nil:
			hasOther = true
		case item.review.plan:
			hasPlan = true
		default:
			hasFinding = true
		}
	}
	single := workflowSingleDecision(pending)
	note := workflowDecisionNote(pending)
	properties := map[string]any{note: workflowNoteField(hasPlan, hasRevision)}
	fields, required := make([]string, 0, len(pending)+1), []string{}
	var checklists []harness.FormChecklist
	for index, item := range pending {
		field := workflowDecisionField(pending, index)
		fields = append(fields, field)
		if item.review != nil {
			properties[field] = map[string]any{"type": "boolean", "title": item.title, "default": item.review.adoptedByDefault()}
			continue
		}
		title := "本次操作"
		if !single {
			title = harness.FormLabel(fmt.Sprintf("第 %d/%d 项：%s", index+1, len(pending), item.title))
		}
		choices, labels := []string{}, []string{}
		ask := workflowCandidateAsk(item.preview)
		for _, option := range item.options {
			choices, labels = append(choices, string(option.ID)), append(labels, option.Label)
			var targets, titles []string
			for position, target := range workflowFormTargets(ask, option.ID) {
				key := workflowTargetField(field, option.ID, position)
				text := workflowValidationObligationText(item.preview.Run, target, position+1)
				titles = append(titles, option.Label+" · "+text)
				properties[key] = map[string]any{"type": "boolean", "title": titles[position], "default": false}
				targets = append(targets, key)
			}
			if len(targets) != 0 {
				fields = append(fields, targets...)
				checklists = append(checklists, harness.FormChecklist{
					Overview: strings.Join(titles, "\n"), Message: option.Label, Fields: targets, Checked: "纳入", Unchecked: "不纳入",
					Shortcuts: []harness.FormShortcut{{Label: fmt.Sprintf("全部纳入（%d 项）", len(targets)), Checked: targets}},
					Choice:    field, Option: string(option.ID),
				})
			}
		}
		if len(choices) == 0 {
			return harness.Form{}, nil, fmt.Errorf("当前待办没有可选择的原选项")
		}
		choice := map[string]any{"type": "string", "title": title, "enum": choices, "enumNames": labels}
		if normal := slices.IndexFunc(item.options, func(option workflow.AskOption) bool { return option.Default }); normal >= 0 {
			choice["default"] = choices[normal]
		}
		properties[field] = choice
		required = append(required, field)
	}
	var message string
	var err error
	switch {
	case single:
		message, err = pending[0].presentation.card()
	default:
		title, summary := "处理待决定事项", fmt.Sprintf("本次一并处理 %d 项，按各项原选项作决定。", len(pending))
		switch {
		case hasPlan && hasFinding:
			title = "确认审查与计划改动"
		case hasPlan:
			title = "确认开发计划改动"
		case hasFinding:
			title = "处置审查意见"
		}
		if hasPlan || hasFinding {
			summary = "勾选的会采纳，不勾选的不采纳"
			if hasDeclined {
				summary += "；核实不成立的默认不勾选"
			}
			if hasOther {
				title += "等事项"
				summary += "；其他事项逐项选择"
			}
			summary += "。"
		}
		message, err = workflowConfirmationCard(title, summary)
		if hasPlan || hasFinding {
			checklists = append(checklists, workflowReviewChecklist(title, pending))
		}
	}
	if err != nil {
		return harness.Form{}, nil, err
	}
	form := harness.Form{Message: message, Checklists: checklists, Note: note, RequestedSchema: map[string]any{"type": "object", "properties": properties, "required": required}}
	if len(required) != 0 {
		form.Questions = []harness.FormChoiceText{{Choice: required[len(required)-1], Text: note}}
	}
	return form, append(fields, note), nil
}

// workflowReviewChecklist offers the default disposition of the review items
// and adopting none of them as single choices.
func workflowReviewChecklist(title string, pending []workflowPendingDecision) harness.FormChecklist {
	list := harness.FormChecklist{Message: title, Checked: "采纳", Unchecked: "不采纳"}
	var adopted, adoptedNumbers, declinedNumbers []string
	lines := []string{title, ""}
	for index, item := range pending {
		if item.review == nil {
			continue
		}
		field, number, line := workflowDecisionField(pending, index), strconv.Itoa(item.review.number), item.title
		list.Fields = append(list.Fields, field)
		if item.review.adoptedByDefault() {
			adopted, adoptedNumbers = append(adopted, field), append(adoptedNumbers, number)
		} else {
			declinedNumbers = append(declinedNumbers, number)
			line += "（默认不采纳）"
		}
		lines = append(lines, line)
	}
	list.Overview = strings.Join(lines, "\n")
	if len(list.Fields) == 1 {
		list.Shortcuts = []harness.FormShortcut{{Label: list.Checked, Checked: list.Fields}, {Label: list.Unchecked}}
		return list
	}
	if len(adopted) != 0 {
		label := "采纳第 " + strings.Join(adoptedNumbers, "、") + " 项"
		if len(declinedNumbers) != 0 {
			label += "，不采纳第 " + strings.Join(declinedNumbers, "、") + " 项"
		}
		if !harness.FormLabelFits(label) {
			label = fmt.Sprintf("按默认处理：采纳 %d 项，不采纳 %d 项", len(adoptedNumbers), len(declinedNumbers))
		}
		list.Shortcuts = append(list.Shortcuts, harness.FormShortcut{Label: label, Checked: adopted})
	}
	list.Shortcuts = append(list.Shortcuts, harness.FormShortcut{Label: "都不采纳"})
	return list
}

// workflowReviewAdoption reads one item's checkbox. A host that returns no
// value for it leaves the item's default disposition.
func workflowReviewAdoption(values map[string]json.RawMessage, field string, adopted bool) (string, error) {
	if raw, supplied := values[field]; supplied {
		var selected *bool
		if json.Unmarshal(raw, &selected) != nil || selected == nil {
			return "", errors.New("须用原复选框选择")
		}
		adopted = *selected
	}
	if adopted {
		return "CONFIRM", nil
	}
	return "DISMISS", nil
}

// workflowSingleDecision reports a lone decision that keeps its own card.
func workflowSingleDecision(pending []workflowPendingDecision) bool {
	return len(pending) == 1 && pending[0].review == nil
}

func workflowDecisionNote(pending []workflowPendingDecision) string {
	if workflowSingleDecision(pending) {
		return "reason"
	}
	return "note"
}

func workflowDecisionField(pending []workflowPendingDecision, index int) string {
	switch {
	case pending[index].review != nil:
		return workflowReviewField(index)
	case workflowSingleDecision(pending):
		return "choice"
	}
	return fmt.Sprintf("decision-%06d-choice", index+1)
}

func workflowFormTargets(ask app.PendingAskFace, option workflow.AskOptionID) []string {
	targets := ask.Targets[option]
	if len(targets) < 2 {
		return nil
	}
	return targets
}

func workflowFormValidation(ask app.PendingAskFace, field, choice string, values map[string]json.RawMessage) (*app.ValidationControlInput, error) {
	var targets []string
	for _, option := range ask.Options {
		for index, target := range workflowFormTargets(ask, option.ID) {
			key := workflowTargetField(field, option.ID, index)
			value, supplied := values[key]
			if !supplied {
				continue
			}
			delete(values, key)
			var selected bool
			if json.Unmarshal(value, &selected) != nil {
				return nil, fmt.Errorf("请用复选框选择检查项")
			}
			if selected {
				if string(option.ID) != choice {
					return nil, fmt.Errorf("勾选的检查项属于「%s」", option.Label)
				}
				targets = append(targets, target)
			}
		}
	}
	if len(targets) == 0 {
		option := workflow.AskOptionID(choice)
		if _, ok := option.DefaultTargets(ask.Targets[option]); !ok {
			return nil, fmt.Errorf("请勾选对应的检查项")
		}
		return nil, nil
	}
	return &app.ValidationControlInput{Obligations: targets}, nil
}

func workflowTargetField(choice string, option workflow.AskOptionID, index int) string {
	return fmt.Sprintf("%s-%s-%06d", choice, option, index+1)
}

func workflowReviewField(index int) string { return fmt.Sprintf("adopt-%06d", index+1) }
