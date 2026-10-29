package host

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
)

// VerifyTaskInput joins a native child turn to the exact parent-sent task.
// Missing or different messages cannot prove that the reserved call ran.
func (thread CodexThread) VerifyTaskInput(turn, digest string) error {
	if !thread.SourceSubagent || thread.AgentPath == "" || turn == "" || digest == "" {
		return ErrInvocationPending
	}
	index := strings.LastIndex(thread.AgentPath, "/")
	if index <= 0 || index == len(thread.AgentPath)-1 {
		return fmt.Errorf("Codex child path has no actual parent")
	}
	parent := thread.AgentPath[:index]
	prefix := "Message Type: NEW_TASK\nTask name: " + thread.AgentPath + "\nSender: " + parent + "\nPayload:\n"
	seen := map[string]bool{}
	identities := map[string]CodexIncomingTask{}
	for _, message := range thread.IncomingTasks {
		if previous, ok := identities[message.ID]; ok && previous != message {
			return fmt.Errorf("Codex native message identity changes its original contents")
		}
		identities[message.ID] = message
		if message.Turn != turn || message.Author != parent || message.Recipient != thread.AgentPath {
			continue
		}
		input, ok := strings.CutPrefix(message.Text, prefix)
		if !ok || fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(input))) != digest {
			continue
		}
		seen[message.ID] = true
	}
	if len(seen) == 0 {
		return ErrInvocationPending
	}
	if len(seen) != 1 {
		return fmt.Errorf("Codex native turn has multiple deliveries of the reserved task")
	}
	return nil
}

// FindCodexInvocation joins a reservation to native parent/path and turn facts.
// A continuation retains its child and starts after the accepted native turn.
func FindCodexInvocation(home string, ref Invocation, agentPath string) (Invocation, error) {
	id := ref.Session
	if id == "" {
		parent, err := FindCodexThread(home, ref.Parent)
		if err != nil {
			return ref, err
		}
		id = parent.Children[agentPath]
		if id == "" {
			return ref, ErrInvocationPending
		}
	}
	thread, err := FindCodexThread(home, id)
	if err != nil {
		return ref, err
	}
	if ref.Session == "" && thread.AgentPath != agentPath {
		return ref, fmt.Errorf("Codex child path differs from its original parent activity")
	}
	if err := thread.ValidateIdentity(thread.ID, ref.Parent); err != nil {
		return ref, err
	}
	index := 0
	if ref.AfterTurn != "" {
		index = -1
		for i, turn := range thread.Turns {
			if turn.ID == ref.AfterTurn {
				index = i + 1
				break
			}
		}
		if index < 0 {
			return ref, fmt.Errorf("Codex continuation has no original prior turn %s", ref.AfterTurn)
		}
	}
	if len(thread.Turns) <= index {
		return ref, ErrInvocationPending
	}
	if ref.InputDigest != "" {
		match := -1
		for i := index; i < len(thread.Turns); i++ {
			err := thread.VerifyTaskInput(thread.Turns[i].ID, ref.InputDigest)
			if errors.Is(err, ErrInvocationPending) {
				continue
			}
			if err != nil {
				return ref, err
			}
			if match >= 0 {
				return ref, fmt.Errorf("Codex reservation has multiple matching native turns")
			}
			match = i
		}
		if match < 0 {
			return ref, ErrInvocationPending
		}
		index = match
	} else if len(thread.Turns) != index+1 {
		return ref, fmt.Errorf("Codex reservation has multiple unbound native turns")
	}
	if thread.Turns[index].Model == "" || thread.Turns[index].Effort == "" {
		return ref, ErrInvocationPending
	}
	ref.Session, ref.Turn, ref.Transcript = thread.ID, thread.Turns[index].ID, thread.Path
	return ref, nil
}
