// Package panel projects the flow-configuration panel's read surface and
// delegates every write to the existing settings and app owners. It adds
// no state, cache, or write path of its own.
package panel

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// Backend projects one project's configuration library for the panel. Root is
// the project directory and Home the user configuration home, matching the
// CLI's overlay inputs. PackageRoot is the calling window's explicit installed
// target; an empty value retains automatic admission resolution.
type Backend struct {
	Application app.Dependencies
	Root        string
	Home        string
	PackageRoot string
}

// RunSummary is the only run projection the panel receives: identity,
// progress, and the engine's node obligations. It never carries tokens or raw
// run state.
type RunSummary struct {
	Installed map[string]bool `json:"installed,omitempty"`
	RunID     string          `json:"runId"`
	Revision  uint64          `json:"revision"`
	Status    string          `json:"status"`
	StartedAt string          `json:"startedAt,omitempty"`
	// Requirement is the run's requirement document display name: the
	// basename of the confirmed intake source path, e.g. "requirements.md".
	Requirement   string                        `json:"requirement,omitempty"`
	Configuration string                        `json:"configuration"`
	Next          workflow.NextResult           `json:"next"`
	Nodes         []workflow.ExecutionNodeState `json:"nodes"`
	BusinessNodes []workflow.BusinessNode       `json:"businessNodes"`
	Topology      *workflow.TopologyBinding     `json:"topology,omitempty"`
	Flow          *workflow.FlowProgress        `json:"flow,omitempty"`
	Slices        []SliceProgress               `json:"slices,omitempty"`
}

// SliceProgress is the read-only identity/status of one slice child run plus
// the child's own node and flow projections; it never carries tokens or raw
// state.
type SliceProgress struct {
	ID              string                        `json:"id"`
	RunID           string                        `json:"runId"`
	Status          string                        `json:"status"`
	EnteredMainline bool                          `json:"enteredMainline,omitempty"`
	Nodes           []workflow.ExecutionNodeState `json:"nodes,omitempty"`
	Flow            *workflow.FlowProgress        `json:"flow,omitempty"`
}

// ConfigurationView adds the overlay scope the merged option was read from;
// settings.ConfigurationOption.Source is an absolute file path, which the API
// write surface must not echo back as the scope argument.
type ConfigurationView struct {
	settings.ConfigurationOption
	Scope        string          `json:"scope,omitempty"`
	EnabledNodes map[string]bool `json:"enabledNodes"`
}

// State is the merged configuration library view the panel renders.
type State struct {
	RoundLimitKeys    map[string]string   `json:"roundLimitKeys"`
	SwitchlessNodes   []string            `json:"switchlessNodes"`
	RoundDefaults     map[string]int      `json:"roundDefaults"`
	Installed         map[string]bool     `json:"installed"`
	ExecutionPrograms []ExecutionProgram  `json:"executionPrograms"`
	ExecutionContext  string              `json:"executionContext"`
	Configurations    []ConfigurationView `json:"configurations"`
	Blank             ConfigurationView   `json:"blank"`
	Active            string              `json:"active"`
	Effective         settings.Effective  `json:"effective"`
	Revisions         map[string]string   `json:"revisions"`
	Bindings          map[string][]string `json:"bindings"`
	Runs              []RunSummary        `json:"runs"`
	Error             string              `json:"error,omitempty"`
}

// IntakeCheck reports a saved confirmation candidate's current validity and
// the selection the panel recorded with it.
type IntakeCheck struct {
	Superseded bool               `json:"superseded"`
	Reason     string             `json:"reason,omitempty"`
	Preview    *app.IntakePreview `json:"preview,omitempty"`
}

// RequirementDocument carries the full source text and its intake-normalized
// Revision, while BoundRevision remains the existing receipt's revision.
type RequirementDocument struct {
	Source        string `json:"source"`
	Content       string `json:"content"`
	Revision      string `json:"revision"`
	BoundRevision string `json:"boundRevision"`
	Intake        bool   `json:"intake"`
}

func (b Backend) Requirement(intakePath, runID string) (RequirementDocument, error) {
	var receipt *app.IntakeConfirmationReceipt
	if runID != "" {
		run, err := b.openRun(b.Root, runID)
		if err != nil {
			return RequirementDocument{}, err
		}
		receipt = run.IntakeConfirmationReceipt
	} else if intakePath != "" {
		original, check, err := b.intakeReceipt(intakePath)
		if err != nil {
			return RequirementDocument{}, err
		}
		if check.Superseded {
			return RequirementDocument{}, errors.New(check.Reason)
		}
		receipt = &original
	}
	if receipt == nil || receipt.RequirementSource == "" {
		return RequirementDocument{}, nil
	}
	source := filepath.Clean(receipt.RequirementSource)
	if !filepath.IsLocal(source) || source == "." {
		return RequirementDocument{}, errors.New("requirement document must be within the project")
	}
	data, err := os.ReadFile(filepath.Join(b.Root, source))
	if err != nil {
		return RequirementDocument{}, fmt.Errorf("无法读取需求文件 %s：%w", receipt.RequirementSource, err)
	}
	return RequirementDocument{Source: receipt.RequirementSource, Content: string(data),
		Revision: app.RequirementContentRevision(data), BoundRevision: receipt.RequirementRevision, Intake: runID == ""}, nil
}

// State reads the merged library, overlay revisions, bindings, and every
// readable top-level run. A dangling active pointer is reported instead of
// silently falling back.
func (b Backend) State() (State, error) {
	effective, options, err := settings.LoadConfigurations(b.Root, b.Home)
	if err != nil && !errors.Is(err, settings.ErrActiveConfigurationMissing) {
		return State{}, err
	}
	blank := settings.DefaultConfiguration()
	state := State{RoundDefaults: map[string]int{}, RoundLimitKeys: map[string]string{},
		Installed:         installedExecutionPrograms(effective.Values.Native),
		ExecutionPrograms: executionPrograms(),
		Configurations:    configurationViews(options, effective),
		Blank:             ConfigurationView{ConfigurationOption: settings.ConfigurationOption{Configuration: blank}, EnabledNodes: configurationEnabledNodes(blank)},
		Active:            effective.ConfigurationName,
		Effective:         effective,
		Revisions:         effective.Revisions,
		Bindings:          map[string][]string{},
		Runs:              []RunSummary{},
	}
	for _, node := range definition.ExecutionNodes() {
		key := settings.RoundLimitKey(node.ID)
		if slices.Contains(settings.RoundLimitNodes, key) {
			state.RoundLimitKeys[node.ID], state.RoundDefaults[key] = key, blank.RoundLimit(node.ID)
		}
		if node.Switchless {
			state.SwitchlessNodes = append(state.SwitchlessNodes, node.ID)
		}
	}
	if err != nil {
		state.Error = err.Error()
	}
	// Only native query inputs identify a reusable library answer; configuration
	// names, overlay revisions and workflow progress do not shape that answer.
	inputs := []any{b.Root, effective.Values.Native, effective.Values.Model, effective.Values.ReasoningEffort}
	if admission, admissionErr := installation.ResolveEngineAdmission(b.Root, b.PackageRoot); admissionErr == nil {
		inputs = append(inputs, admission.LauncherPath, admission.Target, admission.Provider)
	}
	data, err := json.Marshal(inputs)
	if err != nil {
		return State{}, err
	}
	state.ExecutionContext = fmt.Sprintf("%x", sha256.Sum256(data))
	entries, readErr := os.ReadDir(filepath.Join(b.Root, app.EngineNamespace))
	if readErr != nil {
		return state, nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		run, runErr := b.openRun(b.Root, entry.Name())
		if runErr != nil || run.MasterRunID != "" {
			continue
		}
		if unfinished(run) {
			state.Bindings[run.Configuration.Name] = append(state.Bindings[run.Configuration.Name], run.RunID)
		}
		summary := runSummary(run, effective.Values.Native, state.Installed)
		for id, childID := range run.SliceChildren {
			child, err := b.openRun(b.Root, childID)
			if err != nil {
				continue
			}
			summary.Slices = append(summary.Slices, SliceProgress{
				ID:              id,
				RunID:           childID,
				Status:          child.Status,
				EnteredMainline: slices.Contains(run.FlowProgress.EnteredMainlineSlice, id),
				Nodes:           child.NodeStates,
				Flow:            &child.FlowProgress,
			})
		}
		slices.SortFunc(summary.Slices, func(a, b SliceProgress) int {
			return strings.Compare(a.ID, b.ID)
		})
		state.Runs = append(state.Runs, summary)
	}
	return state, nil
}

func (b Backend) openRun(root, runID string) (app.Run, error) {
	f, err := b.Application.Open(root, runID)
	if err != nil {
		return app.Run{}, err
	}
	return f.Show()
}

func runSummary(run app.Run, knownNative map[string]string, knownInstalled map[string]bool) RunSummary {
	requirement := ""
	if receipt := run.IntakeConfirmationReceipt; receipt != nil && receipt.RequirementSource != "" {
		requirement = path.Base(receipt.RequirementSource)
	}
	var installed map[string]bool
	if run.Settings != nil {
		if knownInstalled != nil && maps.Equal(run.Settings.Values.Native, knownNative) {
			installed = knownInstalled
		} else {
			installed = installedExecutionPrograms(run.Settings.Values.Native)
		}
	}
	return RunSummary{
		Installed:     installed,
		RunID:         run.RunID,
		Revision:      run.Revision,
		Status:        run.Status,
		StartedAt:     run.StartedAt,
		Requirement:   requirement,
		Configuration: run.Configuration.Name,
		Next:          run.Next,
		Nodes:         run.NodeStates,
		BusinessNodes: run.BusinessNodes,
		Topology:      run.Review.Topology,
		Flow:          &run.FlowProgress,
	}
}

// configurationViews derives each merged option's overlay scope by comparing
// its absolute source path to the effective overlay files; the built-in
// configuration has no writable scope.
func configurationViews(options []settings.ConfigurationOption, effective settings.Effective) []ConfigurationView {
	views := make([]ConfigurationView, 0, len(options))
	for _, option := range options {
		scope := configurationScope(effective, option.Source)
		views = append(views, ConfigurationView{ConfigurationOption: option, Scope: scope, EnabledNodes: configurationEnabledNodes(option.Configuration)})
	}
	return views
}

func configurationEnabledNodes(configuration settings.Configuration) map[string]bool {
	enabled := map[string]bool{"qa": configuration.FlowNodeRuns("qa")}
	for _, node := range definition.ExecutionNodes() {
		enabled[node.ID] = configuration.FlowNodeRuns(node.ID)
	}
	return enabled
}

func unfinished(run app.Run) bool {
	return run.Status != "COMPLETE" && run.Status != "ABORTED"
}

// Save persists the value selected by the user in the panel.
func (b Backend) Save(scope, name string, candidate settings.Configuration, overwrite bool, expected map[string]string) (settings.Effective, error) {
	return settings.WriteConfiguration(b.Root, b.Home, scope, name, candidate, overwrite, expected, b.writeGuard())
}

func (b Backend) writeGuard() settings.ConfigurationWriteGuard {
	return b.Application.ConfigurationWriteGuard(b.Root, func(app.ConfigurationChange) error { return nil })
}

// Copy delegates to the locked automatic naming in settings.SaveConfiguration.
func (b Backend) Copy(scope, source string, expected map[string]string) (string, error) {
	return settings.SaveConfiguration(b.Root, b.Home, scope, "", source, expected, b.writeGuard())
}

// Rename delegates to the settings owner with live run bindings.
func (b Backend) Rename(scope, name, newName string, expected map[string]string) (settings.Effective, error) {
	return settings.RenameConfiguration(b.Root, b.Home, scope, name, newName, func() (map[string][]string, error) {
		return b.Application.BoundConfigurations(b.Root)
	}, expected, b.writeGuard())
}

// Delete delegates to the settings owner with live run bindings.
func (b Backend) Delete(scope, name string, expected map[string]string) (settings.Effective, error) {
	return settings.DeleteConfiguration(b.Root, b.Home, scope, name, func() (map[string][]string, error) {
		return b.Application.BoundConfigurations(b.Root)
	}, expected, b.writeGuard())
}

// Use delegates to the settings owner; the active pointer writes through the
// project overlay.
func (b Backend) Use(name string, expected map[string]string) (settings.Effective, error) {
	return settings.UseConfiguration(b.Root, b.Home, "project", name, expected)
}

// panelEditableSettings names panel preferences; platform program fields come
// from the registered execution adapters.
var panelEditableSettings = map[string]bool{
	"panelSelection": true,
}

// EditPanelSetting changes one editable setting in its own overlay layer
// through the existing field-edit owner.
func (b Backend) EditPanelSetting(ctx context.Context, name, value string, selection programSelection, expected map[string]string) (settings.Effective, error) {
	if !panelEditableSettings[name] && !slices.ContainsFunc(executionPrograms(), func(program ExecutionProgram) bool {
		return program.Field == name
	}) {
		return settings.Effective{}, fmt.Errorf("setting %q is not editable from the panel", name)
	}
	effective, err := settings.Load(b.Root, b.Home)
	if err != nil {
		return settings.Effective{}, err
	}
	if err := b.validateExecutionProgram(ctx, effective, name, value, selection); err != nil {
		return settings.Effective{}, err
	}
	fields, err := settings.EditableFields(effective)
	if err != nil {
		return settings.Effective{}, err
	}
	for _, field := range fields {
		if field.Name != name {
			continue
		}
		scope := configurationScope(effective, field.Source)
		if scope == "" {
			scope = "project"
		}
		return settings.EditField(b.Root, b.Home, scope, field.Position, value, false, expected)
	}
	return settings.Effective{}, fmt.Errorf("unknown setting %q", name)
}

// ExecutionDefaults reads the native choices for a platform and model from
// the defaults a configuration starts with: a run's frozen base, or the
// installation's own values. Node overrides never apply to defaults.
func (b Backend) ExecutionDefaults(ctx context.Context, runID string, input app.ExecutionSelectionInput) (app.ExecutionOptions, error) {
	if runID != "" {
		f, err := b.Application.Open(b.Root, runID)
		if err != nil {
			return app.ExecutionOptions{}, err
		}
		return f.QueryExecutionDefaults(ctx, input)
	}
	effective, err := settings.Load(b.Root, b.Home)
	if err != nil {
		return app.ExecutionOptions{}, err
	}
	admission, err := installation.ResolveEngineAdmission(b.Root, b.PackageRoot)
	if err != nil {
		return app.ExecutionOptions{}, err
	}
	current := libraryExecutionDefaults(admission.Provider, effective.Values)
	return app.QueryExecutionOptions(ctx, b.Root, admission.LauncherPath, admission.Target, effective.Values.Native, current, input)
}

func libraryExecutionDefaults(provider string, values settings.Values) settings.ExecutionChoice {
	if descriptor, err := host.Lookup(provider); err == nil {
		provider = descriptor.ID
	}
	return settings.ExecutionChoice{Provider: provider, Model: values.Model, ReasoningEffort: values.ReasoningEffort}
}

// intakeReceipt loads the candidate's original confirmation receipt exactly as
// the issuing CLI wrote it; no path generation or renumbering.
func (b Backend) intakeReceipt(candidatePath string) (app.IntakeConfirmationReceipt, IntakeCheck, error) {
	path := candidatePath
	if !filepath.IsAbs(path) {
		path = filepath.Join(b.Root, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return app.IntakeConfirmationReceipt{}, IntakeCheck{Superseded: true, Reason: "the intake candidate no longer exists"}, nil
		}
		return app.IntakeConfirmationReceipt{}, IntakeCheck{}, err
	}
	var receipt app.IntakeConfirmationReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return app.IntakeConfirmationReceipt{}, IntakeCheck{Superseded: true, Reason: "the intake candidate is unreadable"}, nil
	}
	return receipt, IntakeCheck{}, nil
}

// CheckIntakeFreshness validates the candidate's artifact bindings ahead of any
// configuration selection, so a stale candidate surfaces as superseded instead
// of being hidden behind an invalid draft.
func (b Backend) CheckIntakeFreshness(candidatePath string) (IntakeCheck, error) {
	receipt, check, err := b.intakeReceipt(candidatePath)
	if err != nil || check.Superseded {
		return check, err
	}
	preview, err := app.CheckIntakeCandidate(b.Root, receipt, false)
	if err != nil {
		if strings.HasPrefix(err.Error(), app.InvalidIntakeConfirmation) {
			return IntakeCheck{Superseded: true, Reason: err.Error()}, nil
		}
		return IntakeCheck{}, err
	}
	return IntakeCheck{Preview: &preview}, nil
}

func configurationScope(effective settings.Effective, source string) string {
	for index, scope := range []string{"user", "project"} {
		if index < len(effective.Files) && source == effective.Files[index] {
			return scope
		}
	}
	return ""
}
