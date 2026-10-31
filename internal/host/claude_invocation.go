package host

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// ClaudeModelMatches follows Claude's native family aliases and resolved names.
func ClaudeModelMatches(requested, observed string) bool {
	if requested == "" || requested == observed {
		return observed != ""
	}
	switch requested {
	case "sonnet", "opus", "haiku", "fable":
		return strings.HasPrefix(observed, "claude-"+requested+"-")
	}
	return false
}

// ClaudeInput is the original user row emitted by native SendMessage delivery.
func ClaudeInput(prompt string, continued bool) string {
	if continued {
		return "The coordinator sent a message while you were working:\n" + prompt + "\n\nAddress this before completing your current task."
	}
	return prompt
}

type claudeRow struct {
	Type, UUID, ID, AgentID, SessionID, Cwd string
	IsSidechain                             bool
	RequestRef                              string
	Params                                  struct {
		Model        string
		OutputConfig struct{ Effort string } `json:"output_config"`
	}
	Message struct {
		Model      string
		Content    json.RawMessage
		StopReason string `json:"stop_reason"`
		Usage      *claudeUsage
	}
}

type claudeUsage struct {
	Model                string
	InputTokens          int64 `json:"input_tokens"`
	OutputTokens         int64 `json:"output_tokens"`
	CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
}

func (usage claudeUsage) value() Usage {
	return Usage{InputCacheMissTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, InputCacheHitTokens: usage.CacheReadInputTokens}
}

func claudeRows(path string) ([]claudeRow, error) {
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, ErrInvocationPending
	}
	if err != nil {
		return nil, err
	}
	var rows []claudeRow
	seen := map[string]bool{}
	scan := bufio.NewScanner(bytes.NewReader(body))
	scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	for scan.Scan() {
		var row claudeRow
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			return nil, ErrInvocationPending
		}
		if row.UUID != "" {
			if seen[row.UUID] {
				continue
			}
			seen[row.UUID] = true
		}
		rows = append(rows, row)
	}
	return rows, scan.Err()
}

// ClaudeTranscript finds the native session file and verifies its row identity.
func ClaudeTranscript(home, parent, agent string) (string, string, error) {
	pattern := filepath.Join(home, "projects", "*", parent+".jsonl")
	if agent != "" {
		pattern = filepath.Join(home, "projects", "*", parent, "subagents", "agent-"+agent+".jsonl")
	}
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return "", "", err
	}
	if parent == "" || len(paths) != 1 {
		return "", "", ErrInvocationPending
	}
	rows, err := claudeRows(paths[0])
	if err != nil {
		return "", "", err
	}
	workspace := ""
	for _, row := range rows {
		if row.Type != "user" && row.Type != "assistant" {
			continue
		}
		if row.SessionID != parent || row.AgentID != agent || row.IsSidechain != (agent != "") {
			return "", "", fmt.Errorf("Claude native conversation identity differs")
		}
		if row.Cwd != "" {
			workspace = row.Cwd
		}
	}
	if workspace == "" {
		return "", "", ErrInvocationPending
	}
	return paths[0], workspace, nil
}

type claudeEvent struct {
	Type  string `json:"type"`
	Event struct {
		AgentID, TurnID, UUID, Model, Effort, Reason string
		Index                                        int
		IsAborted                                    bool
		Message                                      struct {
			Type    string
			Content []struct{ Type, Text string }
		}
		Usage   *claudeUsage
		Refusal json.RawMessage
	} `json:"event"`
}

func (ref Invocation) observeClaude() (InvocationThread, InvocationTurn, error) {
	thread := InvocationThread{ID: ref.Session, ParentThreadID: ref.Parent, SourceSubagent: true}
	if ref.Session == "" || ref.Transcript == "" {
		return thread, InvocationTurn{}, ErrInvocationPending
	}
	rows, err := claudeRows(ref.Transcript)
	if err != nil {
		return thread, InvocationTurn{}, err
	}
	inputs := map[string]int{}
	selectedInput := ""
	for index, row := range rows {
		if row.Type != "user" && row.Type != "assistant" && row.Type != "api-request" {
			continue
		}
		if row.AgentID != ref.Session || row.SessionID != ref.Parent || row.Type != "api-request" && !row.IsSidechain {
			return thread, InvocationTurn{}, fmt.Errorf("Claude native child identity differs")
		}
		if row.Cwd != "" {
			thread.Workspace = row.Cwd
		}
		var text string
		if row.Type == "user" && json.Unmarshal(row.Message.Content, &text) == nil {
			inputs[row.UUID] = index
			if InputDigest(text) == ref.InputDigest {
				if selectedInput != "" {
					return thread, InvocationTurn{}, fmt.Errorf("Claude original input was accepted more than once")
				}
				selectedInput = row.UUID
			}
		}
	}
	if selectedInput == "" {
		return thread, InvocationTurn{}, ErrInvocationPending
	}
	body, err := os.ReadFile(ref.UsageTranscript)
	if os.IsNotExist(err) {
		return thread, InvocationTurn{}, ErrInvocationPending
	}
	if err != nil {
		return thread, InvocationTurn{}, err
	}
	scan := bufio.NewScanner(bytes.NewReader(body))
	scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	input := ""
	selected := -1
	var current *InvocationTurn
	for scan.Scan() {
		var raw claudeEvent
		if json.Unmarshal(scan.Bytes(), &raw) != nil {
			return thread, InvocationTurn{}, ErrInvocationPending
		}
		event := raw.Event
		if event.AgentID != ref.Session {
			return thread, InvocationTurn{}, fmt.Errorf("Claude native event belongs to another child")
		}
		switch raw.Type {
		case "session.append":
			index, found := inputs[event.UUID]
			if !found || event.Message.Type != "user" || len(event.Message.Content) != 1 || event.Message.Content[0].Type != "text" {
				return thread, InvocationTurn{}, fmt.Errorf("Claude input event has no original native row")
			}
			var text string
			_ = json.Unmarshal(rows[index].Message.Content, &text)
			if text != event.Message.Content[0].Text {
				return thread, InvocationTurn{}, fmt.Errorf("Claude original input differs from its append event")
			}
			input, current = event.UUID, nil
		case "turn.step":
			if input == "" || event.TurnID == "" {
				return thread, InvocationTurn{}, fmt.Errorf("Claude turn has no original input boundary")
			}
			if current == nil {
				thread.Turns = append(thread.Turns, InvocationTurn{ID: event.TurnID, State: "running"})
				current = &thread.Turns[len(thread.Turns)-1]
				if input == selectedInput {
					selected = len(thread.Turns) - 1
				}
			}
			if current.ID != event.TurnID || current.State != "running" {
				return thread, InvocationTurn{}, fmt.Errorf("Claude native turn boundary differs")
			}
			current.Model, current.Effort = event.Model, event.Effort
		case "turn.complete":
			if current == nil || current.ID != event.TurnID || current.State != "running" {
				return thread, InvocationTurn{}, fmt.Errorf("Claude terminal turn differs from its native steps")
			}
			current.Reason = event.Reason
			switch event.Reason {
			case "answer":
				current.State = "completed"
			case "aborted":
				current.State = "aborted"
			case "error", "refusal":
				current.State = "failed"
				current.Failure = event.Refusal
			default:
				return thread, InvocationTurn{}, fmt.Errorf("Claude native terminal reason is unavailable: %s", event.Reason)
			}
			if event.IsAborted != (event.Reason == "aborted") {
				return thread, InvocationTurn{}, fmt.Errorf("Claude native interruption facts differ")
			}
			if event.Usage != nil {
				current.UsageAvailable = true
				current.Usage = event.Usage.value()
				if event.Usage.Model != current.Model {
					return thread, InvocationTurn{}, fmt.Errorf("Claude terminal usage model differs")
				}
			}
		}
	}
	if err := scan.Err(); err != nil {
		return thread, InvocationTurn{}, err
	}
	if selected < 0 {
		return thread, InvocationTurn{}, ErrInvocationPending
	}
	turn := &thread.Turns[selected]
	if ref.Turn != "" && ref.Turn != turn.ID {
		return thread, *turn, fmt.Errorf("Claude original input belongs to another native turn")
	}
	response, terminal := false, false
	usage := Usage{}
	responseUsage := map[string]Usage{}
	requests := map[string]bool{}
	for index := inputs[selectedInput] + 1; index < len(rows); index++ {
		row := rows[index]
		if _, found := inputs[row.UUID]; found {
			break
		}
		if row.Type == "api-request" {
			if row.Params.Model != turn.Model || row.Params.OutputConfig.Effort != turn.Effort {
				return thread, *turn, fmt.Errorf("Claude request model/effort differs from its native turn")
			}
			requests[row.ID] = true
		}
		if row.Type == "assistant" {
			response = true
			terminal = row.Message.StopReason == "end_turn"
			if row.Message.Model != turn.Model {
				return thread, *turn, fmt.Errorf("Claude response model differs from its native turn")
			}
			if row.RequestRef == "" || !requests[row.RequestRef] {
				return thread, *turn, ErrInvocationPending
			}
			if row.Message.Usage != nil {
				value := row.Message.Usage.value()
				prior := responseUsage[row.RequestRef]
				responseUsage[row.RequestRef] = Usage{InputCacheMissTokens: max(prior.InputCacheMissTokens, value.InputCacheMissTokens), InputCacheHitTokens: max(prior.InputCacheHitTokens, value.InputCacheHitTokens), OutputTokens: max(prior.OutputTokens, value.OutputTokens)}
			}
		}
		var blocks []struct {
			Type, ID, Name string
			ToolUseID      string `json:"tool_use_id"`
			Input          json.RawMessage
			Content        json.RawMessage
		}
		if json.Unmarshal(row.Message.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if row.Type == "assistant" && block.Type == "tool_use" {
				turn.Tools = append(turn.Tools, InvocationToolCall{Type: "tool_use", CallID: block.ID, Name: block.Name, Arguments: string(block.Input)})
			}
			if row.Type == "user" && block.Type == "tool_result" {
				for i := range turn.Tools {
					if turn.Tools[i].CallID == block.ToolUseID {
						turn.Tools[i].Output = block.Content
					}
				}
			}
		}
	}
	if turn.Model == "" || turn.State == "completed" && !terminal || turn.UsageAvailable && !response {
		return thread, *turn, ErrInvocationPending
	}
	for _, value := range responseUsage {
		usage.InputCacheMissTokens += value.InputCacheMissTokens
		usage.InputCacheHitTokens += value.InputCacheHitTokens
		usage.OutputTokens += value.OutputTokens
	}
	if turn.UsageAvailable && turn.Usage != usage {
		return thread, *turn, fmt.Errorf("Claude terminal usage differs from its original responses")
	}
	return thread, *turn, nil
}

// FindClaudeInvocation recovers only a unique native child with the issued input.
func FindClaudeInvocation(home string, ref Invocation) (Invocation, error) {
	paths, err := filepath.Glob(filepath.Join(home, "projects", "*", ref.Parent, "subagents", "agent-*.jsonl"))
	if err != nil {
		return ref, err
	}
	var matches []Invocation
	for _, path := range paths {
		rows, err := claudeRows(path)
		if err != nil {
			continue
		}
		for _, row := range rows {
			var text string
			if row.Type != "user" || json.Unmarshal(row.Message.Content, &text) != nil || InputDigest(text) != ref.InputDigest {
				continue
			}
			candidate := ref
			candidate.Session, candidate.Transcript = row.AgentID, path
			matches = append(matches, candidate)
		}
	}
	if len(matches) != 1 || ref.Session != "" && ref.Session != matches[0].Session {
		return ref, ErrInvocationPending
	}
	_, turn, err := matches[0].Observe()
	if err != nil {
		return ref, err
	}
	matches[0].Turn = turn.ID
	return matches[0], nil
}

// VerifyClaudeTool ties the original MCP metadata to the actual assistant call.
func VerifyClaudeTool(ref Invocation, callID, name string, arguments json.RawMessage) error {
	_, turn, err := ref.Observe()
	if err != nil {
		return err
	}
	var expected map[string]any
	if err := json.Unmarshal(arguments, &expected); err != nil {
		return err
	}
	delete(expected, "source")
	for _, tool := range turn.Tools {
		if called, ok := FormalGatesTool(tool.Name); tool.CallID != callID || !ok || called != name {
			continue
		}
		var actual map[string]any
		if json.Unmarshal([]byte(tool.Arguments), &actual) != nil {
			break
		}
		delete(actual, "source")
		if reflect.DeepEqual(actual, expected) {
			return nil
		}
		return fmt.Errorf("Claude native tool arguments differ from the MCP call")
	}
	return ErrInvocationPending
}

// ClaudeStopObserved reports whether the calling conversation's TaskStop for
// the child ref, issued for one action and payload, is recorded as stopping it.
func ClaudeStopObserved(ref Invocation, actionID, payloadDigest string) (bool, error) {
	body, err := os.ReadFile(ref.UsageTranscript)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range bytes.Split(body, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var entry struct {
			Type  string
			Event struct {
				AgentID, TurnID, ActionID, PayloadDigest string
				Source                                   struct{ Session, Agent string }
				Input                                    struct {
					Tool   string
					TaskID string `json:"task_id"`
				}
				Result struct {
					Deny    string
					IsError bool
					Result  struct {
						TaskID   string `json:"task_id"`
						TaskType string `json:"task_type"`
					}
				}
			}
		}
		if json.Unmarshal(line, &entry) != nil {
			return false, ErrInvocationPending
		}
		event := entry.Event
		if entry.Type != "tool.call" || event.AgentID != ref.Session || event.TurnID != ref.Turn {
			continue
		}
		if event.Source.Session != ref.Parent || event.Source.Agent != "" || event.ActionID != actionID || event.PayloadDigest != payloadDigest {
			continue
		}
		if event.Input.Tool != "TaskStop" || event.Input.TaskID != ref.Session {
			continue
		}
		if event.Result.Deny == "" && !event.Result.IsError && event.Result.Result.TaskID == ref.Session && event.Result.Result.TaskType == "local_agent" {
			return true, nil
		}
	}
	return false, nil
}
