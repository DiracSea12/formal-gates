package cli

import (
	"errors"

	"formal-gates/internal/app"
)

// workflowTurnUnfinished reports whether the ending conversation controls a
// workflow that goes on with its next drive. It reads what that drive would
// hand out and changes nothing.
func workflowTurnUnfinished(streams IO, turn app.TurnEnd) (bool, error) {
	runs, err := streams.Application.UnfinishedRuns(turn)
	if err != nil {
		return false, err
	}
	// The drive this answers for asks the user through its own connection.
	streams.nativeTool, streams.nativeCall = "drive", &turn.Caller
	streams.nativeForm = func(any) error { return errors.New("the turn-end hook opens no form") }
	for _, f := range runs {
		unfinished, err := workflowNeedsDrive(streams, f)
		if err != nil || unfinished {
			return unfinished, err
		}
	}
	return false, nil
}

func workflowNeedsDrive(streams IO, f *app.Application) (bool, error) {
	runs, err := f.ControlRunStates()
	if err != nil {
		return false, err
	}
	result := app.AdvanceResult{Run: runs[0], Children: map[string]app.Run{}}
	for _, child := range runs[1:] {
		result.Children[child.RunID] = child
	}
	value, err := workflowConsumptionWithReplies(streams, f, result)
	if err != nil {
		return false, err
	}
	var work []string
	for _, item := range value.Work {
		work = append(work, item.Kind)
	}
	opensForm := false
	for _, run := range runs {
		owner, err := streams.Application.Open(f.Root(), run.RunID)
		if err != nil {
			return false, err
		}
		group, err := pendingWorkflowDecisions(streams, owner, run)
		if err != nil {
			return false, err
		}
		opensForm = opensForm || group.OpensForm(run)
	}
	return result.NeedsDrive(work, opensForm), nil
}
