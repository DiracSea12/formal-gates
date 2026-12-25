package host

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"formal-gates/internal/atomicfile"
)

// ClaudeModelMatches follows Claude's native family aliases and resolved names.
func ClaudeModelMatches(requested, observed string) bool {
	if requested == "" || requested == observed {
		return observed != ""
	}
	requested = strings.TrimSuffix(requested, "[1m]")
	switch requested {
	case "sonnet", "opus", "haiku", "fable":
		return strings.HasPrefix(observed, "claude-"+requested+"-")
	}
	return false
}

type claudeRow struct {
	Type, UUID, ID, AgentID, SessionID, Cwd string
	IsSidechain                             bool
	IsAPIErrorMessage                       bool
	RequestRef                              string
	Params                                  struct {
		Model        string
		OutputConfig struct{ Effort string } `json:"output_config"`
	}
	Message struct {
		Model      string
		Content    json.RawMessage
		StopReason string `json:"stop_reason"`
		Usage      *ClaudeUsage
	}
}

// ClaudeUsage is the usage object Claude reports. Its input tokens exclude
// both cache reads and cache writes.
type ClaudeUsage struct {
	Model                    string
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

// Value converts the native fields to the shared categories.
func (usage ClaudeUsage) Value() Usage {
	return Usage{
		InputCacheHitTokens:  usage.CacheReadInputTokens,
		InputCacheMissTokens: usage.InputTokens + usage.CacheCreationInputTokens,
		OutputTokens:         usage.OutputTokens,
	}
}

// openClaudeRecords streams the complete records of a native Claude JSONL file.
func openClaudeRecords(path string) (*os.File, *bufio.Scanner, error) {
	file, err := atomicfile.OpenRead(path)
	if os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvocationPending, err)
	}
	if err != nil {
		return nil, nil, err
	}
	records := newTranscriptRecords(file, nil)
	records.Buffer(make([]byte, 4096), int(^uint(0)>>1))
	return file, records, nil
}

// scanClaudeRows visits each distinct row of a native Claude JSONL file. A
// malformed complete row keeps the file pending and a read failure is
// returned as-is, even after visit rejected an earlier row; otherwise the
// first rejection is returned and later rows are not visited.
func scanClaudeRows(path string, visit func(claudeRow) error) error {
	file, scan, err := openClaudeRecords(path)
	if err != nil {
		return err
	}
	defer file.Close()
	var rejected error
	seen := map[string]bool{}
	for scan.Scan() {
		var row claudeRow
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			return ErrInvocationPending
		}
		if row.UUID != "" {
			if seen[row.UUID] {
				continue
			}
			seen[row.UUID] = true
		}
		if rejected == nil {
			rejected = visit(row)
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	return rejected
}

func claudeTranscriptPath(home, parent string) (string, error) {
	pattern := filepath.Join(home, "projects", "*", parent+".jsonl")
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return "", err
	}
	if parent == "" || len(paths) != 1 {
		return "", ErrInvocationPending
	}
	return paths[0], nil
}

// ClaudeTranscript finds the native session file and verifies its row identity.
func ClaudeTranscript(home, parent string) (string, error) {
	path, err := claudeTranscriptPath(home, parent)
	if err != nil {
		return "", err
	}
	workspace := ""
	err = scanClaudeRows(path, func(row claudeRow) error {
		if row.Type != "user" && row.Type != "assistant" {
			return nil
		}
		if row.SessionID != parent || row.AgentID != "" || row.IsSidechain {
			return fmt.Errorf("Claude native conversation identity differs")
		}
		if row.Cwd != "" {
			workspace = row.Cwd
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if workspace == "" {
		return "", ErrInvocationPending
	}
	return path, nil
}

// ValidateClaudeRegistration binds persisted child identity to its original
// parent and issued type. Lifecycle and plugin name remain native registry facts.
func ValidateClaudeRegistration(home, parent, child, agentType string) (Invocation, error) {
	transcript, err := ClaudeTranscript(home, parent)
	if err != nil {
		return Invocation{}, err
	}
	path := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents", "agent-"+child+".jsonl")
	if _, err := claudeChildIdentity(path, parent, child, nil); err != nil {
		return Invocation{}, err
	}
	body, err := atomicfile.ReadFile(strings.TrimSuffix(path, ".jsonl") + ".meta.json")
	if os.IsNotExist(err) {
		return Invocation{}, ErrInvocationPending
	}
	if err != nil {
		return Invocation{}, err
	}
	var metadata struct {
		AgentType, ParentAgentID string
		PluginSteered            bool
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		return Invocation{}, err
	}
	if child == "" || agentType == "" || metadata.AgentType != agentType || metadata.ParentAgentID != "" || !metadata.PluginSteered {
		return Invocation{}, fmt.Errorf("Claude native child registration differs from its issued creation")
	}
	return Invocation{Provider: Claude, Parent: parent, Session: child, AgentType: agentType, Transcript: path}, nil
}

// claudeChildIdentity verifies that the conversational rows of a child
// transcript belong to the original child and returns its workspace. keep,
// when set, receives every row.
func claudeChildIdentity(path, parent, child string, keep func(claudeRow)) (string, error) {
	workspace, observed := "", false
	err := scanClaudeRows(path, func(row claudeRow) error {
		if keep != nil {
			keep(row)
		}
		if row.Type != "user" && row.Type != "assistant" && row.Type != "api-request" {
			return nil
		}
		if row.AgentID != child || row.SessionID != parent || row.Type != "api-request" && !row.IsSidechain {
			return fmt.Errorf("Claude native child identity differs")
		}
		observed = true
		if row.Cwd != "" {
			workspace = row.Cwd
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if !observed {
		return "", ErrInvocationPending
	}
	return workspace, nil
}

// ClaudeEvent is one original SDK event in the child event transcript.
type ClaudeEvent struct {
	Type  string `json:"type"`
	Event struct {
		AgentID, TurnID, UUID, Model, Effort, Reason string
		Index                                        int
		IsAborted                                    bool
		Message                                      struct {
			Type    string
			Content []struct{ Type, Text string }
		}
		Usage   *ClaudeUsage
		Refusal json.RawMessage
	} `json:"event"`
}

// DecodeClaudeEvent checks the event identity without requiring later registry files.
// An empty child binds the first event of a snapshot to its original child.
func DecodeClaudeEvent(body []byte, child string) (ClaudeEvent, error) {
	var event ClaudeEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return event, ErrInvocationPending
	}
	if event.Type == "" || event.Event.AgentID == "" || child != "" && event.Event.AgentID != child {
		return event, fmt.Errorf("Claude native event belongs to another child or has no identity")
	}
	return event, nil
}

func (ref Invocation) observeClaude() (InvocationThread, InvocationTurn, error) {
	thread := InvocationThread{ID: ref.Session, ParentThreadID: ref.Parent, SourceSubagent: true}
	if ref.Session == "" || ref.Transcript == "" {
		return thread, InvocationTurn{}, ErrInvocationPending
	}
	var rows []claudeRow
	workspace, err := claudeChildIdentity(ref.Transcript, ref.Parent, ref.Session, func(row claudeRow) { rows = append(rows, row) })
	thread.Workspace = workspace
	if err != nil {
		return thread, InvocationTurn{}, err
	}
	file, scan, err := openClaudeRecords(ref.UsageTranscript)
	if err != nil {
		return thread, InvocationTurn{}, err
	}
	defer file.Close()
	selected := -1
	var current *InvocationTurn
	for scan.Scan() {
		raw, err := DecodeClaudeEvent(scan.Bytes(), ref.Session)
		if err != nil {
			return thread, InvocationTurn{}, err
		}
		event := raw.Event
		switch raw.Type {
		case "turn.start", "turn.step":
			if event.TurnID == "" {
				return thread, InvocationTurn{}, fmt.Errorf("Claude native turn has no identity")
			}
			if current == nil || current.ID != event.TurnID {
				thread.Turns = append(thread.Turns, InvocationTurn{ID: event.TurnID, State: "running"})
				current = &thread.Turns[len(thread.Turns)-1]
				if ref.Turn == "" || event.TurnID == ref.Turn {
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
			if event.Usage != nil {
				current.UsageAvailable = true
				current.Usage = event.Usage.Value()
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
		return thread, *turn, fmt.Errorf("Claude original native turn differs")
	}
	response, terminal := false, false
	replies := claudeReplies{}
	requests := map[string]bool{}
	for _, row := range rows {
		if row.Type == "api-request" {
			if row.Params.Model != turn.Model || row.Params.OutputConfig.Effort != turn.Effort {
				return thread, *turn, fmt.Errorf("Claude request model/effort differs from its native turn")
			}
			requests[row.ID] = true
		}
		// The host writes each API error as an assistant row that no model
		// produced. A turn can recover from one, so only a turn that ended in
		// error reports it.
		if row.IsAPIErrorMessage {
			if turn.Reason == "error" {
				var blocks []struct{ Text json.RawMessage }
				if err := json.Unmarshal(row.Message.Content, &blocks); err != nil {
					return thread, *turn, err
				}
				for _, block := range blocks {
					turn.Failure = block.Text
				}
			}
			continue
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
				replies.record(row.RequestRef, *row.Message.Usage)
			}
		}
		blocks, err := ClaudeToolBlocks(row.Message.Content)
		if err != nil {
			continue
		}
		for _, block := range blocks {
			if row.Type == "assistant" && block.Type == "tool_use" {
				turn.Tools = append(turn.Tools, InvocationToolCall{Type: "tool_use", CallID: block.ID, Name: block.Name, Arguments: string(block.Input)})
				thread.NativeCalls = append(thread.NativeCalls, turn.Tools[len(turn.Tools)-1])
			}
			if row.Type == "user" && block.Type == "tool_result" {
				for i := range turn.Tools {
					if turn.Tools[i].CallID == block.ToolUseID {
						turn.Tools[i].Output = block.Content
						thread.NativeCalls[i].Output = block.Result
					}
				}
			}
		}
	}
	if turn.Model == "" || turn.State == "completed" && !terminal || turn.UsageAvailable && !response {
		return thread, *turn, ErrInvocationPending
	}
	if response {
		turn.Usage = replies.total()
	}
	return thread, *turn, nil
}

func verifyClaudeTool(reference json.RawMessage, callID, name string, arguments json.RawMessage) error {
	ref, err := readCanonicalInvocation(reference)
	if err != nil {
		return err
	}
	_, turn, err := ref.observeClaude()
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

func verifyClaudeController(call Call, home string) (bool, error) {
	if call.Parent != "" || call.Agent != "" {
		return false, nil
	}
	_, err := ClaudeTranscript(home, call.Session)
	return err == nil, err
}
