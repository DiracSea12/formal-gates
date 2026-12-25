package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// ExecutionSelectionInput names current choices by their displayed position or
// semantic value. Omitted fields inherit the effective choice on the same platform.
type ExecutionSelectionInput struct {
	Node     string            `json:"node"`
	Platform string            `json:"platform,omitempty"`
	Model    string            `json:"model,omitempty"`
	Effort   string            `json:"effort,omitempty"`
	Options  map[string]string `json:"options,omitempty"`
	// Refresh re-reads the native catalogue instead of reusing a recent
	// in-process read.
	Refresh bool `json:"refresh,omitempty"`
	// Failures belongs to a listing that asks for several nodes at once.
	Failures CatalogueFailures `json:"-"`
}

type ExecutionOptions struct {
	Node      definition.FlowNode      `json:"node"`
	Effective workflow.ExecutionChoice `json:"effective"`
	Platforms []string                 `json:"platforms"`
	Platform  string                   `json:"platform"`
	// Unavailable marks a platform with no execution-selection adapter; it is
	// a state of the saved/effective value, not a query failure, so the
	// catalogue stays empty. Host marks the unavailable platform whose name
	// still resolves to a registered descriptor: the lookup succeeded but
	// its adapter is not a SelectionAdapter.
	Unavailable bool                    `json:"unavailable,omitempty"`
	Host        bool                    `json:"host,omitempty"`
	Catalogue   host.SelectionCatalogue `json:"catalogue"`
	// ModelScoped marks a catalogue that differs by requested model; any
	// other answer serves every model of its platform.
	ModelScoped bool `json:"modelScoped"`
	// Installed reports, per execution platform name, whether its own
	// executable resolution succeeds on PATH. The API surface fills it; the
	// catalogue query itself never probes.
}

func executionNode(value string) (definition.FlowNode, error) {
	nodes := definition.ExecutionNodes()
	if n, err := strconv.Atoi(value); err == nil {
		return position(nodes, n, "执行节点")
	}
	for _, node := range nodes {
		if value == node.ID || value == node.Description {
			return node, nil
		}
	}
	return definition.FlowNode{}, fmt.Errorf("unknown execution node %q (available: %v)", value, workflow.ExecutionNodeIDs())
}

func selectionPlatform(value string) (host.Descriptor, error) {
	if n, err := strconv.Atoi(value); err == nil {
		name, err := position(executionPlatforms(), n, "platform")
		if err != nil {
			return host.Descriptor{}, fmt.Errorf("%w (available: %v)", err, executionPlatforms())
		}
		return host.Lookup(name)
	}
	descriptor, err := host.Lookup(value)
	if err != nil {
		return descriptor, fmt.Errorf("%w (available: %v)", err, executionPlatforms())
	}
	return descriptor, nil
}

func executionPlatforms() []string {
	var names []string
	for _, adapter := range host.RegisteredAdapters() {
		if _, ok := adapter.(host.SelectionAdapter); ok {
			names = append(names, adapter.HostDescriptor().ID)
		}
	}
	return names
}

// RefreshExecutionCatalogue verifies a candidate through the original catalogue owner.
func RefreshExecutionCatalogue(ctx context.Context, root, launcherPath, runtimeTarget string, native map[string]string, provider, model string) error {
	catalogue, err := selectionCatalogue(ctx, root, launcherPath, runtimeTarget, native, provider, model, true, nil)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(catalogue.Models, func(model host.ModelOption) bool {
		return model.Value != ""
	}) {
		return fmt.Errorf("无法验证所选程序：原生目录未提供可用模型：%s", catalogue.Source)
	}
	return nil
}

func selectionCatalogue(ctx context.Context, root, launcherPath, runtimeTarget string, native map[string]string, provider, model string, refresh bool, failures CatalogueFailures) (host.SelectionCatalogue, error) {
	adapter, err := host.LookupAdapter(provider)
	if err != nil {
		return host.SelectionCatalogue{}, err
	}
	options, ok := adapter.(host.SelectionAdapter)
	if !ok {
		return host.SelectionCatalogue{}, fmt.Errorf("platform %q has no execution selection adapter (available: %v)", provider, executionPlatforms())
	}
	descriptor := adapter.HostDescriptor()
	if !descriptor.ModelScopedSelection {
		// One read answers every model; per-model reads would repeat it.
		model = ""
	}
	key := catalogueReadKey(root, launcherPath, runtimeTarget, native, descriptor.ID, model)
	if err := failures[key]; err != nil {
		return host.SelectionCatalogue{}, err
	}
	catalogue, err := selectionCatalogueReads.read(ctx, key, refresh, func() (host.SelectionCatalogue, error) {
		return options.SelectionOptionsContext(ctx, root, launcherPath, runtimeTarget, native, model)
	})
	if err != nil && failures != nil {
		failures[key] = err
	}
	return catalogue, err
}

func selectionModel(catalogue host.SelectionCatalogue, value string) (host.ModelOption, error) {
	for _, option := range catalogue.Models {
		if option.Value == value {
			return option, nil
		}
	}
	if n, err := strconv.Atoi(value); err == nil {
		option, err := position(catalogue.Models, n, "model")
		if err != nil {
			return option, fmt.Errorf("%w (available: %v)", err, catalogue.Models)
		}
		return option, nil
	}
	var matches []host.ModelOption
	for _, option := range catalogue.Models {
		if strings.EqualFold(option.Value, value) || strings.EqualFold(option.Label, value) {
			matches = append(matches, option)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return host.ModelOption{}, fmt.Errorf("model %q is not an unambiguous native option (available: %v)", value, catalogue.Models)
}

// QueryExecutionOptions reads the native catalogue for configuration editing.
// Current carries the caller's effective tuple.
func QueryExecutionOptions(ctx context.Context, root, launcherPath, runtimeTarget string, native map[string]string, current workflow.ExecutionChoice, input ExecutionSelectionInput) (ExecutionOptions, error) {
	node, err := executionNode(strings.TrimSpace(input.Node))
	if err != nil {
		return ExecutionOptions{}, err
	}
	effective := current.Clone()
	platform := effective.Provider
	if input.Platform != "" {
		descriptor, err := selectionPlatform(input.Platform)
		if err != nil {
			return ExecutionOptions{}, err
		}
		platform = descriptor.ID
	}
	model := (workflow.ExecutionChoice{Provider: platform}).WithDefaults(effective).Model
	adapter, err := host.LookupAdapter(platform)
	if err != nil {
		return ExecutionOptions{Node: node, Effective: effective, Platforms: executionPlatforms(), Platform: platform, Unavailable: true}, nil
	}
	if _, ok := adapter.(host.SelectionAdapter); !ok {
		return ExecutionOptions{Node: node, Effective: effective, Platforms: executionPlatforms(), Platform: platform, Unavailable: true, Host: true}, nil
	}
	catalogue, err := selectionCatalogue(ctx, root, launcherPath, runtimeTarget, native, platform, model, input.Refresh, input.Failures)
	if err != nil {
		return ExecutionOptions{}, err
	}
	if input.Model != "" {
		option, err := selectionModel(catalogue, input.Model)
		if err != nil {
			return ExecutionOptions{}, err
		}
		if option.Value != model {
			catalogue, err = selectionCatalogue(ctx, root, launcherPath, runtimeTarget, native, platform, option.Value, false, input.Failures)
			if err != nil {
				return ExecutionOptions{}, err
			}
		}
	}
	return ExecutionOptions{Node: node, Effective: effective, Platforms: executionPlatforms(), Platform: platform, Catalogue: catalogue, ModelScoped: adapter.HostDescriptor().ModelScopedSelection}, nil
}

// executionContext is the run's execution choice for a node, or its defaults
// for no node, and its frozen native paths. It holds the run only for this
// read, because a platform query that follows can wait for the user's login.
func (f *Application) executionContext(node string) (workflow.ExecutionChoice, map[string]string, error) {
	unlock, err := f.acquireControlNativeWindow()
	if err != nil {
		return workflow.ExecutionChoice{}, nil, err
	}
	defer unlock()
	snap, err := f.engine.Load()
	if err != nil {
		return workflow.ExecutionChoice{}, nil, err
	}
	var native map[string]string
	if snap.State.Settings != nil {
		native = snap.State.Settings.Values.Native
	}
	return snap.State.EffectiveExecutionChoice(node), native, nil
}

// FrozenExecutionDefaults reads the run's original execution choice without a native query.
func (f *Application) FrozenExecutionDefaults() (workflow.ExecutionChoice, error) {
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return workflow.ExecutionChoice{}, err
	}
	return snapshot.State.EffectiveExecutionChoice(""), nil
}

// QueryExecutionDefaults uses the run's frozen base without a node override.
func (f *Application) QueryExecutionDefaults(ctx context.Context, input ExecutionSelectionInput) (ExecutionOptions, error) {
	if retired, ok, err := f.RetiredTerminal(); err != nil {
		return ExecutionOptions{}, err
	} else if ok {
		var native map[string]string
		if retired.Termination.Settings != nil {
			native = retired.Termination.Settings.Values.Native
		}
		return QueryExecutionOptions(ctx, f.root, f.admission.LauncherPath, f.admission.Target, native, retired.Termination.EffectiveExecutionChoice(""), input)
	}
	current, native, err := f.executionContext("")
	if err != nil {
		return ExecutionOptions{}, err
	}
	return QueryExecutionOptions(ctx, f.root, f.admission.LauncherPath, f.admission.Target, native, current, input)
}

// QueryExecutionOptions reads native choices without recording a decision.
func (f *Application) QueryExecutionOptions(ctx context.Context, input ExecutionSelectionInput) (ExecutionOptions, error) {
	node, err := executionNode(strings.TrimSpace(input.Node))
	if err != nil {
		return ExecutionOptions{}, err
	}
	current, native, err := f.executionContext(node.ID)
	if err != nil {
		return ExecutionOptions{}, err
	}
	return QueryExecutionOptions(ctx, f.root, f.admission.LauncherPath, f.admission.Target, native, current, input)
}

// ExecutionSelection is a native choice for one configuration node.
type ExecutionSelection struct {
	Node   string                   `json:"node"`
	Choice workflow.ExecutionChoice `json:"choice"`
}

// PrepareExecutionSelection resolves and validates a tuple against native choices.
func PrepareExecutionSelection(ctx context.Context, root, launcherPath, runtimeTarget string, native map[string]string, current workflow.ExecutionChoice, input ExecutionSelectionInput) (*ExecutionSelection, error) {
	if input.Platform == "" && input.Model == "" && input.Effort == "" && input.Options == nil {
		return nil, fmt.Errorf("execution selection requires a platform, model, effort or native option")
	}
	options, err := QueryExecutionOptions(ctx, root, launcherPath, runtimeTarget, native, current, input)
	if err != nil {
		return nil, err
	}
	if options.Unavailable {
		return nil, fmt.Errorf("platform %q has no execution selection adapter (available: %v)", options.Platform, options.Platforms)
	}
	choice := options.Effective.Clone()
	if options.Platform != choice.Provider {
		choice = workflow.ExecutionChoice{Provider: options.Platform}
	}
	if input.Model != "" {
		model, err := selectionModel(options.Catalogue, input.Model)
		if err != nil {
			return nil, err
		}
		choice.Model = model.Value
	}
	if input.Effort != "" {
		choice.ReasoningEffort = input.Effort
		if n, err := strconv.Atoi(input.Effort); err == nil {
			model := cmp.Or(choice.Model, options.Catalogue.Current.Model, options.Catalogue.Default.Model)
			option, err := selectionModel(options.Catalogue, model)
			if err != nil {
				return nil, err
			}
			if len(option.Efforts) == 0 {
				return nil, validateExecutionChoice(choice, options.Catalogue)
			}
			choice.ReasoningEffort, err = position(option.Efforts, n, "effort")
			if err != nil {
				return nil, fmt.Errorf("%w (native options: %v)", err, option.Efforts)
			}
		}
	}
	if input.Options != nil {
		if choice.Options == nil {
			choice.Options = map[string]string{}
		}
		maps.Copy(choice.Options, input.Options)
	}
	if err := validateExecutionChoice(choice, options.Catalogue); err != nil {
		return nil, err
	}
	return &ExecutionSelection{Node: options.Node.ID, Choice: choice}, nil
}

func validateExecutionChoice(choice workflow.ExecutionChoice, catalogue host.SelectionCatalogue) error {
	if choice.Model == "" && choice.ReasoningEffort == "" && len(choice.Options) == 0 {
		return nil
	}
	model := cmp.Or(choice.Model, catalogue.Current.Model, catalogue.Default.Model)
	available := slices.Clone(catalogue.Options)
	if model != "" {
		option, err := selectionModel(catalogue, model)
		if err != nil {
			return err
		}
		available = append(available, option.Options...)
		if choice.ReasoningEffort != "" {
			switch {
			case option.Efforts == nil:
				return fmt.Errorf("native platform %q did not report effort options for model %q; cannot verify effort %q", choice.Provider, option.Value, choice.ReasoningEffort)
			case len(option.Efforts) == 0:
				return fmt.Errorf("model %q has no selectable reasoning effort (native options: [])", option.Value)
			case !slices.Contains(option.Efforts, choice.ReasoningEffort):
				return fmt.Errorf("effort %q is unavailable for model %q (native options: %v)", choice.ReasoningEffort, option.Value, option.Efforts)
			}
		}
	} else if choice.ReasoningEffort != "" {
		return fmt.Errorf("native platform %q did not report a model or effort options", choice.Provider)
	}
	for id, value := range choice.Options {
		index := slices.IndexFunc(available, func(option host.SelectionOption) bool {
			return option.ID == id
		})
		if index < 0 {
			return fmt.Errorf("native option %q is unavailable for platform %q/model %q", id, choice.Provider, model)
		}
		option := available[index]
		switch option.Kind {
		case "select":
			if !slices.ContainsFunc(option.Choices, func(candidate host.SelectionOptionValue) bool {
				return candidate.Value == value
			}) {
				return fmt.Errorf("native option %q has unavailable value %q", id, value)
			}
		case "text":
			if value == "" {
				return fmt.Errorf("native option %q requires a non-empty string", id)
			}
		case "integer":
			if _, err := strconv.ParseInt(value, 10, 64); err != nil {
				return fmt.Errorf("native option %q requires an integer", id)
			}
		default:
			return fmt.Errorf("native option %q is not writable", id)
		}
	}
	return nil
}
