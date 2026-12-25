package cli

import (
	"fmt"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

type workflowNativeHook struct {
	Event       string `json:"hook_event_name,omitempty"`
	Cwd         string `json:"cwd,omitempty"`
	RootSession string `json:"session_id,omitempty"`
	Agent       string `json:"agent_id,omitempty"`
	Transcript  string `json:"transcript_path,omitempty"`
	Turn        string `json:"turn_id,omitempty"`
}

// Native hook input selects exact original metadata, never a prompt or history search.
func callWorkflowNativeHook(root string, input workflowNativeHook, streams IO) (any, error) {
	switch input.Event {
	case "SubagentStart":
		caller, err := workflowCaller(streams)
		if err != nil {
			return nil, err
		}
		start := app.CodexStartHook{RootSession: input.RootSession, Child: input.Agent, Transcript: input.Transcript, Turn: input.Turn}
		return map[string]any{}, streams.Application.ObserveCodexStartHook(streams.Context, root, start, caller)
	case "SubagentStop":
		parent, err := workflowCaller(streams)
		if err != nil {
			return nil, err
		}
		child := host.Call{Provider: parent.Provider, Session: input.Agent, Parent: parent.Session}
		directive, err := streams.Application.ContinueStoppingWorker(streams.Context, root, child)
		if err != nil {
			return nil, err
		}
		return harness.StoppingChildReply(child.Provider, directive)
	case "Stop":
		thread, err := host.ReadCodexIdentity(input.Transcript)
		if err != nil {
			return nil, err
		}
		if err := thread.ValidateIdentity(input.RootSession, ""); err != nil {
			return nil, err
		}
		caller, err := workflowCaller(streams)
		if err != nil {
			return nil, err
		}
		if caller.Session != input.RootSession {
			return nil, fmt.Errorf("original parent Stop calling scope is unavailable")
		}
		// Codex names only the session in a hook call's metadata; the hook input carries the turn.
		caller.Provider, caller.Turn = host.Codex, input.Turn
		streams.nativeCall = &caller
		streams.nativeSource = nil
		if _, err := receiveWorkflowOperations(workflowWorkerInput{Root: root}, streams, caller); err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	default:
		return nil, fmt.Errorf("unsupported native worker hook %s", input.Event)
	}
}
