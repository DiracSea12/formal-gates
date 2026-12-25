package workflow

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/engine/definition"
)

// NativeCommand binds one worker tool call to the original controller and its
// signed execution. The controller runs it in the issued workspace.
type NativeCommand struct {
	Execution     ExecutionRef     `json:"execution"`
	RequestDigest string           `json:"requestDigest"`
	WorkerCall    string           `json:"workerCall"`
	Provider      string           `json:"provider"`
	Parent        string           `json:"parent"`
	Workspace     string           `json:"workspace"`
	Command       string           `json:"command"`
	EditCheck     *NativeEditCheck `json:"editCheck,omitempty"`
}

// NativeEditCheck is the approved process for one original edit and check number.
type NativeEditCheck struct {
	Edit          int               `json:"edit"`
	Check         int               `json:"check"`
	Argv          []string          `json:"argv"`
	Stdin         string            `json:"stdin"`
	Environment   map[string]string `json:"environment"`
	SourceDigest  string            `json:"source_digest"`
	RequestDigest string            `json:"request_digest"`
}

func NativeEditCheckDirectory(execution string, edit, check int) string {
	return filepath.Join(execution, "edit-checks", strconv.Itoa(edit), strconv.Itoa(check))
}

type NativeCommandDelivery struct {
	Turn       string `json:"turn"`
	CallID     string `json:"callId"`
	Rollout    string `json:"rollout"`
	NativeCall string `json:"nativeCall,omitempty"`
	ResultPath string `json:"resultPath,omitempty"`
}

func (c NativeCommand) actionID() string {
	return "native-command:" + strings.TrimPrefix(digestOfCanonical(struct {
		Execution ExecutionRef
		Call      string
	}{c.Execution, c.WorkerCall}), "sha256:")
}

func (s *State) nativeCommandCurrent(command NativeCommand) bool {
	_, execution, err := s.Execution(command.Execution)
	return err == nil && execution.ClaimRevision != 0 && execution.RequestDigest == command.RequestDigest &&
		execution.Reference.Provider != "" && execution.StopRequestID == "" && execution.Termination() == nil && s.executionCurrent(command.Execution) &&
		!s.abortRequested() && !s.ResetPending() && !s.requirementChangePending() && s.parentReviewReady()
}

func (s *State) NativeCommandResult(command NativeCommand) (*HostActionReceipt, *HostActionIntent, error) {
	id := command.actionID()
	digest := digestOfCanonical(command)
	if receipt, ok := s.HostActionReceipts[id]; ok {
		if receipt.Operation != HostActionExecuteNativeCommand || receipt.PayloadDigest != digest {
			return nil, nil, fmt.Errorf("command differs from the original worker tool call")
		}
		return &receipt, nil, nil
	}
	if intent, ok := s.PendingHostActions[id]; ok && intent.PayloadDigest == digest {
		return nil, &intent, nil
	}
	return nil, nil, fmt.Errorf("command has no matching issued worker tool call")
}

func (e *Evaluation) IssueNativeCommand(command NativeCommand) error {
	state, revision := e.before.State, e.before.Revision
	var parent *State
	if id := state.ControllerParent(); id != "" {
		original, err := e.readParent(id)
		if err != nil {
			return err
		}
		parent = original.State
	}
	controller := state.ControllerState(parent)
	validInput := strings.TrimSpace(command.Command) != ""
	if check := command.EditCheck; check != nil {
		validInput = command.Command == "" && check.Edit > 0 && check.Check > 0 && len(check.Argv) != 0 && check.Argv[0] != "" &&
			check.SourceDigest != "" && check.RequestDigest != "" && check.Environment["FORMAL_GATES_WORKSPACE"] == command.Workspace
	}
	if controller == nil || command.Provider != controller.RunProvider || command.Parent == "" || command.Parent != controller.OwnerSession ||
		command.WorkerCall == "" || command.Workspace == "" || !validInput {
		return fmt.Errorf("command requires its original worker call, workspace and controller")
	}
	id := command.actionID()
	_, accepted := state.HostActionReceipts[id]
	_, pending := state.PendingHostActions[id]
	if accepted || pending {
		_, _, err := state.NativeCommandResult(command)
		return err
	}
	if !state.nativeCommandCurrent(command) {
		return fmt.Errorf("command requires a current qualified worker execution")
	}
	state.PendingHostActions[id] = HostActionIntent{ActionID: id, Operation: HostActionExecuteNativeCommand,
		NativeCommand: &command, PayloadDigest: digestOfCanonical(command), Revision: revision + 1}
	_, err := e.commit(state, revision)
	return err
}

func (s *State) NativeCommandIntents(provider, parent string) []HostActionIntent {
	var commands []HostActionIntent
	for _, intent := range s.PendingHostActions {
		command := intent.NativeCommand
		if command != nil && command.Provider == provider && command.Parent == parent &&
			(intent.Delivery != nil || s.nativeCommandCurrent(*command)) {
			commands = append(commands, intent)
		}
	}
	slices.SortFunc(commands, func(a, b HostActionIntent) int { return strings.Compare(a.ActionID, b.ActionID) })
	return commands
}

// ClaimedNativeCommand identifies the exact source tool call. The second
// result reports whether its issued writer still owns the workspace.
func (s *State) ClaimedNativeCommand(provider, parent, nativeCall string) (HostActionIntent, bool) {
	if nativeCall != "" {
		for _, intent := range s.PendingHostActions {
			command := intent.NativeCommand
			if command != nil && command.Provider == provider && command.Parent == parent &&
				intent.Delivery != nil && intent.Delivery.NativeCall == nativeCall {
				return intent, s.nativeCommandCurrent(*command)
			}
		}
	}
	return HostActionIntent{}, false
}

func (e *Evaluation) ClaimNativeCommand(actionID, provider, parent string, delivery NativeCommandDelivery) (*NativeCommand, error) {
	state, revision := e.before.State, e.before.Revision
	intent := state.PendingHostActions[actionID]
	command := intent.NativeCommand
	if command == nil || command.Provider != provider || command.Parent != parent || intent.Delivery != nil {
		return nil, nil
	}
	if !state.nativeCommandCurrent(*command) || delivery.Turn == "" || delivery.CallID == "" || delivery.Rollout == "" ||
		delivery.NativeCall == "" || delivery.ResultPath == "" {
		return nil, fmt.Errorf("command requires a current execution and original controller call")
	}
	intent.Delivery = &delivery
	state.PendingHostActions[actionID] = intent
	if _, err := e.commit(state, revision); err != nil {
		return nil, err
	}
	return command, nil
}

func (s *State) dropUnclaimedNativeCommands(revision uint64) {
	for _, intent := range s.PendingHostActions {
		if intent.NativeCommand != nil && intent.Delivery == nil && !s.nativeCommandCurrent(*intent.NativeCommand) {
			s.retireNative(intent, "WITHDRAWN", "", nil, revision)
		}
	}
}

func (s *State) nativeCommandStillOwnsTask(task TaskKey) bool {
	for _, intent := range s.PendingHostActions {
		if intent.NativeCommand != nil && intent.Delivery != nil && intent.NativeCommand.Execution.Task == task {
			return true
		}
	}
	return false
}

func (e *Evaluation) CompleteNativeCommand(original HostActionIntent, source string, result json.RawMessage) (bool, error) {
	state, revision := e.before.State, e.before.Revision
	intent := state.PendingHostActions[original.ActionID]
	if intent.NativeCommand == nil || intent.Delivery == nil {
		return false, nil
	}
	if intent.PayloadDigest != original.PayloadDigest || original.Delivery == nil || *intent.Delivery != *original.Delivery ||
		source == "" || !json.Valid(result) {
		return false, fmt.Errorf("native command result differs from its original delivery")
	}
	state.HostActionReceipts[intent.ActionID] = HostActionReceipt{ActionID: intent.ActionID, Operation: intent.Operation,
		Provider: intent.NativeCommand.Provider, PayloadDigest: intent.PayloadDigest, Status: HostActionStatusExecuted,
		Source: source, NativeDelivery: intent.Delivery, Digest: definition.Digest(result)}
	delete(state.PendingHostActions, intent.ActionID)
	_, err := e.commit(state, revision)
	return err == nil, err
}
