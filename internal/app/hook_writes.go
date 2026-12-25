package app

import (
	"slices"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// recordHookWrites uses the same target parsing and session bindings as the wall.
// It records only allowed writes; unknown writers do not exempt candidate inputs.
func recordHookWrites(dependencies Dependencies, value any, write hookWrite, scope runScope, material *worker.Material, caller host.Call) error {
	if scope.root == "" {
		return nil
	}
	transcript, session := hookOwnerIdentity(value)
	writer := workflow.WorkspaceWriter{Session: session}
	role := hookAgentType(value)
	if role == "" {
		role = scope.boundAgentType(session)
	}
	if bound := scope.boundAgentType(role); bound != "" {
		role = bound
	}
	writer.Developer = writeAllowedAgentTypes[role]
	if material != nil && worker.NativeCommands(material.Input.Handler) {
		writer.Developer = true
		writer.ActionID = material.Input.Pending.ActionID
	}
	if role != "" && !writer.Developer {
		return nil
	}
	if agent := hookPayloadField(value, "agent_id", "agentId"); writer.Developer && agent != "" {
		writer.Session = agent
	}
	if material != nil && caller.Provider == host.Codex {
		writer.Session = caller.Session
	}
	if writer.Session == "" {
		writer.Session = transcript
	}
	for _, state := range scope.runs {
		if state.NativeRoot == "" || material != nil && state.RunID != material.Input.RunID {
			continue
		}
		if !writer.Developer {
			// Conversation writes in a child's workspace remain candidate inputs.
			if state.ControllerParent() != "" {
				continue
			}
			known, same := sameOwnerIdentity(controllers(state.State), transcript, session)
			if !known || !same {
				continue
			}
		}
		var paths []string
		for _, target := range write.files {
			if pathWithinRoot(target, state.NativeRoot) {
				paths = append(paths, target)
			}
		}
		if len(paths) == 0 && (!writer.Developer || !write.affects(state.NativeRoot)) {
			continue
		}
		f, err := dependencies.Open(scope.root, state.RunID)
		if err != nil {
			return err
		}
		if err := f.RecordWorkspaceWrites(writer, paths); err != nil {
			return err
		}
	}
	return nil
}

// hookWrite separates actual file targets from VCS worktrees, which only
// qualify the write and do not identify individual files for attribution.
type hookWrite struct {
	cwd       string
	files     []string
	worktrees []string
}

func (write hookWrite) affects(root string) bool {
	if root == "" {
		return false
	}
	within := func(path string) bool { return pathWithinRoot(path, root) }
	return slices.ContainsFunc(write.files, within) || slices.ContainsFunc(write.worktrees, within)
}

func hookWriteTargets(value any, providers ...string) (hookWrite, bool) {
	input := writeBlockPayload{filePath: hookToolInputFilePath(value), cwd: hookPayloadCwd(value, providers...), toolName: hookToolName(value, providers...)}
	command := hookCommand(value)
	if isPatchTool(input.toolName) && command == "" {
		command = hookToolInputText(value)
	}
	files, worktrees := writeTargets(input, command)
	return hookWrite{cwd: input.cwd, files: files, worktrees: worktrees}, len(files)+len(worktrees) != 0
}

// RecordWorkerToolWrite adapts native host tools to the shared write observer.
// Admission is held by the calling harness, as for managed workspace mutations.
func (dependencies Dependencies) RecordWorkerToolWrite(directory string, request, payload map[string]any) error {
	if hookPayloadCwd(payload) == "" {
		payload["cwd"] = request["workspace"]
	}
	write, detected := hookWriteTargets(payload)
	if !detected {
		return nil
	}
	return dependencies.recordWorkerWrites(directory, request, write)
}

func checkWorkerFrozenWrite(root, workspace, runID string, write hookWrite) error {
	for _, scope := range write.runScopes(root, map[string]runScope{}) {
		var developerRun string
		if scope.root != "" && workspace != "" && vcs.SamePath(scope.root, workspace) {
			developerRun = runID
		}
		if err := scope.frozenMaterialWrite(write.files, developerRun); err != nil {
			return err
		}
	}
	return nil
}
