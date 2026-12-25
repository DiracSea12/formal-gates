package app

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

type hookRun struct {
	*workflow.State
	definition *definition.CompiledDefinition
}

// runScope carries only the active discovery snapshots for one repository.
type runScope struct {
	root        string
	development bool
	artifacts   []string
	owners      []ownerIdentity
	runs        []hookRun
}

// runScopes includes the calling and issuing projects and the active projects
// that own the resolved file or worktree targets.
func (write hookWrite) runScopes(root string, loaded map[string]runScope) []runScope {
	scope := activeRunScope(root, loaded)
	scopes := []runScope{scope}
	seen := map[string]bool{"": true, scope.root: true}
	for _, path := range slices.Concat([]string{write.cwd}, write.files, write.worktrees) {
		scope := activeRunScope(path, loaded)
		if !seen[scope.root] {
			seen[scope.root] = true
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

// activeRunScope finds the nearest active root and reuses this hook call's reads.
func activeRunScope(cwd string, loaded map[string]runScope) runScope {
	if cwd = strings.TrimSpace(cwd); cwd == "" {
		return runScope{}
	}
	for root := filepath.Clean(cwd); ; root = filepath.Dir(root) {
		scope, ok := loaded[root]
		if !ok {
			scope = readRunScope(root)
			loaded[root] = scope
		}
		if scope.root != "" || filepath.Dir(root) == root {
			return scope
		}
	}
}

func readRunScope(root string) runScope {
	var scope runScope
	states, _ := nativeRunStates(root, "")
	known := make(map[string]hookRun, len(states))
	for _, id := range slices.Sorted(maps.Keys(states)) {
		state := states[id]
		rules, err := state.hookDefinition(filepath.Join(root, EngineNamespace, id))
		if err != nil {
			continue
		}
		run := hookRun{State: state.State, definition: rules}
		known[id] = run
		if run.Phase != workflow.PhaseTerminal {
			scope.runs = append(scope.runs, run)
		}
	}
	if len(scope.runs) == 0 {
		return scope
	}
	scope.root = root
	for _, run := range scope.runs {
		if !run.DevelopmentStarted() {
			continue
		}
		scope.development = true
		if run.IntakeConfirmationReceipt != nil {
			for _, artifact := range run.IntakeConfirmationReceipt.Artifacts {
				scope.artifacts = append(scope.artifacts, artifact.Path)
			}
		}
		if owner := run.ControllerState(known[run.ControllerParent()].State); owner != nil {
			scope.owners = append(scope.owners, controllers(owner)...)
			if owner != run.State {
				scope.owners = append(scope.owners, controllers(run.State)...)
			}
		}
	}
	return scope
}

func (state nativeRunState) hookDefinition(stateDir string) (*definition.CompiledDefinition, error) {
	if state.envelope.StateSchemaVersion != definition.StateSchemaVersion {
		return nil, unsupported("stateSchemaVersion", definition.StateSchemaVersion, state.envelope.StateSchemaVersion)
	}
	if state.envelope.DefinitionSource != DefaultDefinitionSource {
		return nil, unsupported("definitionSource", DefaultDefinitionSource, state.envelope.DefinitionSource)
	}
	rules, err := resolveDefinitionPayload(stateDir, state.envelope)
	return rules.Definition, err
}

func (scope runScope) frozenMaterialWrite(targets []string, developerRun string) error {
	for _, run := range scope.runs {
		if err := runstate.CheckFrozenMaterialWrites(run.State, scope.root, targets, developerRun == run.RunID); err != nil {
			return err
		}
	}
	return nil
}

// FrozenMaterialWrite applies the hook's confirmed-material rule to program writes.
func FrozenMaterialWrite(root, path string) error {
	return activeRunScope(root, map[string]runScope{}).frozenMaterialWrite([]string{path}, "")
}

// boundAgentType projects the duty of a live registered child when the hook
// supplies a native identity rather than a role name.
func (scope runScope) boundAgentType(identity string) string {
	if identity = strings.TrimSpace(identity); identity == "" {
		return ""
	}
	for _, run := range scope.runs {
		if !run.DevelopmentStarted() {
			continue
		}
		for _, attempt := range run.ActiveAttempts() {
			execution, ok := attempt.CurrentExecution()
			if !ok || execution.RetiredReason != "" || execution.Termination() != nil {
				continue
			}
			if ref, err := host.ReadChildInvocation(execution.Reference.Provider, execution.Reference.Payload); err == nil && ref.Session == identity {
				return run.dispatchTarget(attempt.ActionID)
			}
		}
	}
	return ""
}

func (run hookRun) dispatchTarget(action string) string {
	pending, current := run.PendingActions()[action]
	if !current {
		return ""
	}
	for _, step := range run.definition.Steps {
		if step.Header.ID != pending.Task.Step {
			continue
		}
		if agent, ok := step.Payload.(definition.CompiledAgentStep); ok {
			switch agent.Handler {
			case definition.HandlerDevelopmentBatch, definition.HandlerRepair, definition.HandlerMergeResolve:
				return "development-worker"
			case definition.HandlerQADesign:
				return "qa-design"
			}
		}
		break
	}
	return "gate-review"
}
