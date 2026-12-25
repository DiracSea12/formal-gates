package host

import (
	"encoding/json"
	"fmt"
	"os"
)

// HookCaller is the native child named by one permission hook call. A Codex
// caller carries the rollout this call already read, so observing the same
// child within the call does not read it again.
type HookCaller struct {
	Call
	rollout *CodexThread
}

// Observe reads the native execution evidence of ref, reusing the caller's
// rollout when ref names the same file.
func (hook HookCaller) Observe(ref Invocation) (InvocationThread, InvocationTurn, error) {
	if hook.rollout != nil && ref.Provider == Codex && ref.Session != "" && sameFile(hook.rollout.Path, ref.Transcript) {
		return hook.rollout.observe(ref)
	}
	return ref.Observe()
}

func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

// ReadHookCall preserves the native child and direct-parent identities carried
// by each platform's original permission hook.
func ReadHookCall(provider string, body []byte) (HookCaller, error) {
	descriptor, err := Lookup(provider)
	if err != nil {
		return HookCaller{}, err
	}
	var input struct {
		Session    string `json:"session_id"`
		Agent      string `json:"agent_id"`
		Parent     string `json:"parent_session_id"`
		Turn       string `json:"turn_id"`
		Transcript string `json:"transcript_path"`
	}
	if err := json.Unmarshal(body, &input); err != nil {
		return HookCaller{}, err
	}
	call := Call{Provider: descriptor.ID, Turn: input.Turn, ManagedChild: true}
	var rollout *CodexThread
	switch descriptor.ID {
	case Claude:
		call.Session = input.Agent
		input.Parent = input.Session
	case DeepSeek:
		if input.Agent != input.Session {
			return HookCaller{}, fmt.Errorf("DSH hook child identity differs")
		}
		call.Session = input.Agent
	case Codex:
		thread, err := ReadCodexChild(input.Transcript)
		if err != nil {
			return HookCaller{}, err
		}
		if input.Turn != "" && (len(thread.Turns) == 0 || thread.Turns[len(thread.Turns)-1].ID != input.Turn) {
			return HookCaller{}, fmt.Errorf("Codex hook differs from its original current turn")
		}
		call.Session, input.Parent = thread.ID, thread.ParentThreadID
		call.Workspace = thread.Workspace
		rollout = &thread
	default:
		return HookCaller{}, fmt.Errorf("host does not expose a managed child hook")
	}
	if call.Session == "" || input.Parent == "" {
		return HookCaller{}, fmt.Errorf("native hook has no original child and parent")
	}
	call.Parent = input.Parent
	return HookCaller{Call: call, rollout: rollout}, nil
}
