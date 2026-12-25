package host

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestClaudeToolBlocksKeepRawFieldsAndIgnoreOtherContent(t *testing.T) {
	for _, content := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`[]`), json.RawMessage(`"ordinary user text"`), json.RawMessage(`[{"type":"text","text":"ordinary assistant text"},{"type":"thinking","thinking":"private reasoning"}]`)} {
		blocks, err := ClaudeToolBlocks(content)
		if err != nil || len(blocks) != 0 {
			t.Fatal("ordinary message content became a tool or protocol error", string(content), blocks, err)
		}
	}
	result := json.RawMessage(`{"type":"tool_result","tool_use_id":"raw-input","is_error":false}`)
	content := json.RawMessage(`[{"type":"tool_use","id":"raw-input","name":"Bash","input":{ "command" : "label raw" }},` + string(result) + `,{"type":"tool_use","id":"absent-input","name":"Bash"},{"type":"tool_use","id":"null-input","name":"Bash","input":null}]`)
	blocks, err := ClaudeToolBlocks(content)
	if err != nil || len(blocks) != 4 || string(blocks[0].Input) != `{ "command" : "label raw" }` || !bytes.Equal(blocks[1].Result, result) || blocks[1].Content != nil || blocks[2].Input != nil || string(blocks[3].Input) != "null" {
		t.Fatal("raw tool field bytes or missing/null values changed", blocks, err)
	}
}
