package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Call contains native calling facts, not permission to act on a run or material.
// ManagedChild only identifies a host-managed call that may share a control connection.
type Call struct {
	Provider, Session, Parent, Agent, Turn, CallID, Workspace string
	ItemID                                                    string `json:"-"`
	DirectCommands                                            bool   `json:"-"`
	DirectEditChecks                                          bool   `json:"-"`
	NativeCommandPolicy                                       string `json:"-"`
	ManagedChild                                              bool
	CodeModeCorrelation                                       bool       `json:"-"`
	Owner                                                     CallOwner  `json:"-"`
	Source                                                    CallSource `json:"-"`
	// Sandbox carries the host's exact declaration. A missing launcher keeps
	// its empty slot in Argv. A call with no declaration leaves Sandbox nil.
	Sandbox *Confinement `json:"-"`
	// Shell marks a call identified only from the environment of a process
	// the host session started through its shell, without tool-call metadata.
	Shell bool `json:"-"`
}

// CallOwner is the original metering and conversation binding in tool metadata.
type CallOwner struct{ Transcript, Session, Provider string }

// CallMetadata carries the parsed original wire fields for a platform decoder.
type CallMetadata struct {
	Fields map[string]json.RawMessage
	owner  struct {
		CallOwner
		Parent string
	}
	codexCallID    string
	codexCallIDErr error
}

// CallSource is the native scope supplied by a host's program integration.
// Its session and agent still require the business owner's original-call proof.
type CallSource struct {
	Session                    string `json:"session"`
	Agent                      string `json:"agent,omitempty"`
	Transport                  string `json:"transport,omitempty"`
	PermissionMode             string `json:"permissionMode,omitempty"`
	ChildOperationsUnavailable bool   `json:"childOperationsUnavailable,omitempty"`

	// Resumes names the run that a call repeated after its display continues.
	Resumes string `json:"resumes,omitempty"`
}

// CallSourcePolicy registers a platform's explicit calling transport and its
// native parent evidence and response requirements.
type CallSourcePolicy struct {
	Transport        string
	DeferredControl  bool
	ResultChunkBytes int
	Transcript       func(configRoot, session string) (string, error)
}

// NativeResponseConnection prefixes each connection's directory in NativeResponseRoot.
const NativeResponseConnection = "connection-"

// NativeResponseRoot holds the response payloads of every serving connection
// and the display receipts a host plugin writes beside them.
func NativeResponseRoot() (string, error) {
	return filepath.Abs(filepath.Join(os.TempDir(), "formal-gates-native-responses"))
}

func CallSourceTransports() []string {
	var names []string
	for _, descriptor := range All() {
		if policy := descriptor.CallSource; policy != nil && policy.Transport != "" {
			names = append(names, policy.Transport)
		}
	}
	return names
}

func CallSourceDeclaresControl(transport string) bool {
	if transport == "" {
		return false
	}
	for _, descriptor := range All() {
		if policy := descriptor.CallSource; policy != nil && policy.Transport == transport {
			return policy.DeferredControl
		}
	}
	return false
}

func DecodeCallSource(raw json.RawMessage) (*CallSource, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var source *CallSource
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&source)
	return source, err
}

const CodexCodeModeTransport = "codex-code-mode"

// ReadCall decodes one tools/call's original metadata and source. Each platform
// interprets its own wire fields; generic thread metadata supplies scope only.
func ReadCall(metadata json.RawMessage, source *CallSource) (Call, error) {
	var native CallMetadata
	if len(metadata) != 0 {
		if err := json.Unmarshal(metadata, &native.Fields); err != nil {
			return Call{}, err
		}
	}
	if raw := native.Fields["formal-gates/owner"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &native.owner); err != nil {
			return Call{}, err
		}
	}
	if raw := native.Fields["callId"]; len(raw) != 0 {
		native.codexCallIDErr = json.Unmarshal(raw, &native.codexCallID)
	}
	var itemID string
	correlated := native.codexCallID != "" && json.Unmarshal(native.Fields["itemId"], &itemID) == nil && itemID != ""
	explicit := source != nil && source.Transport != ""
	for _, descriptor := range All() {
		if descriptor.ReadCall == nil {
			continue
		}
		call, err := descriptor.ReadCall(native, source)
		if err != nil {
			return Call{}, err
		}
		if call.Provider == "" {
			continue
		}
		if explicit && (descriptor.CallSource == nil || descriptor.CallSource.Transport != source.Transport || call.Session == "") {
			break
		}
		if source != nil && descriptor.CallSource != nil {
			call.Source = *source
			if explicit {
				call.Source.Session, call.Source.Agent = call.Session, call.Agent
			}
		}
		call.Owner, call.CodeModeCorrelation = native.owner.CallOwner, correlated
		if correlated && call.Provider == Codex {
			call.ItemID = itemID
		}
		return call, nil
	}
	if explicit {
		return Call{}, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: original native calling scope is required")
	}

	session, err := genericCallSession(native.Fields)
	if err != nil {
		return Call{}, err
	}
	if session == "" {
		session = native.owner.Session
	}
	return Call{Session: session, Provider: native.owner.Provider, Owner: native.owner.CallOwner, CodeModeCorrelation: correlated}, nil
}

// toolRecordWait covers the rest of the message that made a call. Observed
// output runs at about 160 tokens a second, so a full 64k-token message takes
// under seven minutes.
const toolRecordWait = 10 * time.Minute

// VerifyTool applies the host's original tool-call proof when that capability is
// declared. A host may run a call before it records the call's message, so a
// missing record is awaited until ctx ends.
func VerifyTool(ctx context.Context, call Call, reference json.RawMessage, name string, arguments json.RawMessage) error {
	descriptor, err := Lookup(call.Provider)
	if err != nil {
		return err
	}
	if descriptor.VerifyTool == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, toolRecordWait)
	defer cancel()
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	for {
		err := descriptor.VerifyTool(reference, call.CallID, name, arguments)
		if !errors.Is(err, ErrInvocationPending) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", err, ctx.Err())
		case <-poll.C:
		}
	}
}

func genericCallSession(fields map[string]json.RawMessage) (string, error) {
	for _, key := range []string{"thread_id", "threadId"} {
		if raw := fields[key]; len(raw) != 0 {
			var session string
			if err := json.Unmarshal(raw, &session); err != nil {
				return "", err
			}
			if session != "" {
				return session, nil
			}
		}
	}
	return "", nil
}

func readCodexCall(metadata CallMetadata, source *CallSource) (Call, error) {
	fields := metadata.Fields
	raw := fields["x-codex-turn-metadata"]
	if len(raw) == 0 && (source == nil || source.Transport != CodexCodeModeTransport) {
		return Call{}, nil
	}
	var turn codexMetadata
	if len(raw) != 0 {
		var err error
		turn, err = codexTurnMetadata(raw)
		if err != nil {
			return Call{}, err
		}
	}
	call := Call{Provider: Codex, Parent: turn.ParentThreadID, Turn: turn.TurnID}
	var err error
	call.Session, err = genericCallSession(fields)
	if err != nil {
		return Call{}, err
	}
	if call.Session == "" {
		call.Session = turn.ThreadID
	}
	if metadata.codexCallIDErr != nil {
		return Call{}, metadata.codexCallIDErr
	}
	call.CallID = metadata.codexCallID
	call.ManagedChild = call.CallID != "" && turn.ThreadID != "" && turn.TurnID != ""
	// Codex replaces these keys with its own sandbox for a server that declares
	// codex/sandbox-state (openai/codex codex-rs/codex-mcp/src/sandbox_metadata.rs);
	// its executable applies that exact state to a command.
	if state := fields["codex/sandbox-state"]; len(state) != 0 {
		var launcher struct {
			CodexExecutable string `json:"codexExecutable"`
		}
		if raw := fields["codex/sandbox-launcher"]; len(raw) != 0 {
			if err := json.Unmarshal(raw, &launcher); err != nil {
				return Call{}, err
			}
		}
		call.Sandbox = &Confinement{Argv: []string{launcher.CodexExecutable, "sandbox", "--sandbox-state-json", string(state), "--"}}
	}
	return call, nil
}

func readClaudeCall(metadata CallMetadata, source *CallSource) (Call, error) {
	fields := metadata.Fields
	raw := fields["claudecode/toolUseId"]
	if len(raw) == 0 && (source == nil || source.Transport != "") {
		return Call{}, nil
	}
	call := Call{Provider: Claude}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &call.CallID); err != nil {
			return Call{}, err
		}
	}
	var err error
	call.Session, err = genericCallSession(fields)
	if err != nil {
		return Call{}, err
	}
	if source != nil && source.Transport == "" {
		if call.Session == "" {
			call.Session = source.Session
		}
		call.Agent = source.Agent
		call.ManagedChild = source.Session != "" && source.Agent != "" && call.CallID != ""
		if call.ManagedChild {
			call.Parent, call.Session = source.Session, source.Agent
		}
	}
	return call, nil
}

func readWorkbuddyCall(metadata CallMetadata, _ *CallSource) (Call, error) {
	fields := metadata.Fields
	raw := fields["workbuddy.ai/conversationId"]
	if len(raw) == 0 {
		return Call{}, nil
	}
	call := Call{Provider: WorkBuddy}
	if err := json.Unmarshal(raw, &call.Session); err != nil {
		return Call{}, err
	}
	if call.Session == "" {
		var err error
		call.Session, err = genericCallSession(fields)
		if err != nil {
			return Call{}, err
		}
	}
	for _, field := range []struct {
		name  string
		value *string
	}{{"workbuddy.ai/requestId", &call.Turn}, {"workbuddy.ai/messageId", &call.CallID}} {
		if raw := fields[field.name]; len(raw) != 0 {
			if err := json.Unmarshal(raw, field.value); err != nil {
				return Call{}, err
			}
		}
	}
	return call, nil
}

func readDSHCall(metadata CallMetadata, _ *CallSource) (Call, error) {
	owner, fields := metadata.owner, metadata.Fields
	if owner.Provider != DeepSeek {
		return Call{}, nil
	}
	session, err := genericCallSession(fields)
	if err != nil {
		return Call{}, err
	}
	if session == "" {
		session = owner.Session
	}
	call := Call{Provider: DeepSeek, Session: session, Parent: owner.Parent}
	if origin := fields["formal-gates/native-command-source"]; owner.Parent == "" && len(origin) != 0 {
		var binding struct {
			Turn       string       `json:"turn"`
			Policy     string       `json:"policy"`
			EditChecks bool         `json:"editChecks"`
			Sandbox    *Confinement `json:"sandbox"`
		}
		if err := json.Unmarshal(origin, &binding); err != nil {
			return Call{}, err
		}
		call.Turn, call.NativeCommandPolicy, call.Sandbox = binding.Turn, binding.Policy, binding.Sandbox
		call.DirectCommands = binding.Turn != "" && binding.Policy != ""
		call.DirectEditChecks = call.DirectCommands && binding.EditChecks
	}
	if raw := fields["formal-gates/call-id"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &call.CallID); err != nil {
			return Call{}, err
		}
	}
	call.ManagedChild = call.Session != "" && call.Parent != "" && call.CallID != ""
	return call, nil
}

func readZcodeCall(metadata CallMetadata, _ *CallSource) (Call, error) {
	fields := metadata.Fields
	raw := fields["com.zcode/request-context"]
	if len(raw) == 0 {
		return Call{}, nil
	}
	var scope struct {
		Session string `json:"session_id"`
		Turn    string `json:"turn_id"`
	}
	if err := json.Unmarshal(raw, &scope); err != nil {
		return Call{}, err
	}
	call := Call{Provider: ZCode, Session: scope.Session, Turn: scope.Turn}
	if call.Session == "" {
		var err error
		call.Session, err = genericCallSession(fields)
		if err != nil {
			return Call{}, err
		}
	}
	return call, nil
}

type codexMetadata struct {
	ThreadID       string `json:"thread_id"`
	TurnID         string `json:"turn_id"`
	ParentThreadID string `json:"parent_thread_id"`
}

func codexTurnMetadata(raw json.RawMessage) (codexMetadata, error) {
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = json.RawMessage(encoded)
	}
	var turn codexMetadata
	err := json.Unmarshal(raw, &turn)
	return turn, err
}
