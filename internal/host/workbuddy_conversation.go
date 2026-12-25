package host

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
)

// WorkBuddySessionRecordPath finds an exact main session across native projects.
// Child session stores are outside this single-level search.
func WorkBuddySessionRecordPath(configRoot, identity string) (string, error) {
	if !filepath.IsAbs(configRoot) || identity == "" || filepath.Base(identity) != identity {
		return "", fmt.Errorf("WORKBUDDY_RECOVERY: native config root and exact session identity required")
	}
	entries, err := os.ReadDir(filepath.Join(configRoot, "projects"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	match := ""
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(configRoot, "projects", entry.Name(), identity+".jsonl")
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			if match != "" {
				return "", fmt.Errorf("WORKBUDDY_RECOVERY: native session identity is ambiguous across project stores")
			}
			match = path
		}
	}
	return match, nil
}

func workBuddyPresentationTool(name, arguments string) bool {
	if name == "DeferExecuteTool" {
		var args struct{ ToolName string }
		if json.Unmarshal([]byte(arguments), &args) != nil {
			return false
		}
		name = args.ToolName
	}
	tool, owned := FormalGatesTool(name)
	return owned && WorkflowPresentationTool(tool)
}

func workBuddyDisplayMatches(content json.RawMessage, matches func(string) bool) bool {
	var parts []struct{ Type, Text string }
	if json.Unmarshal(content, &parts) != nil {
		return false
	}
	var text strings.Builder
	for _, part := range parts {
		if part.Type == "output_text" {
			text.WriteString(part.Text)
		}
	}
	return matches(text.String())
}

type workBuddyDisplayItem struct {
	callID           string
	call             bool
	presentationTool bool
	message          *confirmationMessage
	requested        bool
}

func workBuddyTurnDisplay(turn string, items []workBuddyDisplayItem) string {
	pairWorkBuddyToolCalls(items)
	for _, result := range items {
		if !result.presentationTool || result.message == nil {
			continue
		}
		if id := result.message.pair(turn, result.requested); id != "" {
			return id
		}
	}
	return ""
}

// WorkBuddy pairs calls in transcript order. Each consecutive group
// replaces the queues for its own IDs. Every result uses one call, even
// when it has no publication.
func pairWorkBuddyToolCalls(items []workBuddyDisplayItem) {
	group := make(map[string][]bool)
	pending := make(map[string][]bool)
	for index, item := range slices.Backward(items) {
		if item.call {
			group[item.callID] = append(group[item.callID], item.presentationTool)
			continue
		}
		maps.Copy(pending, group)
		clear(group)
		if calls := pending[item.callID]; len(calls) > 0 {
			items[index].presentationTool = calls[0]
			pending[item.callID] = calls[1:]
		}
	}
}

func readWorkBuddyDisplayedMessage(call Call, root, marker string, matches func(string) bool) (string, error) {
	if call.Turn == "" || call.CallID == "" {
		return "", nil
	}
	path, err := WorkBuddySessionRecordPath(root, call.Session)
	if err != nil || path == "" {
		return "", err
	}
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	active := false
	var confirmed string
	turn := call.Turn
	var message *confirmationMessage
	var items []workBuddyDisplayItem
	err = scanTranscriptTail(file, info.Size(), func(line []byte, _ int64) bool {
		var row struct {
			ID, Type, Role, Status, SessionID, CallID, Name, Arguments string
			Content                                                    json.RawMessage
			Output                                                     json.RawMessage
			ProviderData                                               struct {
				ConversationRequestID, MessageID string
				Discard                          bool
				ToolResult                       struct {
					Error       string
					RawResponse struct {
						IsError bool `json:"is_error"`
					}
					MCPMeta struct{ StructuredContent *confirmationResult }
				}
			}
		}
		if json.Unmarshal(line, &row) != nil || row.SessionID == "" || row.ProviderData.ConversationRequestID == "" {
			return true
		}
		request := row.ProviderData.ConversationRequestID
		if row.Type == "message" && row.ProviderData.Discard {
			return true
		}
		if row.SessionID != call.Session {
			return false
		}
		if !active {
			if request != call.Turn || row.Type == "message" && row.Role == "user" {
				return false
			}
			active = row.Type == "function_call" && row.ProviderData.MessageID == call.CallID &&
				row.CallID != "" && workBuddyPresentationTool(row.Name, row.Arguments)
			return true
		}
		if turn != request {
			confirmed = workBuddyTurnDisplay(turn, items)
			if confirmed != "" {
				return false
			}
			turn, message = request, nil
			items = items[:0]
		}
		if row.Type == "message" && row.Role == "assistant" && row.Status == "completed" && row.ID != "" && workBuddyDisplayMatches(row.Content, matches) {
			message = &confirmationMessage{turn: request, id: row.ID}
		}
		if message == nil {
			return true
		}
		var item workBuddyDisplayItem
		switch row.Type {
		case "function_call":
			item.callID, item.call = row.CallID, true
			item.presentationTool = workBuddyPresentationTool(row.Name, row.Arguments)
		case "function_call_result", "function_call_output":
			item.callID = row.CallID
			result := row.ProviderData.ToolResult
			if row.CallID == "" || row.Status != "completed" || result.Error != "" || result.RawResponse.IsError {
				break
			}
			if published, requested := result.MCPMeta.StructuredContent.publishedConfirmation(row.Output, marker, nil); published {
				item.message, item.requested = message, requested
			}
		}
		items = append(items, item)
		return true
	})
	if confirmed == "" {
		confirmed = workBuddyTurnDisplay(turn, items)
	}
	return confirmed, err
}
