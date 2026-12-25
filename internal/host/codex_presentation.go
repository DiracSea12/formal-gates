package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
)

func readCodexDisplayedMessage(call Call, home, marker string, matches func(string) bool) (string, error) {
	if home == "" || !codexThreadID.MatchString(call.Session) || call.Turn == "" {
		return "", nil
	}
	paths, err := codexActiveRolloutPaths(home, "rollout-*-"+call.Session+"*.jsonl")
	if err != nil {
		return "", err
	}
	var message string
	for _, path := range paths {
		ids := codexRolloutName.FindStringSubmatch(filepath.Base(path))
		if ids == nil || ids[1] != call.Session {
			continue
		}
		id, err := codexRolloutDisplayedMessage(path, call, marker, matches)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrInvocationPending) {
			continue
		}
		if err != nil {
			return "", err
		}
		if id != "" {
			if message != "" {
				return "", fmt.Errorf("Codex displayed message identifies multiple original rollouts")
			}
			message = id
		}
	}
	return message, nil
}

func codexRolloutDisplayedMessage(path string, call Call, marker string, matches func(string) bool) (string, error) {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	thread, _, err := scanCodexThreadIdentity(codexThreadScanner(file))
	if err != nil {
		return "", err
	}
	if thread.ID != call.Session || thread.ParentThreadID != "" ||
		(thread.source != "vscode" && thread.source != "cli") {
		return "", nil
	}
	stat, err := file.Stat()
	if err != nil {
		return "", err
	}
	var message confirmationMessage
	var confirmed string
	active := false
	err = scanTranscriptTail(file, stat.Size(), func(line []byte, _ int64) bool {
		var row struct {
			Type    string
			Payload struct {
				Type     string
				ThreadID string `json:"thread_id"`
				TurnID   string `json:"turn_id"`
				Item     struct {
					Type, ID, Server, Tool, Status, Phase, Delivery string
					Content                                         []struct{ Type, Text string }
					Arguments                                       json.RawMessage
					Result                                          json.RawMessage
				}
			}
		}
		if !decodeCodexRecord(line, &row) || row.Type != "event_msg" {
			return true
		}
		event, item := row.Payload, row.Payload.Item
		switch event.Type {
		case "task_started":
			if !active {
				active = event.TurnID == call.Turn
			}
			return active && confirmed == ""
		case "task_complete", "turn_aborted":
			return active
		case "item_completed":
			if event.ThreadID != call.Session || event.TurnID == "" || !active && event.TurnID != call.Turn || item.ID == "" || confirmed != "" {
				return true
			}
			switch item.Type {
			case "AgentMessage":
				if (message.id == "" || message.turn != event.TurnID) && item.Phase == "final_answer" && item.Delivery == "async" &&
					len(item.Content) == 1 && item.Content[0].Type == "Text" && matches(item.Content[0].Text) {
					message = confirmationMessage{turn: event.TurnID, id: item.ID}
				}
			case "McpToolCall":
				tool, owned := FormalGatesTool("mcp__" + item.Server + "__" + item.Tool)
				if message.id == "" || !owned || item.Status != "completed" {
					return true
				}
				published, requested := codexPublishedConfirmation(tool, item.Arguments, item.Result, marker)
				if published {
					confirmed = message.pair(event.TurnID, requested)
					return !active || confirmed == ""
				}
			}
		}
		return true
	})
	if !active {
		return "", err
	}
	return confirmed, err
}

func codexPublishedConfirmation(tool string, arguments, result json.RawMessage, marker string) (published, requested bool) {
	var output *struct {
		IsError           bool
		StructuredContent *confirmationResult
	}
	if json.Unmarshal(result, &output) != nil || output == nil || output.IsError {
		return false, false
	}
	var workerRun *string
	if tool == WorkerTool {
		var request struct {
			Operation, RunID string
			ObserveOnly      bool
		}
		if output.StructuredContent == nil || json.Unmarshal(arguments, &request) != nil || request.ObserveOnly ||
			request.Operation != "observe" && request.Operation != "operations" {
			return false, false
		}
		workerRun = &request.RunID
	} else if !WorkflowPresentationTool(tool) {
		return false, false
	}
	return output.StructuredContent.publishedConfirmation(result, marker, workerRun)
}
