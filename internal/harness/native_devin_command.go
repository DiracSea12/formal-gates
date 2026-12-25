package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"time"

	"formal-gates/internal/atomicfile"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

const devinNativeCallField = "formal_gates_native_call"

func devinControllerToolCall(ctx context.Context, directory, tool string, _ json.RawMessage, raw json.RawMessage) (json.RawMessage, string, string, error) {
	value, err := decodeNativeJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	input := objectOrEmpty(value)
	call := nativeSelectionString(input[devinNativeCallField])
	if call == "" {
		return nil, "", "", &bindingError{message: "DEVIN_BINDING: controlled tool requires its original native call"}
	}
	identity, request, err := readACPRecoveryInputs(directory, "DEVIN")
	if err != nil {
		return nil, "", "", err
	}
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, "", "", err
	}
	session := nativeSelectionString(getOf(identity, "identity"))
	if session == "" || getOf(source, "sessionId") != session || !proofcodec.ValuesEqual(getOf(source, "workspace"), getOf(request, "workspace")) {
		return nil, "", "", &bindingError{message: "DEVIN_BINDING: controlled tool differs from the original session or workspace"}
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", "", err
		}
		turn, err := devinLiveCommandTurn(directory, session, taskToolPrefix+tool, call, input)
		if err != nil {
			return nil, "", "", err
		}
		if NativeJobStopped(directory) {
			return nil, "", "", &bindingError{message: "DEVIN_BINDING: the original prompt is no longer active"}
		}
		if turn != "" {
			delete(input, devinNativeCallField)
			arguments, err := proofcodec.CanonicalBody(input)
			return arguments, turn, call, err
		}
		// The original ACP tool frame and the MCP request arrive on separate pipes.
		select {
		case <-ctx.Done():
			return nil, "", "", ctx.Err()
		case <-time.After(nativeAnswerPollInterval):
		}
	}
}

func devinLiveCommandTurn(directory, session, tool, call string, input map[string]any) (string, error) {
	body, err := atomicfile.ReadFile(filepath.Join(directory, "native-events.jsonl"))
	if err != nil {
		return "", err
	}
	var prompt any
	matched := false
	err = forEachEventLineReader(bytes.NewReader(host.CompleteTranscriptPrefix(body)), func(line string) error {
		frame, err := decodeNativeJSON([]byte(line))
		if err != nil {
			return err
		}
		request := getOf(frame, "request")
		if getOf(request, "method") == "session/prompt" {
			id := getOf(request, "id")
			if prompt != nil || id == nil || getOf(getOf(request, "params"), "sessionId") != session {
				return &bindingError{message: "DEVIN_BINDING: controlled tool requires the single original session prompt"}
			}
			prompt = id
			return nil
		}
		if prompt == nil {
			return nil
		}
		method := getOf(frame, "method")
		if method == nil && proofcodec.ValuesEqual(getOf(frame, "id"), prompt) {
			return &bindingError{message: "DEVIN_BINDING: the original prompt is no longer active"}
		}
		if method != "session/update" {
			return nil
		}
		params := getOf(frame, "params")
		update := acpToolUpdate(params)
		if update["toolCallId"] != call || update["sessionUpdate"] != "tool_call" {
			return nil
		}
		meta := getOf(update, "_meta")
		if getOf(params, "sessionId") != session || getOf(meta, "cognition.ai/eventType") != "mcp_tool_call" ||
			getOf(meta, "cognition.ai/toolName") != tool || !proofcodec.ValuesEqual(update["rawInput"], input) {
			return &bindingError{message: "DEVIN_BINDING: controlled tool differs from its original ACP tool call or input"}
		}
		matched = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if prompt == nil {
		return "", &bindingError{message: "DEVIN_BINDING: the original session prompt has not been issued"}
	}
	if !matched {
		return "", nil
	}
	return nativeSerializeID(prompt), nil
}
