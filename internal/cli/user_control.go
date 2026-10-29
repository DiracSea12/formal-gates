package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
)

var errUserControlCancelled = errors.New("USER_CONTROL_CANCELLED: 已取消本次输入，尚未提交本次决定")

type workflowControlFeedbackRequired struct {
	feedback string
	sources  []map[string]string
}

func (required *workflowControlFeedbackRequired) Error() string {
	return "HOST_FEEDBACK_REQUIRED: 请先在当前聊天说明本次问题和具体改法，再继续确认\n" + required.feedback
}

func workflowRequirementPackage(candidate facade.ControlCandidate) *protocol.RequirementDecisionPackage {
	if request := candidate.Event.Request; request != nil && request.Control == protocol.ControlRequestRequirementChange {
		return request.Package
	}
	if decision := candidate.Event.Decide; decision != nil {
		if pending := candidate.Run.PendingRequirementAsk; pending != nil && pending.RequestID == string(decision.Request) {
			return pending.Package
		}
	}
	return nil
}

func workflowReviewRequirementPackage(run facade.Run, pkg *protocol.RequirementDecisionPackage) bool {
	if pkg == nil || pkg.Source != protocol.RequirementSourceReviewFindingP1 && pkg.Source != protocol.RequirementSourceReviewFindingP2 {
		return false
	}
	for _, action := range run.Review.Actions {
		for _, candidate := range action.Candidates {
			if candidate.Excluded {
				continue
			}
			for _, finding := range candidate.Findings {
				if finding.Digest == pkg.FindingDigest && (finding.EffectiveDecision == "CONFIRM" || finding.EffectiveDecision == "RESEVERITIZE") {
					blocking := finding.Severity == "P0" || finding.Severity == "P1"
					return blocking == (pkg.Source == protocol.RequirementSourceReviewFindingP1)
				}
			}
		}
	}
	return false
}

func requireWorkflowControlFeedback(streams IO, candidate facade.ControlCandidate, recovery bool) error {
	if streams.nativeForm == nil && streams.nativeConfirmation == nil && !workflowCodeModeConfirmation(streams) {
		return nil
	}
	source := workflowControlFeedbackSource(candidate, recovery)
	if workflowPresentationContinues(streams, []map[string]string{source}, "control:"+workflowFeedbackSourceKey(source)) {
		return nil
	}
	return &workflowControlFeedbackRequired{feedback: workflowControlFeedbackText(candidate, recovery), sources: []map[string]string{source}}
}

func workflowUserControlConfirmation(streams IO, f *facade.Facade, candidate facade.ControlCandidate) (func(any) error, error) {
	material := workflowReviewRequirementPackage(candidate.Run, workflowRequirementPackage(candidate))
	decision := candidate.Event.Decide != nil && candidate.Event.Decide.Review == nil
	if streams.nativeForm == nil || !material && !decision {
		return terminalControlConfirmation(streams)
	}
	return workflowInteractionConfirmation(streams, func(value any) error {
		original, ok := value.(facade.ControlCandidate)
		if !ok {
			return fmt.Errorf("user control is missing its original candidate")
		}
		if err := requireWorkflowControlFeedback(streams, original, false); err != nil {
			return err
		}
		message := "需求修订"
		operation := "采用本次修订并继续"
		if original.Event.Decide != nil {
			for _, ask := range original.Run.PendingAsks {
				if ask.RequestID == string(original.Event.Decide.Request) {
					for _, option := range ask.Options {
						if option.ID == original.Event.Decide.Choice {
							operation = option.Label
						}
					}
				}
			}
			message = operation
		}
		form := harness.Form{ChoiceText: &harness.FormChoiceText{Choice: "choice", Text: "reason"}, Message: message, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"choice": workflowChoiceProperty("本次决定", []protocol.AskOption{{ID: "CONFIRM", Label: operation}, {ID: "CANCEL", Label: "取消本次确认"}}),
			"reason": map[string]any{"type": "string", "title": "补充说明", "description": "采用可留空；保留原需求时请说明理由。"},
		}, "required": []string{"choice"}}}
		if !material {
			form = harness.Form{Message: workflowControlFeedbackText(original, false), RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
				"choice": workflowChoiceProperty("本次决定", []protocol.AskOption{{ID: "confirm", Label: "确认"}, {ID: "cancel", Label: "取消"}}),
			}, "required": []string{"choice"}}}
		}
		if err := workflowUserFormResponse(streams, original, &form); err != nil {
			return fmt.Errorf("USER_CONTROL_REQUIRED: 本次材料确认未提交；可修改后重试，已接纳的先前决定仍保留：%w", err)
		}
		var answer struct {
			Choice string `json:"choice"`
			Reason string `json:"reason"`
		}
		if err := harness.StrictDecode(form.Content, &answer); err != nil {
			return fmt.Errorf("本次决定未提交：响应不符合表单，请重新选择：%w", err)
		}
		if material && answer.Choice != "CONFIRM" || !material && (form.Action != "accept" || answer.Choice != "confirm") {
			return fmt.Errorf("USER_CONTROL_REQUIRED: 已取消本次决定，当前待办保留；先前已接纳的决定不受影响")
		}
		current, err := f.PrepareControl(original.Input)
		if err != nil {
			return err
		}
		if err := workflowControlCandidateCurrent(original, current); err != nil {
			return err
		}
		if err := workflowUserConfigurationCurrent(original); err != nil {
			return err
		}
		if material && original.Event.Decide != nil && original.Event.Decide.Choice != "proceed" && strings.TrimSpace(answer.Reason) == "" {
			return form.Reject("本次决定未提交：保留原需求必须说明理由")
		}
		return nil
	}), nil
}

// The material request and its Ask retain distinct acceptances; a saved
// decision is accepted only for its own original candidate.
func submitWorkflowUserControl(streams IO, f *facade.Facade, original facade.ControlCandidate, confirm func(any) error) (acceptance protocol.Acceptance, run facade.Run, err error) {
	material := workflowReviewRequirementPackage(original.Run, workflowRequirementPackage(original))
	requestAccepted := false
	defer func() {
		if requestAccepted && err != nil {
			err = fmt.Errorf("修订请求已接纳，本次采用决定尚未提交；原待办保留：%w", err)
		}
	}()
	if _, recorded, err := f.RecordedControl(original); err != nil || recorded {
		if err != nil {
			return protocol.Acceptance{}, facade.Run{}, err
		}
		return f.SubmitUserControl(original, confirm)
	}
	if original.Event.Request != nil {
		acceptance, run, err = f.SubmitUserControl(original, confirm)
		requestAccepted = err == nil
	} else {
		// A saved decision describes the original operation. Its optional user
		// text is collected before preparing the event that carries that text.
		current, prepareErr := f.PrepareControl(original.Input)
		if prepareErr != nil {
			return acceptance, run, prepareErr
		}
		if current.Run.Revision != original.Run.Revision {
			return acceptance, run, fmt.Errorf("待决定材料已变化，本次决定未提交；请查看当前待办")
		}
		err = confirm(original)
		run = original.Run
	}
	if err != nil {
		return acceptance, run, err
	}
	if streams.userReply == nil || streams.userReply.Choice == "" {
		return acceptance, run, fmt.Errorf("本次材料决定缺少原生响应；已接纳的请求保留，请继续当前待办")
	}
	answer := *streams.userReply
	input := original.Input
	if original.Event.Request != nil {
		input = facade.ControlInput{Choice: "proceed"}
		for index, ask := range run.PendingAsks {
			if ask.RequestID == acceptance.RequestID && ask.Control == protocol.ControlRequestRequirementChange {
				input.Ask = index + 1
			}
		}
		if input.Ask == 0 {
			return acceptance, run, fmt.Errorf("已接纳修订请求，但对应原待办不可得；请查看当前流程后继续")
		}
	}
	if material {
		input.Reason = answer.Reason
	}
	input.UserInput, err = workflowNativeUserInput(streams)
	if err != nil {
		return acceptance, run, err
	}
	if material && strings.TrimSpace(input.Reason) == "" && input.Choice == "proceed" {
		input.Reason = facade.AcceptedReviewWithoutComment
	}
	decision, err := f.PrepareControl(input)
	if err != nil {
		return acceptance, run, err
	}
	if material {
		if decision.Run.Revision != run.Revision || !reflect.DeepEqual(workflowRequirementPackage(original), workflowRequirementPackage(decision)) {
			return acceptance, run, fmt.Errorf("修订请求已保留，但材料或待办已变化；请查看更新内容后重试")
		}
	} else if err := workflowControlCandidateCurrent(original, decision); err != nil {
		return acceptance, run, err
	}
	// The native response authorizes only this exact package and current Ask.
	// No nested submission occurs inside the request's confirmation callback.
	acceptance, run, err = f.SubmitUserControl(decision, func(any) error {
		if err := workflowUserConfigurationCurrent(original); err != nil {
			return err
		}
		return workflowInteractionContextError(streams)
	})
	if err == nil {
		recordWorkflowUserReply(streams, decision, answer.Choice, answer.Reason)
	}
	return acceptance, run, err
}

func workflowControlCandidateCurrent(original, current facade.ControlCandidate) error {
	expectedEvent, actualEvent := original.Event, current.Event
	if expectedEvent.Decide != nil && actualEvent.Decide != nil {
		expected, actual := *expectedEvent.Decide, *actualEvent.Decide
		expected.UserInput, actual.UserInput = nil, nil
		expectedEvent.Decide, actualEvent.Decide = &expected, &actual
	}
	expectedEvent.ID, actualEvent.ID = "comparison", "comparison"
	expected, err := expectedEvent.CanonicalBytes()
	if err != nil {
		return err
	}
	actual, err := actualEvent.CanonicalBytes()
	if err != nil {
		return err
	}
	if current.Run.Revision != original.Run.Revision || !reflect.DeepEqual(current.Run.Configuration, original.Run.Configuration) || !bytes.Equal(expected, actual) || !reflect.DeepEqual(current.Intake, original.Intake) || !reflect.DeepEqual(current.ReviewDelta, original.ReviewDelta) || !reflect.DeepEqual(current.Continuation, original.Continuation) || !reflect.DeepEqual(current.FullTestInvocation, original.FullTestInvocation) || !reflect.DeepEqual(current.Reset, original.Reset) || !reflect.DeepEqual(current.DevelopmentPlan, original.DevelopmentPlan) {
		return fmt.Errorf("确认期间原待办或材料已变化，本次决定未提交")
	}
	return nil
}

func workflowUserFormResponse(streams IO, original facade.ControlCandidate, form *harness.Form) error {
	err := workflowInteractionConfirmation(streams, streams.nativeForm)(form)
	if captureErr := captureWorkflowFormResponse(streams, original, form); captureErr != nil {
		return errors.Join(err, captureErr)
	}
	return err
}

func workflowUserConfigurationCurrent(original facade.ControlCandidate) error {
	configuration, err := facade.StartConfiguration(original.Root, original.Run.Configuration.Name)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(configuration.Configuration, original.Run.Configuration.Configuration) {
		return fmt.Errorf("保存配置在确认期间发生变化，本次决定未提交；请查看更新内容后重试")
	}
	return nil
}

func workflowInteractionContextError(streams IO) error {
	if streams.Context != nil && streams.Context.Err() != nil {
		return streams.Context.Err()
	}
	if streams.terminal != nil {
		return streams.terminal.ctx.Err()
	}
	return nil
}

func workflowInteractionConfirmation(streams IO, confirm func(any) error) func(any) error {
	if confirm == nil {
		return nil
	}
	return func(value any) error {
		if err := workflowInteractionContextError(streams); err != nil {
			return err
		}
		if err := confirm(value); err != nil {
			return err
		}
		return workflowInteractionContextError(streams)
	}
}

// terminalControlConfirmation is unavailable to piped commands and MCP calls.
// It reads a direct keyboard response instead of a host permission decision.
func terminalControlConfirmation(streams IO) (func(any) error, error) {
	if _, err := terminalControlInput(streams); err != nil {
		return nil, err
	}
	return func(value any) error {
		candidate, ok := value.(facade.ControlCandidate)
		if !ok {
			return fmt.Errorf("user control is missing its original candidate")
		}
		var preview strings.Builder
		if err := writeUserControlPreview(&preview, candidate); err != nil {
			return err
		}
		return confirmTerminalChoice(streams, preview.String())
	}, nil
}

func terminalControlInput(streams IO) (*os.File, error) {
	input, ok := streams.Stdin.(*os.File)
	if !ok || !userTerminal(input) || streams.confirmation != nil {
		return nil, fmt.Errorf("USER_CONTROL_REQUIRED: 请打开流程面板，或在交互式终端执行此命令；管道输入和宿主权限批准不能替代本次业务决定")
	}
	return input, nil
}

func confirmTerminalChoice(streams IO, preview string) (err error) {
	reader, finish, err := workflowTerminalReader(streams)
	if err != nil {
		return err
	}
	defer func() { finish(err) }()
	if _, err := fmt.Fprint(streams.Stderr, preview, "\n确认执行此操作？输入 yes 确认，其他输入取消： "); err != nil {
		return err
	}
	answer, err := readWorkflowTerminalLine(streams, reader)
	if err != nil && err != io.EOF {
		return err
	}
	if strings.TrimSpace(answer) != "yes" {
		return errUserControlCancelled
	}
	return workflowInteractionContextError(streams)
}

// A keyboard cancellation settles the same pending request with its existing
// keep-current option, so a reset or requirement barrier cannot remain active.
func cancelUserControl(f *facade.Facade, candidate facade.ControlCandidate) (protocol.Acceptance, facade.Run, error) {
	if candidate.Event.Decide == nil {
		return protocol.Acceptance{}, facade.Run{}, errUserControlCancelled
	}
	run, err := f.Show()
	if err != nil {
		return protocol.Acceptance{}, facade.Run{}, err
	}
	for index, ask := range run.PendingAsks {
		if ask.RequestID != string(candidate.Event.Decide.Request) {
			continue
		}
		choice := "decline"
		if ask.Control == protocol.ControlRequestRequirementChange {
			choice = "abort"
		}
		for _, option := range ask.Options {
			if string(option.ID) != choice {
				continue
			}
			decline, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: choice, Reason: "用户取消当前操作，保留原流程"})
			if err != nil {
				return protocol.Acceptance{}, facade.Run{}, err
			}
			return f.SubmitUserControl(decline, func(any) error { return nil })
		}
	}
	return protocol.Acceptance{}, facade.Run{}, errUserControlCancelled
}

func writeUserControlPreview(out io.Writer, candidate facade.ControlCandidate) error {
	if workflowReviewRequirementPackage(candidate.Run, workflowRequirementPackage(candidate)) {
		_, err := io.WriteString(out, workflowControlFeedbackText(candidate, false)+"\n")
		return err
	}
	var text strings.Builder
	fmt.Fprintf(&text, "\n项目：%s\n流程：%s，版本：%d\n", candidate.Root, candidate.Run.RunID, candidate.Run.Revision)
	if p := candidate.Continuation; p != nil {
		fmt.Fprintf(&text, "从 %s 转到 %s (%s)\n", strings.Join(p.From, "、"), p.To.Label, p.To.ID)
		for _, effect := range p.Effects {
			fmt.Fprintln(&text, "影响："+effect)
		}
		for _, work := range p.Work {
			fmt.Fprintf(&text, "工作处置：%s — %s\n", work.Disposition, work.Reason)
		}
	}
	if request := candidate.Event.Request; request != nil {
		fmt.Fprintf(&text, "本次请求：%s\n", workflowControlTitle(request.Control))
		if p := request.Package; p != nil {
			fmt.Fprintf(&text, "需求版本：%s → %s\n重新执行：产品审 %t，技术审 %t，路线 %t，拓扑 %t\n", candidate.Run.Review.RequirementRevision, p.CandidateRevision, p.RedoProductReview, p.RedoStartReadiness, p.RedoRoute, p.RedoTopology)
		}
	}
	if decision := candidate.Event.Decide; decision != nil {
		label := string(decision.Choice)
		for _, ask := range candidate.Run.PendingAsks {
			if ask.RequestID == string(decision.Request) {
				for _, option := range ask.Options {
					if option.ID == decision.Choice {
						label = option.Label
					}
				}
			}
		}
		fmt.Fprintf(&text, "本次决定：%s\n理由：%s\n", label, candidate.Input.Reason)
	}
	if p := candidate.Reset; p != nil {
		fmt.Fprintln(&text, "保留："+strings.Join(p.Preserve, "；"))
		fmt.Fprintln(&text, "清除："+strings.Join(p.Clear, "；"))
		fmt.Fprintln(&text, "涉及子流程："+strings.Join(p.Children, "、"))
	}
	if p := candidate.FullTestInvocation; p != nil {
		fmt.Fprintf(&text, "完整测试调用：%s\n工具：%s\n参数：%q\n工作目录：%s\n源码版本：%s\n源码摘要：%s\n", p.Command, p.Tool, p.Arguments, p.WorkingDirectory, p.SourceIdentity, p.SourceDigest)
		keys := make([]string, 0, len(p.Environment))
		for key := range p.Environment {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Fprintf(&text, "调用环境 %s=%q\n", key, p.Environment[key])
		}
	}
	if candidate.Event.Decide != nil && candidate.Event.Decide.Review != nil && candidate.Event.Decide.Review.Correction != nil || candidate.Event.Observation != nil && candidate.Event.Observation.Review != nil {
		if err := writeWorkflowReviewFeedback(&text, candidate.Run.Review); err != nil {
			return err
		}
	}
	_, err := io.WriteString(out, text.String())
	return err
}
