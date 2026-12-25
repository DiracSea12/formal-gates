package worker

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"os"
	"path/filepath"

	"formal-gates/internal/engine/workflow"
)

// ToolCallsFile is an execution's original record of its worker tool calls.
const ToolCallsFile = "native-tool-calls.jsonl"

// ToolCall is one original record of ToolCallsFile with its request's method,
// tool name, worker operation and execution identity decoded; Params keeps the
// request's original parameters for the fields a reader decodes itself.
type ToolCall struct {
	Record    map[string]json.RawMessage
	Method    string
	Name      string
	Operation string
	Execution workflow.ExecutionRef
	Params    json.RawMessage
}

// ToolCalls yields, in order, the records of the directory's ToolCallsFile
// written from offset on; a missing file has none.
func ToolCalls(directory string, offset int64) iter.Seq2[ToolCall, error] {
	return func(yield func(ToolCall, error) bool) {
		file, err := os.Open(filepath.Join(directory, ToolCallsFile))
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil {
			yield(ToolCall{}, err)
			return
		}
		defer file.Close()
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			yield(ToolCall{}, err)
			return
		}
		scan := bufio.NewScanner(file)
		scan.Buffer(make([]byte, 4096), int(^uint(0)>>1))
		for scan.Scan() {
			call, err := decodeToolCall(scan.Bytes())
			if !yield(call, err) || err != nil {
				return
			}
		}
		if err := scan.Err(); err != nil {
			yield(ToolCall{}, err)
		}
	}
}

func decodeToolCall(line []byte) (ToolCall, error) {
	var call ToolCall
	if err := json.Unmarshal(line, &call.Record); err != nil {
		return ToolCall{}, err
	}
	var request struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(call.Record["request"], &request); err != nil {
		return ToolCall{}, err
	}
	var params struct {
		Name      string                `json:"name"`
		Operation string                `json:"operation"`
		Execution workflow.ExecutionRef `json:"execution"`
	}
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return ToolCall{}, err
	}
	call.Method, call.Params = request.Method, request.Params
	call.Name, call.Operation, call.Execution = params.Name, params.Operation, params.Execution
	return call, nil
}
