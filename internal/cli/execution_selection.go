package cli

import (
	"cmp"
	"context"
	"io"

	"formal-gates/internal/app"
)

func runWorkflowExecutionOptions(args []string, streams IO) (int, error) {
	fs := newFlagSet("workflow execution-options", streams)
	root := fs.String("root", ".", "repository root")
	runID := fs.String("run-id", "", "program integration: exact engine run id")
	runChoice := fs.Int("run", 0, "select a run by its displayed number")
	machine := fs.Bool("machine", false, "print the complete native option catalogue")
	input := app.ExecutionSelectionInput{}
	fs.StringVar(&input.Node, "execution-node", "", "execution group name or displayed execution-node number")
	fs.StringVar(&input.Platform, "platform", "", "native platform name or displayed platform number")
	fs.StringVar(&input.Model, "model", "", "native model name, label or displayed model number")
	if code, err, done := parseFlagSet(fs, args, streams.Stdout); done {
		return code, err
	}
	f, selected, err := streams.requireWorkflowRun(*root, runID, *runChoice, streams.Stdout)
	if err != nil {
		return 1, err
	}
	if !selected {
		return 0, nil
	}
	options, err := f.QueryExecutionOptions(cmp.Or(streams.Context, context.Background()), input)
	if err != nil || *machine {
		return printValue(streams.Stdout, options, err)
	}
	return printText(streams.Stdout, executionOptionsText(options))
}

func (streams IO) requireWorkflowRun(root string, runID *string, choice int, out io.Writer) (*app.Application, bool, error) {
	f, selected, err := streams.selectWorkflowRun(root, runID, choice, out)
	if err != nil || !selected || f != nil {
		return f, selected, err
	}
	return nil, true, missingWorkflowRun(*runID)
}
