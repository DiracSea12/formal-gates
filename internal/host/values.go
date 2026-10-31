package host

import (
	"encoding/json"
	"fmt"
	"strings"
)

func ScalarString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case float64, bool:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
	return ""
}

// ConversationSession reads the current host session from tools/call metadata.
func ConversationSession(metadata json.RawMessage) (string, error) {
	var context struct {
		ThreadID string          `json:"thread_id"`
		Thread   string          `json:"threadId"`
		Codex    json.RawMessage `json:"x-codex-turn-metadata"`
		ZCode    *struct {
			Session string `json:"session_id"`
		} `json:"com.zcode/request-context"`
	}
	if len(metadata) != 0 {
		if err := json.Unmarshal(metadata, &context); err != nil {
			return "", err
		}
	}
	if context.ZCode != nil && context.ZCode.Session != "" {
		return context.ZCode.Session, nil
	}
	session := context.ThreadID
	if session == "" {
		session = context.Thread
	}
	if session == "" && len(context.Codex) != 0 {
		var encoded string
		if json.Unmarshal(context.Codex, &encoded) == nil {
			context.Codex = json.RawMessage(encoded)
		}
		var turn struct {
			ThreadID string `json:"thread_id"`
		}
		if err := json.Unmarshal(context.Codex, &turn); err != nil {
			return "", err
		}
		session = turn.ThreadID
	}
	return session, nil
}

// ConversationTurn reads the actual Codex tools/call turn, including the
// encoded metadata form supplied by native clients.
func ConversationTurn(metadata json.RawMessage) (string, error) {
	var context struct {
		Codex json.RawMessage `json:"x-codex-turn-metadata"`
	}
	if len(metadata) == 0 {
		return "", nil
	}
	if err := json.Unmarshal(metadata, &context); err != nil {
		return "", err
	}
	if len(context.Codex) == 0 {
		return "", nil
	}
	var encoded string
	if json.Unmarshal(context.Codex, &encoded) == nil {
		context.Codex = json.RawMessage(encoded)
	}
	var turn struct {
		ID string `json:"turn_id"`
	}
	if err := json.Unmarshal(context.Codex, &turn); err != nil {
		return "", err
	}
	return turn.ID, nil
}

// FormalGatesTool returns the formal-gates tool a host-qualified MCP tool
// name calls, whether the host loaded the service as a plugin or as a
// configured MCP server.
func FormalGatesTool(name string) (string, bool) {
	for _, prefix := range []string{"mcp__formal_gates__", "mcp__formal-gates__", "mcp__plugin_formal-gates_formal-gates__"} {
		if tool, found := strings.CutPrefix(name, prefix); found {
			return tool, true
		}
	}
	return "", false
}

// ManagedChildCall reports tools/call metadata from a native child its host
// manages: a Claude subagent names its session, agent and tool use, and a
// Codex child carries its calling conversation and turn.
func ManagedChildCall(session, agent string, metadata json.RawMessage) bool {
	var meta struct {
		ClaudeCall string          `json:"claudecode/toolUseId"`
		CallID     string          `json:"callId"`
		Codex      json.RawMessage `json:"x-codex-turn-metadata"`
	}
	if json.Unmarshal(metadata, &meta) != nil {
		return false
	}
	if session != "" && agent != "" && meta.ClaudeCall != "" {
		return true
	}
	if meta.CallID == "" || len(meta.Codex) == 0 {
		return false
	}
	codex, _ := json.Marshal(map[string]json.RawMessage{"x-codex-turn-metadata": meta.Codex})
	conversation, sessionErr := ConversationSession(codex)
	turn, turnErr := ConversationTurn(codex)
	return sessionErr == nil && turnErr == nil && conversation != "" && turn != ""
}
