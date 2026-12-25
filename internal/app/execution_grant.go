package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func readExecutionGrant(request nativeRequest) (*host.ExecutionGrant, error) {
	var binding map[string]json.RawMessage
	var grant *host.ExecutionGrant
	if err := request.field("binding", &binding); err != nil || binding[host.ExecutionGrantField] == nil {
		return nil, err
	}
	return grant, json.Unmarshal(binding[host.ExecutionGrantField], &grant)
}

// sameAuthority compares the controller facts two choices were made from.
// The runner level follows the duty, so a continuation that turns a read-only
// duty writable keeps its authority. A changed lent sandbox is a changed
// authority.
func sameAuthority(signed, current *host.ExecutionGrant) bool {
	if signed == nil || current == nil {
		return signed == current
	}
	return signed.Method == current.Method && signed.Controller == current.Controller &&
		(signed.Handoff == nil) == (current.Handoff == nil) && (signed.Handoff == nil || *signed.Handoff == *current.Handoff) &&
		signed.Confinement.Equal(current.Confinement)
}

// permissionRefusal is one duty's missing permission: missing states it to the
// user, detail is the diagnosis.
type permissionRefusal struct {
	missing string
	detail  error
}

func (refusal *permissionRefusal) Error() string {
	return "HOST_PERMISSION_UNAVAILABLE: " + refusal.detail.Error()
}

func (refusal *permissionRefusal) Unwrap() error { return refusal.detail }

func refusePermission(missing, format string, values ...any) error {
	return &permissionRefusal{missing: missing, detail: fmt.Errorf(format, values...)}
}

var errCheckSandboxUnavailable = refusePermission("主对话没有提供运行本地检查所需的沙箱启动程序", "the controller did not supply a sandbox launcher for local checks")

// A lending host can withhold a launcher on a restricted turn. A direct
// command host supplies its policy even without a foreground command turn.
// Both need a signed grant to distinguish full access from missing evidence.
func requiresSandboxGrant(source host.Descriptor) bool {
	return source.LendsSandbox || source.DirectCommandTurn != nil
}

// selectExecutionGrant chooses how a runner inherits the controlling
// session's authority. Issue, the unstarted-start check and continuation all
// call it and compare with the signed choice.
func (f *Application) selectExecutionGrant(state *workflow.State, input workflow.WorkerInput, caller host.Call) (*host.ExecutionGrant, error) {
	return f.dependencies.chooseExecutionGrant(state.RunProvider, input, caller, func(source host.Descriptor) (host.Grant, error) {
		return f.readControllerGrant(state, source, caller, materialWorkspace(f.root, input))
	})
}

// chooseExecutionGrant is the one judgement of whether caller's authority
// carries to the runner of input. A nil grant keeps a controller child's native
// inheritance, or managed tools only for a duty without native commands whose
// controller has no shared grant to carry.
func (dependencies Dependencies) chooseExecutionGrant(runProvider string, input workflow.WorkerInput, caller host.Call, read func(host.Descriptor) (host.Grant, error)) (*host.ExecutionGrant, error) {
	source, _ := host.Lookup(runProvider)
	livePolicy := requiresSandboxGrant(source)
	controllerChild := host.ControllerChild(runProvider, input.Provider)
	if controllerChild && caller.Sandbox == nil && !livePolicy {
		return nil, nil
	}
	checks := worker.EditCheckDefinitions(input)
	missingLauncher := caller.Sandbox.MissingLauncher()
	if missingLauncher && len(checks) != 0 {
		return nil, errCheckSandboxUnavailable
	}
	readOnly, err := worker.ReadOnly(input)
	if err != nil {
		return nil, err
	}
	// An unknown platform declares no capability.
	runner, _ := host.Lookup(input.Provider)
	native := worker.NativeCommands(input.Handler)
	editChecks := slices.ContainsFunc(checks, func(check plan.DevelopmentCheck) bool {
		return check.Purpose == plan.CheckEdit
	})
	managed := !native && readOnly || native && (!editChecks && !readOnly || editChecks && caller.DirectEditChecks)
	// A runner that delegates its commands to run_command can run them in the
	// controller's sandbox, whatever its own platform.
	confinable := caller.Sandbox != nil && !missingLauncher && runner.DelegateNativeCommands
	// Only a controller that runs commands in its own live call takes them over.
	handoff := caller.Sandbox == nil && !controllerChild && runner.DelegateNativeCommands && managed && source.DirectCommandTurn != nil && caller.DirectCommands
	levels := runner.ExecutorLevels[runtime.GOOS]
	var controller host.Grant
	unshared := errors.New("no mechanism carries its grant to this runner")
	if source.ReadControllerGrant != nil && (caller.Sandbox != nil || livePolicy || len(levels) != 0) {
		controller, err = read(source)
		if err != nil && (!errors.Is(err, host.ErrUnmappableGrant) || livePolicy && caller.Sandbox == nil) {
			return nil, refusePermission("程序读不到主对话当前的权限", "%w", err)
		}
		unshared = err
	}
	// The controller's own sandbox refuses every write of a read-only
	// controller, so a workspace-writing duty is refused before it is signed.
	if !readOnly && unshared == nil && controller.Write == host.WriteNone {
		return nil, refusePermission("主对话对项目目录只有只读权限，而该职责需要写入", "the original %s controller is read-only for the execution workspace; the %s runner's duty writes it", runProvider, input.Provider)
	}
	// Local checks run outside the runner. Even a command-free duty must
	// preserve the controller's sandbox declaration for checks issued later.
	var inherited *host.ExecutionGrant
	if caller.Sandbox != nil || livePolicy && controller.Unconfined() {
		inherited = &host.ExecutionGrant{Method: host.GrantInherit, Controller: controller, Confinement: caller.Sandbox}
	}
	switch {
	case controllerChild && inherited != nil:
		return inherited, nil
	// The lent sandbox confines the runner's commands and the checks
	// formal-gates runs whether or not the controller's grant maps to a
	// shared one; an unmapped grant is signed as its zero value.
	case confinable:
		return &host.ExecutionGrant{Method: host.GrantConfinement, Controller: controller, Confinement: caller.Sandbox}, nil
	// A controller without a shared grant, undeclared or unmappable, leaves a
	// duty without native commands to managed tools and refuses one with them.
	case unshared != nil && !native:
		return inherited, nil
	case unshared != nil:
		return nil, refusePermission("主对话当前的权限模式无法转交给独立会话运行命令", "the original %s controller cannot supply its command permissions to the %s runner: %w", runProvider, input.Provider, unshared)
	case controllerChild:
		return nil, errCheckSandboxUnavailable
	// Without the controller's sandbox the checks formal-gates runs are
	// unconfined, so only an unconfined controller takes over the runner's
	// commands.
	case handoff && controller.Unconfined():
		return &host.ExecutionGrant{Method: host.GrantHandoff, Controller: controller, Handoff: &host.CommandHandoff{
			Provider: caller.Provider, Parent: caller.Session, Policy: caller.NativeCommandPolicy, EditChecks: editChecks && caller.DirectEditChecks,
		}}, nil
	case !native && len(levels) == 0 && controller.Unconfined():
		return inherited, nil
	}
	level, refused := widestFittingLevel(controller, levels, readOnly)
	if level == nil {
		if missingLauncher && !native && readOnly {
			return inherited, nil
		}
		return nil, refusePermission("执行平台可用的权限档位都超出了主对话的权限", "the original %s controller grants %s; %s runner levels on %s: %s",
			runProvider, controller, input.Provider, runtime.GOOS, strings.Join(refused, "; "))
	}
	if caller.Sandbox == nil && !controller.Unconfined() && len(checks) != 0 {
		return nil, errCheckSandboxUnavailable
	}
	return &host.ExecutionGrant{Method: host.GrantExecutor, Controller: controller, Executor: level, Confinement: caller.Sandbox}, nil
}

// widestFittingLevel returns the widest declared level that fits the duty and
// widens no dimension of the controller's grant; otherwise it explains why
// each level was refused. Development writes the workspace; a read-only duty
// writes nothing.
func widestFittingLevel(controller host.Grant, levels []host.ExecutorLevel, readOnly bool) (*host.ExecutorLevel, []string) {
	var refused []string
	for _, level := range slices.Backward(levels) {
		if readOnly != (level.Grant.Write == host.WriteNone) {
			continue
		}
		widened := level.Grant.Widens(controller)
		if len(widened) == 0 {
			return &level, nil
		}
		refused = append(refused, level.Sandbox+" widens "+strings.Join(widened, ", "))
	}
	if len(refused) == 0 {
		refused = []string{"none fits this duty"}
	}
	return nil, refused
}

// readControllerGrant reads the original controlling conversation's current
// grant for the execution workspace. Its caller names the error code.
func (f *Application) readControllerGrant(state *workflow.State, source host.Descriptor, caller host.Call, workspace string) (host.Grant, error) {
	owner, err := f.engine.ControllerState(state)
	if err != nil {
		return host.Grant{}, err
	}
	if !controlsRun(owner, caller) {
		return host.Grant{}, fmt.Errorf("reconnect the original controlling conversation to supply its current permissions")
	}
	if source.DirectCommandTurn != nil {
		if caller.Owner.Transcript == "" {
			caller.Owner.Transcript = owner.OwnerTranscript
		}
		if !vcs.SamePath(caller.Owner.Transcript, owner.OwnerTranscript) {
			return host.Grant{}, fmt.Errorf("the DSH workspace permission belongs to another conversation")
		}
	}
	return f.dependencies.readHostGrant(source, caller, stateSettings(state).Values, workspace)
}

// readHostGrant reads caller's current grant from the host configuration root
// that values name.
func (dependencies Dependencies) readHostGrant(source host.Descriptor, caller host.Call, values settings.Values, workspace string) (host.Grant, error) {
	home, err := dependencies.NativeConfigRoot(source.ID, values)
	if err != nil {
		return host.Grant{}, err
	}
	return source.ReadControllerGrant(caller, home, workspace)
}

// checkStartPermissions judges every enabled duty of the selected configuration
// with the permissions of the conversation that starts the run, before the run
// exists. The approved checks are still unknown, so each issue judges again.
func (dependencies Dependencies) checkStartPermissions(root, runProvider string, effective settings.Effective, caller host.Call) error {
	var refused []string
	for _, node := range definition.ExecutionNodes() {
		if !effective.Configuration.FlowNodeRuns(node.ID) {
			continue
		}
		provider := effective.Configuration.EffectiveExecutionChoice(node.ID, settings.ExecutionChoice{Provider: runProvider}).Provider
		for _, handler := range node.Handlers {
			input := workflow.WorkerInput{Handler: string(handler), Provider: provider, Validation: &workflow.ValidationInput{}}
			if node.ID == "qa-whitebox" {
				input.Validation.Manifest.Binding.ReviewKind = qa.ReviewWhitebox
			}
			_, err := dependencies.chooseExecutionGrant(runProvider, input, caller, func(source host.Descriptor) (host.Grant, error) {
				return dependencies.readHostGrant(source, caller, effective.Values, root)
			})
			var refusal *permissionRefusal
			if errors.As(err, &refusal) {
				platform, _ := host.Lookup(provider)
				refused = append(refused, fmt.Sprintf("- %s（由 %s 执行）：%s。诊断：%s", definition.DutyName(node.ID), platform.ManifestName, refusal.missing, refusal.detail))
				break
			}
			if err != nil {
				return err
			}
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: 以下职责拿不到所需权限：\n%s\n请在原主对话补齐上述权限；或在配置中把这些职责改由其他平台执行，再重新选择配置", strings.Join(refused, "\n"))
}

// recheckRunnerStart compares an unsent start's signed authority with the
// current choice for the same duty. A changed authority withdraws the start
// that no supervisor has claimed, and the caller reissues the duty from the
// current state; a claimed start keeps the authority it was signed with.
func (f *Application) recheckRunnerStart(state *workflow.State, operation workflow.ExecutionOperation, caller host.Call) (reissue bool, err error) {
	request, err := decodeNativeRequest(operation.Request)
	if err != nil {
		return false, err
	}
	signed, err := readExecutionGrant(request)
	if err != nil {
		return false, err
	}
	input, current := state.WorkerInput(operation.Material.ActionID, f.definition)
	if !current {
		return false, fmt.Errorf("the unsent runner start has no current duty")
	}
	choice, err := f.selectExecutionGrant(state, input, caller)
	if err != nil || sameAuthority(signed, choice) {
		return false, err
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return false, err
	}
	defer release()
	// A supervisor claims the execution directory before its admission, which
	// takes this window and refuses a withdrawn execution.
	if claimed, err := proofcodec.JobClaimed(operation.Directory); err != nil || claimed {
		return false, err
	}
	return true, f.engine.WithdrawRunnerStart(operation.Ref, "the controller authority changed before the runner started")
}

// verifyCommandHandoff confirms before a managed write that the controller
// still holds the grant its command handoff was signed with.
func (f *Application) verifyCommandHandoff(state *workflow.State, signed host.ExecutionGrant, workspace string) error {
	handoff := signed.Handoff
	source, err := host.Lookup(handoff.Provider)
	if err != nil || source.ReadControllerGrant == nil {
		return fmt.Errorf("HOST_COMMAND_UNAVAILABLE: original controller command source is unavailable")
	}
	current, err := f.readControllerGrant(state, source, host.Call{Provider: handoff.Provider, Session: handoff.Parent, NativeCommandPolicy: handoff.Policy}, workspace)
	if err != nil {
		return fmt.Errorf("HOST_COMMAND_UNAVAILABLE: %w", err)
	}
	if current != signed.Controller {
		return fmt.Errorf("HOST_COMMAND_UNAVAILABLE: the original controller permissions changed after the command handoff was signed")
	}
	return nil
}

// ShellConfined reports that caller is a process its host session started
// through the shell inside the sandbox the host lends only to MCP calls, so
// the process holds no lent sandbox, and the session's current grant is
// confined. Such a process admits its own input but runs no host action or
// runner; the host's MCP entry continues the work. values are the settings
// that name the host's configuration root: a run's frozen settings, or the
// project's before a run exists.
func (dependencies Dependencies) ShellConfined(caller host.Call, values settings.Values, workspace string) (bool, error) {
	source, lending := dependencies.lendingShell(caller)
	if !lending {
		return false, nil
	}
	controller, err := dependencies.readHostGrant(source, caller, values, workspace)
	if err != nil {
		return false, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: %w", err)
	}
	return !controller.Unconfined(), nil
}

// lendingShell returns the host of a shell caller whose session lends its
// sandbox only to MCP calls, so the shell itself may be confined.
func (dependencies Dependencies) lendingShell(caller host.Call) (host.Descriptor, bool) {
	source, err := host.Lookup(caller.Provider)
	return source, err == nil && caller.Shell && source.LendsSandbox
}

// ConfinedShell returns this run's ShellConfinement for a confined shell
// caller, or the error that kept the caller's grant from being read. The
// grant is read from the configuration root the run froze, the same root
// readControllerGrant reads; the caller need not be the run's controller,
// because the shell's own sandbox decides what it can run. Only a shell of a
// lending host reads the run state for it.
func (f *Application) ConfinedShell(caller host.Call) error {
	if _, lending := f.dependencies.lendingShell(caller); !lending {
		return nil
	}
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return err
	}
	confined, err := f.dependencies.ShellConfined(caller, stateSettings(snapshot.State).Values, f.root)
	if err != nil || !confined {
		return err
	}
	return ShellConfinement{Provider: caller.Provider, Root: f.root, RunID: f.runID}
}

// ShellConfinement is the boundary of a confined shell call: its input is
// admitted and the run continues through the host's MCP entry.
type ShellConfinement struct{ Provider, Root, RunID string }

func (confinement ShellConfinement) Error() string {
	return "HOST_SANDBOX_CONFINED: this shell runs inside the host sandbox and starts no host action; accepted input waits for the MCP entry" +
		nativeParentEntry(confinement.Provider, confinement.Root, confinement.RunID)
}
