package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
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
	return streams.nativeSource != nil && streams.nativeSource.Transport == "codex-code-mode"
}

func callWorkflowHostConfirmation(streams IO, ctx context.Context, tool string, arguments map[string]any) error {
	if workflowCodeModeConfirmation(streams) {
		return &workflowHostConfirmation{Tool: tool, Arguments: arguments}
	}
	_, err := streams.nativeControl(ctx, arguments)
	return err
}

// Requirement material decisions retain their original preview and current Ask.
// The requesting connection carries the actual native choice or terminal input.
func confirmWorkflowPendingAsk(streams IO, f *facade.Facade, root string, run facade.Run) (changed bool, err error) {
	if len(run.PendingAsks) == 0 {
		return false, nil
	}
	ask := run.PendingAsks[0]
	if ask.Control == protocol.ControlReviewFindingDecision {
		return confirmWorkflowReviewFindings(streams, f, run)
	}
	conversation, err := workflowAskAwaitsConversation(f, run, ask)
	if err != nil {
		return false, err
	}
	if conversation {
		if pending := run.PendingRequirementAsk; pending != nil && pending.RequestID == ask.RequestID && pending.Package != nil {
			_, _, err := workflowPendingRequirementFeedback(streams, f, root, run)
			return false, err
		}
		return false, nil
	}
	streams, finish, err := workflowTerminalInteraction(streams)
	if err != nil {
		return false, err
	}
	defer func() { finish(err) }()
	configuration, err := facade.StartConfiguration(root, run.Configuration.Name)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(configuration.Configuration, run.Configuration.Configuration) {
		return false, fmt.Errorf("保存配置与已展示流程不一致，本次决定未提交；请查看当前流程后再确认")
	}
	userRequested, err := f.PendingUserControlRequest(ask.RequestID)
	if err != nil {
		return false, err
	}
	if !userRequested {
		return false, nil
	}
	if streams.nativeForm == nil {
		if _, err := terminalControlInput(streams); err != nil {
			return false, nil
		}
	}
	input := facade.ControlInput{Ask: 1}
	selected := false
	if pending := run.PendingRequirementAsk; streams.nativeForm != nil && pending != nil && pending.RequestID == ask.RequestID {
		if workflowReviewRequirementPackage(run, pending.Package) {
			input, selected, err = readWorkflowRequirementEvidence(streams, f, root, run, ask)
		} else {
			_, _, err = workflowPendingRequirementFeedback(streams, f, root, run)
		}
		if err != nil {
			return false, err
		}
	}
	if !selected {
		input, err = readWorkflowControlChoice(streams, run, ask)
		if err != nil {
			return false, err
		}
	}
	current, err := f.Show()
	if err != nil {
		return false, err
	}
	configuration, err = facade.StartConfiguration(root, run.Configuration.Name)
	if err != nil {
		return false, err
	}
	if current.Revision != run.Revision || !reflect.DeepEqual(configuration.Configuration, run.Configuration.Configuration) {
		return false, fmt.Errorf("确认期间流程已变化，本次决定未提交；请查看更新后的内容再重试")
	}
	input.UserInput, err = workflowNativeUserInput(streams)
	if err != nil {
		return false, err
	}
	candidate, err := f.PrepareControl(input)
	if err != nil {
		return false, err
	}
	if candidate.Run.Revision != run.Revision || !reflect.DeepEqual(candidate.Run.Configuration, run.Configuration) || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != ask.RequestID {
		return false, fmt.Errorf("待办已变化，本次决定未提交；请重新查看当前待办")
	}
	protected, err := f.UserControlRequired(candidate)
	if err != nil {
		return false, err
	}
	confirm := func(any) error {
		if err := workflowInteractionContextError(streams); err != nil {
			return err
		}
		current, err := f.Show()
		if err != nil {
			return err
		}
		configuration, err := facade.StartConfiguration(root, candidate.Run.Configuration.Name)
		if err != nil {
			return err
		}
		if current.Revision != candidate.Run.Revision || !reflect.DeepEqual(configuration.Configuration, candidate.Run.Configuration.Configuration) {
			return fmt.Errorf("确认期间流程或保存配置已变化，本次决定未提交；请查看更新后的内容再重试")
		}
		return workflowInteractionContextError(streams)
	}
	if protected {
		_, _, err = f.SubmitUserControl(candidate, confirm)
	} else {
		candidate.Confirmation = string(streams.confirmationChannel)
		_, _, err = f.SubmitControl(candidate, confirm)
	}
	if err == nil && streams.userReply != nil && streams.userReply.Choice != "" {
		recordWorkflowUserReply(streams, candidate, streams.userReply.Choice, streams.userReply.Reason)
	}
	return err == nil, err
}

// An Ask has no chosen effect yet. Conversation submission classifies the exact
// candidate; a bound requirement package can already carry its full effects.
func workflowAskAwaitsConversation(f *facade.Facade, run facade.Run, ask facade.PendingAskFace) (bool, error) {
	switch ask.Control {
	case protocol.ControlReviewFindingDecision:
		return false, nil
	case protocol.ControlRequestRequirementChange:
		pending := run.PendingRequirementAsk
		if pending == nil || pending.RequestID != ask.RequestID || pending.Package == nil {
			return true, nil
		}
		return f.RequirementConversationEligible(ask.RequestID)
	default:
		return true, nil
	}
}

func workflowPendingRequirementFeedback(streams IO, f *facade.Facade, root string, run facade.Run) (facade.ControlCandidate, bool, error) {
	preview, err := f.PendingRequirementPreview()
	missing := false
	if err != nil {
		var unavailable *facade.RequirementEvidenceUnavailable
		if !errors.As(err, &unavailable) {
			return preview, false, err
		}
		preview = facade.ControlCandidate{Root: root, Run: unavailable.Run, Intake: &unavailable.Confirmed}
		missing = true
	}
	if preview.Run.Revision != run.Revision {
		return preview, missing, fmt.Errorf("展示前流程已变化，请重新读取当前已确认材料")
	}
	return preview, missing, requireWorkflowControlFeedback(streams, preview, missing)
}

func readWorkflowRequirementEvidence(streams IO, f *facade.Facade, root string, run facade.Run, ask facade.PendingAskFace) (facade.ControlInput, bool, error) {
	preview, missing, err := workflowPendingRequirementFeedback(streams, f, root, run)
	if err != nil {
		return facade.ControlInput{}, false, err
	}
	if missing {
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
		form := harness.Form{ChoiceText: &harness.FormChoiceText{Choice: "action", Text: "reason"}, Message: "恢复修订材料", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"action": map[string]any{"type": "string", "title": "本次操作", "enum": choices, "enumNames": labels},
			"file":   map[string]any{"type": "string", "title": "原来保存的候选文件", "description": "选择恢复时必填，请填写原文件路径；提供文件不代表批准修订。"},
			"reason": map[string]any{"type": "string", "title": "保留原需求的理由", "description": "选择保留原需求时必填；只恢复证据时可留空。"},
		}, "required": []string{"action"}}}
		candidate := facade.ControlCandidate{Root: root, Run: run, Event: protocol.Event{Decide: &protocol.DecidePayload{Request: protocol.RequestID(ask.RequestID)}}}
		if err := workflowInteractionConfirmation(streams, streams.nativeForm)(&form); err != nil {
			return facade.ControlInput{}, false, fmt.Errorf("材料恢复操作未提交；待办仍保留，可修改后重试：%w", errors.Join(err, captureWorkflowFormResponse(streams, candidate, &form)))
		}
		if err := captureWorkflowFormResponse(streams, candidate, &form); err != nil {
			return facade.ControlInput{}, false, err
		}
		var answer struct {
			Action string `json:"action"`
			File   string `json:"file"`
			Reason string `json:"reason"`
		}
		if err := harness.StrictDecode(form.Content, &answer); err != nil {
			return facade.ControlInput{}, false, err
		}
		if !slices.Contains(choices, answer.Action) {
			return facade.ControlInput{}, false, fmt.Errorf("材料恢复操作未提交：请选择本次表单实际提供的操作")
		}
		if answer.Action == "abort" {
			if strings.TrimSpace(answer.Reason) == "" {
				return facade.ControlInput{}, false, form.Reject("保留原需求的决定未提交：请填写理由后重试")
			}
			if streams.userReply != nil {
				streams.userReply.Choice, streams.userReply.Reason = answer.Action, answer.Reason
			}
			return facade.ControlInput{Ask: 1, Choice: answer.Action, Reason: answer.Reason}, true, nil
		}
		if strings.TrimSpace(answer.File) == "" {
			return facade.ControlInput{}, false, fmt.Errorf("材料证据尚未恢复：请提供原来保存的候选文件路径后重试")
		}
		var original facade.ControlCandidate
		if err := readJSONFileInto(answer.File, &original); err != nil {
			return facade.ControlInput{}, false, err
		}
		if _, recorded, err := f.RecordedControl(original); err != nil {
			return facade.ControlInput{}, false, err
		} else if !recorded {
			return facade.ControlInput{}, false, fmt.Errorf("该候选文件不属于原来已接纳的请求，材料证据未恢复；请检查文件路径")
		}
		if _, _, err := f.SubmitControl(original); err != nil {
			return facade.ControlInput{}, false, err
		}
		preview, err = f.PendingRequirementPreview()
		if err != nil {
			return facade.ControlInput{}, false, err
		}
	}
	if preview.Run.Revision != run.Revision {
		return facade.ControlInput{}, false, fmt.Errorf("待决定材料已变化；请先阅读当前原材料，再重新选择")
	}
	return facade.ControlInput{}, false, requireWorkflowControlFeedback(streams, preview, false)
}

func workflowHostRunPosition(root string, master facade.Run) (string, int, error) {
	for master.MasterRunID != "" {
		owner, _, err := openEngineIfPresent(root, master.MasterRunID)
		if err != nil {
			return "", 0, err
		}
		master, err = owner.Show()
		if err != nil {
			return "", 0, err
		}
	}
	var choices bytes.Buffer
	selected := ""
	_, done, err := selectWorkflowRun(root, &selected, 0, &choices)
	if err != nil {
		return "", 0, err
	}
	position := 1
	if done {
		if selected != master.RunID {
			return "", 0, fmt.Errorf("原流程已不在当前可选择范围，请重新查看流程列表")
		}
	} else {
		var projection struct {
			Runs []struct {
				RunID string `json:"runId"`
				Run   int    `json:"run"`
			} `json:"runs"`
		}
		if err := json.Unmarshal(choices.Bytes(), &projection); err != nil {
			return "", 0, err
		}
		position = 0
		for _, choice := range projection.Runs {
			if choice.RunID == master.RunID {
				position = choice.Run
				break
			}
		}
		if position == 0 {
			return "", 0, fmt.Errorf("原流程已不在当前可选择范围，请重新查看流程列表")
		}
	}
	return master.RunID, position, nil
}

func workflowFullTestMessage(invocation facade.CheckInvocationFace) (string, error) {
	message := fmt.Sprintf("本次完整测试需要单独授权。\n\n- 命令：%s\n- 执行工具：%s\n- 完整参数：%q\n- 工作目录：%s", invocation.Command, invocation.Tool, invocation.Arguments, invocation.WorkingDirectory)
	keys := []string{}
	for key := range invocation.Environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		message += fmt.Sprintf("\n- %s=%q", key, invocation.Environment[key])
	}
	return message, nil
}

func relayWorkflowNativeInteractions(streams IO, root string, run facade.Run) (changed bool, err error) {
	streams, finish, err := workflowTerminalInteraction(streams)
	if err != nil {
		return false, err
	}
	defer func() { finish(err) }()
	var operation func(harness.NativeAnswerCandidate) (harness.NativeAnswerReceipt, error)
	if streams.nativeControl != nil || workflowCodeModeConfirmation(streams) {
		operation = func(candidate harness.NativeAnswerCandidate) (harness.NativeAnswerReceipt, error) {
			return executeWorkflowNativeAnswer(streams, root, run, candidate)
		}
	}
	return harness.RelayNativeInteractions(filepath.Join(root, facade.EngineNamespace, run.RunID), string(streams.confirmationChannel), workflowInteractionConfirmation(streams, streams.nativePermission), workflowNativeForm(streams), operation)
}

func executeWorkflowNativeAnswer(streams IO, root string, run facade.Run, candidate harness.NativeAnswerCandidate) (harness.NativeAnswerReceipt, error) {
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
		_, position, err := workflowHostRunPosition(root, run)
		if err != nil {
			return receipt, err
		}
		directory, err := harness.NativeAnswerPayloadDirectory(candidate)
		if err != nil {
			return receipt, err
		}
		directory = filepath.Join(directory, "decisions")
		payload, err := facade.SaveOriginalCandidate(directory, candidate)
		if err != nil {
			return receipt, err
		}
		paths, err := facade.OriginalPayloadPaths(directory)
		if err != nil {
			return receipt, err
		}
		message, err := harness.NativeAnswerConfirmationMessage(candidate)
		if err != nil {
			return receipt, err
		}
		callErr := callWorkflowHostConfirmation(streams, ctx, "confirm_native", map[string]any{"root": root, "run": position, "material": paths[payload-1], "summary": message})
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

func reviewedWorkflowTopology(run facade.Run) (facade.ControlInput, bool) {
	input := facade.ControlInput{Ask: 1}
	plan := run.Review.ReadinessProposal
	if plan == nil || strings.TrimSpace(plan.Reason) == "" || len(plan.Batches) == 0 {
		return input, false
	}
	owners := []string{}
	pointOwners := map[string][]string{}
	for _, batch := range plan.Batches {
		owner := batch.Owner
		if owner == "" {
			owner = "master-merge"
		}
		if owner != "master-merge" && !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
		for _, point := range batch.RequirementPoints {
			if !slices.Contains(pointOwners[point], owner) {
				pointOwners[point] = append(pointOwners[point], owner)
			}
		}
	}
	input.Reason = plan.Reason
	if len(owners) == 0 {
		input.Choice = "no-split"
		return input, true
	}
	if len(owners) < 2 || run.Validation == nil {
		return input, false
	}
	for _, requirement := range run.Validation.Document.Requirements {
		for _, ac := range requirement.AcceptanceConditions {
			assigned := pointOwners[ac.ID]
			if len(assigned) != 1 {
				return input, false
			}
			input.Owners = append(input.Owners, slices.Index(owners, assigned[0])+1)
		}
	}
	// Parallel is the protocol's textual explanation; batch dependencies remain
	// in the exact original DevelopmentPlan prepared by the facade.
	input.Choice, input.Parallel = "split", plan.Reason
	return input, true
}

func readWorkflowControlChoice(streams IO, run facade.Run, ask facade.PendingAskFace) (facade.ControlInput, error) {
	input := facade.ControlInput{Ask: 1}
	order := []string{"choice", "reason"}
	choices := []string{}
	labels := []string{}
	for _, option := range ask.Options {
		choices = append(choices, string(option.ID))
		labels = append(labels, option.Label)
	}
	if len(choices) == 0 {
		return input, fmt.Errorf("当前待办 %s 没有可选择的原选项", ask.Control)
	}
	optionalComment := ask.Control == protocol.ControlRequestRequirementChange && run.PendingRequirementAsk != nil && run.PendingRequirementAsk.RequestID == ask.RequestID && workflowReviewRequirementPackage(run, run.PendingRequirementAsk.Package)
	var reasons []string
	for _, option := range ask.Options {
		if workflowControlReasonRequired(ask, string(option.ID), optionalComment) {
			reasons = append(reasons, "「"+option.Label+"」")
		}
	}
	reasonDescription := "可留空。"
	if len(reasons) == len(choices) {
		reasonDescription = "本次操作必须说明理由。"
	} else if len(reasons) != 0 {
		reasonDescription = "选择" + strings.Join(reasons, "、") + "时必填；其他选择可留空。"
	}
	properties := map[string]any{
		"choice": map[string]any{"type": "string", "title": "本次操作", "enum": choices, "enumNames": labels},
		"reason": map[string]any{"type": "string", "title": "补充说明", "description": reasonDescription},
	}
	preview := run
	preview.PendingAsks = []facade.PendingAskFace{ask}
	message := workflowControlTitle(ask.Control)
	if streams.nativeForm == nil {
		message = workflowControlDecisionText(facade.ControlCandidate{Run: preview}) + "\n\n" + workflowControlQuestion(ask)
	}
	form := harness.Form{ChoiceText: &harness.FormChoiceText{Choice: "choice", Text: "reason"}, Message: message, RequestedSchema: map[string]any{"type": "object", "properties": properties, "required": []string{"choice"}}}
	candidate := facade.ControlCandidate{Run: run, Event: protocol.Event{Decide: &protocol.DecidePayload{Request: protocol.RequestID(ask.RequestID)}}}
	if streams.nativeForm != nil {
		if err := readWorkflowNativeControlForm(workflowInteractionConfirmation(streams, streams.nativeForm), &form, order); err != nil {
			return input, errors.Join(err, captureWorkflowFormResponse(streams, candidate, &form))
		}
	} else {
		if err := readTerminalWorkflowForm(streams, &form, order); err != nil {
			return input, err
		}
	}
	if err := captureWorkflowFormResponse(streams, candidate, &form); err != nil {
		return input, err
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(form.Content, &answer); err != nil {
		return input, err
	}
	for key := range answer {
		if _, ok := properties[key]; !ok {
			return input, fmt.Errorf("本次响应含表单未提供的字段 %q，决定未提交", key)
		}
	}
	read := func(key string, target any) error {
		if len(answer[key]) == 0 {
			return nil
		}
		return json.Unmarshal(answer[key], target)
	}
	if err := read("choice", &input.Choice); err != nil {
		return input, err
	}
	if err := read("reason", &input.Reason); err != nil {
		return input, err
	}
	if !slices.Contains(choices, input.Choice) {
		return input, fmt.Errorf("本次决定未提交：请选择实际提供的操作")
	}
	if workflowControlReasonRequired(ask, input.Choice, optionalComment) && strings.TrimSpace(input.Reason) == "" {
		return input, form.Reject("本次决定未提交：请在同一表单的补充说明中填写此操作需要的理由")
	}
	if optionalComment && input.Choice == "proceed" && strings.TrimSpace(input.Reason) == "" {
		input.Reason = facade.AcceptedReviewWithoutComment
	}
	return input, nil
}

func workflowControlReasonRequired(ask facade.PendingAskFace, choice string, optionalComment bool) bool {
	return ask.Control == protocol.ControlRequestRequirementChange && (choice != "proceed" || !optionalComment)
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
	defer func() { finish(err) }()
	return readWorkflowTerminalFields(streams, reader, form, order)
}

func readWorkflowTerminalFields(streams IO, reader *workflowTerminal, form *harness.Form, order []string) error {
	var err error
	answer := map[string]any{}
	if _, err := fmt.Fprintln(streams.Stderr, form.Message); err != nil {
		return err
	}
	for _, key := range order {
		field := form.RequestedSchema["properties"].(map[string]any)[key].(map[string]any)
		title, _ := field["title"].(string)
		if title == "" {
			title = key
		}
		if _, err := fmt.Fprint(streams.Stderr, title); err != nil {
			return err
		}
		if description, _ := field["description"].(string); description != "" {
			if _, err := fmt.Fprint(streams.Stderr, " — ", description); err != nil {
				return err
			}
		}
		if choices, ok := field["enum"].([]string); ok {
			labels, _ := field["enumNames"].([]string)
			for position, choice := range choices {
				label := choice
				if position < len(labels) {
					label = labels[position]
				}
				if _, err := fmt.Fprintf(streams.Stderr, "\n%d. %s", position+1, label); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprint(streams.Stderr, "\n输入选项序号（留空取消）"); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprint(streams.Stderr, ": "); err != nil {
			return err
		}
		required := false
		switch fields := form.RequestedSchema["required"].(type) {
		case []string:
			required = slices.Contains(fields, key)
		case []any:
			for _, name := range fields {
				required = required || name == key
			}
		}
		choices, enumerated := field["enum"].([]string)
		var line string
		retry := false
		for {
			var readErr error
			line, readErr = readWorkflowTerminalLine(streams, reader)
			if readErr != nil && readErr != io.EOF {
				return readErr
			}
			line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			if readErr == io.EOF || retry && strings.TrimSpace(line) == "/cancel" {
				return errUserControlCancelled
			}
			if enumerated {
				line = strings.TrimSpace(line)
				if line == "" {
					if required {
						return errUserControlCancelled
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
				if _, err := fmt.Fprintf(streams.Stderr, "本次决定尚未提交。“%s”不能为空，请补填，或输入 /cancel 取消并保留原待办： ", title); err != nil {
					return err
				}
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
	return func(value any) error {
		form, ok := value.(*harness.Form)
		if !ok {
			return fmt.Errorf("当前输入缺少原表单，决定未提交")
		}
		order := []string{}
		for name := range form.RequestedSchema["properties"].(map[string]any) {
			order = append(order, name)
		}
		sort.Strings(order)
		return readTerminalWorkflowForm(streams, form, order)
	}
}
