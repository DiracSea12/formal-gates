package cli

import (
	"fmt"

	"formal-gates/internal/engine/workflow"
)

// runWorkflowGuardPreview calculates a read-only preview without loading a run.
// The engine enforces the guard independently when issuing work.
func runWorkflowGuardPreview(args []string, streams IO) (int, error) {
	fs := newFlagSet("workflow guard-preview", streams)
	input := fs.String("input", "", "basis JSON file (non-authoritative, read-only calculation)")
	if code, err, done := parseFlagSet(fs, args, streams.Stdout); done {
		return code, err
	}
	if *input == "" {
		return 1, fmt.Errorf("workflow guard-preview requires --input <basis.json> and no positional arguments")
	}
	var basis workflow.Basis
	if err := readWorkflowInput(*input, streams.Stdin, &basis); err != nil {
		return 1, fmt.Errorf("guard-preview input %q: %w", *input, err)
	}
	result, err := workflow.Calculate(basis)
	if err != nil {
		return 1, fmt.Errorf("guard-preview input %q: %w", *input, err)
	}
	return printJSON(streams.Stdout, struct {
		workflow.Result
		RuntimeIntegration string `json:"runtimeIntegration"`
	}{result, workflow.GuardRuntimeIntegration})
}
