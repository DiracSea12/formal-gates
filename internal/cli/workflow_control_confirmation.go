package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

// The controlling program carries only the exact original registered tool call.
// Approval and delivery remain facts of the original control and native owners.
type workflowHostConfirmation struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

func (pending *workflowHostConfirmation) Error() string {
	return "HOST_CONFIRMATION_REQUIRED: 本次操作尚未提交，请通过原工具取得对应的宿主权限"
}

func workflowCodeModeConfirmation(streams IO) bool {
	return streams.nativeSource != nil && host.CallSourceDeclaresControl(streams.nativeSource.Transport)
}

func callWorkflowHostConfirmation(streams IO, ctx context.Context, tool string, arguments map[string]any) error {
	if workflowCodeModeConfirmation(streams) {
		return &workflowHostConfirmation{Tool: tool, Arguments: arguments}
	}
	if streams.holdInteraction != nil {
		streams.holdInteraction()
	}
	_, err := streams.nativeControl(ctx, arguments)
	return err
}

func confirmWorkflowPendingAsk(streams IO, f *app.Application, offer app.PreparedControlDecision) (changed bool, err error) {
	preview := offer.Preview
	run := preview.Run
	streams.replyRoot = f.Root()
	if streams.nativeForm == nil && !interactiveTerminal(streams) {
		if offer.Control == workflow.ControlRequestRequirementChange {
			_, _, err := workflowPendingRequirementFeedback(streams, f, f.Root())
			return false, err
		}
		if streams.feedbackInChat() {
			return false, requireWorkflowControlFeedback(streams, preview, false)
		}
		return false, nil
	}
	if streams.userReply == nil {
		streams.userReply = &workflowUserReply{}
	}
	streams, finish, err := workflowTerminalInteraction(streams)
	if err != nil {
		return false, err
	}
	defer func() { finish(err) }()
	ask := run.PendingAsks[preview.Input.Ask-1]
	var input app.ControlInput
	var form *harness.Form
	if offer.Control == workflow.ControlRequestRequirementChange {
		selected := false
		if workflowReviewRequirementPackage(run, run.PendingRequirementAsk.Package) {
			input, selected, err = readWorkflowRequirementEvidence(streams, f, f.Root(), run, ask)
		} else {
			_, _, err = workflowPendingRequirementFeedback(streams, f, f.Root())
		}
		if err != nil {
			return false, err
		}
		if !selected {
			input, err = readWorkflowControlChoice(streams, run, ask)
		}
	} else {
		accept, keep, binary := workflowAskConfirmation(ask)
		if !binary || offer.Control == workflow.ControlValidation && preview.Input.Choice == "" {
			acceptance, _, _, err := confirmPreparedWorkflowDecisions(streams, f, f.Root(), run, nil, []app.PreparedControlDecision{offer})
			return acceptance.EventID != "", err
		}
		if err := requireWorkflowControlFeedback(streams, preview, false); err != nil {
			return false, err
		}
		input, form, err = readWorkflowControlAnswer(streams, preview, accept, keep)
	}
	interactionErr := err
	if err != nil && input.Choice == "" {
		if form != nil {
			err = errors.Join(err, captureWorkflowFormResponse(streams, preview, form, err))
		}
		return false, err
	}
	response := streams
	if form != nil {
		response.userReply = &workflowUserReply{Choice: form.Action, Reason: input.Reason, Action: form.Action}
	}
	input.Ask = preview.Input.Ask
	input.UserInput, err = workflowNativeUserInput(response)
	if err != nil {
		return false, err
	}
	if form != nil && input.UserInput != nil {
		input.UserInput.ContentDigest = definition.Digest(workflowFormReplyContent(form))
	}
	candidate, err := f.PrepareControlDecisions(run, []app.ControlInput{input})
	if err != nil {
		if form != nil {
			err = errors.Join(err, captureWorkflowFormResponse(streams, preview, form, err))
		}
		return false, err
	}
	if form != nil {
		if err := captureWorkflowFormResponse(streams, candidate, form, err); err != nil {
			return false, err
		}
	}
	if interactionErr != nil {
		return false, interactionErr
	}
	protected, err := f.UserControlRequired(candidate)
	if err != nil {
		return false, recordRejectedWorkflowReply(streams, candidate, err)
	}
	confirm := func(any) error { return workflowInteractionContextError(streams) }
	caller, _ := workflowCaller(streams)
	if protected {
		_, _, err = f.SubmitUserControl(caller, candidate, confirm)
	} else {
		candidate.Confirmation = string(streams.confirmationChannel)
		_, _, err = f.SubmitControl(caller, candidate, confirm)
	}
	if err != nil {
		return false, recordRejectedWorkflowReply(streams, candidate, err)
	}
	if streams.userReply.Choice != "" {
		recordWorkflowUserReply(streams, candidate, streams.userReply.Choice, streams.userReply.Reason)
		if streams.nativeForm == nil {
			err = captureWorkflowUserReply(streams, candidate, *streams.userReply)
		}
	}
	return err == nil, err
}

func workflowPendingRequirementFeedback(streams IO, f *app.Application, root string) (app.ControlCandidate, bool, error) {
	preview, err := f.PendingRequirementPreview()
	missing := false
	if err != nil {
		var unavailable *app.RequirementEvidenceUnavailable
		if !errors.As(err, &unavailable) {
			return preview, false, err
		}
		preview = app.ControlCandidate{Root: root, Run: unavailable.Run, Intake: &unavailable.Confirmed}
		missing = true
	}
	return preview, missing, requireWorkflowControlFeedback(streams, preview, missing)
}

func readWorkflowRequirementEvidence(streams IO, f *app.Application, root string, run app.Run, ask app.PendingAskFace) (app.ControlInput, bool, error) {
	preview, missing, err := workflowPendingRequirementFeedback(streams, f, root)
	if err != nil {
		return app.ControlInput{}, false, err
	}
	if !missing {
		return app.ControlInput{}, false, nil
	}
	choices := []string{"restore"}
	for _, option := range ask.Options {
		if option.ID == "abort" {
			choices = append(choices, string(option.ID))
		}
	}
	labels := []string{"恢复原候选文件中的材料证据"}
	if len(choices) > 1 {
		labels = append(labels, "保留原来已确认的需求")
	}
	message, err := workflowControlPresentation(preview, true).card()
	if err != nil {
		return app.ControlInput{}, false, err
	}
	form := harness.Form{Questions: []harness.FormChoiceText{{Choice: "action", Text: "reason"}}, Message: message, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
		"action": map[string]any{"type": "string", "title": "本次操作", "enum": choices, "enumNames": labels},
		"file":   map[string]any{"type": "string", "title": "原候选文件路径（选择恢复时必填）"},
		"reason": harness.ConfirmationNoteField(),
	}, "required": []string{"action"}}}
	candidate := app.ControlCandidate{Root: root, Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID)}}}
	if err := workflowInteractionConfirmation(streams, streams.nativeForm)(&form); err != nil {
		return app.ControlInput{}, false, fmt.Errorf("材料恢复操作未提交；待办仍保留，可修改后重试：%w", errors.Join(err, captureWorkflowFormResponse(streams, candidate, &form, err)))
	}
	if err := captureWorkflowFormResponse(streams, candidate, &form, err); err != nil {
		return app.ControlInput{}, false, err
	}
	var answer struct {
		Action string `json:"action"`
		File   string `json:"file"`
		Reason string `json:"reason"`
	}
	if err := harness.StrictDecode(form.Content, &answer); err != nil {
		return app.ControlInput{}, false, err
	}
	if !slices.Contains(choices, answer.Action) {
		return app.ControlInput{}, false, fmt.Errorf("材料恢复操作未提交：请选择本次表单实际提供的操作")
	}
	if answer.Action == "abort" {
		if streams.userReply != nil {
			streams.userReply.Choice, streams.userReply.Reason = answer.Action, answer.Reason
		}
		return app.ControlInput{Ask: 1, Choice: answer.Action, Reason: answer.Reason}, true, nil
	}
	if strings.TrimSpace(answer.File) == "" {
		return app.ControlInput{}, false, fmt.Errorf("材料证据尚未恢复：请提供原来保存的候选文件路径后重试")
	}
	var original app.ControlCandidate
	if err := readJSONFileInto(answer.File, &original); err != nil {
		return app.ControlInput{}, false, err
	}
	if _, recorded, err := f.RecordedControl(original); err != nil {
		return app.ControlInput{}, false, err
	} else if !recorded {
		return app.ControlInput{}, false, fmt.Errorf("该候选文件不属于原来已接纳的请求，材料证据未恢复；请检查文件路径")
	}
	caller, _ := workflowCaller(streams)
	if _, _, err := f.SubmitControl(caller, original, nil); err != nil {
		return app.ControlInput{}, false, err
	}
	preview, err = f.PendingRequirementPreview()
	if err != nil {
		return app.ControlInput{}, false, err
	}
	// The restored evidence is presented before the user decides on it.
	return app.ControlInput{}, false, requireWorkflowControlFeedback(streams, preview, false)
}

func (streams IO) workflowHostRunPosition(root string, master app.Run) (string, int, error) {
	for master.MasterRunID != "" {
		owner, _, err := streams.openEngineIfPresent(root, master.MasterRunID)
		if err != nil {
			return "", 0, err
		}
		master, err = owner.Show()
		if err != nil {
			return "", 0, err
		}
	}
	runs, err := streams.workflowRunChoices(root, "")
	if err != nil {
		return "", 0, err
	}
	for index, run := range runs {
		if run.id == master.RunID {
			return master.RunID, index + 1, nil
		}
	}
	return "", 0, fmt.Errorf("原流程已不在当前可选择范围，请重新查看流程列表")
}

func relayWorkflowNativeInteractions(streams IO, root string, run app.Run) (changed bool, err error) {
	var operation func(harness.NativeAnswerCandidate) (harness.NativeAnswerReceipt, error)
	if streams.nativeControl != nil || workflowCodeModeConfirmation(streams) {
		operation = func(candidate harness.NativeAnswerCandidate) (harness.NativeAnswerReceipt, error) {
			return executeWorkflowNativeAnswer(streams, root, run, candidate)
		}
	}
	source := string(streams.confirmationChannel)
	var form func(any) error
	channel, caller := streams.decisionChannel()
	if channel == app.DecisionTerminal {
		form = workflowNativeForm(streams)
		if source == "" && operation == nil {
			source = harness.TerminalConfirmationSource
			form = workflowInteractionConfirmation(streams, form)
		}
	} else {
		form = func(value any) error {
			question := value.(*harness.Form)
			item := workflowNativeQuestion(run, question)
			if channel == app.DecisionConversation {
				return workflowFormUnavailable(streams, "执行者的提问仍待回答。请用户在支持表单的主会话中继续推进流程并亲自作答。", item)
			}
			if err := requireWorkflowConfirmation(streams, workflowInlineRun{root, run.RunID}, workflowConfirmationValues(run), []workflowConfirmationItem{item}); err != nil {
				return err
			}
			question.OnAnswerQueued = func() error {
				recordWorkflowInlineAdmission(streams, run.RunID)
				return saveWorkflowWorkerReply(streams, root, run, question)
			}
			return question.OpenShort("题面与选项说明见对话，请在此作答。", workflowNativeForm(streams))
		}
	}
	changed, err = harness.RelayNativeInteractions(filepath.Join(root, app.EngineNamespace, run.RunID), source, workflowInteractionConfirmation(streams, workflowNativePermission(streams)), form, operation, caller)
	if errors.Is(err, harness.ErrNativeFormDismissed) {
		err = nil
	}
	return changed, err
}

func workflowNativeQuestion(run app.Run, form *harness.Form) workflowConfirmationItem {
	directory, origin := filepath.Base(proofcodec.NativeInputExecutionDirectory(form.RequestMaterial)), "执行者"
	for task, attempt := range run.Attempts {
		if execution, ok := attempt.CurrentExecution(); ok && filepath.Base(execution.Directory) == directory {
			origin = "「" + run.DutyNames[task] + "」"
			break
		}
	}
	if run.SliceID != "" {
		origin = "分片「" + run.SliceID + "」的" + origin
	}
	lines := []string{"提问来源：" + origin, workflowFormHeading(form)}
	for _, key := range workflowFormOrder(form) {
		field := form.RequestedSchema["properties"].(map[string]any)[key].(map[string]any)
		_, text, _ := workflowFormField(key, field)
		lines = append(lines, text)
	}
	body, _ := json.Marshal(form)
	return workflowConfirmationItem{
		source: map[string]string{
			"kind":        "native-form",
			"runId":       run.RunID,
			"material":    form.RequestMaterial,
			"reopenCount": strconv.Itoa(form.ReopenCount),
			"formDigest":  definition.Digest(body),
		},
		problem: strings.Join(lines, "\n"),
	}
}

func executeWorkflowNativeAnswer(streams IO, root string, run app.Run, candidate harness.NativeAnswerCandidate) (harness.NativeAnswerReceipt, error) {
	receipt, recorded, err := harness.RecordedNativeAnswer(candidate)
	if err != nil || recorded {
		return receipt, err
	}
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if receipt.Status != "awaiting-delivery" {
		if err := workflowInteractionContextError(streams); err != nil {
			return receipt, err
		}
		if !harness.NativeJobAlive(candidate.Directory) {
			return receipt, fmt.Errorf("original native invocation is no longer active")
		}
		_, position, err := streams.workflowHostRunPosition(root, run)
		if err != nil {
			return receipt, err
		}
		material, err := saveNativePermissionDecision(candidate)
		if err != nil {
			return receipt, err
		}
		message := harness.NativeAnswerConfirmationMessage(candidate)
		callErr := callWorkflowHostConfirmation(streams, ctx, "confirm_native", map[string]any{"root": root, "run": position, "material": material, "summary": message})
		receipt, recorded, err = harness.RecordedNativeAnswer(candidate)
		if err != nil || recorded {
			return receipt, err
		}
		if callErr != nil {
			return receipt, callErr
		}
		if receipt.Status != "awaiting-delivery" {
			return receipt, fmt.Errorf("NATIVE_ANSWER_UNACCEPTED: the host did not submit the original native answer")
		}
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		receipt, recorded, err = harness.RecordedNativeAnswer(candidate)
		if err != nil || recorded {
			return receipt, err
		}
		if !harness.NativeJobAlive(candidate.Directory) {
			return receipt, fmt.Errorf("original native invocation stopped before its exact answer receipt was available")
		}
		select {
		case <-ctx.Done():
			return receipt, ctx.Err()
		case <-ticker.C:
		}
	}
}

func readWorkflowControlChoice(streams IO, run app.Run, ask app.PendingAskFace) (app.ControlInput, error) {
	candidate := app.ControlCandidate{Root: streams.replyRoot, Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID)}}}
	if run.PendingRequirementAsk == nil || run.PendingRequirementAsk.RequestID != ask.RequestID {
		if err := requireWorkflowControlFeedback(streams, candidate, false); err != nil {
			return app.ControlInput{}, err
		}
	}
	input := app.ControlInput{Ask: 1}
	if accept, keep, binary := workflowAskConfirmation(ask); binary {
		return readWorkflowControlConfirmation(streams, run, ask, accept, keep)
	}
	form, order, err := workflowDecisionForm([]workflowPendingDecision{{preview: candidate, presentation: workflowControlPresentation(candidate, false), options: ask.Options}})
	if err != nil {
		return input, err
	}
	if streams.nativeForm != nil {
		if err := readWorkflowNativeControlForm(workflowInteractionConfirmation(streams, streams.nativeForm), &form, order); err != nil {
			return input, errors.Join(err, captureWorkflowFormResponse(streams, candidate, &form, err))
		}
	} else {
		if err := readTerminalWorkflowForm(streams, &form, order); err != nil {
			return input, err
		}
	}
	if err := captureWorkflowFormResponse(streams, candidate, &form, err); err != nil {
		return input, err
	}
	// Both readers validate the fields and offered choice.
	var answer struct {
		Choice string `json:"choice"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(form.Content, &answer); err != nil {
		return input, err
	}
	input.Choice, input.Reason = answer.Choice, answer.Reason
	return input, nil
}

// workflowAskConfirmation splits an Ask that offers one decision into the
// option its acceptance submits and the keep-current option its decline
// submits, if any. Asks offering other choices keep their option field.
func workflowAskConfirmation(ask app.PendingAskFace) (accept, keep *workflow.AskOption, binary bool) {
	keepID := workflow.AskOptionID("decline")
	if ask.Control == workflow.ControlRequestRequirementChange {
		keepID = "abort"
	}
	for i := range ask.Options {
		switch {
		case ask.Options[i].ID == keepID:
			keep = &ask.Options[i]
		case accept == nil:
			accept = &ask.Options[i]
		default:
			return nil, nil, false
		}
	}
	return accept, keep, accept != nil
}

// readWorkflowControlConfirmation reads one decision from the original native
// form. Declining submits the keep-current option with
// the note as its reason; closing the window, or declining an Ask without
// one, submits nothing and the Ask stays pending.
func readWorkflowControlConfirmation(streams IO, run app.Run, ask app.PendingAskFace, accept, keep *workflow.AskOption) (app.ControlInput, error) {
	candidate := app.ControlCandidate{Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Choice: accept.ID}}}
	input, form, err := readWorkflowControlAnswer(streams, candidate, accept, keep)
	if form != nil {
		err = errors.Join(err, captureWorkflowFormResponse(streams, candidate, form, err))
	}
	return input, err
}

func readWorkflowControlAnswer(streams IO, candidate app.ControlCandidate, accept, keep *workflow.AskOption) (app.ControlInput, *harness.Form, error) {
	form, err := workflowControlForm(candidate)
	if err != nil {
		return app.ControlInput{}, nil, err
	}
	interactionErr := workflowNativeForm(streams)(form)
	answerErr := interactionErr
	interrupted := form.Action == "accept" && len(form.Content) != 0 && len(form.UnacceptedContent) == 0 &&
		(errors.Is(interactionErr, context.Canceled) || errors.Is(interactionErr, context.DeadlineExceeded))
	if interrupted {
		answerErr = nil
	}
	action, note, err := workflowConfirmationAnswer(form, answerErr)
	if err != nil {
		return app.ControlInput{}, form, fmt.Errorf("本次业务决定未提交；已填写的信息尚未落账，可修改后重试：%w", err)
	}
	var option *workflow.AskOption
	switch action {
	case "accept":
		option = accept
	case "decline":
		option = keep
	}
	if option == nil {
		return app.ControlInput{}, form, errors.New(workflowCancelledText)
	}
	if !interrupted {
		interactionErr = nil
	}
	return app.ControlInput{Ask: 1, Choice: string(option.ID), Reason: note}, form, interactionErr
}

// workflowConfirmationAnswer reads the logical decision of a confirmation form
// ("accept", "decline" or "cancel") with its note as entered; the note of a
// declined or cancelled form is kept when the host returns it. Any other
// failure never reached the user's decision.
func workflowConfirmationAnswer(form *harness.Form, err error) (action, reason string, _ error) {
	var note struct {
		Reason string `json:"reason"`
	}
	if form.Action == "decline" || form.Action == "cancel" {
		_ = json.Unmarshal(form.UnacceptedContent, &note)
		return form.Action, note.Reason, nil
	}
	if err != nil {
		return "", "", err
	}
	if err := harness.StrictDecode(form.Content, &note); err != nil {
		return "", "", err
	}
	return form.Action, note.Reason, nil
}

// All fields for one semantic decision share the original native form.
func readWorkflowNativeControlForm(native func(any) error, form *harness.Form, order []string) (err error) {
	properties := form.RequestedSchema["properties"].(map[string]any)
	requiredFields, declared := form.RequestedSchema["required"].([]string)
	if !declared {
		requiredFields = order
	}
	if err := native(form); err != nil {
		return fmt.Errorf("本次业务决定未提交；已填写的信息尚未落账，可修改后重试：%w", err)
	}
	defer func() {
		if err != nil && len(form.RawContent) != 0 {
			err = form.Reject(err.Error())
		}
	}()
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(form.Content, &answer); err != nil {
		return err
	}
	for name := range answer {
		if _, offered := properties[name]; !offered {
			return fmt.Errorf("本次响应含表单未提供的字段 %q，决定未提交", name)
		}
	}
	for _, name := range order {
		field := properties[name].(map[string]any)
		title, _ := field["title"].(string)
		if !slices.Contains(requiredFields, name) && len(answer[name]) == 0 {
			continue
		}
		switch field["type"] {
		case "string":
			var text string
			if err := json.Unmarshal(answer[name], &text); err != nil {
				return fmt.Errorf("本次决定未提交：请填写“%s”：%w", title, err)
			}
			if strings.TrimSpace(text) == "" && slices.Contains(requiredFields, name) {
				return fmt.Errorf("本次决定未提交：“%s”不能为空，请补填或取消后重试", title)
			}
			if choices, ok := field["enum"].([]string); ok && text != "" && !slices.Contains(choices, text) {
				return fmt.Errorf("本次决定未提交：请为“%s”选择本页实际提供的选项", title)
			}
		case "boolean":
			var selected *bool
			if err := json.Unmarshal(answer[name], &selected); err != nil {
				return fmt.Errorf("本次决定未提交：请明确选择“%s”是否纳入：%w", title, err)
			}
			if selected == nil {
				return fmt.Errorf("本次决定未提交：请明确选择“%s”是否纳入", title)
			}
		}
	}
	return nil
}

func readTerminalWorkflowForm(streams IO, form *harness.Form, order []string) (err error) {
	reader, finish, err := workflowTerminalReader(streams)
	if err != nil {
		return fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: 当前交互入口暂不可用，本次决定未提交；原待办保留，恢复当前宿主的交互能力后可重试：%w", err)
	}
	defer func() {
		finish(err)
	}()

	return readWorkflowTerminalFields(streams, reader, form, order)
}

func workflowFormOrder(form *harness.Form) []string {
	return slices.Sorted(maps.Keys(form.RequestedSchema["properties"].(map[string]any)))
}

func workflowFormHeading(form *harness.Form) string {
	heading := form.Message
	if title, _ := form.RequestedSchema["title"].(string); title != "" && title != heading {
		heading = title + "\n" + heading
	}
	if description, _ := form.RequestedSchema["description"].(string); description != "" {
		heading += "\n" + description
	}
	return heading
}

func workflowFormField(key string, field map[string]any) (title, text string, choices []string) {
	title, _ = field["title"].(string)
	if title == "" {
		title = key
	}
	text = title
	if description, _ := field["description"].(string); description != "" {
		text += " — " + description
	}
	lines := []string{text}
	options := harness.FormOptions(field)
	if _, offered := field["default"].(bool); offered {
		options = []any{map[string]any{"value": true, "label": "勾选"}, map[string]any{"value": false, "label": "不勾选"}}
	}
	for position, option := range options {
		choice := option.(map[string]any)
		choices = append(choices, fmt.Sprint(choice["value"]))
		label := fmt.Sprintf("%d. %v", position+1, choice["label"])
		if choice["value"] == field["default"] {
			label += "（默认）"
		}
		if description, _ := choice["description"].(string); description != "" {
			label += " — " + description
		}
		lines = append(lines, label)
	}
	return title, strings.Join(lines, "\n"), choices
}

// workflowNoteField is the optional note of a decision. The user also states
// there what to change in the development plan or the requirement when the
// question offers that.
func workflowNoteField(decidesPlan, offersRevision bool) map[string]any {
	field := harness.ConfirmationNoteField()
	var changes string
	if offersRevision {
		changes += "选修订需求时，在这里写要改什么。"
	}
	if decidesPlan {
		changes += "对计划有异议也写在这里，如：保留两步，先做共用规则。"
	}
	if changes != "" {
		field["description"] = "可留空。" + changes + "其余内容只供参考，不改变所选结果。"
	}
	return field
}

func offersRequirementRevision(options []workflow.AskOption) bool {
	return slices.ContainsFunc(options, func(option workflow.AskOption) bool { return option.ID.RevisesRequirement() })
}

func readWorkflowTerminalNote(streams IO, reader *workflowTerminal, field map[string]any) (string, error) {
	_, prompt, _ := workflowFormField("reason", field)
	return readWorkflowTerminalLine(streams, reader, prompt+": ")
}

func readWorkflowTerminalFields(streams IO, reader *workflowTerminal, form *harness.Form, order []string) error {
	if form.IsConfirmation() {
		if _, err := fmt.Fprintln(streams.Stderr, form.Message, "\n1 接受 / 2 拒绝 / 0 取消"); err != nil {
			return err
		}
		line, err := readWorkflowTerminalLine(streams, reader, "请选择： ")
		if err != nil {
			return err
		}
		form.Action = map[string]string{"1": "accept", "2": "decline"}[strings.TrimSpace(line)]
		if form.Action == "" {
			form.Action = "cancel"
			return errUserControlCancelled
		}
		properties := form.RequestedSchema["properties"].(map[string]any)
		note, err := readWorkflowTerminalNote(streams, reader, properties["reason"].(map[string]any))
		if err != nil {
			return err
		}
		content, err := json.Marshal(map[string]string{"reason": strings.TrimSuffix(strings.TrimSuffix(note, "\n"), "\r")})
		if form.Action == "decline" {
			form.UnacceptedContent = content
		} else {
			form.Content = content
		}
		return err
	}
	var err error
	answer := map[string]any{}
	if _, err := fmt.Fprintln(streams.Stderr, workflowFormHeading(form)); err != nil {
		return err
	}
	for _, key := range order {
		field := form.RequestedSchema["properties"].(map[string]any)[key].(map[string]any)
		title, prompt, choices := workflowFormField(key, field)
		fields, _ := form.RequestedSchema["required"].([]string)
		decodedFields, _ := form.RequestedSchema["required"].([]any)
		required := slices.Contains(fields, key) || slices.Contains(decodedFields, any(key))
		normal := ""
		if value, offered := field["default"]; offered && len(choices) != 0 {
			normal = fmt.Sprint(value)
		}
		if len(choices) != 0 {
			if _, err := fmt.Fprintln(streams.Stderr, prompt); err != nil {
				return err
			}
			prompt = "输入选项序号（留空跳过）"
			if normal != "" {
				prompt = "输入选项序号（留空保持默认，/cancel 取消）"
			} else if required {
				prompt = "输入选项序号（留空取消）"
			}
		}
		prompt += ": "
		var line string
		retry := false
		for {
			var readErr error
			line, readErr = readWorkflowTerminalLine(streams, reader, prompt)
			if readErr != nil {
				return readErr
			}
			line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			trimmed := strings.TrimSpace(line)
			if (retry || normal != "") && trimmed == "/cancel" || required && len(choices) != 0 && normal == "" && trimmed == "" {
				form.Action = "cancel"
				return errUserControlCancelled
			}
			if len(choices) != 0 {
				line = trimmed
				if line == "" {
					if required {
						line = normal
					}
					break
				}
				if position, err := strconv.Atoi(line); err == nil && position > 0 && position <= len(choices) {
					line = choices[position-1]
				}
				if !slices.Contains(choices, line) {
					return fmt.Errorf("本次决定未提交：请为“%s”选择实际提供的选项后重试", title)
				}
			}
			if required && strings.TrimSpace(line) == "" {
				prompt = fmt.Sprintf("本次决定尚未提交。“%s”不能为空，请补填，或输入 /cancel 取消并保留原待办： ", title)
				retry = true
				continue
			}
			break
		}
		if !required && line == "" {
			continue
		}
		if field["type"] != "string" {
			line = strings.TrimSpace(line)
		}

		switch field["type"] {
		case "boolean":
			selected := false
			if line != "" {
				selected, err = strconv.ParseBool(line)
				if err != nil {
					return err
				}
			}
			answer[key] = selected
		case "integer", "number":
			var number json.Number
			if err := json.Unmarshal([]byte(line), &number); err != nil || field["type"] == "integer" && strings.ContainsAny(line, ".eE") {
				return fmt.Errorf("请输入 %s 类型的“%s”值", field["type"], title)
			}
			answer[key] = number
		case "string":
			answer[key] = line
		default:
			return fmt.Errorf("当前表单字段 %s 不支持类型 %v，本次输入未提交", title, field["type"])
		}
	}
	if err := workflowInteractionContextError(streams); err != nil {
		return err
	}
	form.Content, err = json.Marshal(answer)
	return err
}

func workflowNativeForm(streams IO) func(any) error {
	if streams.nativeForm != nil {
		return workflowInteractionConfirmation(streams, streams.nativeForm)
	}
	return func(value any) (err error) {
		form, ok := value.(*harness.Form)
		if !ok {
			return fmt.Errorf("当前输入缺少原表单，决定未提交")
		}
		current, finish, err := workflowTerminalInteraction(streams)
		if err != nil {
			return err
		}
		defer func() { finish(err) }()
		err = readTerminalWorkflowForm(current, form, workflowFormOrder(form))
		if !form.IsConfirmation() && form.Action == "cancel" && errors.Is(err, errUserControlCancelled) {
			return workflowInteractionContextError(streams)
		}
		return err
	}
}

func workflowNativePermission(streams IO) func(any) error {
	if streams.confirmationChannel == host.ConfirmationHostPermission {
		return nil
	}
	return streams.nativeForm
}
