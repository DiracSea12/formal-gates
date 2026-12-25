package host

import (
	"bytes"
	"encoding/json"
)

type ClaudeToolBlock struct {
	Type, ID, Name string
	ToolUseID      string `json:"tool_use_id"`
	Input          json.RawMessage
	Content        json.RawMessage
	Result         json.RawMessage `json:"-"`
}

// ClaudeToolBlocks decodes only tool subjects. Result retains the complete
// original tool_result block; ordinary text and other message blocks are omitted.
func ClaudeToolBlocks(content json.RawMessage) ([]ClaudeToolBlock, error) {
	content = bytes.TrimSpace(content)
	if len(content) == 0 || content[0] != '[' {
		return nil, nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(content, &raw); err != nil {
		return nil, err
	}
	var blocks []ClaudeToolBlock
	for _, value := range raw {
		var block ClaudeToolBlock
		if err := json.Unmarshal(value, &block); err != nil {
			return nil, err
		}
		switch block.Type {
		case "tool_use":
		case "tool_result":
			block.Result = value
		default:
			continue
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}
