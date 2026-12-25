package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

type workflowNativeResult struct {
	Payloads []string `json:"payloads"`
}

// workflowNativePayload is one reply as a host script reads it from its files.
type workflowNativePayload struct {
	Result json.RawMessage `json:"result"`
	Text   string          `json:"text,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// workflowNativeResponses owns what one MCP connection keeps for the host
// scripts beside it: reply files, which remain readable across run cleanup and
// retire when that connection closes, and the facts of the conversation's calls.
type workflowNativeResponses struct {
	mu        sync.Mutex
	directory string
	release   func()
	facts     map[string]any
}

const workflowResponseOwner = "owner.lock"

func openWorkflowResponses() (string, func(), error) {
	root, err := host.NativeResponseRoot()
	if err != nil {
		return "", nil, err
	}
	unlock, err := coordination.AcquirePathWaiting(filepath.Join(root, "connections.lock"), "native response connections")
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), host.NativeResponseConnection) {
			continue
		}
		directory := filepath.Join(root, entry.Name())
		owner := filepath.Join(directory, workflowResponseOwner)
		if _, err := os.Stat(owner); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", nil, err
		}
		release, err := coordination.AcquirePath(owner, "native response connection")
		var held *coordination.LockHeldError
		if errors.As(err, &held) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		// Creation, close and recovery share the namespace lock. The
		// kernel releases each connection's writer on process death.
		release()
		if err := os.RemoveAll(directory); err != nil {
			return "", nil, err
		}
	}
	directory, err := os.MkdirTemp(root, host.NativeResponseConnection)
	if err != nil {
		return "", nil, err
	}
	release, err := coordination.AcquirePath(filepath.Join(directory, workflowResponseOwner), "native response connection")
	if err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(directory))
	}
	return directory, release, nil
}

func (responses *workflowNativeResponses) close() error {
	responses.mu.Lock()
	defer responses.mu.Unlock()
	if responses.directory == "" {
		return nil
	}
	directory := responses.directory
	root := filepath.Dir(directory)
	unlock, err := coordination.AcquirePathWaiting(filepath.Join(root, "connections.lock"), "native response connections")
	responses.release()
	responses.directory, responses.release = "", nil
	if err != nil {
		return err
	}
	defer unlock()
	return os.RemoveAll(directory)
}

// workflowTypedReply gives a value without its own text to both readers.
func workflowTypedReply(value any, callErr error) (harness.MCPToolResult, error) {
	reply, typed := value.(harness.MCPToolResult)
	if typed || callErr != nil {
		return reply, callErr
	}
	body, err := json.Marshal(value)
	return harness.MCPToolResult{Text: string(body), Program: json.RawMessage(body)}, err
}

// present gives every reply to its reader. The conversation reads the text
// alone; a host script or host program reads the facts it acts on.
func (responses *workflowNativeResponses) present(reply harness.MCPToolResult, callErr error, request workflowProgramCall, caller host.Call) (any, error) {
	limit := 0
	if caller.Source.Session != "" && caller.Source.Agent == "" {
		if descriptor, err := host.Lookup(caller.Provider); err == nil && descriptor.CallSource != nil {
			limit = descriptor.CallSource.ResultChunkBytes
		}
	}
	if workflowHostCall(request.Tool, request.Arguments, caller) {
		if limit != 0 {
			return responses.save(reply, callErr, limit)
		}
		return reply, callErr
	}
	if callErr == nil && limit != 0 && caller.CallID != "" {
		responses.meet(caller.CallID, reply.Program)
	}
	reply.Program = nil
	return reply, callErr
}

// workflowHostCall reports a call made by a host script or a host program
// instead of a conversation's model.
func workflowHostCall(name string, raw json.RawMessage, caller host.Call) bool {
	if caller.Source.Transport != "" {
		return true
	}
	var input struct{ Operation string }
	return name == host.WorkerTool && json.Unmarshal(raw, &input) == nil && !harness.IsHostWorkerOperation(input.Operation)
}

// workflowAnsweredCall names the conversation's call whose facts a host script
// asks for after reading its answer.
func workflowAnsweredCall(name string, raw json.RawMessage) string {
	if name != host.WorkerTool {
		return ""
	}
	var input struct {
		Operation string
		Arguments struct{ Call string }
	}
	if json.Unmarshal(raw, &input) != nil || input.Operation != "operations" {
		return ""
	}
	return input.Arguments.Call
}

// meet hands the facts of one call from its reply to the script that asks for
// them. The second arrival takes what the first left. A script asks early about
// a call the host moved to the background: those facts are dropped, and the
// run's next operations carry its work.
func (responses *workflowNativeResponses) meet(call string, facts any) any {
	responses.mu.Lock()
	defer responses.mu.Unlock()
	if held, waiting := responses.facts[call]; waiting {
		delete(responses.facts, call)
		return held
	}
	if responses.facts == nil {
		responses.facts = map[string]any{}
	}
	responses.facts[call] = facts
	return nil
}

func (responses *workflowNativeResponses) save(reply harness.MCPToolResult, callErr error, limit int) (any, error) {
	payload := workflowNativePayload{Text: reply.Text}
	if callErr != nil {
		payload.Error = callErr.Error()
	}
	body, err := json.Marshal(reply.Program)
	if err == nil {
		payload.Result = body
		body, err = json.Marshal(payload)
	}
	if err != nil {
		return nil, errors.Join(callErr, err)
	}
	responses.mu.Lock()
	defer responses.mu.Unlock()
	if responses.directory == "" {
		responses.directory, responses.release, err = openWorkflowResponses()
		if err != nil {
			return nil, errors.Join(callErr, err)
		}
	}
	var reference workflowNativeResult
	for len(body) != 0 {
		size := min(len(body), limit)
		if size < len(body) {
			for !utf8.RuneStart(body[size]) {
				size--
			}
		}
		path := filepath.Join(responses.directory, strings.TrimPrefix(definition.Digest(body[:size]), "sha256:")+".json")
		_, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			err = atomicfile.Publish(path, body[:size], 0600, true)
		}
		if err != nil {
			return nil, errors.Join(callErr, err)
		}
		reference.Payloads = append(reference.Payloads, path)
		body = body[size:]
	}
	return reference, nil
}
