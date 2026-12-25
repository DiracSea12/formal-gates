package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"formal-gates/internal/app"
)

// The original finding Ask owns disposition and freshness. Terminal input only
// supplies its semantic choice; host permission never supplies that choice.
func confirmTerminalReviewFindings(streams IO, f *app.Application, run app.Run) (changed bool, err error) {
	if streams.reviewOutput == nil {
		streams = workflowReviewOutput(streams)
	}
	feedback, reports := workflowReviewDecisionText(run)
	pending, err := pendingReviewFindings(run, reports)
	if err != nil || len(pending) == 0 {
		return false, err
	}
	reader, finish, err := workflowTerminalReader(streams)
	if err != nil {
		return false, err
	}
	defer func() {
		finish(err)
	}()

	if err := writeTerminalReview(streams, feedback, reports); err != nil {
		return false, err
	}
	choice, err := readTerminalReviewDisposition(streams, reader, pending[0].adoptedByDefault())
	if err != nil || choice == "" {
		if choice == "" && streams.terminal != nil {
			streams.terminal.stop()
		}
		return false, err
	}
	reason, err := readWorkflowTerminalNote(streams, reader, workflowNoteField(pending[0].plan, false))
	if errors.Is(err, io.EOF) {
		if streams.terminal != nil {
			streams.terminal.stop()
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	note := strings.TrimSuffix(reason, "\n")
	candidate, err := f.PrepareControlDecisions(run, []app.ControlInput{{Ask: pending[0].ask + 1, Choice: choice, Reason: note}})
	if err != nil {
		return false, err
	}
	caller, _ := workflowCaller(streams)
	accepted, _, err := f.SubmitUserControl(caller, candidate, func(any) error {
		return workflowInteractionContextError(streams)
	})
	if err != nil {
		return false, err
	}
	if streams.userReply == nil {
		streams.userReply = &workflowUserReply{}
	}
	answer := pending[0].title() + "：采纳"
	if choice == "DISMISS" {
		answer = pending[0].title() + "：不采纳"
	}
	err = captureWorkflowUserReply(streams, candidate, workflowUserReply{EventID: accepted.EventID, Choice: choice, Reason: note, Answer: answer, Decision: string(candidate.Event.Decide.Choice), Accepted: true})
	return true, err
}

func readTerminalReviewDisposition(streams IO, reader *workflowTerminal, adopted bool) (string, error) {
	kept, unanswered := "采纳", "CONFIRM"
	if !adopted {
		kept, unanswered = "不采纳", "DISMISS"
	}
	for {
		if _, err := fmt.Fprintln(streams.Stderr, "1 采纳并修改 / 2 不采纳 / 0 取消，保留待决定 / 留空按默认："+kept); err != nil {
			return "", err
		}
		line, err := readWorkflowTerminalLine(streams, reader, "请选择： ")
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		choice := map[string]string{"1": "CONFIRM", "2": "DISMISS", "": unanswered}[strings.TrimSpace(line)]
		if strings.TrimSpace(line) == "0" {
			return "", nil
		}
		if choice != "" {
			return choice, nil
		}
	}
}
