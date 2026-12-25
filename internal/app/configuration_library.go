package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// ValidateStartConfiguration rejects a configuration that cannot start a run:
// QA, gates or repair without an enabled development node, or no enabled
// flow node at all.
func ValidateStartConfiguration(configuration settings.Configuration) error {
	enabled := configuration.FlowNodeRuns
	if !enabled("development") && (enabled("qa") || enabled("gate") || enabled("repair")) {
		return fmt.Errorf("QA, gates and repair require an enabled development node")
	}
	for _, node := range definition.MainFlowNodes() {
		if enabled(node.ID) {
			return nil
		}
	}
	return fmt.Errorf("starting a run requires at least one enabled flow node")
}

func StartConfiguration(root, selection string) (settings.Effective, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return settings.Effective{}, err
	}
	effective, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		return effective, err
	}
	selected, err := settings.SelectConfiguration(options, selection)
	if err != nil {
		return effective, err
	}
	effective.ConfigurationName, effective.Configuration, effective.ConfigurationSource = selected.Name, selected.Configuration, selected.Source
	return effective, nil
}

// configurationLibrary resolves the exact bound name in the merged library.
func configurationLibrary(root string) func(string) (settings.Configuration, error) {
	return func(name string) (settings.Configuration, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return settings.Configuration{}, err
		}
		_, options, err := settings.LoadConfigurations(root, home)
		var read *fs.PathError
		if errors.As(err, &read) {
			return settings.Configuration{}, err
		}
		if err != nil {
			return settings.Configuration{}, &workflow.ConfigurationUnavailable{Reason: err.Error()}
		}
		for _, option := range options {
			if option.Name == name {
				return option.Configuration, nil
			}
		}
		return settings.Configuration{}, &workflow.ConfigurationUnavailable{Reason: fmt.Sprintf("bound configuration %q does not exist", name)}
	}
}

func gateCatalog(target, root string) (prompts.PromptCatalog, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return prompts.PromptCatalog{}, err
	}
	return prompts.LoadGateCatalog(target, root, home, nil)
}

// workerCatalogSource reads current prompt sources once per preparation. A
// caller outside the gate write window takes the package read lock on use.
func workerCatalogSource(target, root string, lockPackage bool) func(includeRoles bool) (prompts.PromptCatalog, error) {
	gates := sync.OnceValues(func() (prompts.PromptCatalog, error) {
		catalog, err := gateCatalog(target, root)
		if err != nil {
			return prompts.PromptCatalog{}, &workflow.ConfigurationUnavailable{Reason: err.Error()}
		}
		return catalog, nil
	})
	roles := sync.OnceValues(func() (prompts.PromptCatalog, error) {
		var catalog prompts.PromptCatalog
		if err := catalog.LoadWorkerPrompts(target); err != nil {
			return prompts.PromptCatalog{}, err
		}
		return catalog, nil
	})
	return func(rolePrompts bool) (prompts.PromptCatalog, error) {
		if lockPackage {
			release, err := prompts.ReadLockPackageGate(target)
			if err != nil {
				return prompts.PromptCatalog{}, err
			}
			defer release()
		}
		if rolePrompts {
			return roles()
		}
		return gates()
	}
}

func configurationGates(target, root string) func() ([]string, error) {
	return func() ([]string, error) {
		catalogue, err := gateCatalog(target, root)
		if err != nil {
			return nil, err
		}
		return append(slices.Clone(settings.QAModes), catalogue.RouteCandidates()...), nil
	}
}
