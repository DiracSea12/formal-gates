package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/validate"
)

func selectStandaloneContext(root string, position int, out io.Writer) (string, bool, error) {
	paths, err := app.OriginalPayloadPaths(filepath.Join(root, ".gates", "tmp", "gate-review"))
	if err != nil {
		return "", true, err
	}
	choices := []map[string]any{}
	for i, path := range paths {
		var context validate.StandaloneGateContext
		if err := readJSONFileInto(path, &context); err != nil {
			return "", true, err
		}
		choices = append(choices, map[string]any{"review": i + 1, "gates": context.Gates, "vcs": context.VCS, "scope": context.Scope, "base": context.Base})
	}
	if position == 0 && len(paths) == 1 {
		position = 1
	}
	if position == 0 {
		_, err := printJSON(out, choices)
		return "", false, err
	}
	if position < 1 || position > len(paths) {
		return "", true, fmt.Errorf("select an original displayed review")
	}
	return paths[position-1], true, nil
}

func saveNativePermissionDecision(candidate harness.NativeAnswerCandidate) (string, error) {
	directory, err := harness.NativeAnswerPayloadDirectory(candidate)
	if err != nil {
		return "", err
	}
	material, _, err := app.SaveOriginalCandidate(filepath.Join(directory, "decisions"), candidate)
	return material, err
}

func nativePermissionDecisionView(material string, candidate harness.NativeAnswerCandidate) map[string]any {
	return map[string]any{"material": material, "question": candidate.Pending, "selection": candidate.Selection}
}

// Native interaction payloads belong to the original pending request directory.
func runNativeInteraction(args []string, streams IO) (int, error) {
	if len(args) == 0 || (args[0] != "show" && args[0] != "respond") {
		flags := flag.NewFlagSet("native show|respond", flag.ContinueOnError)
		flags.SetOutput(streams.Stderr)
		if code, err, done := parseFlagSet(flags, args, streams.Stdout); done {
			return code, err
		}
		return 1, fmt.Errorf("native show or respond is required")
	}
	command, args := args[0], args[1:]
	flags := flag.NewFlagSet("native show", flag.ContinueOnError)
	flags.SetOutput(streams.Stderr)
	var execute func() int
	if command == "respond" {
		publish := func(candidate harness.NativeAnswerCandidate) error {
			material, err := saveNativePermissionDecision(candidate)
			if err != nil {
				return err
			}
			_, err = printJSON(streams.Stdout, nativePermissionDecisionView(material, candidate))
			return err
		}
		flags, execute = harness.NativeRespondFlags(streams.Stderr, string(streams.confirmationChannel), streams.confirmation, publish)
		flags.Lookup("run").DefValue = "0"
		if err := flags.Lookup("run").Value.Set("0"); err != nil {
			return 1, err
		}
	} else {
		flags.String("run", "0", "select a run by its displayed number")
	}
	flags.Lookup("run").Usage = "select a run by its displayed number"
	root := flags.String("root", ".", "repository root")
	id := flags.String("run-id", "", "program integration: exact engine run id")
	var listDecisions bool
	if command == "respond" {
		flags.BoolVar(&listDecisions, "decisions", false, "list original saved permission decisions")
	}
	if code, err, done := parseFlagSet(flags, args, streams.Stdout); done {
		return code, err
	}
	if command == "respond" && flags.Lookup("decision-file").Value.String() != "" {
		return execute(), nil
	}
	choice, err := strconv.Atoi(flags.Lookup("run").Value.String())
	if err != nil {
		return 1, err
	}
	_, selected, err := streams.requireWorkflowRun(*root, id, choice, streams.Stdout)
	if err != nil {
		return 1, err
	}
	if !selected {
		return 0, nil
	}
	fullRoot, err := filepath.Abs(*root)
	if err != nil {
		return 1, err
	}
	directory := filepath.Join(fullRoot, app.EngineNamespace, *id)
	if command == "show" {
		return harness.NativeShow(directory, streams.Stdout, streams.Stderr), nil
	}
	if !listDecisions {
		if err := flags.Set("run", directory); err != nil {
			return 1, err
		}
		return execute(), nil
	}
	var invalid bool
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "root", "run", "run-id", "question", "decisions":
		default:
			invalid = true
		}
	})
	if invalid {
		return 1, fmt.Errorf("list decisions without preparing an answer")
	}
	question := flags.Lookup("question").Value.(flag.Getter).Get().(int)
	payloadDirectory, err := harness.NativeRequestPayloadDirectory(directory, question)
	if err != nil {
		return 1, err
	}
	paths, err := app.OriginalPayloadPaths(filepath.Join(payloadDirectory, "decisions"))
	if err != nil {
		return 1, err
	}
	decisions := make([]map[string]any, 0, len(paths))
	for _, material := range paths {
		file, err := harness.ReadNativeDecisionMaterial(material)
		if err != nil {
			return 1, err
		}
		decisions = append(decisions, nativePermissionDecisionView(material, file.NativeAnswerCandidate))
	}
	return printJSON(streams.Stdout, decisions)
}

func hasFlagArgument(args []string, name string) bool {
	for _, arg := range args {
		if arg == "--"+name || arg == "-"+name || strings.HasPrefix(arg, "--"+name+"=") || strings.HasPrefix(arg, "-"+name+"=") {
			return true
		}
	}
	return false
}
