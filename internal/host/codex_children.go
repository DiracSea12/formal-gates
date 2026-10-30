package host

import (
	"encoding/json"
	"fmt"
)

// codexCaller binds a dispatch to the Codex turn that is actually calling:
// the turn must still be running and contain the calling tool item.
func codexCaller(nativeHome, parent string, metadata json.RawMessage) (Invocation, error) {
	var controller Invocation
	session, err := ConversationSession(metadata)
	if err != nil {
		return controller, err
	}
	turn, err := ConversationTurn(metadata)
	if err != nil {
		return controller, err
	}
	var call struct{ ItemID, CallID string }
	if err := json.Unmarshal(metadata, &call); err != nil {
		return controller, err
	}
	if parent == "" || session != parent || turn == "" || call.ItemID == "" || call.CallID == "" {
		return controller, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller metadata is incomplete")
	}
	thread, err := FindCodexThread(nativeHome, parent)
	if err != nil {
		return controller, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: current native controller is unavailable: %w", err)
	}
	controller = Invocation{Provider: Codex, Transcript: thread.Path, Session: parent, Parent: thread.ParentThreadID, Turn: turn}
	_, actual, err := controller.Observe()
	if err != nil {
		return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: current native controller cannot be observed: %w", err)
	}
	if actual.State != "running" {
		return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller turn is not running")
	}
	for _, tool := range actual.Tools {
		if tool.Type == "custom_tool_call" && tool.ItemID == call.ItemID {
			return controller, nil
		}
	}
	return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller call is unavailable")
}

// findCodexChild resolves the child Codex started for a reservation. A new
// child is located by its agent path under the parent thread.
func findCodexChild(nativeHome string, reserved Invocation, taskName string) (Invocation, error) {
	agentPath := ""
	if reserved.Session == "" {
		parent, err := FindCodexThread(nativeHome, reserved.Parent)
		if err != nil {
			return Invocation{}, err
		}
		agentPath = parent.AgentPath
		if agentPath == "" {
			agentPath = "/root"
		}
		agentPath += "/" + taskName
	}
	return FindCodexInvocation(nativeHome, reserved, agentPath)
}

// findClaudeChild resolves the child Claude Code started for a reservation.
func findClaudeChild(nativeHome string, reserved Invocation, _ string) (Invocation, error) {
	return FindClaudeInvocation(nativeHome, reserved)
}
