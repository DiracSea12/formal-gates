package host

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"formal-gates/internal/atomicfile"
)

// DSHToolNamespace identifies formal-gates registrations in both DSH
// session events and ACP tool calls, which carry bare tool names.
func DSHToolNamespace(name string) string {
	switch name {
	case WorkerTool, "workspace", "submit_semantics":
		return "formal-gates"
	}
	return ""
}

// DSH evidence is a native Session snapshot followed by original session/event
// envelopes. The in-process host adapter owns decompression and cold observation.
func (ref Invocation) observeDSH() (InvocationThread, InvocationTurn, error) {
	file, err := atomicfile.OpenRead(ref.Transcript)
	if os.IsNotExist(err) {
		return InvocationThread{}, InvocationTurn{}, fmt.Errorf("%w: %w", ErrInvocationPending, err)
	}
	if err != nil {
		return InvocationThread{}, InvocationTurn{}, err
	}
	defer file.Close()
	var header struct {
		Header struct {
			ID     string `json:"id"`
			Parent string `json:"parentSession"`
			Origin string `json:"origin"`
			Seeded bool   `json:"isSeeded"`
			Cwd    string `json:"cwd"`
		} `json:"header"`
		Inherited int `json:"inheritedEventCount"`
	}
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	started := scan.Scan()
	if err := scan.Err(); err != nil {
		return InvocationThread{}, InvocationTurn{}, err
	}
	if !started || json.Unmarshal(scan.Bytes(), &header) != nil || header.Header.ID != ref.Session || header.Header.Parent != ref.Parent || header.Header.Origin != "subagent" || header.Header.Seeded || header.Inherited != 0 {
		return InvocationThread{}, InvocationTurn{}, fmt.Errorf("DSH native child header differs from its original fresh parent binding")
	}
	thread := InvocationThread{ID: ref.Session, ParentThreadID: ref.Parent, SourceSubagent: true, Workspace: header.Header.Cwd}
	var current *InvocationTurn
	var config struct{ Model, ReasoningEffort string }
	approval, sandbox := "", ""
	descriptor := false
	hasWorkspaceRoot := false
	selected := -1
	usageLines := map[string]*bytes.Buffer{}
	nativeCalls := map[string][]InvocationToolCall{}
	var seq int64
	for scan.Scan() {
		var raw struct {
			Session string `json:"sessionId"`
			Event   struct {
				Seq  int64           `json:"seq"`
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			} `json:"event"`
		}
		if err := json.Unmarshal(scan.Bytes(), &raw); err != nil || raw.Session != ref.Session || raw.Event.Seq != seq {
			return thread, InvocationTurn{}, fmt.Errorf("DSH native event sequence or session differs")
		}
		seq++
		switch raw.Event.Type {
		case "workspace-root/change", "working-directory/change":
			// A workspace-root record supersedes all working-directory events.
			// Its top-level cwd is local, even when host.cwd selects a remote target.
			if raw.Event.Type == "workspace-root/change" {
				hasWorkspaceRoot = true
			} else if hasWorkspaceRoot {
				continue
			}
			var value struct {
				Cwd string `json:"cwd"`
			}
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			thread.Workspace = value.Cwd
		case "subagent/descriptor":
			var value struct {
				Version int
				Mode    string
			}
			if json.Unmarshal(raw.Event.Data, &value) != nil || descriptor || value.Version != 3 || value.Mode != "continuable" {
				return thread, InvocationTurn{}, fmt.Errorf("DSH child has no unique native continuable descriptor")
			}
			descriptor = true
		case "approval/policy":
			var value struct{ Policy string }
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			approval = value.Policy
			if current != nil {
				current.ApprovalPolicy = json.RawMessage(strconv.Quote(approval))
			}
		case "sandbox/mode":
			var value struct{ Mode string }
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			sandbox = value.Mode
			if current != nil {
				current.SandboxPolicy = json.RawMessage(strconv.Quote(sandbox))
			}
		case "request/header":
			var value struct {
				Header struct {
					Config struct {
						Provider string `json:"provider"`
						Model    string `json:"model"`
						Effort   string `json:"reasoningEffort"`
					} `json:"config"`
				} `json:"header"`
			}
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			model, _ := json.Marshal([]string{value.Header.Config.Provider, value.Header.Config.Model})
			config.Model, config.ReasoningEffort = string(model), value.Header.Config.Effort
			if current != nil {
				current.Model, current.Effort = config.Model, config.ReasoningEffort
			}
		case "turn/start":
			var value struct{ Turn int }
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			thread.Turns = append(thread.Turns, InvocationTurn{ID: strconv.Itoa(value.Turn), State: "running", Model: config.Model, Effort: config.ReasoningEffort, ApprovalPolicy: json.RawMessage(strconv.Quote(approval)), SandboxPolicy: json.RawMessage(strconv.Quote(sandbox))})
			current = &thread.Turns[len(thread.Turns)-1]
			usageLines[current.ID] = &bytes.Buffer{}
			if ref.Turn == "" || current.ID == ref.Turn {
				selected = len(thread.Turns) - 1
			}
		case "tool/call", "tool/result":
			var value struct {
				Turn      int
				CallID    string `json:"callId"`
				Name      string
				Arguments string
				Message   struct {
					ToolCallID string `json:"toolCallId"`
					Content    json.RawMessage
					IsError    *bool `json:"isError"`
				}
			}
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			turnID := strconv.Itoa(value.Turn)
			if _, known := usageLines[turnID]; !known {
				return thread, InvocationTurn{}, fmt.Errorf("DSH tool event has no original turn")
			}
			if raw.Event.Type == "tool/call" {
				if value.CallID == "" || value.Name == "" {
					return thread, InvocationTurn{}, fmt.Errorf("DSH tool call has no original identity or name")
				}
				call := InvocationToolCall{Type: "tool/call", CallID: value.CallID, Namespace: DSHToolNamespace(value.Name), Name: value.Name, Arguments: value.Arguments}
				nativeCalls[turnID] = append(nativeCalls[turnID], call)
			} else {
				for i := range nativeCalls[turnID] {
					call := &nativeCalls[turnID][i]
					if call.CallID != value.Message.ToolCallID {
						continue
					}
					output := map[string]any{"turn": value.Turn, "toolCallId": value.Message.ToolCallID}
					if len(value.Message.Content) != 0 {
						output["content"] = value.Message.Content
					}
					if value.Message.IsError != nil {
						output["isError"] = *value.Message.IsError
					}
					call.Output, err = json.Marshal(output)
					if err != nil {
						return thread, InvocationTurn{}, err
					}
				}
			}
		case "turn/end":
			var value struct {
				Turn   int
				Reason struct {
					Kind  string
					Error json.RawMessage
				}
			}
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			if current == nil || current.ID != strconv.Itoa(value.Turn) {
				return thread, InvocationTurn{}, fmt.Errorf("DSH terminal turn differs from its native start")
			}
			current.Reason = value.Reason.Kind
			switch value.Reason.Kind {
			case "completed", "aborted", "interrupted", "forked":
				current.State = value.Reason.Kind
			case "error", "blocked", "max-tokens":
				current.State = "failed"
				current.Failure = value.Reason.Error
			default:
				return thread, InvocationTurn{}, fmt.Errorf("DSH native terminal reason is unavailable: %s", value.Reason.Kind)
			}
			current = nil
		}
		if current != nil && (raw.Event.Type == "assistant/message" || raw.Event.Type == "assistant/attempt" || raw.Event.Type == "compaction/summary") {
			usageLines[current.ID].Write(append(append([]byte{}, scan.Bytes()...), '\n'))
		}
	}
	if err := scan.Err(); err != nil {
		return thread, InvocationTurn{}, err
	}
	if !descriptor {
		return thread, InvocationTurn{}, fmt.Errorf("DSH native child descriptor is unavailable")
	}
	if selected < 0 {
		return thread, InvocationTurn{}, ErrInvocationPending
	}
	turn := &thread.Turns[selected]
	thread.NativeCalls = nativeCalls[turn.ID]
	if turn.Model == "" {
		if turn.State == "running" {
			return thread, *turn, ErrInvocationPending
		}
		return thread, *turn, fmt.Errorf("DSH original terminal turn has no native model selection")
	}
	if ref.Turn != "" && ref.Turn != turn.ID {
		return thread, InvocationTurn{}, fmt.Errorf("DSH original native turn differs")
	}
	if lines := usageLines[turn.ID]; lines.Len() > 0 {
		if usage, err := parseDSHTranscript(bytes.NewReader(lines.Bytes())); err == nil {
			turn.Usage = usage
			turn.UsageAvailable = true
		}
	}
	return thread, *turn, nil
}
