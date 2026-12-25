package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/host"
)

// FlowSelection owns the fixed main-flow choices of a run.
type FlowSelection struct {
	Disabled []string `json:"disabled"`
}

// ExecutionChoice preserves native values. On the run platform, omitted values
// inherit run defaults. Changing platform leaves omitted native options unset.
type ExecutionChoice struct {
	Provider        string            `json:"provider,omitempty"`
	Model           string            `json:"model,omitempty"`
	ReasoningEffort string            `json:"reasoningEffort,omitempty"`
	Options         map[string]string `json:"options,omitempty"`
}

// ExecutionDefaults is the choice a node of an installation on the provider
// starts from.
func (values Values) ExecutionDefaults(provider string) ExecutionChoice {
	return ExecutionChoice{Provider: provider, Model: values.Model, ReasoningEffort: values.ReasoningEffort}
}

// Equal compares the complete native execution choice by value.
func (choice ExecutionChoice) Equal(other ExecutionChoice) bool {
	return choice.Provider == other.Provider && choice.Model == other.Model && choice.ReasoningEffort == other.ReasoningEffort && maps.Equal(choice.Options, other.Options)
}

func (choice ExecutionChoice) Clone() ExecutionChoice {
	choice.Options = maps.Clone(choice.Options)
	return choice
}

// Configuration groups workflow choices. A nil Gates selects all discovered
// ordinary gates; an explicit empty list selects none. QA is selected separately.
// An omitted round limit uses the default of its responsibility.
type Configuration struct {
	FlowSelection *FlowSelection             `json:"flowSelection,omitempty"`
	QAModes       []string                   `json:"qaModes"`
	Gates         *[]string                  `json:"gates,omitempty"`
	Execution     map[string]ExecutionChoice `json:"execution,omitempty"`
	RoundLimits   map[string]int             `json:"roundLimits,omitempty"`
}

// Built-in configurations supply defaults until a user or project entry with
// the same name overrides them. Their names cannot be renamed or deleted.
const (
	DefaultConfigurationName = "默认"
	FullConfigurationName    = "全量路线"
)

// RoundLimitNodes are the responsibilities with a configurable automatic
// round limit.
var RoundLimitNodes = []string{"product-review", "tech-review", "qa-blackbox", "qa-whitebox", "repair"}

const DefaultRoundLimit = 3

// DefaultCaseReviewLimit is how often one place of a case set may be rejected.
const DefaultCaseReviewLimit = 2

// QAModes are the QA groups a configuration can select.
var QAModes = []string{BlackboxQAID, WhiteboxQAID}

// ErrActiveConfigurationMissing reports an active pointer that names no
// configuration in any layer.
var ErrActiveConfigurationMissing = errors.New("does not exist")

var builtinConfigurations = map[string]Configuration{
	DefaultConfigurationName: DefaultConfiguration(),
	FullConfigurationName:    {QAModes: slices.Clone(QAModes)},
}

func isBuiltinConfiguration(name string) bool {
	_, found := builtinConfigurations[name]
	return found
}

func builtinConfigurationError(name string) error {
	return fmt.Errorf("built-in configuration %q cannot be created, renamed or deleted; edit it or overwrite its saved value", name)
}

func DefaultConfiguration() Configuration {
	return Configuration{QAModes: []string{}}
}

// QAModeForNode returns the configuration mode of a selectable QA group node.
func QAModeForNode(node string) string {
	switch node {
	case "qa-" + BlackboxQAID:
		return BlackboxQAID
	case "qa-" + WhiteboxQAID:
		return WhiteboxQAID
	default:
		return ""
	}
}

// FlowNodeRuns reports whether the configuration enables a flow node or QA group.
func (configuration Configuration) FlowNodeRuns(node string) bool {
	if mode := QAModeForNode(node); mode != "" {
		return configuration.QAModeEnabled(mode)
	}
	if sources := definition.SwitchlessSources(node); sources != nil {
		return slices.ContainsFunc(sources, configuration.FlowNodeRuns)
	}
	if configuration.FlowSelection != nil && slices.Contains(configuration.FlowSelection.Disabled, node) {
		return false
	}
	return node != "qa" || len(configuration.QAModes) != 0
}

func (configuration Configuration) QAModeEnabled(mode string) bool {
	return configuration.FlowNodeRuns("qa") && slices.Contains(configuration.QAModes, mode)
}

// SetQAMode changes the effective QA selection and keeps its two persisted
// fields consistent. Disabled QA discards latent modes before editing, so
// enabling one mode cannot silently enable the other. No selected modes
// disables the QA node; selecting any mode enables it.
func (configuration *Configuration) SetQAMode(mode string, enabled bool) {
	if configuration.FlowSelection == nil {
		configuration.FlowSelection = &FlowSelection{}
	}
	if slices.Contains(configuration.FlowSelection.Disabled, "qa") {
		configuration.QAModes = nil
	}
	configuration.QAModes = SetSelection(configuration.QAModes, mode, enabled)
	configuration.FlowSelection.Disabled = SetSelection(configuration.FlowSelection.Disabled, "qa", len(configuration.QAModes) == 0)
}

// SetFlowNodeEnabled edits a flow node or QA group. The aggregate QA node switches both groups.
func (configuration *Configuration) SetFlowNodeEnabled(node string, enabled bool) {
	if mode := QAModeForNode(node); mode != "" {
		configuration.SetQAMode(mode, enabled)
		return
	}
	if node == "qa" {
		for _, mode := range QAModes {
			configuration.SetQAMode(mode, enabled)
		}
		return
	}
	if configuration.FlowSelection == nil {
		configuration.FlowSelection = &FlowSelection{}
	}
	configuration.FlowSelection.Disabled = SetSelection(configuration.FlowSelection.Disabled, node, !enabled)
}

func (configuration Configuration) EffectiveExecutionChoice(node string, defaults ExecutionChoice) ExecutionChoice {
	return configuration.Execution[node].WithDefaults(defaults)
}

// WithDefaults fills omissions from the defaults of the same provider.
func (choice ExecutionChoice) WithDefaults(defaults ExecutionChoice) ExecutionChoice {
	defaults = defaults.Clone()
	if choice.Provider != "" && choice.Provider != defaults.Provider {
		defaults = ExecutionChoice{Provider: choice.Provider}
	}
	if choice.Model != "" {
		defaults.Model = choice.Model
	}
	if choice.ReasoningEffort != "" {
		defaults.ReasoningEffort = choice.ReasoningEffort
	}
	if len(choice.Options) > 0 {
		if defaults.Options == nil {
			defaults.Options = map[string]string{}
		}
		maps.Copy(defaults.Options, choice.Options)
	}
	return defaults
}

// RoundLimitKey maps an execution responsibility to its persisted limit key.
func RoundLimitKey(node string) string {
	if node == "start-readiness" {
		return "tech-review"
	}
	return node
}

func (configuration Configuration) RoundLimit(node string) int {
	if limit, present := configuration.RoundLimits[RoundLimitKey(node)]; present {
		return limit
	}
	if node == "qa-blackbox" || node == "qa-whitebox" {
		return DefaultCaseReviewLimit
	}
	return DefaultRoundLimit
}

func ValidateFlowSelection(selection *FlowSelection) error {
	if selection == nil {
		return nil
	}
	var ids []string
	for _, node := range definition.MainFlowNodes() {
		ids = append(ids, node.ID)
	}
	for i, id := range selection.Disabled {
		if !slices.Contains(ids, id) {
			return fmt.Errorf("flow selection: unknown main-flow node %q (available: %v)", id, ids)
		}
		if slices.Contains(selection.Disabled[:i], id) {
			return fmt.Errorf("flow selection: node %q is disabled more than once", id)
		}
		if sources := definition.SwitchlessSources(id); sources != nil {
			var names []string
			for _, source := range sources {
				names = append(names, definition.DutyName(source))
			}
			return fmt.Errorf("%s随%s启用，不能单独关闭；可以改它的平台、模型和推理强度", definition.DutyName(id), strings.Join(names, "、"))
		}
	}
	return nil
}

func ValidateConfiguration(configuration Configuration) error {
	if err := ValidateFlowSelection(configuration.FlowSelection); err != nil {
		return err
	}
	for i, mode := range configuration.QAModes {
		if !slices.Contains(QAModes, mode) {
			return fmt.Errorf("unknown QA mode %q (available: %s)", mode, strings.Join(QAModes, ", "))
		}
		if slices.Contains(configuration.QAModes[:i], mode) {
			return fmt.Errorf("QA mode %q is selected more than once", mode)
		}
	}
	if configuration.Gates != nil {
		for i, gate := range *configuration.Gates {
			if !IsOrdinaryGateID(gate) {
				return fmt.Errorf("%q is not an ordinary gate", gate)
			}
			if slices.Contains((*configuration.Gates)[:i], gate) {
				return fmt.Errorf("gate %q is selected more than once", gate)
			}
		}
	}
	var ids []string
	for _, node := range definition.ExecutionNodes() {
		ids = append(ids, node.ID)
	}
	for node, choice := range configuration.Execution {
		if !slices.Contains(ids, node) {
			return fmt.Errorf("unknown execution node %q (available: %v)", node, ids)
		}
		if choice.Provider != "" {
			platform, err := host.Lookup(choice.Provider)
			if err != nil || platform.ID != choice.Provider {
				return fmt.Errorf("execution node %s: unsupported canonical platform %q", node, choice.Provider)
			}
		}
		if choice.Model != "" && strings.TrimSpace(choice.Model) == "" || choice.ReasoningEffort != "" && strings.TrimSpace(choice.ReasoningEffort) == "" {
			return fmt.Errorf("execution node %s: model and effort must be nonempty values or omitted", node)
		}
		for key, value := range choice.Options {
			if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
				return fmt.Errorf("execution node %s: native option keys and values must be nonempty", node)
			}
		}
	}
	for node, limit := range configuration.RoundLimits {
		if !slices.Contains(RoundLimitNodes, node) {
			return fmt.Errorf("unknown round limit %q (available: %v)", node, RoundLimitNodes)
		}
		if limit < 1 || limit > 64 {
			return fmt.Errorf("round limit %s must be 1..64", node)
		}
	}
	return nil
}

type ConfigurationOption struct {
	Position      int           `json:"position"`
	Name          string        `json:"name"`
	Source        string        `json:"source"`
	Active        bool          `json:"active"`
	Builtin       bool          `json:"builtin,omitempty"`
	Configuration Configuration `json:"configuration"`
}

// LoadConfigurations uses the same loader as run creation and field editing.
// Only the selected configuration is included in Effective.
// With ErrActiveConfigurationMissing it still returns the merged options so
// the active pointer can be rewritten.
func LoadConfigurations(root, home string) (Effective, []ConfigurationOption, error) {
	return load(root, home, "", nil)
}

type configurationSet struct {
	values  map[string]Configuration
	sources map[string]string
	active  string
}

func newConfigurationSet() *configurationSet {
	set := &configurationSet{values: map[string]Configuration{}, sources: map[string]string{}, active: DefaultConfigurationName}
	for name, configuration := range builtinConfigurations {
		set.values[name], set.sources[name] = CloneConfiguration(configuration), "default"
	}
	return set
}

func (set *configurationSet) apply(path string, raw map[string]json.RawMessage) error {
	if data, present := raw["configurations"]; present {
		var named map[string]json.RawMessage
		if err := json.Unmarshal(data, &named); err != nil {
			return fmt.Errorf("%s: configurations: %w", path, err)
		}
		for name, data := range named {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("%s: configuration name must be nonempty", path)
			}
			var fields map[string]any
			if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
				return fmt.Errorf("%s: configuration %q must be an object", path, name)
			}
			if configurationHasNull(fields) {
				return fmt.Errorf("%s: configuration %q: null is invalid; remove the field to inherit", path, name)
			}
			configuration := DefaultConfiguration()
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&configuration); err != nil {
				return fmt.Errorf("%s: configuration %q: %w", path, name, err)
			}
			configuration, err := CanonicalConfiguration(configuration)
			if err != nil {
				return fmt.Errorf("%s: configuration %q: %w", path, name, err)
			}
			if err := ValidateConfiguration(configuration); err != nil {
				return fmt.Errorf("%s: configuration %q: %w", path, name, err)
			}
			set.values[name], set.sources[name] = configuration, path
		}
	}
	if data, present := raw["configuration"]; present {
		if err := json.Unmarshal(data, &set.active); err != nil || strings.TrimSpace(set.active) == "" {
			return fmt.Errorf("%s: configuration must name an existing configuration", path)
		}
	}
	return nil
}

func configurationHasNull(value any) bool {
	switch value := value.(type) {
	case nil:
		return true
	case map[string]any:
		for _, child := range value {
			if configurationHasNull(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if configurationHasNull(child) {
				return true
			}
		}
	}
	return false
}

func (set *configurationSet) options() []ConfigurationOption {
	names := make([]string, 0, len(set.values))
	for name := range set.values {
		if name != DefaultConfigurationName {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	names = append([]string{DefaultConfigurationName}, names...)
	options := make([]ConfigurationOption, 0, len(names))
	for i, name := range names {
		options = append(options, ConfigurationOption{Position: i + 1, Name: name, Source: set.sources[name], Active: name == set.active, Builtin: isBuiltinConfiguration(name), Configuration: set.values[name]})
	}
	return options
}

func SelectConfiguration(options []ConfigurationOption, selection string) (ConfigurationOption, error) {
	for _, option := range options {
		if option.Name == selection || selection == "" && option.Active {
			return option, nil
		}
	}
	if n, err := strconv.Atoi(selection); err == nil && n >= 1 && n <= len(options) {
		return options[n-1], nil
	}
	return ConfigurationOption{}, fmt.Errorf("unknown configuration %q; use settings show to select its name or position", selection)
}

func CloneConfiguration(configuration Configuration) Configuration {
	if configuration.FlowSelection != nil {
		configuration.FlowSelection = &FlowSelection{Disabled: slices.Clone(configuration.FlowSelection.Disabled)}
	}
	configuration.QAModes = slices.Clone(configuration.QAModes)
	configuration.Execution = maps.Clone(configuration.Execution)
	for node, choice := range configuration.Execution {
		configuration.Execution[node] = choice.Clone()
	}
	configuration.RoundLimits = maps.Clone(configuration.RoundLimits)
	if configuration.Gates != nil {
		gates := slices.Clone(*configuration.Gates)
		configuration.Gates = &gates
	}
	return configuration
}

func SetSelection(values []string, value string, selected bool) []string {
	values = slices.DeleteFunc(values, func(existing string) bool {
		return existing == value
	})
	if selected {
		values = append(values, value)
	}
	return values
}

func configurationMap(raw map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	named := map[string]json.RawMessage{}
	if data, present := raw["configurations"]; present {
		if err := json.Unmarshal(data, &named); err != nil {
			return nil, err
		}
	}
	return named, nil
}

// SaveConfiguration returns the created name without changing the active pointer.
// An omitted name ("") requests a unique copy name from the locked merged view.
func SaveConfiguration(root, home, scope, name, from string, expected map[string]string, guards ...ConfigurationWriteGuard) (string, error) {
	if name != "" && strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("configuration name must be nonempty")
	}
	if isBuiltinConfiguration(name) {
		return "", builtinConfigurationError(name)
	}
	_, err := editOverlay(root, home, scope, expected, func(raw map[string]json.RawMessage, effective Effective, options []ConfigurationOption) error {
		selected, err := SelectConfiguration(options, from)
		if err != nil {
			return err
		}
		if name == "" {
			base := selected.Name + " 副本"
			name = base
			for number := 2; slices.ContainsFunc(options, func(option ConfigurationOption) bool {
				return option.Name == name
			}); number++ {
				name = fmt.Sprintf("%s %d", base, number)
			}
		} else if slices.ContainsFunc(options, func(option ConfigurationOption) bool {
			return option.Name == name
		}) {
			return fmt.Errorf("configuration %q already exists; use settings set to modify it", name)
		}
		return storeConfiguration(raw, name, selected.Configuration)
	}, guards...)
	if err != nil {
		return "", err
	}
	return name, nil
}

func storeConfiguration(raw map[string]json.RawMessage, name string, configuration Configuration) error {
	configuration, err := CanonicalConfiguration(configuration)
	if err != nil {
		return err
	}
	named, err := configurationMap(raw)
	if err != nil {
		return err
	}
	if configuration.QAModes == nil {
		configuration.QAModes = []string{}
	}
	if configuration.FlowSelection != nil && configuration.FlowSelection.Disabled == nil {
		configuration.FlowSelection.Disabled = []string{}
	}
	if configuration.Gates != nil && *configuration.Gates == nil {
		empty := []string{}
		configuration.Gates = &empty
	}
	named[name], err = json.Marshal(configuration)
	if err != nil {
		return err
	}
	raw["configurations"], err = json.Marshal(named)
	return err
}

// CanonicalConfiguration accepts host aliases and returns a copy using only
// descriptor IDs so execution inheritance and edit guards compare one identity.
func CanonicalConfiguration(configuration Configuration) (Configuration, error) {
	configuration = CloneConfiguration(configuration)
	for node, choice := range configuration.Execution {
		if choice.Provider == "" {
			continue
		}
		platform, err := host.Lookup(choice.Provider)
		if err != nil {
			return Configuration{}, fmt.Errorf("execution node %s: unsupported platform %q", node, choice.Provider)
		}
		choice.Provider = platform.ID
		configuration.Execution[node] = choice
	}
	return configuration, nil
}

// WriteConfiguration stores a complete named value in one locked transaction:
// create requires a free name in the merged view. Overwrite requires the target
// to live in this scope, except built-in names may be overridden in either
// layer. The active pointer is unchanged.
func WriteConfiguration(root, home, scope, name string, configuration Configuration, overwrite bool, expected map[string]string, guards ...ConfigurationWriteGuard) (Effective, error) {
	if strings.TrimSpace(name) == "" {
		return Effective{}, fmt.Errorf("configuration name must be nonempty")
	}
	return editOverlay(root, home, scope, expected, func(raw map[string]json.RawMessage, effective Effective, options []ConfigurationOption) error {
		var existing *ConfigurationOption
		for i := range options {
			if options[i].Name == name {
				existing = &options[i]
				break
			}
		}
		if !overwrite {
			if existing != nil {
				return fmt.Errorf("configuration %q already exists", name)
			}
		} else {
			if existing == nil {
				return fmt.Errorf("configuration %q does not exist", name)
			}
			path := configurationScopePath(effective.Files, scope)
			if existing.Source != path && !isBuiltinConfiguration(name) {
				return fmt.Errorf("configuration %q source is %s, not the %s scope; select its source scope", name, existing.Source, scope)
			}
		}
		return storeConfiguration(raw, name, configuration)
	}, guards...)
}

// EditConfiguration reads and changes its selected value while holding the
// same overlay lock as field edits, preserving concurrent edits to other values.
func EditConfiguration(root, home, scope, selection string, expected map[string]string, change func(*Configuration) error, guards ...ConfigurationWriteGuard) (Effective, error) {
	return editOverlay(root, home, scope, expected, func(raw map[string]json.RawMessage, effective Effective, options []ConfigurationOption) error {
		selected, err := SelectConfiguration(options, selection)
		if err != nil {
			return err
		}
		path := configurationScopePath(effective.Files, scope)
		if scope == "user" && selected.Source != path && !isBuiltinConfiguration(selected.Name) {
			return fmt.Errorf("configuration %q source is %s, not the %s scope; select its source scope", selected.Name, selected.Source, scope)
		}
		configuration := CloneConfiguration(selected.Configuration)
		if err := change(&configuration); err != nil {
			return err
		}
		return storeConfiguration(raw, selected.Name, configuration)
	}, guards...)
}

// UseConfiguration also repairs a dangling active pointer: its target may be
// any configuration saved in a layer, or a built-in configuration.
func UseConfiguration(root, home, scope, selection string, expected map[string]string) (Effective, error) {
	return editOverlay(root, home, scope, expected, func(raw map[string]json.RawMessage, effective Effective, options []ConfigurationOption) error {
		selected, err := SelectConfiguration(options, selection)
		if err != nil {
			return err
		}
		raw["configuration"], err = json.Marshal(selected.Name)
		return err
	})
}

// DeleteConfiguration and RenameConfiguration require the selected source scope
// and change only that file. resolveBindings reads unfinished run bindings inside
// the locked edit window; it must not acquire business or writer locks.
func DeleteConfiguration(root, home, scope, selection string, resolveBindings func() (map[string][]string, error), expected map[string]string, guards ...ConfigurationWriteGuard) (Effective, error) {
	return editOverlay(root, home, scope, expected, func(raw map[string]json.RawMessage, effective Effective, options []ConfigurationOption) error {
		name, named, err := unboundSavedConfiguration(raw, effective, options, scope, selection, resolveBindings)
		if err != nil {
			return err
		}
		delete(named, name)
		if raw["configurations"], err = json.Marshal(named); err != nil {
			return err
		}
		return retargetActive(raw, name, DefaultConfigurationName)
	}, guards...)
}

func RenameConfiguration(root, home, scope, selection, newName string, resolveBindings func() (map[string][]string, error), expected map[string]string, guards ...ConfigurationWriteGuard) (Effective, error) {
	if strings.TrimSpace(newName) == "" {
		return Effective{}, fmt.Errorf("new configuration name must be supplied by the user")
	}
	if isBuiltinConfiguration(newName) {
		return Effective{}, builtinConfigurationError(newName)
	}
	return editOverlay(root, home, scope, expected, func(raw map[string]json.RawMessage, effective Effective, options []ConfigurationOption) error {
		name, named, err := unboundSavedConfiguration(raw, effective, options, scope, selection, resolveBindings)
		if err != nil {
			return err
		}
		for _, option := range options {
			if option.Name == newName {
				return fmt.Errorf("configuration %q already exists", newName)
			}
		}
		named[newName] = named[name]
		delete(named, name)
		if raw["configurations"], err = json.Marshal(named); err != nil {
			return err
		}
		return retargetActive(raw, name, newName)
	}, guards...)
}

func unboundSavedConfiguration(raw map[string]json.RawMessage, effective Effective, options []ConfigurationOption, scope, selection string, resolveBindings func() (map[string][]string, error)) (string, map[string]json.RawMessage, error) {
	selected, err := SelectConfiguration(options, selection)
	if err != nil {
		return "", nil, err
	}
	if isBuiltinConfiguration(selected.Name) {
		return "", nil, builtinConfigurationError(selected.Name)
	}
	path := configurationScopePath(effective.Files, scope)
	named, err := configurationMap(raw)
	if err != nil {
		return "", nil, err
	}
	if selected.Source != path {
		return "", nil, fmt.Errorf("configuration %q source is %s, not the %s scope; select its source scope", selected.Name, selected.Source, scope)
	}
	bound, err := resolveBindings()
	if err != nil {
		return "", nil, err
	}
	if runs := bound[selected.Name]; len(runs) != 0 {
		return "", nil, fmt.Errorf("configuration %q is bound to unfinished runs %s; edit it instead", selected.Name, strings.Join(runs, ", "))
	}
	return selected.Name, named, nil
}

// retargetActive keeps this file's active pointer naming an existing value.
func retargetActive(raw map[string]json.RawMessage, from, to string) error {
	data, present := raw["configuration"]
	if !present {
		return nil
	}
	var active string
	if err := json.Unmarshal(data, &active); err != nil || active != from {
		return err
	}
	var err error
	raw["configuration"], err = json.Marshal(to)
	return err
}
