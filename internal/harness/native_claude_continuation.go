package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type claudeContinuation struct {
	Session        string `json:"sessionId"`
	Workspace      string `json:"workspace"`
	Model          string `json:"model"`
	Effort         string `json:"effort,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
}

var claudeUUID = regexp.MustCompile(`^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$`)

func claudeContinuationBinding(request any) (*claudeContinuation, error) {
	handle := jsondoc.Get(request, "continuation")
	if handle == nil {
		return nil, nil
	}
	value := jsondoc.Get(handle, "payload")
	continuation := claudeContinuation{
		Session:        nativeSelectionString(jsondoc.Get(value, "sessionId")),
		Workspace:      nativeSelectionString(jsondoc.Get(value, "workspace")),
		Model:          nativeSelectionString(jsondoc.Get(value, "model")),
		Effort:         nativeSelectionString(jsondoc.Get(value, "effort")),
		PermissionMode: nativeSelectionString(jsondoc.Get(value, "permissionMode")),
	}
	workspace := nativeSelectionString(jsondoc.Get(request, "workspace"))
	if jsondoc.Get(handle, "provider") != host.Claude || claudeExecutionID(request) == "" ||
		nativeSelectionString(jsondoc.Get(request, "sourceResult")) == "" || !claudeUUID.MatchString(continuation.Session) ||
		workspace == "" || continuation.Workspace == "" || !vcs.SamePath(workspace, continuation.Workspace) ||
		!host.ClaudeModelMatches(nativeSelectionString(jsondoc.Get(request, "model")), continuation.Model) {
		return nil, &blockedError{message: "CLAUDE_BINDING: continuation requires the original session, workspace and model"}
	}
	if err := claudeCheckEffort(request, continuation.Effort); err != nil {
		return nil, err
	}
	return &continuation, nil
}

func claudeExecutionID(request any) string {
	return nativeSelectionString(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "execution"), "executionId"))
}

func claudeRequestedEffort(request any) string {
	if effort := nativeSelectionString(jsondoc.Get(request, "reasoning_effort")); effort != "" {
		return effort
	}
	return nativeSelectionString(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "continuation"), "payload"), "effort"))
}

func claudeRequestedModel(request any) string {
	if model := nativeSelectionString(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "continuation"), "payload"), "model")); model != "" {
		return model
	}
	return nativeSelectionString(jsondoc.Get(request, "model"))
}

// The native result echoes this user UUID. The new signed execution already
// supplies its unique input identity, so observing it needs no extra state.
func claudeContinuationInputID(request any) string {
	return claudeInputUUID(claudeExecutionID(request))
}

func claudeInputUUID(seed string) string {
	id := sha256.Sum256([]byte(seed))
	id[6] = (id[6] & 15) | 128
	id[8] = (id[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

func claudeContinuationEvidence(directory, identity string) (workflow.NativeHandle, error) {
	start, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	acknowledgement := jsondoc.Get(start, "acknowledgement")
	workspace := nativeSelectionString(jsondoc.Get(start, "workspace"))
	original, err := runnerStartEvidence("claude", directory)
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return workflow.NativeHandle{}, err
	}
	selection := jsondoc.Get(source, "selection")
	continuation := claudeContinuation{
		Session: identity, Workspace: workspace,
		Model:          nativeSelectionString(jsondoc.Get(selection, "model")),
		Effort:         nativeSelectionString(jsondoc.Get(selection, "reasoning_effort")),
		PermissionMode: nativeSelectionString(jsondoc.Get(acknowledgement, "permissionMode")),
	}
	if identity != original || !claudeUUID.MatchString(identity) ||
		jsondoc.Get(source, "sessionId") != identity || continuation.Model == "" ||
		!claudeInitWorkspace(acknowledgement, workspace) {
		return workflow.NativeHandle{}, &blockedError{message: "CLAUDE_BINDING: continuation differs from the verified original session"}
	}
	body, err := json.Marshal(continuation)
	return workflow.NativeHandle{Provider: host.Claude, Payload: body}, err
}

func claudeInitWorkspace(acknowledgement any, workspace string) bool {
	actual := nativeSelectionString(jsondoc.Get(acknowledgement, "cwd"))
	return actual != "" && workspace != "" && vcs.SamePath(actual, workspace)
}

func claudeVerifyStart(request, acknowledgement any, identity string) error {
	if err := nativeInitAcknowledgement(request, acknowledgement, identity); err != nil {
		return err
	}
	if signedGrant(request).ControllerCommands() {
		if err := verifyTaskTools("CLAUDE", request, acknowledgement); err != nil {
			return err
		}
		for _, entry := range jsondoc.List(jsondoc.Get(acknowledgement, "tools")) {
			name := jsondoc.Text(entry)
			if _, owned := taskToolName(name); !owned && name != "AskUserQuestion" && name != "EndConversation" {
				return &blockedError{message: "CLAUDE_BINDING: the original controlled runner exposed an unexpected tool: " + name}
			}
		}
	}
	continuation, err := claudeContinuationBinding(request)
	if err != nil || continuation == nil {
		return err
	}
	if identity != continuation.Session || !claudeInitWorkspace(acknowledgement, continuation.Workspace) ||
		jsondoc.Get(acknowledgement, "model") != continuation.Model ||
		continuation.PermissionMode != "" && jsondoc.Get(acknowledgement, "permissionMode") != continuation.PermissionMode {
		return &blockedError{message: "CLAUDE_BINDING: resumed session configuration differs from the original"}
	}
	return nil
}

func claudeResumeInteraction(request any, continuation *claudeContinuation) func(*nativeClient, any) error {
	initialized := false
	return func(client *nativeClient, frame any) error {
		if !streamSubagent(frame) {
			switch jsondoc.Get(frame, "type") {
			case "system":
				if jsondoc.Get(frame, "subtype") == "init" {
					if err := claudeVerifyStart(request, frame, continuation.Session); err != nil {
						return err
					}
					initialized = true
				}
			case "control_request":
				if !initialized {
					return &blockedError{message: "CLAUDE_BINDING: permission request precedes the resumed session acknowledgement"}
				}
			case "result":
				if jsondoc.Get(frame, "is_error") == false {
					if !initialized {
						return &blockedError{message: "CLAUDE_BINDING: successful result lacks the resumed session acknowledgement"}
					}
					if err := claudeCheckResult(request, frame); err != nil {
						return err
					}
				}
			}
		}
		return claudeHoldPermission(client, frame)
	}
}

func claudeCheckResult(request, response any) error {
	continuation, err := claudeContinuationBinding(request)
	if err != nil {
		return err
	}
	if continuation != nil && !claudeMatchesResult(request, continuation, response) {
		return &blockedError{message: "CLAUDE_BINDING: native result does not acknowledge this continuation input"}
	}
	return claudeCheckFastMode(request, response)
}

func claudeMatchesResult(request any, continuation *claudeContinuation, frame any) bool {
	return !streamSubagent(frame) && jsondoc.Get(frame, "type") == "result" && jsondoc.Get(frame, "session_id") == continuation.Session &&
		jsondoc.Get(frame, "user_message_uuid") == claudeContinuationInputID(request)
}

func claudeCompletedLifecycle(_, terminal, event map[string]any) bool {
	input := nativeSelectionString(terminal["user_message_uuid"])
	return claudeUUID.MatchString(input) && event["type"] == "command_lifecycle" && event["state"] == "completed" &&
		event["command_uuid"] == input && jsondoc.ValuesEqual(event["session_id"], terminal["session_id"])
}

func claudeExecutionUsage(directory string, transcript []byte, read func(string) ([]byte, error)) (host.Usage, error) {
	body, err := read(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return host.Usage{}, err
	}
	request, err := jsondoc.Decode(body)
	if err != nil {
		return host.Usage{}, err
	}
	journal, err := decodeClaudeTurnJournal(request, transcript)
	if err != nil {
		return host.Usage{}, err
	}
	if journal.supported {
		var total host.Usage
		var measured bool
		for _, turn := range journal.turns {
			if turn.terminal == nil {
				continue
			}
			usage, err := claudeResultUsage(turn.terminal["usage"])
			if err != nil {
				return host.Usage{}, err
			}
			total.Add(usage)
			measured = true
		}
		if !measured {
			return host.Usage{}, fmt.Errorf("Claude has no original result usage")
		}
		return total, nil
	}
	continuation, err := claudeContinuationBinding(request)
	if err != nil {
		return host.Usage{}, err
	}
	if continuation == nil {
		descriptor, err := host.Lookup(host.Claude)
		if err != nil {
			return host.Usage{}, err
		}
		return descriptor.ReadUsage(bytes.NewReader(transcript))
	}
	// Print stream result.usage is turn-local. modelUsage includes restored
	// history, and assistant lines only carry the API's initial output count.
	var usage *host.Usage
	err = forEachEventLineReader(bytes.NewReader(transcript), func(line string) error {
		frame, err := jsondoc.Decode([]byte(line))
		if err != nil || !claudeMatchesResult(request, continuation, frame) {
			return err
		}
		if usage != nil {
			return fmt.Errorf("Claude returned repeated usage for this continuation input")
		}
		measured, err := claudeResultUsage(jsondoc.Get(frame, "usage"))
		if err != nil {
			return err
		}
		usage = &measured
		return nil
	})
	if err != nil {
		return host.Usage{}, err
	}
	if usage == nil {
		return host.Usage{}, fmt.Errorf("Claude continuation has no original turn usage")
	}
	return *usage, nil
}

func claudeResultUsage(frame any) (host.Usage, error) {
	if jsondoc.Get(frame, "input_tokens") == nil || jsondoc.Get(frame, "output_tokens") == nil {
		return host.Usage{}, fmt.Errorf("Claude has no complete original turn usage")
	}
	body, err := json.Marshal(frame)
	if err != nil {
		return host.Usage{}, err
	}
	var usage host.ClaudeUsage
	if err := json.Unmarshal(body, &usage); err != nil {
		return host.Usage{}, err
	}
	return usage.Value(), nil
}
