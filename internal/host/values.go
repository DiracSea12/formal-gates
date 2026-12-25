package host

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const confirmationPrefix = "confirmation:"

// ConfirmationMarker binds a displayed body to its original sources.
func ConfirmationMarker(sources []map[string]string, body string) string {
	payload, _ := json.Marshal([]any{sources, body})
	digest := sha256.Sum256(payload)
	return confirmationPrefix + base64.RawURLEncoding.EncodeToString(digest[:])
}

type confirmationResult struct {
	FeedbackDeliveries []struct{ ConfirmationMarker, ResumeRunID string }
}

// Text-only tool results carry the marker on a line of its own.
var confirmationLine = regexp.MustCompile(fmt.Sprintf(`(?:"|\\n)(%s[A-Za-z0-9_-]{%d})\\n`, confirmationPrefix, base64.RawURLEncoding.EncodedLen(sha256.Size)))

func (view *confirmationResult) publishedConfirmation(result json.RawMessage, marker string, workerRun *string) (published, requested bool) {
	if view == nil {
		lines := confirmationLine.FindAllSubmatch(result, -1)
		for _, line := range lines {
			if string(line[1]) == marker {
				return true, true
			}
		}
		return len(lines) != 0, false
	}
	for _, item := range view.FeedbackDeliveries {
		if item.ConfirmationMarker == "" {
			continue
		}
		if workerRun != nil && (item.ResumeRunID == "" || *workerRun != "" && item.ResumeRunID != *workerRun) {
			continue
		}
		published = true
		if item.ConfirmationMarker == marker {
			return true, true
		}
	}
	return published, false
}

type confirmationMessage struct{ turn, id string }

// In reverse transcript order the nearest publication in this turn owns
// the visible message, even when it was prepared for a different request.
func (message *confirmationMessage) pair(turn string, requested bool) string {
	if message.turn != turn {
		return ""
	}
	id := message.id
	message.id = ""
	if !requested {
		return ""
	}
	return id
}

func ScalarString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case float64, bool:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
	return ""
}

// WorkerTool is the one tool an issued child runs its duty through, on every
// host. A host reports it by this name, bare or qualified.
const WorkerTool = "worker"

// FormalGatesTool returns the formal-gates tool a host-qualified MCP tool
// name calls, whether the host loaded the service as a plugin or as a
// configured MCP server.
func FormalGatesTool(name string) (string, bool) {
	for _, prefix := range []string{"mcp__formal_gates__", "mcp__formal-gates__", "mcp__plugin_formal-gates_formal-gates__", "MCP:"} {
		if tool, found := strings.CutPrefix(name, prefix); found {
			return tool, true
		}
	}
	return "", false
}

// WorkflowPresentationTool identifies formal tools participating in the main-conversation presentation.
func WorkflowPresentationTool(name string) bool {
	switch name {
	case "drive", "select_intake", "confirm_control", "confirm_conversation", "configure_conversation":
		return true
	default:
		return false
	}
}
