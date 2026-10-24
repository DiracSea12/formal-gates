package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
)

var errUserControlCancelled = errors.New("USER_CONTROL_CANCELLED: workflow unchanged")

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
		return nil, fmt.Errorf("USER_CONTROL_REQUIRED: open the route panel or run this command in an interactive terminal; piped input and host permission approval cannot confirm it")
	}
	return input, nil
}

func confirmTerminalChoice(streams IO, preview string) error {
	input, err := terminalControlInput(streams)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprint(streams.Stderr, preview, "\n确认执行此操作？输入 yes 确认，其他输入取消： "); err != nil {
		return err
	}
	answer, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && err != io.EOF {
		return err
	}
	if strings.TrimSpace(answer) != "yes" {
		return errUserControlCancelled
	}
	return nil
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
		fmt.Fprintf(&text, "请求：%s\n", request.Control)
		if p := request.Package; p != nil {
			fmt.Fprintf(&text, "需求版本：%s → %s\n重新执行：产品审 %t，技术审 %t，路线 %t，拓扑 %t\n", candidate.Run.Review.RequirementRevision, p.CandidateRevision, p.RedoProductReview, p.RedoStartReadiness, p.RedoRoute, p.RedoTopology)
		}
	}
	if decision := candidate.Event.Decide; decision != nil {
		fmt.Fprintf(&text, "决定：%s\n理由：%s\n", decision.Choice, candidate.Input.Reason)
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
