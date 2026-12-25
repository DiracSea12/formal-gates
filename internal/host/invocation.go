package host

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrInvocationPending means the reserved native call has no accepted input yet.
var ErrInvocationPending = errors.New("native invocation has no observed input")

// ErrUnregisteredWorkerExecution is the tool rejection for a caller without a bound execution.
var ErrUnregisteredWorkerExecution = errors.New("native caller has no current registered worker execution")

// Invocation identifies the native evidence for one issued worker call.
// Provider selects the host. Turn is an observation boundary,
// not a workflow completion flag.
type Invocation struct {
	Transcript      string `json:"transcript"`
	Session         string `json:"session"`
	Parent          string `json:"parent"`
	Turn            string `json:"turn"`
	Provider        string `json:"provider,omitempty"`
	UsageTranscript string `json:"usageTranscript,omitempty"`
	RunID           string `json:"runId,omitempty"`
	AgentPath       string `json:"agentPath,omitempty"`
	AgentType       string `json:"agentType,omitempty"`
}

type InvocationThread struct {
	ID             string
	ParentThreadID string
	SourceSubagent bool
	Turns          []InvocationTurn
	Workspace      string
	// NativeCalls holds independent native tool facts for the selected turn.
	NativeCalls []InvocationToolCall `json:"-"`
}

type InvocationTurn struct {
	ID                string
	State             string
	Reason            string
	Failure           json.RawMessage `json:",omitempty"`
	Model             string
	Effort            string
	ApprovalPolicy    json.RawMessage
	ApprovalsReviewer string
	SandboxPolicy     json.RawMessage
	Usage             Usage
	UsageAvailable    bool
	Tools             []InvocationToolCall

	Workspace               string          `json:",omitempty"`
	FileSystemSandboxPolicy json.RawMessage `json:",omitempty"`
	PermissionProfile       json.RawMessage `json:",omitempty"`
	ActivePermissionProfile json.RawMessage `json:",omitempty"`
}

// CheckSelection compares the issued selection with the native turn's actual
// configuration. Native family aliases remain owned by their host codec.
func (turn InvocationTurn) CheckSelection(provider, model, effort string) error {
	modelMatches := model == "" || turn.Model == model
	reportsEffort := turn.Effort != ""
	if descriptor, err := Lookup(provider); err == nil && descriptor.Children != nil {
		if model != "" {
			modelMatches = descriptor.Children.SameModel(model, turn.Model)
		}
		reportsEffort = reportsEffort || descriptor.Children.ReportsEffort
	}
	if !modelMatches || reportsEffort && effort != "" && turn.Effort != effort {
		return fmt.Errorf("native model or reasoning effort differs from the issued selection")
	}
	return nil
}

// InvocationToolCall preserves native call/output bytes. Output presence does
// not establish tool success or prove a nested call in an execution wrapper.
type InvocationToolCall struct {
	// Private excludes this native record from public evidence.
	Private   bool `json:"-"`
	Type      string
	ItemID    string `json:",omitempty"`
	CallID    string
	Namespace string
	Name      string
	Arguments string
	Input     string
	Output    json.RawMessage

	// omittedOutputSize is the size of an output record whose bytes the reader
	// did not keep because the record is not evidence.
	omittedOutputSize int
	// NativeStatus is available from the original call record during observation.
	NativeStatus string `json:"-"`
}

// OutputLen is the size of the call's original output record, and zero when
// the call has none.
func (call InvocationToolCall) OutputLen() int {
	if call.omittedOutputSize != 0 {
		return call.omittedOutputSize
	}
	return len(call.Output)
}

func (ref Invocation) Platform() string {
	return ref.Provider
}

func (ref Invocation) Observe() (InvocationThread, InvocationTurn, error) {
	descriptor, err := Lookup(ref.Provider)
	if err != nil || descriptor.Children == nil || descriptor.Children.Observe == nil {
		return InvocationThread{}, InvocationTurn{}, fmt.Errorf("native invocation evidence is unavailable for %s", ref.Provider)
	}
	return descriptor.Children.Observe(ref)
}

func (ref Invocation) observeCodex() (InvocationThread, InvocationTurn, error) {
	if ref.Session == "" {
		return InvocationThread{}, InvocationTurn{}, ErrInvocationPending
	}
	thread, err := ReadCodexThread(ref.Transcript)
	if err != nil {
		return InvocationThread{}, InvocationTurn{}, err
	}
	return thread.observe(ref)
}

// observe selects ref's turn from its rollout after checking the original
// registration.
func (thread CodexThread) observe(ref Invocation) (InvocationThread, InvocationTurn, error) {
	if err := thread.ValidateIdentity(ref.Session, ref.Parent); err != nil {
		return InvocationThread{}, InvocationTurn{}, err
	}
	if ref.AgentPath != "" && thread.AgentPath != ref.AgentPath {
		return InvocationThread{}, InvocationTurn{}, fmt.Errorf("Codex creation path differs from its original execution")
	}
	return thread.InvocationTurn(ref.Turn)
}

// InvocationTurn selects a turn after the caller has verified the thread's registration.
func (thread CodexThread) InvocationTurn(id string) (InvocationThread, InvocationTurn, error) {
	if id == "" {
		if len(thread.Turns) == 0 {
			return InvocationThread{}, InvocationTurn{}, ErrInvocationPending
		}
		id = thread.Turns[len(thread.Turns)-1].ID
	}
	for _, turn := range thread.Turns {
		if turn.ID != id {
			continue
		}
		if turn.Model == "" || turn.Effort == "" {
			return InvocationThread{}, InvocationTurn{}, ErrInvocationPending
		}
		observed := InvocationThread{ID: thread.ID, ParentThreadID: thread.ParentThreadID, SourceSubagent: thread.SourceSubagent, Turns: thread.Turns, Workspace: turn.Workspace, NativeCalls: thread.NativeCalls[turn.ID]}
		return observed, turn, nil
	}
	return InvocationThread{}, InvocationTurn{}, fmt.Errorf("original Codex worker turn %s is unavailable", id)
}

// NewSessionID names a native session formal-gates starts itself, as the
// random UUID hosts expect.
func NewSessionID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6] = (id[6] & 15) | 64
	id[8] = (id[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}
