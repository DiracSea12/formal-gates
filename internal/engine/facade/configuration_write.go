package facade

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/settings"
)

// ConfigurationChange is the exact scope-aware library reduction for user review.
// It is a transient preview; the library and original run bindings own the facts.
type ConfigurationChange struct {
	Name           string                   `json:"name"`
	Scope          string                   `json:"scope"`
	Source         string                   `json:"source"`
	Configurations []string                 `json:"configurations,omitempty"`
	Before         *settings.Configuration  `json:"before,omitempty"`
	After          *settings.Configuration  `json:"after,omitempty"`
	Effects        []ConfigurationRunChange `json:"effects"`
	Digest         string                   `json:"digest"`
}

type ConfigurationRunChange struct {
	RunID string   `json:"runId,omitempty"`
	Nodes []string `json:"nodes"`
	Gates []string `json:"gates"`
}

type ConfigurationUserControlRequired struct{ Change ConfigurationChange }

func (e *ConfigurationUserControlRequired) Error() string {
	return "USER_CONTROL_REQUIRED: configuration changes can skip workflow duties in their scope; use the route panel or an interactive terminal\n" + e.Change.Preview()
}

func (change ConfigurationChange) Preview() string {
	var text strings.Builder
	fmt.Fprintf(&text, "配置：%s\n", change.Name)
	if len(change.Configurations) > 1 {
		fmt.Fprintf(&text, "本次库内变更：%s\n", strings.Join(change.Configurations, "、"))
	}
	if change.Scope == "user" {
		text.WriteString("作用域：共享用户配置，可能影响任何读取此用户配置库的项目；这里不枚举其他项目。\n")
	}
	if change.Source != "" {
		fmt.Fprintf(&text, "配置源：%s\n", change.Source)
	}
	if change.After == nil {
		text.WriteString("删除或更名共享配置；仍读取该名称的项目可能暂停，需由用户确认。\n")
	}
	if change.Scope == "user" && change.After != nil && change.After.Gates != nil && (change.Before == nil || change.Before.Gates == nil) {
		fmt.Fprintf(&text, "普通门从全部限制为：%s；未列出的普通门不再执行。\n", strings.Join(*change.After.Gates, "、"))
	}
	for _, effect := range change.Effects {
		if effect.RunID != "" {
			fmt.Fprintf(&text, "流程：%s\n", effect.RunID)
		}
		if len(effect.Nodes) > 0 {
			fmt.Fprintf(&text, "关闭后续节点：%s\n", strings.Join(effect.Nodes, "、"))
		}
		if len(effect.Gates) > 0 {
			fmt.Fprintf(&text, "移除后续普通门：%s\n", strings.Join(effect.Gates, "、"))
		}
	}
	text.WriteString("已经领取执行的职责保留原执行配置；这些选择用于后续尚未领取的职责。\n")
	return text.String()
}

// ConfigurationWriteGuard uses original bindings and scoped values under the
// settings lock. User interaction occurs outside this callback, before retry.
func ConfigurationWriteGuard(root string, approve func(ConfigurationChange) error) settings.ConfigurationWriteGuard {
	return func(scope string, before, after []settings.ConfigurationOption) error {
		var changedNames []string
		for _, original := range before {
			if !slices.ContainsFunc(after, func(candidate settings.ConfigurationOption) bool {
				return candidate.Name == original.Name && reflect.DeepEqual(candidate.Configuration, original.Configuration)
			}) {
				changedNames = append(changedNames, original.Name)
			}
		}
		for _, candidate := range after {
			if !slices.ContainsFunc(before, func(original settings.ConfigurationOption) bool { return original.Name == candidate.Name }) {
				changedNames = append(changedNames, candidate.Name)
			}
		}
		slices.Sort(changedNames)
		authorize := func(change ConfigurationChange) error {
			change.Configurations = changedNames
			slices.SortFunc(change.Effects, func(a, b ConfigurationRunChange) int { return strings.Compare(a.RunID, b.RunID) })
			if scope == "user" {
				change.Digest = controlDigest(struct {
					Scope         string
					Before, After []settings.ConfigurationOption
				}{scope, before, after})
			} else {
				change.Digest = controlDigest(struct {
					Change        ConfigurationChange
					Before, After []settings.ConfigurationOption
				}{change, before, after})
			}
			if approve == nil {
				return &ConfigurationUserControlRequired{Change: change}
			}
			return approve(change)
		}
		if scope == "user" {
			for _, original := range before {
				if slices.ContainsFunc(after, func(option settings.ConfigurationOption) bool { return option.Name == original.Name }) {
					continue
				}
				if err := authorize(ConfigurationChange{Name: original.Name, Scope: scope, Source: original.Source, Before: &original.Configuration}); err != nil {
					return err
				}
			}
		}
		var bound map[string][]string
		for _, candidate := range after {
			position := slices.IndexFunc(before, func(value settings.ConfigurationOption) bool { return value.Name == candidate.Name })
			var original *settings.Configuration
			if position >= 0 {
				original = &before[position].Configuration
			}
			if original == nil && scope != "user" {
				continue
			}
			if original != nil && reflect.DeepEqual(original.FlowSelection, candidate.Configuration.FlowSelection) && slices.Equal(original.QAModes, candidate.Configuration.QAModes) && reflect.DeepEqual(original.Gates, candidate.Configuration.Gates) {
				continue
			}
			change := ConfigurationChange{Name: candidate.Name, Scope: scope, Source: candidate.Source, Before: original, After: &candidate.Configuration}
			if scope == "user" {
				// A new shared name can restore an unavailable binding in another project.
				basis := settings.Configuration{QAModes: []string{"blackbox", "whitebox"}}
				if original != nil {
					basis = *original
				}
				var known []string
				if basis.Gates != nil {
					known = *basis.Gates
				}
				nodes, removed := configurationReductions(basis, candidate.Configuration, known)
				if len(nodes) == 0 && len(removed) == 0 && !(basis.Gates == nil && candidate.Configuration.Gates != nil) {
					continue
				}
				change.Effects = []ConfigurationRunChange{{Nodes: nodes, Gates: removed}}
			} else {
				if bound == nil {
					var err error
					bound, err = BoundConfigurations(root)
					if err != nil {
						return err
					}
				}
				if len(bound[candidate.Name]) == 0 {
					continue
				}
				for _, id := range bound[candidate.Name] {
					owner, err := Open(root, id)
					if err != nil {
						return err
					}
					gates, err := configurationGates(owner.admission.Target, owner.root)()
					if err != nil {
						return err
					}
					nodes, removed := configurationReductions(*original, candidate.Configuration, gates)
					if len(nodes) > 0 || len(removed) > 0 {
						change.Effects = append(change.Effects, ConfigurationRunChange{RunID: id, Nodes: nodes, Gates: removed})
					}
				}
			}
			if len(change.Effects) == 0 {
				continue
			}
			if err := authorize(change); err != nil {
				return err
			}
		}
		return nil
	}
}

func configurationReductions(before, after settings.Configuration, gates []string) ([]string, []string) {
	enabled := func(value settings.Configuration, node string) bool {
		return value.FlowSelection == nil || !slices.Contains(value.FlowSelection.Disabled, node)
	}
	var nodes, removed []string
	for _, node := range definition.MainFlowNodes() {
		if node.ID != "qa" && enabled(before, node.ID) && !enabled(after, node.ID) {
			nodes = append(nodes, node.ID)
		}
	}
	for _, mode := range []string{"blackbox", "whitebox"} {
		if before.QAModeEnabled(mode) && !after.QAModeEnabled(mode) {
			nodes = append(nodes, "qa-"+mode)
		}
	}
	if enabled(before, "gate") && enabled(after, "gate") {
		for _, gate := range gates {
			if (before.Gates == nil || slices.Contains(*before.Gates, gate)) && after.Gates != nil && !slices.Contains(*after.Gates, gate) {
				removed = append(removed, gate)
			}
		}
	}
	return nodes, removed
}
