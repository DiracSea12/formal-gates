package host

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrInvocationPending means the reserved native call has no accepted input yet.
var ErrInvocationPending = errors.New("native invocation has no observed input")

// Invocation identifies the native evidence for one issued worker call.
// Provider may be omitted for Codex references. Turn is an observation boundary,
// not a workflow completion flag.
type Invocation struct {
	Transcript      string `json:"transcript"`
	Session         string `json:"session"`
	Parent          string `json:"parent"`
	Turn            string `json:"turn"`
	AfterTurn       string `json:"afterTurn,omitempty"`
	Provider        string `json:"provider,omitempty"`
	InputDigest     string `json:"inputDigest,omitempty"`
	UsageTranscript string `json:"usageTranscript,omitempty"`
}

type InvocationThread struct {
	ID               string
	ParentThreadID   string
	SourceSubagent   bool
	InheritedHistory bool
	Turns            []InvocationTurn
	Workspace        string
}

type InvocationTurn struct {
	ID                string
	State             string
	Reason            string
	Failure           json.RawMessage `json:",omitempty"`
	Model             string
	Effort            string
	ApprovalPolicy    string
	ApprovalsReviewer string
	SandboxPolicy     json.RawMessage
	Usage             Usage
	UsageAvailable    bool
	Tools             []InvocationToolCall
}

// InvocationToolCall preserves native call/output bytes. Output presence does
// not establish tool success or prove a nested call in an execution wrapper.
type InvocationToolCall struct {
	Type      string
	ItemID    string `json:",omitempty"`
	CallID    string
	Namespace string
	Name      string
	Arguments string
	Input     string
	Output    json.RawMessage
}

// InputDigest names the exact input sent to a native child. Dispatch records
// it and the platform readers compare it, so both sides share one format.
func InputDigest(input string) string {
	sum := sha256.Sum256([]byte(input))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (ref Invocation) Platform() string {
	if ref.Provider == "" {
		return Codex
	}
	return ref.Provider
}

func (ref Invocation) Observe() (InvocationThread, InvocationTurn, error) {
	if ref.Provider == Claude {
		return ref.observeClaude()
	}
	if ref.Provider == DeepSeek {
		return ref.observeDSH()
	}
	if ref.Provider != "" && ref.Provider != Codex {
		return InvocationThread{}, InvocationTurn{}, fmt.Errorf("native invocation evidence is unavailable for %s", ref.Provider)
	}
	if ref.Session == "" || ref.Turn == "" {
		return InvocationThread{}, InvocationTurn{}, ErrInvocationPending
	}
	thread, err := ReadCodexThread(ref.Transcript)
	if err != nil {
		return InvocationThread{}, InvocationTurn{}, err
	}
	if err := thread.ValidateIdentity(ref.Session, ref.Parent); err != nil {
		return InvocationThread{}, InvocationTurn{}, err
	}
	for _, turn := range thread.Turns {
		if turn.ID != ref.Turn {
			continue
		}
		observed := InvocationThread{ID: thread.ID, ParentThreadID: thread.ParentThreadID, SourceSubagent: thread.SourceSubagent, InheritedHistory: thread.InheritedHistory, Turns: thread.Turns, Workspace: thread.Workspace}
		if ref.InputDigest != "" {
			if err := thread.VerifyTaskInput(turn.ID, ref.InputDigest); err != nil {
				return observed, turn, err
			}
		}
		return observed, turn, nil
	}
	return InvocationThread{}, InvocationTurn{}, fmt.Errorf("original Codex worker turn %s is unavailable", ref.Turn)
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
