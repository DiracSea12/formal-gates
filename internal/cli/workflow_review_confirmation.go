package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/panel"
)

// presentWorkflowReviewConfirmations is called by consuming commands, never
// by passive inspection. Original engine Asks remain the authority on cancel,
// unavailable interaction, concurrent answers and recovery.
func presentWorkflowReviewConfirmations(streams IO, f *facade.Facade, root string) error {
	runs, err := f.ControlRuns()
	if err != nil {
		return err
	}
	pending := false
	for _, run := range runs {
		for _, ask := range run.PendingAsks {
			pending = pending || ask.Control == protocol.ControlReviewFindingDecision
		}
	}
	if !pending {
		return nil
	}
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if streams.panelCtl != nil {
		_, err := streams.panelCtl.presentReviews(ctx, root, runs)
		if err != nil {
			var feedback strings.Builder
			for _, run := range runs {
				if writeErr := writeWorkflowReviewFeedback(&feedback, run.Review); writeErr != nil {
					return writeErr
				}
			}
			return fmt.Errorf("USER_CONTROL_REQUIRED: 专用审查确认暂不可用，原意见仍待决定：%w\n%s", err, feedback.String())
		}
		return err
	}
	if _, err := terminalControlInput(streams); err != nil {
		for _, run := range runs {
			if err := writeWorkflowReviewFeedback(streams.Stderr, run.Review); err != nil {
				return err
			}
		}
		if _, nativeInput := streams.Stdin.(*os.File); !nativeInput {
			_, err := fmt.Fprintln(streams.Stderr, "USER_CONTROL_REQUIRED: direct user interaction is unavailable; original review decisions remain pending")
			return err
		}
		if _, err := panel.FindBrowser(); err != nil {
			_, writeErr := fmt.Fprintf(streams.Stderr, "USER_CONTROL_REQUIRED: %v；审查意见仍待决定，请在交互终端执行 workflow drive。管道输入和宿主权限不能代替你的选择。\n", err)
			return writeErr
		}
		controller, err := newPanelController()
		if err != nil {
			return err
		}
		defer controller.Close()
		windows, err := controller.presentReviews(ctx, root, runs)
		if err != nil {
			return err
		}
		for _, window := range windows {
			if _, _, err := panel.WaitWindowOn(ctx, window.instance, window.window.Window); err != nil {
				return err
			}
		}
		return nil
	}
	for _, run := range runs {
		current := f
		if run.RunID != runs[0].RunID {
			current, err = facade.Open(root, run.RunID)
			if err != nil {
				return err
			}
		}
		if _, err := confirmTerminalReviewFindings(streams, current, run); err != nil {
			return err
		}
	}
	return nil
}
