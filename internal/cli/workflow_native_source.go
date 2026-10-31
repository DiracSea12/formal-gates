package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/host"
)

func workflowCodeModeFeedbackCaller(streams IO) bool {
	var metadata struct{ ItemID, CallID string }
	return json.Unmarshal(streams.nativeMetadata, &metadata) == nil && metadata.ItemID != "" && metadata.CallID != ""
}

func workflowFeedbackSourceKey(source map[string]string) string {
	body, _ := json.Marshal(source)
	return string(body)
}

// workflowPresentation is the caller's statement that it explained one
// feedback source in chat. It routes the next interaction only.
type workflowPresentation struct {
	Source  map[string]string `json:"source"`
	Problem string            `json:"problem"`
	Fix     string            `json:"fix"`
}

// workflowPresentationContinues reports whether the caller presented every source.
func workflowPresentationContinues(streams IO, sources []map[string]string) bool {
	if len(sources) == 0 {
		return false
	}
	presented := map[string]bool{}
	for _, item := range streams.presentation {
		presented[workflowFeedbackSourceKey(item.Source)] = true
	}
	for _, source := range sources {
		if !presented[workflowFeedbackSourceKey(source)] {
			return false
		}
	}
	return true
}

// codexCodeModeTransport selects the Codex Code Mode driver for the controlling drive call.
const codexCodeModeTransport = "codex-code-mode"

// The source envelope carries native scope; the original MCP metadata and
// transcript remain the tool-call evidence.
type workflowNativeSource struct {
	Session              string                            `json:"session"`
	Agent                string                            `json:"agent,omitempty"`
	Transport            string                            `json:"transport,omitempty"`
	ObserveInterruptions []workflowInterruptionObservation `json:"observeInterruptions,omitempty"`
	home                 string
}

// programHost names the host whose program driver makes this call and
// dispatches native children itself: the Codex Code Mode transport, or a
// Claude conversation rather than one of its subagents.
func (s *workflowNativeSource) programHost() string {
	switch {
	case s == nil || s.Agent != "":
		return ""
	case s.Transport == codexCodeModeTransport:
		return host.Codex
	case s.Transport == "":
		return host.Claude
	}
	return ""
}

// interruptionObserved reports whether the program driver's stop of a running
// child is already recorded: Codex reports the interruptions it observes, and
// Claude records its TaskStop call.
func (s *workflowNativeSource) interruptionObserved(ref host.Invocation, intent protocol.HostActionIntent) (bool, error) {
	if s.programHost() == host.Codex {
		return slices.Contains(s.ObserveInterruptions, workflowInterruptionObservation{ActionID: intent.ActionID, PayloadDigest: intent.PayloadDigest, Reference: ref}), nil
	}
	return host.ClaudeStopObserved(ref, intent.ActionID, intent.PayloadDigest)
}

// workflowCallSource takes the native source envelope out of a tool call's
// arguments: the Codex Code Mode transport of the controlling drive call, or
// a Claude conversation or managed subagent proved by its transcript.
func workflowCallSource(name string, raw, metadata json.RawMessage) (json.RawMessage, *workflowNativeSource, *facade.OwnerBinding, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, nil, err
	}
	if fields["source"] == nil {
		return raw, nil, nil, nil
	}
	var source workflowNativeSource
	if err := json.Unmarshal(fields["source"], &source); err != nil {
		return nil, nil, nil, err
	}
	delete(fields, "source")
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, nil, err
	}
	if source.Transport != "" {
		if source.Transport != codexCodeModeTransport || name != "drive" || source.Session != "" || source.Agent != "" {
			return nil, nil, nil, fmt.Errorf("select the Codex Code Mode transport only for the controlling drive call; native identity comes from host metadata")
		}
		source.Session, err = host.ConversationSession(metadata)
		if err != nil {
			return nil, nil, nil, err
		}
		turn, err := host.ConversationTurn(metadata)
		if err != nil {
			return nil, nil, nil, err
		}
		if source.Session == "" || turn == "" {
			return nil, nil, nil, fmt.Errorf("HOST_CONTEXT_UNAVAILABLE: actual Codex calling conversation and turn are required")
		}
		return body, &source, &facade.OwnerBinding{Session: source.Session, Provider: host.Codex}, nil
	}
	if len(source.ObserveInterruptions) != 0 {
		return nil, nil, nil, fmt.Errorf("interruption observation requires the controlling Codex Code Mode drive call")
	}
	source.home = os.Getenv("CLAUDE_CONFIG_DIR")
	if source.home == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, nil, err
		}
		source.home = filepath.Join(home, ".claude")
	}
	parent, _, err := host.ClaudeTranscript(source.home, source.Session, "")
	if err != nil {
		return nil, nil, nil, err
	}
	owner := &facade.OwnerBinding{Session: source.Session, Transcript: parent, Provider: host.Claude}
	if source.Agent != "" {
		if name != "worker" {
			return nil, nil, nil, fmt.Errorf("managed native child requires its original worker tool")
		}
		var input workflowWorkerInput
		if err := json.Unmarshal(body, &input); err != nil {
			return nil, nil, nil, err
		}
		if input.Material == "" {
			return nil, nil, nil, fmt.Errorf("native child requires its original material")
		}
		f, material, err := facade.OpenWorkerMaterial(input.Material)
		if err != nil {
			return nil, nil, nil, err
		}
		run, err := f.Show()
		if err != nil {
			return nil, nil, nil, err
		}
		resume := ""
		for _, intent := range run.AdapterIntents {
			if intent.Resume != nil && intent.Resume.WorkerActionID == material.ActionID {
				resume = intent.ActionID
			}
		}
		request, _, _, _, err := f.WorkerExecutionRequest(material, resume)
		if err != nil {
			return nil, nil, nil, err
		}
		var ref host.Invocation
		reference, err := json.Marshal(request["host"])
		if err == nil {
			err = json.Unmarshal(reference, &ref)
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if ref.Provider != host.Claude || ref.Parent != source.Session {
			return nil, nil, nil, fmt.Errorf("Claude caller differs from its original reservation")
		}
		if ref.Turn == "" {
			ref, err = host.FindClaudeInvocation(source.home, ref)
			if err != nil {
				return nil, nil, nil, err
			}
		}
		if ref.Session != source.Agent {
			return nil, nil, nil, fmt.Errorf("Claude caller differs from its original child")
		}
		var meta struct {
			CallID string `json:"claudecode/toolUseId"`
		}
		if err := json.Unmarshal(metadata, &meta); err != nil {
			return nil, nil, nil, err
		}
		if meta.CallID == "" {
			return nil, nil, nil, fmt.Errorf("Claude original MCP tool-use identity is unavailable")
		}
		if err := host.VerifyClaudeTool(ref, meta.CallID, name, body); err != nil {
			return nil, nil, nil, err
		}
	}
	return body, &source, owner, nil
}
