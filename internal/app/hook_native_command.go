package app

import (
	"path/filepath"
	"slices"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
)

// controllerCommandWrite looks up a direct native delivery by the source hook's
// call ID. The transport's root is only a locator for the owning run.
func (dependencies Dependencies) controllerCommandWrite(value any, write hookWrite, loaded map[string]runScope, providers ...string) (host.HookDecision, bool) {
	payload, _ := value.(map[string]any)
	root, _ := payload["native_command_root"].(string)
	callID, _ := payload["tool_use_id"].(string)
	transcript, session := hookOwnerIdentity(value)
	if len(providers) == 0 || !filepath.IsAbs(root) || callID == "" || transcript == "" || session == "" ||
		hookAgentType(value) != "" || hookPayloadField(value, "parent_session_id") != "" {
		return host.HookDecision{}, false
	}
	source, err := host.Lookup(providers[0])
	if err != nil || source.DirectCommandTurn == nil {
		return host.HookDecision{}, false
	}
	scope := activeRunScope(root, loaded)
	if scope.root == "" || !vcs.SamePath(scope.root, root) {
		return host.HookDecision{}, false
	}
	caller := host.Call{Provider: source.ID, Session: session, CallID: callID, Owner: host.CallOwner{Transcript: transcript}}
	for i, run := range scope.runs {
		intent, _ := run.ClaimedNativeCommand(source.ID, session, callID)
		if intent.NativeCommand == nil {
			continue
		}
		f, err := dependencies.Open(scope.root, run.RunID)
		if err != nil {
			return denyWrite(err.Error()), true
		}
		return f.writeControllerCommand(payload, write, loaded, scope, i, caller), true
	}
	return host.HookDecision{}, false
}

func (f *Application) writeControllerCommand(payload map[string]any, write hookWrite, loaded map[string]runScope, scope runScope, runIndex int, caller host.Call) host.HookDecision {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return denyWrite(err.Error())
	}
	defer release()
	snapshot, err := f.engine.Load()
	if err != nil {
		return denyWrite(err.Error())
	}
	state := snapshot.State
	intent, current := state.ClaimedNativeCommand(caller.Provider, caller.Session, caller.CallID)
	owner, err := f.engine.ControllerState(state)
	if err != nil {
		return denyWrite(err.Error())
	}
	if !current || !controlsRun(owner, caller) || !vcs.SamePath(owner.OwnerTranscript, caller.Owner.Transcript) || !vcs.SamePath(intent.Delivery.Rollout, caller.Owner.Transcript) {
		return denyWrite("native command has no current claimed writing authority")
	}
	command := intent.NativeCommand
	input, _ := payload["tool_input"].(map[string]any)
	shell, _ := input["command"].(string)
	workdir, _ := input["workdir"].(string)
	if shell != command.Command || !filepath.IsAbs(workdir) || !vcs.SamePath(workdir, command.Workspace) || !vcs.SamePath(write.cwd, workdir) {
		return denyWrite("native command differs from its original command or workspace")
	}
	_, execution, err := state.Execution(command.Execution)
	if err != nil {
		return denyWrite(err.Error())
	}
	request, err := readNativeRequest(execution.Directory)
	if err != nil {
		return denyWrite(err.Error())
	}
	binding, err := request.binding(true)
	var signedWorkspace string
	if err != nil || binding.Execution != command.Execution || request.field("workspace", &signedWorkspace) != nil || !vcs.SamePath(signedWorkspace, workdir) {
		return denyWrite("native command does not belong to its original worker request")
	}
	invocation, err := f.verifyNativeWorkerInvocation(execution.Directory, request, binding, state)
	if err != nil {
		return denyWrite(err.Error())
	}
	workerInput := invocation.material.Input
	workspace := materialWorkspace(f.root, workerInput)
	if !worker.NativeCommands(workerInput.Handler) || !vcs.SamePath(workspace, workdir) {
		return denyWrite("native command does not belong to an issued implementation workspace")
	}

	scope.runs[runIndex].State = state
	canonicalWorkspace := vcs.CanonicalPath(workspace)
	for _, affected := range write.runScopes(scope.root, loaded) {
		developer := affected.root != "" && vcs.SamePath(affected.root, scope.root)
		if developer {
			developer = !slices.ContainsFunc(slices.Concat(write.files, write.worktrees), func(target string) bool {
				return pathWithinRoot(target, affected.root) && !pathWithinRoot(vcs.CanonicalPath(target), canonicalWorkspace)
			})
		}
		var developerRun string
		if developer && vcs.SamePath(affected.root, workspace) {
			developerRun = state.RunID
		}
		if decision := affected.decideWriteBlock(write, payload, developer, developerRun); decision.PermissionDecision == "deny" {
			return decision
		}
	}
	if write.affects(workspace) {
		if err := f.recordVerifiedWorkerWrites(execution.Directory, invocation, workerInput, write); err != nil {
			return denyWrite(err.Error())
		}
	}
	return allowHook("issued developer uses native tools under host permissions")
}
