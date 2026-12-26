package harness

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

// streamAdapter supplies platform differences to the shared print-mode lifecycle.
type streamAdapter struct {
	usageTranscript  func(string, map[string]any, string, []string) (string, error)
	prepareInput     func(*nativeClient, any, string, string, map[string]any) error
	hooks            func([]string) nativeHooks
	interaction      func(*nativeClient, any) error
	continueTurn     func(*nativeClient) (bool, error)
	readFrames       func(string, any, func(any) error) (string, error)
	checkResult      func(any, any) error
	checkMessage     func(any) error
	afterTerminal    func(initialization, terminal, event map[string]any) bool
	provider, prefix string
	capture          func() (map[string]any, error)
	probe            func(map[string]any, string, map[string]string) (map[string]any, error)
	selectionOptions func(map[string]any, string, string, map[string]string) (host.SelectionCatalogue, error)
	arguments        func(any, string, map[string]any, string, map[string]string, string) ([]string, string, error)
	selection        func(any, any) map[string]any
	checkSelection   func(any, map[string]any) error
}

func streamExecute(adapter streamAdapter, request any, directory string, probe bool, services ExecutionServices) (map[string]any, error) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, err
	}
	binding, err := nativeExecutionBinding(request, adapter.capture)
	if err != nil {
		return nil, err
	}
	launch := jsondoc.Object(jsondoc.Get(binding, "launch"))
	if executable, _ := jsondoc.Get(launch, "executable").(string); executable == "" {
		return nil, &bindingError{message: adapter.prefix + "_BINDING: missing executable"}
	}
	environment := nativeBindingEnvironment(binding)
	workspace, _ := jsondoc.Get(request, "workspace").(string)
	if probe {
		if jsondoc.Get(request, "selection_options") == true && adapter.selectionOptions != nil {
			catalogue, err := adapter.selectionOptions(launch, workspace, directory, environment)
			return map[string]any{"selection_options": catalogue, "model_calls": 0}, err
		}
		return adapter.probe(launch, workspace, environment)
	}
	prompt, ok := jsondoc.Get(request, "prompt").(string)
	if !ok {
		return nil, fmt.Errorf("prompt must be a string")
	}
	_, ok = jsondoc.Get(request, "read_only").(bool)
	if !ok {
		return nil, fmt.Errorf("read_only must be a boolean")
	}
	argv, nativeWorkspace, err := adapter.arguments(request, directory, launch, workspace, environment, prompt)
	if err != nil {
		return nil, err
	}
	hooks := nativeHooks{transportPrefix: adapter.prefix + "_NATIVE", closedMessage: "Native output closed"}
	if adapter.hooks != nil {
		hooks = adapter.hooks(argv)
	}
	client, err := newNativeClientWithEnv(hooks, argv, nativeWorkspace, directory, environment)
	if err != nil {
		return nil, err
	}
	defer client.close()
	// Interactive print protocols keep stdin available for original permission
	// replies until their root terminal result; text protocols end input now.
	selection := map[string]any{}
	if adapter.prepareInput != nil {
		if err := adapter.prepareInput(client, request, directory, prompt, selection); err != nil {
			return nil, err
		}
	}
	if adapter.interaction == nil {
		client.stdin.Close()
	}
	interaction := adapter.interaction
	if adapter.continueTurn != nil && interaction != nil {
		original := client.hooks.received
		client.hooks.received = func(event any) error {
			if original != nil {
				if err := original(event); err != nil {
					return err
				}
			}
			return adapter.interaction(client, event)
		}
		interaction = nil
	}
	identity := ""
	initialized := false
	nativeSource := map[string]any{"sessionId": identity, "workspace": workspace, "nativeWorkspace": nativeWorkspace, "selection": selection}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
		return nil, err
	}
	var streamErr error
	for {
		message, err := client.receive(nil)
		if err != nil {
			if !errors.Is(err, errNativeOutputClosed) {
				streamErr = err
			}
			break
		}
		if interaction != nil {
			if err := interaction(client, message); err != nil {
				return nil, err
			}
		}
		if adapter.checkMessage != nil {
			if err := adapter.checkMessage(message); err != nil {
				return nil, err
			}
		}
		if streamSubagent(message) {
			continue
		}
		if observed, _ := jsondoc.Get(message, "session_id").(string); observed != "" {
			changed := identity == ""
			if identity == "" {
				identity = observed
				nativeSource["sessionId"] = identity
			}
			if identity != observed {
				streamErr = &blockedError{message: adapter.prefix + "_BINDING: mixed native session identities"}
				break
			}
			if !initialized && jsondoc.ValuesEqual(jsondoc.Get(message, "type"), "system") && jsondoc.ValuesEqual(jsondoc.Get(message, "subtype"), "init") {
				initialized = true
				changed = true
			}
			fragment := adapter.selection(request, message)
			if len(fragment) != 0 {
				maps.Copy(selection, fragment)
				nativeSource["selection"] = selection
			}
			if changed || len(fragment) != 0 {
				if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
					return nil, err
				}
			}
			if changed {
				if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), map[string]any{
					"identity": identity, "workspace": workspace, "nativeWorkspace": nativeWorkspace, "selection": selection, "acknowledgement": message}); err != nil {
					return nil, err
				}

			}
		}
		if adapter.interaction != nil && jsondoc.Get(message, "type") == "result" {
			if adapter.continueTurn != nil {
				more, err := adapter.continueTurn(client)
				if err != nil {
					streamErr = err
					break
				}
				if more {
					continue
				}
			}
			client.stdin.Close()
		}
	}
	waitErr := client.close()
	process := map[string]any{"exit_code": client.cmd.ProcessState.ExitCode(), "error": ""}
	if waitErr != nil {
		process["error"] = waitErr.Error()
	}
	nativeSource["process"] = process
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), nativeSource); err != nil {
		return nil, err
	}
	if streamErr != nil {
		if identity == "" {
			return nil, &blockedError{message: streamErr.Error(), host: true}
		}
		return nil, streamErr
	}
	return nil, nil
}

// streamObserve only consumes this invocation's original native evidence.
// Reaching EOF is useful for draining the stream, never a completion proof.
func streamObserve(adapter streamAdapter, directory string, services ExecutionServices) (map[string]any, error) {
	source, _, err := streamSubmission(adapter, directory, services)
	return source, err
}

func streamSubmission(adapter streamAdapter, directory string, services ExecutionServices) (map[string]any, *nativeSubmission, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, nil, err
	}
	identity, _ := jsondoc.Get(source, "sessionId").(string)
	process := jsondoc.Get(source, "process")
	processFailed := !jsondoc.ValuesEqual(jsondoc.Get(process, "exit_code"), 0) || !jsondoc.ValuesEqual(jsondoc.Get(process, "error"), "")
	processFailure := adapter.prefix + "_PROCESS: native process did not exit successfully: " + jsondoc.Text(process)
	if identity == "" {
		if processFailed {
			return nil, nil, &blockedError{message: processFailure, host: true}
		}
		return nil, nil, &blockedError{message: adapter.prefix + "_BINDING: native session identity is missing", host: true}
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, nil, err
	}
	if !jsondoc.ValuesEqual(jsondoc.Get(source, "workspace"), jsondoc.Get(request, "workspace")) {
		return nil, nil, &blockedError{message: adapter.prefix + "_BINDING: workspace changed"}
	}
	var terminal map[string]any
	selection := map[string]any{}
	var initialization map[string]any
	assistantIDs := []string{}
	observe := func(value any) error {
		event, ok := value.(map[string]any)
		if !ok {
			return &blockedError{message: adapter.prefix + "_NATIVE: native message is not an object"}
		}
		if !streamSubagent(event) {
			if terminal != nil {
				if adapter.afterTerminal != nil && adapter.afterTerminal(initialization, terminal, event) {
					return nil
				}
				return &blockedError{message: adapter.prefix + "_RESULT: root message after terminal result"}
			}
			if session, _ := event["session_id"].(string); session != "" && session != identity {
				return &blockedError{message: adapter.prefix + "_BINDING: mixed native session identities"}
			}
			maps.Copy(selection, adapter.selection(request, event))
			if jsondoc.ValuesEqual(event["type"], "system") && jsondoc.ValuesEqual(event["subtype"], "init") {
				if !jsondoc.ValuesEqual(event["session_id"], identity) || !jsondoc.ValuesEqual(resolveNativePath(jsondoc.Text(event["cwd"])), resolveNativePath(jsondoc.Text(jsondoc.GetOr(source, "nativeWorkspace", jsondoc.Get(source, "workspace"))))) {
					return &blockedError{message: adapter.prefix + "_BINDING: native init does not match the session workspace"}
				}
				if initialization == nil {
					initialization = event
				}
			}
			if adapter.usageTranscript != nil && jsondoc.ValuesEqual(event["type"], "assistant") {
				assistantIDs = append(assistantIDs, jsondoc.Text(event["uuid"]))
			}
			if jsondoc.ValuesEqual(event["type"], "result") {
				if !jsondoc.ValuesEqual(event["session_id"], identity) {
					return &blockedError{message: adapter.prefix + "_BINDING: native result session differs"}
				}
				if !jsondoc.ValuesEqual(event["is_error"], false) {
					if malformed := nativeModelOutputFailure(adapter.prefix, event); malformed != nil {
						return malformed
					}
					return &blockedError{message: adapter.prefix + "_RESULT: native result failed: " + jsondoc.Text(event)}
				}
				terminal = event
			}
		}
		return nil
	}
	turn := ""
	if adapter.readFrames == nil {
		err = forEachNativeEvent(directory, observe)
	} else {
		turn, err = adapter.readFrames(directory, request, observe)
	}
	if err != nil {
		return nil, nil, err
	}
	if turn == "" && terminal != nil && adapter.checkResult != nil {
		if err := adapter.checkResult(request, terminal); err != nil {
			return nil, nil, err
		}
	}
	if processFailed {
		return nil, nil, &blockedError{message: processFailure}
	}
	if terminal == nil {
		return nil, nil, &blockedError{message: adapter.prefix + "_RESULT: native terminal result is missing"}
	}
	if err := adapter.checkSelection(request, selection); err != nil {
		return nil, nil, err
	}
	if !jsondoc.ValuesEqual(selection, jsondoc.Get(source, "selection")) {
		return nil, nil, &blockedError{message: adapter.prefix + "_BINDING: native selection differs from recorded identity"}
	}
	submission, err := writeSubmittedAnswer(directory, turn, services)
	if err != nil {
		return nil, nil, err
	}
	var usage any
	if terminal["usage"] != nil || terminal["modelUsage"] != nil {
		usage = nativePickParams(terminal, "usage", "modelUsage")
	}
	extra := map[string]any{"selection": selection, "native_result": terminal, "usage_evidence": usage, "transcript": filepath.Join(directory, "native-events.jsonl")}
	if adapter.usageTranscript != nil {
		path, err := adapter.usageTranscript(directory, jsondoc.Object(request), identity, assistantIDs)
		if err != nil {
			delete(extra, "transcript")
			extra["usage_evidence"] = map[string]any{"native": usage, "unavailableReason": err.Error()}
		} else {
			extra["transcript"] = path
		}
	}
	receipt, err := submission.evidenceSource(directory, adapter.provider, identity, extra, services)
	return receipt, submission, err
}

func streamContinueTurn(client *nativeClient, services ExecutionServices, terminalError error, released func() bool, resume func(string) error) (bool, error) {
	var failure *nativeTurnError
	if !errors.As(terminalError, &failure) {
		return false, terminalError
	}
	for !released() {
		if _, err := client.receive(nil); err != nil {
			return false, nativeTurnTransportFailure(failure.turnID, err)
		}
	}
	if err := client.awaitTurnContinuation(context.Background(), failure, services); err != nil {
		return false, err
	}
	err := nativeTurnTransportFailure(failure.turnID, resume(failure.Error()))
	return err == nil, err
}

func streamSemanticOmission(prefix, turnID string, initialization any) error {
	for _, server := range jsondoc.List(jsondoc.Get(initialization, "mcp_servers")) {
		if jsondoc.Get(server, "name") != taskToolServer {
			continue
		}
		status := nativeSelectionString(jsondoc.Get(server, "status"))
		if status == "" {
			break
		}
		if status == "connected" {
			tools, ok := jsondoc.Get(initialization, "tools").([]any)
			if !ok {
				break
			}
			if slices.Contains(tools, any(taskToolPrefix+nativeSemanticTool)) {
				return &nativeTurnError{turnID: turnID, err: ErrSemanticSubmissionMissing, failureClass: definition.FailureAgentRecoverable}
			}
		}
		return &nativeTurnError{turnID: turnID, failureClass: definition.FailureTransientEngine,
			err: &blockedError{message: prefix + "_MCP: original semantic tool is unavailable: " + jsondoc.Text(server), host: true}}
	}
	return ErrSemanticSubmissionMissing
}

// A subagent's messages are native evidence, but never the root session's
// identity or final answer. Claude identifies them with parent_tool_use_id.
func streamSubagent(event any) bool { return jsondoc.Get(event, "parent_tool_use_id") != nil }

func streamSelection(_ any, event any) map[string]any {
	if jsondoc.Get(event, "type") != "system" || jsondoc.Get(event, "subtype") != "init" {
		return nil
	}
	return map[string]any{"model": jsondoc.Get(event, "model"), "reasoning_effort": jsondoc.Get(event, "effort")}
}
