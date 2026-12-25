package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/harness"
	"formal-gates/internal/installation"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func (call *toolCall) settingsCommand(raw json.RawMessage, packageRoot string) (confirmationCommand, error) {
	var input struct {
		Root          string `json:"root"`
		Operation     string `json:"operation"`
		Configuration string `json:"configuration"`
		Gates         bool   `json:"gates"`
		ExecutionNode string `json:"executionNode"`
		Platform      string `json:"platform"`
		Model         string `json:"model"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return confirmationCommand{}, err
	}
	switch input.Operation {
	case "", "show":
		if input.ExecutionNode != "" || input.Platform != "" || input.Model != "" {
			return confirmationCommand{}, fmt.Errorf("executionNode, platform and model require execution-options")
		}
		return confirmationCommand{execute: func(_ []string, streams IO) (int, error) {
			return printSettings(root, home, input.Configuration, input.Gates, packageRoot, streams)
		}}, nil
	case "execution-options":
		if input.Gates {
			return confirmationCommand{}, fmt.Errorf("gates requires show")
		}
		if input.ExecutionNode == "" && (input.Platform != "" || input.Model != "") {
			return confirmationCommand{}, fmt.Errorf("platform and model require executionNode")
		}
		execution := app.ExecutionSelectionInput{Node: input.ExecutionNode, Platform: input.Platform, Model: input.Model}
		return confirmationCommand{execute: func(_ []string, streams IO) (int, error) {
			return printSettingsExecutionOptions(root, home, input.Configuration, execution, packageRoot, streams)
		}}, nil
	default:
		return confirmationCommand{}, fmt.Errorf("settings supports only show and execution-options")
	}
}

func runSettings(args []string, streams IO) (int, error) {
	code, err := runSettingsCommand(args, streams, nil, nil)
	var required *app.ConfigurationUserControlRequired
	if !errors.As(err, &required) {
		return code, err
	}
	if confirmErr := confirmTerminalChoice(streams, required.Change.Preview()); confirmErr != nil {
		return 1, confirmErr
	}
	return runSettingsCommand(args, streams, func(change app.ConfigurationChange) error {
		if change.Digest != required.Change.Digest {
			return fmt.Errorf("configuration effects changed after user confirmation; reload and retry")
		}
		return nil
	}, nil)
}

func runSettingsCommand(args []string, streams IO, approve func(app.ConfigurationChange) error, wrap func(settings.ConfigurationWriteGuard) settings.ConfigurationWriteGuard) (int, error) {
	command := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	scalarName, scalarValue := "", ""
	if (command == "set" || command == "remove") && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		scalarName, args = args[0], args[1:]
		if command == "set" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			scalarValue, args = args[0], args[1:]
		}
	}
	fs := flag.NewFlagSet("settings "+command, flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	root := fs.String("root", ".", "project root")
	home, homeErr := os.UserHomeDir()
	userHome := fs.String("home", home, "user configuration home")
	scope := fs.String("scope", "project", "project or user overlay")
	field := fs.Int("field", 0, "published scalar field position")
	value := fs.String("value", "", "new scalar value; stdin when omitted")
	configuration := fs.String("configuration", "", "configuration name or displayed position; omitted selects the active configuration")
	name := fs.String("name", "", "new name for save or rename; omitted on save generates a unique copy name")
	roundLimit := fs.String("round-limit", "", "round limit name or displayed position; set takes --value 1..64, remove restores the default")
	var revisionFlags stringListFlag
	fs.Var(&revisionFlags, "revision", "scope=sha256 overlay revision from settings show; a changed file rejects the write; repeatable")
	flowNode := fs.String("flow-node", "", "flow-node name or displayed position")
	qaMode := fs.String("qa-mode", "", "QA group name or displayed position")
	enabled := fs.String("enabled", "", "true or false for the selected flow node or QA group")
	listGates := fs.Bool("gates", false, "show ordinary gate choices from the registered runtime")
	allGates := fs.Bool("all-gates", false, "select all discovered ordinary gates")
	noGates := fs.Bool("no-gates", false, "select no ordinary gates")
	var gates stringListFlag
	fs.Var(&gates, "gate", "ordinary gate name or displayed position; repeatable")
	execution := app.ExecutionSelectionInput{}
	fs.StringVar(&execution.Node, "execution-node", "", "execution group name or displayed position")
	fs.StringVar(&execution.Platform, "platform", "", "native platform name or displayed position")
	fs.StringVar(&execution.Model, "model", "", "native model name, label or displayed position")
	fs.StringVar(&execution.Effort, "effort", "", "native effort name or displayed position")
	var executionOptions stringListFlag
	fs.Var(&executionOptions, "option", "native model option key=value; repeatable")
	if code, err, done := parseFlagSet(fs, args, streams.Stdout); done {
		return code, err
	}
	if len(executionOptions) > 0 {
		execution.Options = map[string]string{}
		for _, option := range executionOptions {
			key, value, ok := strings.Cut(option, "=")
			if !ok || key == "" || value == "" {
				return 1, fmt.Errorf("--option requires key=value")
			}
			if _, duplicate := execution.Options[key]; duplicate {
				return 1, fmt.Errorf("duplicate native option %q", key)
			}
			execution.Options[key] = value
		}
	}
	if homeErr != nil && *userHome == "" {
		return 1, homeErr
	}
	supplied := map[string]bool{}
	fs.Visit(func(argument *flag.Flag) {
		supplied[argument.Name] = true
	})
	if scalarName != "" {
		if *field != 0 {
			return 1, fmt.Errorf("select a field by name or by --field")
		}
		effective, err := settings.Load(*root, *userHome)
		if err != nil {
			return 1, err
		}
		fields, err := settings.EditableFields(effective)
		if err != nil {
			return 1, err
		}
		for _, option := range fields {
			if option.Name == scalarName {
				*field = option.Position
			}
		}
		if *field == 0 {
			return 1, fmt.Errorf("unknown settings field %q", scalarName)
		}
		if scalarValue != "" {
			*value, supplied["value"] = scalarValue, true
		}
	}
	if execution.Node == "" && (supplied["platform"] || supplied["model"] || supplied["effort"] || supplied["option"]) {
		return 1, fmt.Errorf("--platform, --model, --effort and --option require --execution-node")
	}
	if supplied["enabled"] && *flowNode == "" && *qaMode == "" {
		return 1, fmt.Errorf("--enabled requires --flow-node or --qa-mode")
	}
	var expected map[string]string
	for _, entry := range revisionFlags {
		revisionScope, revision, ok := strings.Cut(entry, "=")
		if !ok {
			return 1, fmt.Errorf("--revision must be scope=sha256")
		}
		if expected == nil {
			expected = map[string]string{}
		}
		expected[revisionScope] = revision
	}
	profileEdit := *flowNode != "" || *qaMode != "" || execution.Node != "" || *roundLimit != "" || *allGates || *noGates || len(gates) != 0
	guard := func(root string) settings.ConfigurationWriteGuard {
		check := streams.Application.ConfigurationWriteGuard(root, approve)
		if wrap != nil {
			check = wrap(check)
		}
		return check
	}
	if profileEdit && command != "set" && command != "remove" && command != "execution-options" {
		return 1, fmt.Errorf("workflow choices are changed with settings set or remove")
	}
	if *field != 0 && profileEdit {
		return 1, fmt.Errorf("select a scalar field or a workflow configuration setting")
	}
	if (command == "set" || command == "remove") && !profileEdit {
		if *field == 0 {
			return 1, fmt.Errorf("select a published --field or workflow configuration setting")
		}
		if command == "set" && !supplied["value"] {
			data, err := io.ReadAll(streams.Stdin)
			if err != nil {
				return 1, err
			}
			*value = string(data)
		}
		if _, err := settings.EditField(*root, *userHome, *scope, *field, *value, command == "remove", expected); err != nil {
			return 1, err
		}
	} else {
		switch command {
		case "show":
		case "save":
			if supplied["name"] && strings.TrimSpace(*name) == "" {
				return 1, fmt.Errorf("configuration name must be nonempty")
			}
			created, err := settings.SaveConfiguration(*root, *userHome, *scope, *name, *configuration, expected, guard(*root))
			if err != nil {
				return 1, err
			}
			*configuration = created
		case "use":
			if _, err := settings.UseConfiguration(*root, *userHome, *scope, *configuration, expected); err != nil {
				return 1, err
			}
		case "delete", "rename":
			resolveBindings := func() (map[string][]string, error) {
				return streams.Application.BoundConfigurations(*root)
			}
			var err error
			if command == "delete" {
				_, err = settings.DeleteConfiguration(*root, *userHome, *scope, *configuration, resolveBindings, expected, guard(*root))
				*configuration = ""
			} else {
				_, err = settings.RenameConfiguration(*root, *userHome, *scope, *configuration, *name, resolveBindings, expected, guard(*root))
				*configuration = *name
			}
			if err != nil {
				return 1, err
			}
		case "set", "remove":
			if command == "remove" && execution.Node == "" && *roundLimit == "" {
				return 1, fmt.Errorf("settings remove accepts a scalar field, an execution group to inherit or a round limit to restore its default")
			}
			edit := settingsProfileEdit{context: cmp.Or(streams.Context, context.Background()), root: *root, home: *userHome, command: command, flowNode: *flowNode, qaMode: *qaMode, enabled: *enabled, roundLimit: *roundLimit, value: *value, execution: execution, supplied: supplied, allGates: *allGates, noGates: *noGates, gates: gates}
			_, err := settings.EditConfiguration(*root, *userHome, *scope, *configuration, expected, edit.apply, guard(*root))
			if err != nil {
				return 1, err
			}
		case "execution-options":
			return printSettingsExecutionOptions(*root, *userHome, *configuration, execution, "", streams)
		default:
			return 1, fmt.Errorf("settings command must be show, save, set, remove, use, rename, delete or execution-options")
		}
	}
	return printSettings(*root, *userHome, *configuration, *listGates, "", streams)
}

func settingsNode(nodes []definition.FlowNode, value string) (definition.FlowNode, error) {
	for _, node := range nodes {
		if value == node.ID || value == node.Description {
			return node, nil
		}
	}
	if n, err := strconv.Atoi(value); err == nil && n >= 1 && n <= len(nodes) {
		return nodes[n-1], nil
	}
	return definition.FlowNode{}, fmt.Errorf("unknown node %q; select its name or position from settings show", value)
}

func settingsChoice(choices []string, input, label string) (string, error) {
	if slices.Contains(choices, input) {
		return input, nil
	}
	if n, err := strconv.Atoi(input); err == nil && n >= 1 && n <= len(choices) {
		return choices[n-1], nil
	}
	return "", fmt.Errorf("unknown %s %q (available: %v)", label, input, choices)
}

func settingsExecutionContext(root, home string, configuration settings.Configuration, node string) (installation.EngineAdmission, map[string]string, settings.ExecutionChoice, error) {
	effective, err := settings.Load(root, home)
	if err != nil {
		return installation.EngineAdmission{}, nil, settings.ExecutionChoice{}, err
	}
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		return admission, nil, settings.ExecutionChoice{}, err
	}
	return admission, effective.Values.Native, configuration.EffectiveExecutionChoice(node, defaultExecutionChoice(admission, effective.Values)), nil
}

func settingsGates(root, home, packageRoot, provider string) ([]string, error) {
	admission, err := installation.ResolveHostedEngineAdmission(root, packageRoot, provider)
	if err != nil {
		return nil, err
	}
	catalog, err := prompts.LoadGateCatalog(admission.Target, root, home, nil)
	if err != nil {
		return nil, err
	}
	return catalog.RouteCandidates(), nil
}

func printSettings(root, home, selection string, listGates bool, packageRoot string, streams IO) (int, error) {
	effective, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		return 1, err
	}
	selected, err := settings.SelectConfiguration(options, selection)
	if err != nil {
		return 1, err
	}
	text := settingsText(effective.Values, options, selected)
	if listGates {
		available, err := settingsGates(root, home, packageRoot, streams.connectionProvider())
		if err != nil {
			return 1, err
		}
		text += "\n\n" + workflowNumberedText("可选的普通门（gate）", numberedNames(available))
	}
	// The settings command edits what the settings tool only shows.
	if streams.nativeTool == "" {
		fields, err := settings.EditableFields(effective)
		if err != nil {
			return 1, err
		}
		text += "\n\n" + settingsFieldsText(fields, effective.Revisions)
	}
	return printText(streams.Stdout, text)
}

// settingsProfileEdit is the one workflow choice a settings set or remove
// makes in a saved configuration.
type settingsProfileEdit struct {
	context                                      context.Context
	root, home, command                          string
	flowNode, qaMode, enabled, roundLimit, value string
	execution                                    app.ExecutionSelectionInput
	supplied                                     map[string]bool
	allGates, noGates                            bool
	gates                                        []string
}

func (e settingsProfileEdit) apply(selected *settings.Configuration) error {
	categories := 0
	for _, present := range []bool{e.flowNode != "", e.qaMode != "", e.execution.Node != "", e.roundLimit != "", e.allGates || e.noGates || len(e.gates) != 0} {
		if present {
			categories++
		}
	}
	if categories != 1 {
		return fmt.Errorf("select one flow node, QA group, execution group, round limit or ordinary gate set")
	}
	if e.allGates && e.noGates || (e.allGates || e.noGates) && len(e.gates) != 0 {
		return fmt.Errorf("select --all-gates, --no-gates or explicit --gate choices")
	}

	if e.flowNode != "" || e.qaMode != "" {
		on, err := strconv.ParseBool(e.enabled)
		if err != nil {
			return fmt.Errorf("--enabled must be true or false")
		}
		if e.flowNode != "" {
			node, err := settingsNode(definition.MainFlowNodes(), e.flowNode)
			if err != nil {
				return err
			}
			selected.SetFlowNodeEnabled(node.ID, on)
		} else {
			mode, err := settingsChoice([]string{settings.BlackboxQAID, settings.WhiteboxQAID}, e.qaMode, "QA group")
			if err != nil {
				return err
			}
			selected.SetQAMode(mode, on)
		}
		return nil
	}
	if e.execution.Node != "" {
		node, err := settingsNode(definition.ExecutionNodes(), e.execution.Node)
		if err != nil {
			return err
		}
		if e.command == "remove" {
			delete(selected.Execution, node.ID)
			return nil
		}
		for flag, value := range map[string]string{"platform": e.execution.Platform, "model": e.execution.Model, "effort": e.execution.Effort} {
			if e.supplied[flag] && value == "" {
				return fmt.Errorf("--%s requires a value; use settings remove --execution-node to inherit", flag)
			}
		}
		options, native, current, err := settingsExecutionContext(e.root, e.home, *selected, node.ID)
		if err != nil {
			return err
		}
		choice, err := app.PrepareExecutionSelection(e.context, e.root, options.LauncherPath, options.Target, native, current, e.execution)
		if err != nil {
			return err
		}
		if selected.Execution == nil {
			selected.Execution = map[string]settings.ExecutionChoice{}
		}
		selected.Execution[node.ID] = choice.Choice
		return nil
	}
	if e.roundLimit != "" {
		node, err := settingsChoice(settings.RoundLimitNodes, e.roundLimit, "round limit")
		if err != nil {
			return err
		}
		if e.command == "remove" {
			delete(selected.RoundLimits, node)
			return nil
		}
		limit, err := strconv.Atoi(strings.TrimSpace(e.value))
		if err != nil {
			return fmt.Errorf("--value must be an integer from 1 to 64")
		}
		if selected.RoundLimits == nil {
			selected.RoundLimits = map[string]int{}
		}
		selected.RoundLimits[node] = limit
		return nil
	}
	if e.allGates {
		selected.Gates = nil
		return nil
	}
	chosen := []string{}
	if len(e.gates) != 0 {
		available, err := settingsGates(e.root, e.home, "", "")
		if err != nil {
			return err
		}
		for _, input := range e.gates {
			gate, err := settingsChoice(available, input, "ordinary gate")
			if err != nil {
				return err
			}
			chosen = append(chosen, gate)
		}
	}
	selected.Gates = &chosen
	return nil
}

// printSettingsExecutionOptions shows the native choices of one execution
// node, or of every node, for a saved configuration.
func printSettingsExecutionOptions(root, home, configuration string, execution app.ExecutionSelectionInput, packageRoot string, streams IO) (int, error) {
	effective, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		return 1, err
	}
	selected, err := settings.SelectConfiguration(options, configuration)
	if err != nil {
		return 1, err
	}
	admission, err := installation.ResolveHostedEngineAdmission(root, packageRoot, streams.connectionProvider())
	if err != nil {
		return 1, err
	}
	query := func(node definition.FlowNode, input app.ExecutionSelectionInput) (app.ExecutionOptions, error) {
		current := selected.Configuration.EffectiveExecutionChoice(node.ID, defaultExecutionChoice(admission, effective.Values))
		return app.QueryExecutionOptions(cmp.Or(streams.Context, context.Background()), root, admission.LauncherPath, admission.Target, effective.Values.Native, current, input)
	}
	name := "配置：" + selected.Name + "\n\n"
	if execution.Node != "" {
		node, err := settingsNode(definition.ExecutionNodes(), execution.Node)
		if err != nil {
			return 1, err
		}
		queried, err := query(node, execution)
		if err != nil {
			return 1, fmt.Errorf("execution node %q: %w", node.ID, err)
		}
		return printText(streams.Stdout, name+executionOptionsText(queried))
	}
	// Nodes on one platform share its catalogue and its failure.
	failures := app.CatalogueFailures{}
	var nodes, platforms, models []string
	for index, node := range definition.ExecutionNodes() {
		line := fmt.Sprintf("%d. %s：", index+1, definition.DutyName(node.ID))
		queried, err := query(node, app.ExecutionSelectionInput{Node: node.ID, Failures: failures})
		if err != nil {
			nodes = append(nodes, line+"查询失败，"+err.Error())
			continue
		}
		nodes, platforms = append(nodes, line+executionChoiceText(queried.Effective)), numberedNames(queried.Platforms)
		if listed := executionModelsText(queried); !slices.Contains(models, listed) {
			models = append(models, listed)
		}
	}
	return printText(streams.Stdout, name+strings.Join(append([]string{
		workflowNumberedText("各项工作由谁执行（execution-node）", nodes),
		workflowNumberedText("可选的平台（platform）", platforms),
	}, models...), "\n\n"))
}

func defaultExecutionChoice(admission installation.EngineAdmission, values settings.Values) settings.ExecutionChoice {
	return settings.ExecutionChoice{Provider: admission.Provider, Model: values.Model, ReasoningEffort: values.ReasoningEffort}
}
