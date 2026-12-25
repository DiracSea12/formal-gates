package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"formal-gates/internal/atomicfile"
	proofcodec "formal-gates/internal/harness/proof"
)

const cursorHookCallField = "formalGatesHookCall"

var cursorHookCallID = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

type cursorToolHook struct {
	Input      any      `json:"tool_input"`
	Event      string   `json:"hook_event_name"`
	Tool       string   `json:"tool_name"`
	Server     string   `json:"mcp_server_name"`
	Cwd        string   `json:"cwd"`
	Session    string   `json:"session_id"`
	Workspaces []string `json:"workspace_roots"`
	CallID     string   `json:"tool_use_id"`
}

func cursorHookProofPath(root, call string) (string, error) {
	if !cursorTemporaryPluginRoot(root) || !cursorHookCallID.MatchString(call) {
		return "", &bindingError{message: "CURSOR_BINDING: command requires its original invocation and tool hook identity"}
	}
	return filepath.Join(root, "tool-"+call+".sha256"), nil
}

func (hook cursorToolHook) bindCommand(root, session, tool, workspace string, response map[string]any) error {
	if session == "" || hook.Session != session || !slices.ContainsFunc(hook.Workspaces, func(path string) bool {
		return resolveNativePath(path) == workspace
	}) {
		return &bindingError{message: "CURSOR_BINDING: tool hook differs from the original session or workspace"}
	}
	path, err := cursorHookProofPath(root, hook.CallID)
	if err != nil {
		return err
	}
	if hook.Event == "preToolUse" {
		if _, ok := hook.Input.(map[string]any); !ok {
			return &bindingError{message: "CURSOR_BINDING: original preToolUse input is missing"}
		}
		response["updated_input"] = map[string]any{cursorHookCallField: hook.CallID}
		return nil
	}
	arguments, call, err := cursorHookCommandArguments([]byte(textOf(hook.Input)))
	if err != nil || call != hook.CallID {
		return &bindingError{message: "CURSOR_BINDING: beforeMCPExecution differs from its original tool hook"}
	}
	digest, err := cursorHookCommandDigest(session, tool, arguments)
	if err != nil {
		return err
	}
	err = atomicfile.Publish(path, []byte(digest), 0600, true)
	if os.IsExist(err) {
		return verifyCursorHookCommand(path, digest)
	}
	return err
}

func cursorHookCommandArguments(raw []byte) (map[string]any, string, error) {
	value, err := decodeNativeJSON(raw)
	if err != nil {
		return nil, "", err
	}
	arguments := objectOrEmpty(value)
	call := nativeSelectionString(arguments[cursorHookCallField])
	delete(arguments, cursorHookCallField)
	return arguments, call, nil
}

func cursorHookCommandDigest(session, tool string, arguments map[string]any) (string, error) {
	return proofcodec.CanonicalDigest(map[string]any{"session": session, "tool": tool, "arguments": arguments})
}

func verifyCursorHookCommand(path, digest string) error {
	original, err := atomicfile.ReadFile(path)
	if os.IsNotExist(err) || err == nil && string(original) != digest {
		return &bindingError{message: "CURSOR_BINDING: command differs from its original beforeMCPExecution hook"}
	}
	return err
}

func cursorCommandToolCall(ctx context.Context, directory, tool string, _ json.RawMessage, raw json.RawMessage) (json.RawMessage, string, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", "", err
	}
	arguments, call, err := cursorHookCommandArguments(raw)
	if err != nil {
		return nil, "", "", err
	}
	root, session, err := cursorToolSource(directory)
	if err != nil {
		return nil, "", "", err
	}
	path, err := cursorHookProofPath(root, call)
	if err != nil {
		return nil, "", "", err
	}
	digest, err := cursorHookCommandDigest(session, tool, arguments)
	if err != nil {
		return nil, "", "", err
	}
	if err := verifyCursorHookCommand(path, digest); err != nil {
		return nil, "", "", err
	}
	// Cursor print's generation_id aliases the session. The invocation root and
	// original hook identify the command without a separate native turn.
	body, err := proofcodec.CanonicalBody(arguments)
	return body, "", call, err
}
