package host

import (
	"encoding/json"
	"fmt"
	"slices"
)

// codexCall is the calling Codex conversation, turn and tool item that MCP
// metadata names; ok is false when any of them is missing.
func codexCall(metadata json.RawMessage) (session, turn, item string, ok bool, err error) {
	if session, err = ConversationSession(metadata); err != nil {
		return
	}
	if turn, err = ConversationTurn(metadata); err != nil {
		return
	}
	var call struct{ ItemID, CallID string }
	if err = json.Unmarshal(metadata, &call); err != nil {
		return
	}
	return session, turn, call.ItemID, session != "" && turn != "" && call.ItemID != "" && call.CallID != "", nil
}

// turnHasToolItem reports whether a Codex turn holds the calling tool item.
func turnHasToolItem(turn CodexTurn, item string) bool {
	return slices.ContainsFunc(turn.Tools, func(tool CodexToolCall) bool { return tool.Type == "custom_tool_call" && tool.ItemID == item })
}

// codexCaller binds a dispatch to the Codex turn that is actually calling:
// the turn must still be running and contain the calling tool item.
func codexCaller(nativeHome, parent string, metadata json.RawMessage) (Invocation, error) {
	session, turn, item, ok, err := codexCall(metadata)
	if err != nil {
		return Invocation{}, err
	}
	if !ok || session != parent {
		return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller metadata is incomplete")
	}
	thread, err := FindCodexThread(nativeHome, parent)
	if err != nil {
		return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: current native controller is unavailable: %w", err)
	}
	controller := Invocation{Provider: Codex, Transcript: thread.Path, Session: parent, Parent: thread.ParentThreadID, Turn: turn}
	_, actual, err := controller.Observe()
	if err != nil {
		return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: current native controller cannot be observed: %w", err)
	}
	if actual.State != "running" {
		return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller turn is not running")
	}
	if !turnHasToolItem(actual, item) {
		return Invocation{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: the current native controller call is unavailable")
	}
	return controller, nil
}

// codexDispatchCall checks that a reported dispatch error came from a tool
// item of the calling Codex turn and returns the tool call the dispatch
// projected: spawn_agent starts a child, followup_task continues one.
func codexDispatchCall(nativeHome string, child Invocation, metadata json.RawMessage, dispatch ChildDispatch) (string, map[string]any, error) {
	session, turn, item, ok, err := codexCall(metadata)
	if err != nil {
		return "", nil, err
	}
	if !ok || session != child.Parent {
		return "", nil, fmt.Errorf("native dispatch error differs from its original parent, call or continuation")
	}
	thread, err := FindCodexThread(nativeHome, child.Parent)
	if err != nil {
		return "", nil, err
	}
	if !slices.ContainsFunc(thread.Turns, func(actual CodexTurn) bool { return actual.ID == turn && turnHasToolItem(actual, item) }) {
		return "", nil, fmt.Errorf("native dispatch error calling item is absent from its original parent turn")
	}
	if child.AfterTurn == "" {
		input := map[string]any{"task_name": dispatch.TaskName, "message": dispatch.Prompt, "fork_turns": "none"}
		if dispatch.Model != "" {
			input["model"] = dispatch.Model
		}
		if dispatch.Effort != "" {
			input["reasoning_effort"] = dispatch.Effort
		}
		return "spawn_agent", input, nil
	}
	continued, err := ReadCodexThread(child.Transcript)
	if err != nil {
		return "", nil, err
	}
	if err := continued.ValidateIdentity(child.Session, child.Parent); err != nil {
		return "", nil, err
	}
	return "followup_task", map[string]any{"target": continued.AgentPath, "message": dispatch.Prompt}, nil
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
