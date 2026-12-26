package mcp

import (
	"encoding/json"
	"errors"
	"strings"
)

// ToolResult is a result whose parts are chosen for their reader: the text
// a conversation reads, the data a program acts on, and client-owned metadata.
// Hosts show the data to the model, so only a result read by a program has any.
type ToolResult struct {
	Text     string
	Program  any
	Metadata map[string]any
}

// SemanticContractRejection marks a refused submission its worker may correct.
type SemanticContractRejection struct {
	RequirementRejected bool `json:"requirementRejected"`
}

type toolCallResult struct {
	id          json.RawMessage
	result      map[string]any
	err         error
	responseErr error
	recordErr   error
	afterReply  func(error, error)
}

func toolResult(value any, callErr error) (map[string]any, error) {
	reply, prepared := value.(ToolResult)
	if rejection, ok := value.(SemanticContractRejection); ok {
		reply.Program = rejection
	} else if !prepared && callErr == nil {
		body, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		reply.Text = string(body)
	}
	if callErr != nil {
		reply.Text = strings.TrimSpace(reply.Text + "\n\n" + callErr.Error())
	}
	result := map[string]any{"content": []any{map[string]any{"type": "text", "text": reply.Text}}, "isError": callErr != nil}
	if reply.Program != nil {
		body, err := json.Marshal(reply.Program)
		if err != nil {
			return nil, errors.Join(callErr, err)
		}
		result["structuredContent"] = json.RawMessage(body)
	}
	if reply.Metadata != nil {
		result["_meta"] = reply.Metadata
	}
	return result, nil
}
