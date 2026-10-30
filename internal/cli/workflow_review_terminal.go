package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
)

// The original finding Ask owns disposition and freshness. Terminal input only
// supplies its semantic choice; host permission never supplies that choice.
func confirmTerminalReviewFindings(streams IO, f *facade.Facade, run facade.Run) (changed bool, err error) {
	if streams.reviewOutput == nil {
		streams = workflowReviewOutput(streams)
	}
	current, err := f.Show()
	if err != nil {
		return false, err
	}
	if current.RunID != run.RunID {
		return false, fmt.Errorf("review confirmation belongs to a different workflow")
	}
	hasFinding := false
	for _, ask := range current.PendingAsks {
		hasFinding = hasFinding || ask.Control == protocol.ControlReviewFindingDecision
	}
	if !hasFinding {
		return false, nil
	}
	reader, finish, err := workflowTerminalReader(streams)
	if err != nil {
		return false, err
	}
	defer func() { finish(err) }()
	for {
		index := -1
		for i, ask := range current.PendingAsks {
			if ask.Control == protocol.ControlReviewFindingDecision {
				index = i
				break
			}
		}
		if index < 0 {
			return changed, nil
		}
		if err := requireWorkflowReviewFeedback(streams, current); err != nil {
			return changed, err
		}
		ask := current.PendingAsks[index]
		_, finding, err := pendingReviewFinding(current)
		if err != nil {
			return changed, err
		}
		if _, err := fmt.Fprintf(streams.Stderr, "\n%s\n", workflowReviewFindingPrompt(current, finding)); err != nil {
			return changed, err
		}
		choice, reason, err := readTerminalReviewDisposition(streams, reader)
		if err != nil || choice == "" {
			if choice == "" && streams.terminal != nil {
				streams.terminal.stop()
			}
			return changed, err
		}
		candidate, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: choice, Reason: reason})
		if err != nil {
			return changed, err
		}
		if candidate.Run.Revision != current.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != ask.RequestID {
			return changed, fmt.Errorf("审查反馈已变化，请重新阅读当前反馈后确认")
		}
		_, current, err = f.SubmitUserControl(candidate, func(any) error { return workflowInteractionContextError(streams) })
		if err != nil {
			return changed, err
		}
		changed = true
	}
}

func readTerminalReviewDisposition(streams IO, reader *workflowTerminal) (string, string, error) {
	out := streams.Stderr
	for {
		if _, err := fmt.Fprint(out, "1 采纳（修订仍需确认） / 2 驳回 / 3 暂缓处理 / 0 取消，保留待决定\n请选择： "); err != nil {
			return "", "", err
		}
		line, err := readWorkflowTerminalLine(streams, reader)
		if errors.Is(err, io.EOF) {
			return "", "", nil
		}
		if err != nil {
			return "", "", err
		}
		choice := map[string]string{"1": "CONFIRM", "2": "DISMISS", "3": "DEFER"}[strings.TrimSpace(line)]
		if strings.TrimSpace(line) == "0" || strings.TrimSpace(line) == "" {
			return "", "", nil
		}
		if choice == "" {
			continue
		}
		if _, err := fmt.Fprint(out, "补充说明（采纳可留空；驳回或暂缓处理需说明）： "); err != nil {
			return "", "", err
		}
		var reason string
		for {
			reason, err = readWorkflowTerminalLine(streams, reader)
			if errors.Is(err, io.EOF) {
				return "", "", nil
			}
			if err != nil {
				return "", "", err
			}
			reason = strings.TrimSpace(reason)
			if reason == "" {
				if choice != "CONFIRM" {
					if _, err := fmt.Fprint(out, "本次处置尚未提交：驳回或暂缓处理必须填写理由。请补填理由，或输入 0 取消并保留待办： "); err != nil {
						return "", "", err
					}
					continue
				}
				reason = facade.AcceptedReviewWithoutComment
			}
			if reason == "0" {
				return "", "", nil
			}
			break
		}
		return choice, reason, nil
	}
}
