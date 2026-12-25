package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
)

// controlsRun reports that caller is the controlling conversation of owner,
// the run that controls the current one, itself rather than one of its agents.
func controlsRun(owner *workflow.State, caller host.Call) bool {
	return owner != nil && caller.Session != "" && caller.Provider == owner.RunProvider && caller.Session == owner.OwnerSession &&
		caller.Agent == "" && caller.Parent == ""
}

// NativeCommandProblems keeps the original issue and execution with a relay failure.
type NativeCommandProblems map[string]error

func (problems NativeCommandProblems) Add(intent workflow.HostActionIntent, err error) {
	id := intent.NativeCommand.Execution.ExecutionID
	problems[id] = errors.Join(problems[id], fmt.Errorf("%s: %w", intent.ActionID, err))
}

func (problems NativeCommandProblems) Error() string {
	if err := errors.Join(problems.Unwrap()...); err != nil {
		return err.Error()
	}
	return ""
}

func (problems NativeCommandProblems) Unwrap() []error {
	var failures []error
	for _, id := range slices.Sorted(maps.Keys(problems)) {
		failures = append(failures, problems[id])
	}
	return failures
}

func (f *Application) RelayNativeCommands(caller host.Call) ([]workflow.HostActionIntent, bool, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return nil, false, err
	}
	state := snapshot.State
	owner, err := f.engine.ControllerState(state)
	if err != nil || owner == nil {
		return nil, false, err
	}
	intents := state.NativeCommandIntents(owner.RunProvider, owner.OwnerSession)
	var ready []workflow.HostActionIntent
	var changed bool
	problems := NativeCommandProblems{}
	for _, intent := range intents {
		if intent.Delivery == nil {
			if controlsRun(owner, caller) {
				ready = append(ready, intent)
			}
			continue
		}
		_, completed, err := f.AdmitNativeCommandReceipt(intent)
		if err != nil {
			problems.Add(intent, err)
		}
		changed = changed || completed
	}
	if len(problems) != 0 {
		return ready, changed, problems
	}
	return ready, changed, nil
}

// AdmitNativeCommandReceipt uses the same original evidence for the delivering
// host and a reconnected consumer, including receipts already admitted by either.
func (f *Application) AdmitNativeCommandReceipt(intent workflow.HostActionIntent) (found, changed bool, err error) {
	identity, result, err := readNativeCommandResult(intent.NativeCommand.Parent, intent.ActionID, intent.PayloadDigest, *intent.Delivery)
	if identity == "" || err != nil {
		return false, false, err
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return false, false, err
	}
	defer release()
	changed, err = f.engine.CompleteNativeCommand(intent, identity, result)
	return err == nil, changed, err
}

func NativeCommandMarker(intent workflow.HostActionIntent) string {
	return nativeCommandMarker(intent.ActionID, intent.PayloadDigest, intent.Delivery.CallID)
}

func nativeCommandMarker(actionID, digest, callID string) string {
	return "formal-gates command receipt " + actionID + " " + digest + " " + callID + "\n"
}

type nativeCommandReceipt struct {
	Session string          `json:"session"`
	Turn    string          `json:"turn"`
	CallID  string          `json:"callId"`
	Marker  string          `json:"marker"`
	Result  json.RawMessage `json:"result"`
}

func readNativeCommandResult(parent, actionID, digest string, delivery workflow.NativeCommandDelivery) (string, json.RawMessage, error) {
	if delivery.ResultPath == "" || delivery.NativeCall == "" {
		return "", nil, fmt.Errorf("HOST_COMMAND_UNRESOLVED: no result location was bound to the original command")
	}
	body, err := atomicfile.ReadFile(delivery.ResultPath)
	if os.IsNotExist(err) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var receipt nativeCommandReceipt
	if err := json.Unmarshal(body, &receipt); err != nil || receipt.Session != parent || receipt.Turn != delivery.Turn ||
		receipt.CallID != delivery.NativeCall || !json.Valid(receipt.Result) || receipt.Marker != nativeCommandMarker(actionID, digest, delivery.CallID) {
		return "", nil, fmt.Errorf("command result differs from its original signed call")
	}
	return receipt.CallID, receipt.Result, nil
}

func (f *Application) nativeCommandResult(command workflow.NativeCommand) (json.RawMessage, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	receipt, intent, err := snapshot.State.NativeCommandResult(command)
	if err != nil {
		return nil, err
	}
	if intent != nil {
		if intent.Delivery == nil {
			return nil, nil
		}
		_, _, err := readNativeCommandResult(command.Parent, intent.ActionID, intent.PayloadDigest, *intent.Delivery)
		return nil, err
	}
	if receipt.NativeDelivery == nil {
		return nil, fmt.Errorf("command receipt has no original controller delivery")
	}
	identity, result, err := readNativeCommandResult(command.Parent, receipt.ActionID, receipt.PayloadDigest, *receipt.NativeDelivery)
	if err != nil {
		return nil, err
	}
	if identity != receipt.Source || definition.Digest(result) != receipt.Digest {
		return nil, fmt.Errorf("command result differs from its accepted original controller receipt")
	}
	return result, nil
}

func (f *Application) ClaimNativeCommand(actionID string, caller host.Call) (*workflow.HostActionIntent, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	state := snapshot.State
	intent := state.PendingHostActions[actionID]
	if intent.NativeCommand == nil || intent.Delivery != nil {
		return nil, nil
	}
	owner, err := f.engine.ControllerState(state)
	if err != nil {
		return nil, err
	}
	if intent.NativeCommand.Provider != caller.Provider || intent.NativeCommand.Parent != caller.Session || !controlsRun(owner, caller) {
		return nil, fmt.Errorf("native command belongs to another controller")
	}
	descriptor, err := host.Lookup(caller.Provider)
	if err != nil {
		return nil, fmt.Errorf("HOST_COMMAND_UNAVAILABLE: original controller execution channel is unavailable: %w", err)
	}
	delivery, err := f.nativeCommandDelivery(state, owner, intent, descriptor, caller)
	if err != nil {
		return nil, err
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return nil, err
	}
	defer release()
	if intent.NativeCommand.EditCheck != nil {
		if err := f.verifyNativeEditCheckSource(state, *intent.NativeCommand); err != nil {
			return nil, err
		}
	}
	command, err := f.engine.ClaimNativeCommand(actionID, caller.Provider, caller.Session, delivery)
	if err != nil || command == nil {
		return nil, err
	}
	intent.Delivery = &delivery
	return &intent, nil
}

func (f *Application) verifyNativeEditCheckSource(state *workflow.State, command workflow.NativeCommand) error {
	_, execution, err := state.Execution(command.Execution)
	if err != nil {
		return err
	}
	request, err := readNativeRequest(execution.Directory)
	if err != nil {
		return err
	}
	binding, err := request.binding(true)
	if err != nil || binding.Execution != command.Execution {
		return fmt.Errorf("native edit check differs from its original execution")
	}
	invocation, err := f.verifyNativeWorkerInvocation(execution.Directory, request, binding, state)
	if err != nil {
		return err
	}
	input, err := state.WorkerExecutionIdentity(command.Execution, f.definition)
	if err != nil {
		return err
	}
	input, err = f.projectWorkerContext(state, input, invocation.material)
	if err != nil {
		return err
	}
	readOnly, err := worker.ReadOnly(input)
	if err != nil || readOnly {
		return fmt.Errorf("native edit check requires the current writable implementation duty")
	}
	check := command.EditCheck
	directory := workflow.NativeEditCheckDirectory(execution.Directory, check.Edit, check.Check)
	body, err := atomicfile.ReadFile(filepath.Join(directory, "request.json"))
	if err != nil {
		return err
	}
	original, err := proofcodec.CanonicalBody(json.RawMessage(body))
	if err != nil || strings.TrimPrefix(definition.Digest(original), "sha256:") != check.RequestDigest {
		return fmt.Errorf("native edit check differs from its original approved request")
	}
	source, err := worker.EditCheckWorkspaceDigest(input, lifecycle.VCSRuntimeFiles(f.runtimeFiles))
	if err != nil {
		return err
	}
	if source != check.SourceDigest {
		return fmt.Errorf("unfinished edit check source differs from the original request")
	}
	return nil
}

func (f *Application) nativeCommandDelivery(state, owner *workflow.State, intent workflow.HostActionIntent, source host.Descriptor, caller host.Call) (workflow.NativeCommandDelivery, error) {
	delivery := workflow.NativeCommandDelivery{Turn: caller.Turn, CallID: caller.CallID}
	if intent.NativeCommand.EditCheck != nil && !caller.DirectEditChecks {
		return delivery, fmt.Errorf("HOST_COMMAND_UNAVAILABLE: reconnect the original controller with native edit checks")
	}
	_, execution, err := state.Execution(intent.NativeCommand.Execution)
	if err != nil {
		return delivery, err
	}
	if source.DirectCommandTurn == nil || !caller.DirectCommands {
		return delivery, fmt.Errorf("HOST_COMMAND_UNAVAILABLE: the original controller runs no handed-over command in this call")
	}
	if !vcs.SamePath(caller.Owner.Transcript, owner.OwnerTranscript) {
		return delivery, fmt.Errorf("original native command caller has a different parent transcript")
	}
	turn, err := source.DirectCommandTurn(caller)
	if err != nil {
		return delivery, err
	}
	delivery.NativeCall = caller.CallID + ":" + intent.ActionID
	delivery.ResultPath = filepath.Join(execution.Directory, "controller-command-"+strings.TrimPrefix(intent.ActionID, "native-command:")+".json")
	if check := intent.NativeCommand.EditCheck; check != nil {
		delivery.ResultPath = filepath.Join(workflow.NativeEditCheckDirectory(execution.Directory, check.Edit, check.Check), "exit.json")
	}
	delivery.Turn, delivery.Rollout = turn, caller.Owner.Transcript
	return delivery, nil
}

// HasControllerProgram verifies that the active tool cell is the host's controller program cell.
func (f *Application) HasControllerProgram(source host.Descriptor, caller host.Call) bool {
	if caller.ItemID == "" || caller.CallID == "" || caller.Turn == "" {
		return false
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return false
	}
	_, _, err = f.controllerProgramCell(snapshot.State, source, caller)
	return err == nil
}

func (f *Application) controllerProgramCell(state *workflow.State, source host.Descriptor, caller host.Call) (string, string, error) {
	if source.CommandCell == nil {
		return "", "", fmt.Errorf("HOST_COMMAND_UNAVAILABLE: original controller execution channel is unavailable")
	}
	root, err := f.dependencies.NativeConfigRoot(source.ID, stateSettings(state).Values)
	if err != nil {
		return "", "", err
	}
	return source.CommandCell(root, caller)
}
