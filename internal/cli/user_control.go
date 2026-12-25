package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

const workflowCancelledText = "用户已取消，决定未提交，原待办保留。需要作答时用原参数再次执行，会重新打开表单。"

var errUserControlCancelled = errors.New(workflowCancelledText)

const workflowWindowUnavailable = "当前主会话无法打开表单，原待办保留。请用户在支持表单的宿主中继续并在专用窗口确认，或在交互终端亲自确认。"

type workflowControlFeedbackRequired struct {
	show     *workflowWorkItem
	feedback string
	sources  []map[string]string
	problem  string
	display  *workflowInlineDisplay
}

func (required *workflowControlFeedbackRequired) Error() string {
	return "HOST_FEEDBACK_REQUIRED: " + required.problem + "\n" + required.feedback
}

func workflowRequirementPackage(candidate app.ControlCandidate) *workflow.RequirementDecisionPackage {
	if request := candidate.Event.Request; request != nil && request.Control == workflow.ControlRequestRequirementChange {
		return request.Package
	}
	if decision := candidate.Event.Decide; decision != nil {
		if pending := candidate.Run.PendingRequirementAsk; pending != nil && pending.RequestID == string(decision.Request) {
			return pending.Package
		}
	}
	return nil
}

func workflowReviewRequirementPackage(run app.Run, pkg *workflow.RequirementDecisionPackage) bool {
	if pkg == nil || pkg.Source != workflow.RequirementSourceReviewFindingP1 && pkg.Source != workflow.RequirementSourceReviewFindingP2 {
		return false
	}
	remaining := map[string]bool{}
	for _, digest := range pkg.FindingDigests {
		remaining[digest] = true
	}
	blocking := false
	for _, action := range run.Review.Actions {
		for _, candidate := range action.Candidates {
			if candidate.Excluded || candidate.AdvisoryOnly {
				continue
			}
			for _, finding := range candidate.Findings {
				if remaining[finding.Digest] && (finding.EffectiveDecision == "CONFIRM" || finding.EffectiveDecision == "RESEVERITIZE") {
					blocking = blocking || finding.Severity == "P0" || finding.Severity == "P1"
					delete(remaining, finding.Digest)
				}
			}
		}
	}
	return len(remaining) == 0 && blocking == (pkg.Source == workflow.RequirementSourceReviewFindingP1)
}

func requireWorkflowControlFeedback(streams IO, candidate app.ControlCandidate, recovery bool) error {
	return requireWorkflowConfirmation(streams, workflowInlineRun{candidate.Root, candidate.Run.RunID}, workflowConfirmationValues(candidate.Run), []workflowConfirmationItem{workflowControlPresentation(candidate, recovery)})
}

func workflowUserControlConfirmation(streams IO, candidate app.ControlCandidate) (func(any) error, error) {
	// Every user-exclusive control uses the host's own window when it has one.
	if streams.nativeForm == nil && !streams.feedbackInChat() {
		return terminalControlConfirmation(streams)
	}
	return workflowInteractionConfirmation(streams, func(value any) error {
		original, ok := value.(app.ControlCandidate)
		if !ok {
			return fmt.Errorf("user control is missing its original candidate")
		}
		if err := requireWorkflowControlFeedback(streams, original, false); err != nil {
			return err
		}
		if streams.nativeForm == nil {
			return fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: %s", workflowWindowUnavailable)
		}
		form, err := workflowControlForm(original)
		if err != nil {
			return err
		}
		action, _, err := workflowConfirmationAnswer(form, workflowUserFormResponse(streams, original, form))
		switch {
		case err != nil:
			return fmt.Errorf("USER_CONTROL_REQUIRED: 本次确认未提交，当前待办保留；可修改后重试，已接纳的先前决定仍保留：%w", err)
		case action == "decline":
			return errUserControlCancelled
		case action != "accept":
			// Closing the window leaves the question open; only declining settles it.
			return errors.New(workflowCancelledText)
		}
		return nil
	}), nil
}

// submitWorkflowUserControl collects the actual response before committing the
// exact request or decision. A complete revision opens and adopts its Ask atomically.
func submitWorkflowUserControl(streams IO, f *app.Application, original app.ControlCandidate, confirm func(any) error) (workflow.Acceptance, app.Run, error) {
	if _, recorded, err := f.RecordedControl(original); err != nil || recorded {
		if err != nil {
			return workflow.Acceptance{}, app.Run{}, err
		}
		caller, _ := workflowCaller(streams)
		return f.SubmitUserControl(caller, original, confirm)
	}
	if streams.userReply != nil {
		*streams.userReply = workflowUserReply{}
	}
	if workflowRequestJoinsDecisions(original) {
		if acceptance, run, grouped, err := confirmWorkflowDecisions(streams, f, original.Root, original.Run, &original); grouped || err != nil {
			return acceptance, run, err
		}
	}
	if err := confirm(original); err != nil {
		return workflow.Acceptance{}, original.Run, err
	}
	if streams.userReply == nil || streams.userReply.Choice == "" {
		return workflow.Acceptance{}, original.Run, fmt.Errorf("本次决定缺少原生响应，尚未提交；原待办保留")
	}
	if original.AcceptsNativeControlReply() {
		return submitWorkflowNativeControlReply(streams, f, original)
	}
	answer := *streams.userReply
	input, err := workflowNativeUserInput(streams)
	if err != nil {
		return workflow.Acceptance{}, original.Run, err
	}
	caller, _ := workflowCaller(streams)
	acceptance, run, err := f.SubmitNativeControlReply(caller, original, input, func(any) error {
		return workflowInteractionContextError(streams)
	})
	if err == nil {
		recordWorkflowUserReply(streams, original, answer.Choice, answer.Reason)
	}
	return acceptance, run, err
}

// submitWorkflowNativeControlReply consumes the same response on receipt and on
// reconnect. A continuation can select only the candidate and session it binds.
func submitWorkflowNativeControlReply(streams IO, f *app.Application, candidate app.ControlCandidate) (workflow.Acceptance, app.Run, error) {
	reply := streams.userReply
	if reply == nil || reply.Action != "accept" || reply.RunID != candidate.Run.RunID {
		return workflow.Acceptance{}, app.Run{}, fmt.Errorf("原生回复与本次展示的待办不匹配，决定未提交")
	}
	input, err := workflowNativeUserInput(streams)
	if err != nil {
		return workflow.Acceptance{}, app.Run{}, err
	}
	if input == nil || !reply.hasPendingControl() {
		return workflow.Acceptance{}, app.Run{}, fmt.Errorf("原生决定缺少原会话，决定未提交")
	}
	if reply.Control.Session != input.Session {
		return workflow.Acceptance{}, app.Run{}, fmt.Errorf("原生回复与本次会话或原候选不匹配，决定未提交")
	}
	var original *workflow.Event
	if reply.Control.OriginalCandidate != 0 {
		displayed, err := reply.Control.candidateAt(candidate.Root, reply.Control.OriginalCandidate)
		if err != nil {
			return workflow.Acceptance{}, app.Run{}, err
		}
		original = &displayed.Event
		if request := candidate.Event.Request; request != nil && len(request.Additional) == 0 {
			expected, expectedErr := workflowControlReplyDigest(displayed)
			provided, providedErr := workflowControlReplyDigest(candidate)
			if expectedErr != nil || providedErr != nil || expected != provided {
				return workflow.Acceptance{}, app.Run{}, fmt.Errorf("原生回复与本次会话或原候选不匹配，决定未提交")
			}
			candidate, err = reply.Control.candidateAt(candidate.Root, reply.Control.CandidateIndex)
			if err != nil {
				return workflow.Acceptance{}, app.Run{}, err
			}
		}
	}
	digest, err := reply.Control.candidateDigest(candidate)
	if err != nil || reply.Control.CandidateDigest != digest || reply.RunID != candidate.Run.RunID || !reply.matchesRequest(candidate) || reply.Revision != candidate.Run.Revision {
		return workflow.Acceptance{}, app.Run{}, fmt.Errorf("原生回复与本次会话或原候选不匹配，决定未提交")
	}
	if original != nil {
		candidate.Event, err = candidate.Event.WithOriginalRequest(*original)
		if err != nil {
			return workflow.Acceptance{}, app.Run{}, err
		}
	}
	input.ContentDigest = definition.Digest([]byte(reply.Content))
	caller, _ := workflowCaller(streams)
	acceptance, run, err := f.SubmitNativeControlReply(caller, candidate, input, func(any) error {
		return workflowInteractionContextError(streams)
	})
	if acceptance.EventID == "" {
		return acceptance, run, recordRejectedWorkflowReply(streams, candidate, err)
	}
	recordWorkflowInlineAdmission(streams, candidate.Run.RunID)
	if err == nil {
		recordWorkflowUserReply(streams, candidate, reply.Choice, reply.Reason)
	}
	return acceptance, run, err
}

// workflowReviewInvalidation is the operator's reason to invalidate a whole
// review result; voiding a result is the user's decision in the native window.
func workflowReviewInvalidation(candidate app.ControlCandidate) string {
	if observation := candidate.Event.Observation; observation != nil && observation.Review != nil {
		return observation.Review.InvalidReason
	}
	return ""
}

func workflowUserFormResponse(streams IO, original app.ControlCandidate, form *harness.Form) error {
	err := workflowInteractionConfirmation(streams, streams.nativeForm)(form)
	if captureErr := captureWorkflowFormResponse(streams, original, form, err); captureErr != nil {
		return errors.Join(err, captureErr)
	}
	return err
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
		if streams.holdInteraction != nil {
			streams.holdInteraction()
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
		candidate, ok := value.(app.ControlCandidate)
		if !ok {
			return fmt.Errorf("user control is missing its original candidate")
		}
		if err := requireWorkflowControlFeedback(streams, candidate, false); err != nil {
			return err
		}
		form, err := workflowControlForm(candidate)
		if err != nil {
			return err
		}
		action, _, err := workflowConfirmationAnswer(form, workflowNativeForm(streams)(form))
		if err != nil {
			return err
		}
		if action == "accept" {
			return workflowInteractionContextError(streams)
		}
		if streams.groupDigest != "" {
			if err := captureWorkflowFormResponse(streams, candidate, form, err); err != nil {
				return err
			}
		}
		return errUserControlCancelled
	}, nil
}

// interactiveTerminal reports whether the user can answer on this terminal.
func interactiveTerminal(streams IO) bool {
	_, err := terminalControlInput(streams)
	return err == nil
}

func terminalControlInput(streams IO) (*os.File, error) {
	input, ok := streams.Stdin.(*os.File)
	output, visible := streams.Stderr.(*os.File)
	if !ok || !visible || !userTerminal(input) || !userTerminal(output) || streams.confirmation != nil {
		return nil, fmt.Errorf("USER_CONTROL_REQUIRED: 本次决定需要当前宿主的用户确认窗口（通过 MCP confirm_control 提交原候选）或交互式终端；管道输入和宿主权限批准不能替代本次业务决定")
	}
	return input, nil
}

func confirmTerminalChoice(streams IO, preview string) (err error) {
	reader, finish, err := workflowTerminalReader(streams)
	if err != nil {
		return err
	}
	defer func() {
		finish(err)
	}()
	if _, err := fmt.Fprintln(streams.Stderr, preview); err != nil {
		return err
	}
	answer, err := readWorkflowTerminalLine(streams, reader, "输入 yes 接受，其他输入取消： ")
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
// The note the user entered while declining is the decline's reason.
func cancelUserControl(f *app.Application, caller host.Call, candidate app.ControlCandidate, note string) (workflow.Acceptance, app.Run, error) {
	if candidate.Event.Decide == nil {
		return workflow.Acceptance{}, app.Run{}, errUserControlCancelled
	}
	run, err := f.Show()
	if err != nil {
		return workflow.Acceptance{}, app.Run{}, err
	}
	for index, ask := range run.PendingAsks {
		if ask.RequestID != string(candidate.Event.Decide.Request) {
			continue
		}
		choice := "decline"
		if ask.Control == workflow.ControlRequestRequirementChange {
			choice = "abort"
		}
		if string(candidate.Event.Decide.Choice) == choice {
			break
		}
		for _, option := range ask.Options {
			if string(option.ID) != choice {
				continue
			}
			reason := note
			if strings.TrimSpace(reason) == "" {
				reason = "用户取消当前操作，保留原流程"
			}
			decline, err := f.PrepareControl(app.ControlInput{Ask: index + 1, Choice: choice, Reason: reason})
			if err != nil {
				return workflow.Acceptance{}, app.Run{}, err
			}
			return f.SubmitUserControl(caller, decline, func(any) error {
				return nil
			})
		}
	}
	return workflow.Acceptance{}, app.Run{}, errUserControlCancelled
}

// workflowRequestJoinsDecisions reports a request asked for together with the
// other pending decisions. A finding correction and a QA repair keep their own window.
func workflowRequestJoinsDecisions(candidate app.ControlCandidate) bool {
	request := candidate.Event.Request
	return request != nil && !candidate.CorrectsFinding() && !request.AdoptsQAArtifactRepair() && (request.Adoption != nil || request.Control == workflow.ControlContinueNode)
}

// workflowControlNeedsInput binds a native reply only for requests that carry user input.
func workflowControlNeedsInput(candidate app.ControlCandidate, conversationEligible bool) bool {
	return candidate.Event.Request != nil && candidate.Event.Request.Control == workflow.ControlContinueNode || candidate.CorrectsFinding() || candidate.Event.Request.AdoptsQAArtifactRepair() || workflowRequirementPackage(candidate) != nil || !conversationEligible && candidate.Event.Decide != nil && candidate.Event.Decide.Review == nil
}
