package host

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"formal-gates/internal/atomicfile"
)

// DSH evidence is a native Session snapshot followed by original session/event
// envelopes. The in-process host adapter owns decompression and cold observation.
func (ref Invocation) observeDSH() (InvocationThread, InvocationTurn, error) {
	body, err := atomicfile.ReadFile(ref.Transcript)
	if os.IsNotExist(err) {
		return InvocationThread{}, InvocationTurn{}, ErrInvocationPending
	}
	if err != nil {
		return InvocationThread{}, InvocationTurn{}, err
	}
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
	scan := bufio.NewScanner(bytes.NewReader(body))
	scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	if !scan.Scan() || json.Unmarshal(scan.Bytes(), &header) != nil || header.Header.ID != ref.Session || header.Header.Parent != ref.Parent || header.Header.Origin != "subagent" || header.Header.Seeded || header.Inherited != 0 {
		return InvocationThread{}, InvocationTurn{}, fmt.Errorf("DSH native child header differs from its original fresh parent binding")
	}
	thread := InvocationThread{ID: ref.Session, ParentThreadID: ref.Parent, SourceSubagent: true, Workspace: header.Header.Cwd}
	var current *InvocationTurn
	var config struct{ Model, ReasoningEffort string }
	approval, sandbox := "", ""
	descriptor := false
	selected := -1
	matched := false
	usageLines := map[string]*bytes.Buffer{}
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
		case "working-directory/change":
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
				current.ApprovalPolicy = approval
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
			thread.Turns = append(thread.Turns, InvocationTurn{ID: strconv.Itoa(value.Turn), State: "running", Model: config.Model, Effort: config.ReasoningEffort, ApprovalPolicy: approval, SandboxPolicy: json.RawMessage(strconv.Quote(sandbox))})
			current = &thread.Turns[len(thread.Turns)-1]
			usageLines[current.ID] = &bytes.Buffer{}
		case "user/message":
			var value struct{ Content []struct{ Type, Text string } }
			if err := json.Unmarshal(raw.Event.Data, &value); err != nil {
				return thread, InvocationTurn{}, err
			}
			if current != nil && len(value.Content) == 1 && value.Content[0].Type == "text" && fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(value.Content[0].Text))) == ref.InputDigest {
				if matched {
					return thread, InvocationTurn{}, fmt.Errorf("DSH original input was accepted more than once")
				}
				selected, matched = len(thread.Turns)-1, true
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
	if !matched {
		return thread, InvocationTurn{}, ErrInvocationPending
	}
	turn := &thread.Turns[selected]
	if turn.Model == "" {
		if turn.State == "running" {
			return thread, *turn, ErrInvocationPending
		}
		return thread, *turn, fmt.Errorf("DSH original terminal turn has no native model selection")
	}
	if ref.Turn != "" && ref.Turn != turn.ID {
		return thread, InvocationTurn{}, fmt.Errorf("DSH original input belongs to another turn")
	}
	if lines := usageLines[turn.ID]; lines.Len() > 0 {
		turn.Usage, err = parseDSHTranscript(bytes.NewReader(lines.Bytes()))
		if err != nil {
			return thread, InvocationTurn{}, err
		}
		turn.UsageAvailable = true
	}
	return thread, *turn, nil
}
