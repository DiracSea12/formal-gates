package app

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"formal-gates/internal/engine/workflow"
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
	Configuration string    `json:"configuration,omitempty"`
	RunID         string    `json:"runId,omitempty"`
	Nodes         []string  `json:"nodes"`
	Gates         []string  `json:"gates"`
	LimitedGates  *[]string `json:"limitedGates,omitempty"`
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
	for _, effect := range change.Effects {
		if effect.Configuration != "" && effect.Configuration != change.Name {
			fmt.Fprintf(&text, "配置：%s\n", effect.Configuration)
		}
		if effect.RunID != "" {
			fmt.Fprintf(&text, "流程：%s\n", effect.RunID)
		}
		if effect.LimitedGates != nil {
			fmt.Fprintf(&text, "普通门从全部限制为：%s；未列出的普通门不再执行。\n", strings.Join(*effect.LimitedGates, "、"))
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

// ConfigurationWriteGuard validates effective run changes under the settings
// transaction and applies the caller's user-control boundary to reductions.
func (dependencies Dependencies) ConfigurationWriteGuard(root string, approve func(ConfigurationChange) error) settings.ConfigurationWriteGuard {
	return func(write settings.ConfigurationWrite, holdUntilWrite func(func())) error {
		effective := configurationChanges(write.EffectiveBefore, write.EffectiveAfter)
		var bindings map[string]*configurationBindings
		var owners map[string]*Application
		hold := func(id, name string) error {
			owner := owners[id]
			if owner == nil {
				return fmt.Errorf("configuration %q is bound to unavailable run %s", name, id)
			}
			unlock, err := owner.acquireNativeWindow()
			if err != nil {
				return err
			}
			holdUntilWrite(unlock)
			return nil
		}
		for _, change := range effective {
			if change.After == nil {
				continue
			}
			if owners == nil {
				runs, err := dependencies.ProjectRuns(root)
				if err != nil {
					return err
				}
				bindings, owners = configurationRuns(runs), map[string]*Application{}
				for _, run := range runs {
					owners[run.RunID] = run.Application
				}
			}
			runs := bindings[change.Name]
			if runs == nil {
				continue
			}
			for _, master := range runs.masters {
				if err := hold(master, change.Name); err != nil {
					return err
				}
				owner := owners[master]
				parent, nodes, gates, err := owner.engine.ValidateConfigurationWrite(change.Name, change.Before, *change.After, nil)
				if err != nil {
					return err
				}
				effect := ConfigurationRunChange{RunID: master, Nodes: nodes, Gates: gates}
				for _, child := range runs.children[master] {
					if parent.State.SliceEnteredMainline(child) {
						continue
					}
					if err := hold(child, change.Name); err != nil {
						return err
					}
					childOwner := owners[child]
					if childOwner.admission != owner.admission || childOwner.envelope != owner.envelope {
						return fmt.Errorf("child installation and version identity differ from the parent")
					}
					_, nodes, gates, err := childOwner.engine.ValidateConfigurationWrite(change.Name, change.Before, *change.After, &parent)
					if err != nil {
						return err
					}
					effect.Nodes = appendMissing(effect.Nodes, nodes)
					effect.Gates = appendMissing(effect.Gates, gates)
				}
				if len(effect.Nodes) > 0 || len(effect.Gates) > 0 {
					change.Effects = append(change.Effects, effect)
				}
			}
		}

		changes := effective
		if write.Scope == "user" {
			changes = configurationChanges(write.Before, write.After)
		}
		var names []string
		for _, change := range changes {
			names = append(names, change.Name)
		}
		var protected *ConfigurationChange
		var effects []ConfigurationRunChange
		for _, change := range changes {
			if write.Scope == "user" {
				if change.After == nil {
					protected = change
					continue
				}
				// A new shared name may restore an unavailable binding in another project.
				basis := settings.Configuration{QAModes: slices.Clone(settings.QAModes)}
				if change.Before != nil {
					basis = *change.Before
				}
				var known []string
				if basis.Gates != nil {
					known = *basis.Gates
				}
				nodes, gates := workflow.ConfigurationReductions(basis, *change.After, known)
				effect := ConfigurationRunChange{Nodes: nodes, Gates: gates}
				if basis.Gates == nil {
					effect.LimitedGates = change.After.Gates
				}
				if len(nodes) > 0 || len(gates) > 0 || effect.LimitedGates != nil {
					change.Effects = []ConfigurationRunChange{effect}
				}
			}
			if protected == nil && len(change.Effects) > 0 {
				protected = change
			}
			for _, effect := range change.Effects {
				if len(changes) > 1 {
					effect.Configuration = change.Name
				}
				effects = append(effects, effect)
			}
		}
		if protected == nil {
			return nil
		}
		preview := *protected
		preview.Scope, preview.Configurations, preview.Effects = write.Scope, names, effects
		preview.Digest = controlDigest(struct {
			Scope   string
			Changes []*ConfigurationChange
		}{write.Scope, changes})
		if approve == nil {
			return &ConfigurationUserControlRequired{Change: preview}
		}
		return approve(preview)
	}
}

// ConfirmConfigurationWrite makes one configuration write. A write that takes
// pending duties away asks the user first and happens only while its effects
// are the ones the user accepted.
func (dependencies Dependencies) ConfirmConfigurationWrite(root string, write func(settings.ConfigurationWriteGuard) error, confirm func(ConfigurationChange) error) error {
	err := write(dependencies.ConfigurationWriteGuard(root, nil))
	var required *ConfigurationUserControlRequired
	if !errors.As(err, &required) {
		return err
	}
	if err := confirm(required.Change); err != nil {
		return err
	}
	return write(dependencies.ConfigurationWriteGuard(root, func(current ConfigurationChange) error {
		if current.Digest != required.Change.Digest {
			return fmt.Errorf("configuration effects changed after user confirmation; reload and retry")
		}
		return nil
	}))
}

func appendMissing(values, additional []string) []string {
	for _, value := range additional {
		if !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}

func configurationChanges(before, after []settings.ConfigurationOption) []*ConfigurationChange {
	changes := map[string]*ConfigurationChange{}
	for _, option := range before {
		changes[option.Name] = &ConfigurationChange{Name: option.Name, Source: option.Source, Before: &option.Configuration}
	}
	for _, option := range after {
		if change := changes[option.Name]; change != nil {
			if reflect.DeepEqual(*change.Before, option.Configuration) {
				delete(changes, option.Name)
				continue
			}
			change.After, change.Source = &option.Configuration, option.Source
		} else {
			changes[option.Name] = &ConfigurationChange{Name: option.Name, Source: option.Source, After: &option.Configuration}
		}
	}
	ordered := make([]*ConfigurationChange, 0, len(changes))
	for _, change := range changes {
		ordered = append(ordered, change)
	}
	slices.SortFunc(ordered, func(a, b *ConfigurationChange) int { return strings.Compare(a.Name, b.Name) })
	return ordered
}
