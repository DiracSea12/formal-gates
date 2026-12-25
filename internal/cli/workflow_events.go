package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"formal-gates/internal/app"
)

// runWorkflowEvents observes the existing progress projection without driving
// the workflow or taking its execution lock. The cursor is local to this reader.
func runWorkflowEvents(args []string, streams IO) (int, error) {
	fs := newFlagSet("workflow events", streams)
	root := fs.String("root", ".", "repository root")
	runID := fs.String("run-id", "", "program integration: exact engine run id")
	runChoice := fs.Int("run", 0, "select a run by its displayed number")
	follow := fs.Bool("follow", false, "continue reporting exceptions and state changes until interrupted")
	after := fs.Uint64("after-revision", 0, "last observed progress revision")
	if code, err, done := parseFlagSet(fs, args, streams.Stdout); done {
		return code, err
	}
	f, selected, err := streams.selectWorkflowRun(*root, runID, *runChoice, streams.Stdout)
	if err != nil {
		return 1, err
	}
	if !selected {
		return 0, nil
	}
	if f == nil {
		return 1, fmt.Errorf("current engine run not found")
	}
	return observeWorkflowEvents(streams, f, *after, *follow)
}

func observeWorkflowEvents(streams IO, f *app.Application, after uint64, follow bool) (int, error) {
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var previous []byte
	for {
		if ctx.Err() != nil {
			return 0, nil
		}
		progress, err := f.ProgressSince(after)
		if err != nil {
			return 1, err
		}
		run, err := f.Show()
		if err != nil {
			return 1, err
		}
		if run.Revision != progress.Revision {
			select {
			case <-ctx.Done():
				return 0, nil
			case <-ticker.C:
			}
			continue
		}
		// Recovery records retain failures even when a later state change has
		// already completed between observations. The original revision is the cursor.
		exceptions := make([]map[string]any, 0)
		for _, record := range run.RecoveryRecords {
			if record.Revision > after && (record.Class != "" || record.InterruptionReason != "") {
				exceptions = append(exceptions, map[string]any{
					"revision": record.Revision, "action": record.ActionID, "class": record.Class,
					"recovery": record.Action, "reason": record.InterruptionReason, "detail": record.Detail,
				})
			}
		}
		actions := make([]map[string]string, 0, len(progress.Current))
		for _, action := range progress.Current {
			actions = append(actions, map[string]string{"action": action.ActionID, "stage": action.Stage, "status": action.Status})
		}
		state := map[string]any{
			"run": run.RunID, "status": run.Status, "nodes": run.NodeStates,
			"actions": actions, "blocked": progress.Blocked,
			"completed": progress.Completed, "failed": progress.Failed,
			"notStarted": progress.NotStarted, "retired": progress.Retired,
		}
		current, err := json.Marshal(state)
		if err != nil {
			return 1, err
		}
		if !bytes.Equal(previous, current) || len(progress.NewResults) != 0 || len(exceptions) != 0 {
			state["revision"] = progress.Revision
			if len(exceptions) != 0 {
				state["exceptions"] = exceptions
			}
			if len(progress.NewResults) != 0 {
				state["results"] = progress.NewResults
			}
			if err := json.NewEncoder(streams.Stdout).Encode(state); err != nil {
				return 1, err
			}
			previous = current
		}
		after = progress.Revision
		if !follow || workflowFinished(run.Status) {
			return 0, nil
		}
		select {
		case <-ctx.Done():
			return 0, nil
		case <-ticker.C:
		}
	}
}
