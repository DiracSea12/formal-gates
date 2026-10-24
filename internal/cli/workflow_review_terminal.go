package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
)

// The original finding Ask owns disposition and freshness. Terminal input only
// supplies its semantic choice; host permission never supplies that choice.
func confirmTerminalReviewFindings(streams IO, f *facade.Facade, run facade.Run) (bool, error) {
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
	input, err := terminalControlInput(streams)
	if err != nil {
		return false, err
	}
	if err := writeWorkflowReviewFeedback(streams.Stderr, current.Review); err != nil {
		return false, err
	}
	reader := bufio.NewReader(input)
	changed := false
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
		ask := current.PendingAsks[index]
		if _, err := fmt.Fprintf(streams.Stderr, "\n审查意见确认 · 流程 %s\n", current.RunID); err != nil {
			return changed, err
		}
	showFinding:
		for _, action := range current.Review.Actions {
			for _, candidate := range action.Candidates {
				if candidate.Excluded {
					continue
				}
				for _, finding := range candidate.Findings {
					if finding.EffectiveDecision != "" {
						continue
					}
					for _, option := range ask.Options {
						if string(option.ID) == "confirm:"+finding.ID {
							if _, err := fmt.Fprintf(streams.Stderr, "当前意见 [%s]：%s\n", finding.Evidence.Severity, finding.Evidence.Message); err != nil {
								return changed, err
							}
							break showFinding
						}
					}
				}
			}
		}
		choice, reason, err := readTerminalReviewDisposition(reader, streams.Stderr)
		if err != nil || choice == "" {
			return changed, err
		}
		candidate, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: choice, Reason: reason})
		if err != nil {
			return changed, err
		}
		if candidate.Run.Revision != current.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != ask.RequestID {
			return changed, fmt.Errorf("审查反馈已变化，请重新阅读当前反馈后确认")
		}
		_, current, err = f.SubmitUserControl(candidate, func(any) error { return nil })
		if err != nil {
			return changed, err
		}
		changed = true
	}
}

func readTerminalReviewDisposition(reader *bufio.Reader, out io.Writer) (string, string, error) {
	for {
		if _, err := fmt.Fprint(out, "1 采纳（修订仍需确认） / 2 驳回 / 3 搁置 / 0 取消，保留待决定\n请选择： "); err != nil {
			return "", "", err
		}
		line, err := reader.ReadString('\n')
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
		if _, err := fmt.Fprint(out, "补充说明（采纳可留空；驳回或搁置需说明）： "); err != nil {
			return "", "", err
		}
		reason, err := reader.ReadString('\n')
		if errors.Is(err, io.EOF) {
			return "", "", nil
		}
		if err != nil {
			return "", "", err
		}
		reason = strings.TrimSpace(reason)
		if reason == "" {
			if choice != "CONFIRM" {
				return "", "", nil
			}
			reason = acceptedReviewWithoutComment
		}
		return choice, reason, nil
	}
}
