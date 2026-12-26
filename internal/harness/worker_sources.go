package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"

	"formal-gates/internal/engine/worker"
)

// workerSourceRecords reads original evidence without constructing semantic
// tools or acquiring another execution window inside a context read.
func workerSourceRecords(source workflow.WorkerSourceRef, section string, record int, public bool) (any, error) {
	body, err := atomicfile.ReadFile(filepath.Join(source.Directory, "native-request.json"))
	if err != nil {
		return nil, err
	}
	if definition.Digest(body) != source.RequestDigest {
		return nil, fmt.Errorf("source request differs from its registered execution")
	}
	var request struct {
		Provider string `json:"provider"`
		Engine   struct {
			Execution workflow.ExecutionRef `json:"execution"`
		} `json:"engine"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	if request.Engine.Execution != source.Execution || source.Reference.Provider == "" {
		return nil, fmt.Errorf("source request has a different issued execution")
	}
	if !source.ToolCalls {
		if section == "nativeCalls" {
			return nil, fmt.Errorf("this duty may not read source native calls")
		}
		if section == "toolCalls" {
			return nil, fmt.Errorf("this duty may not read source tool calls")
		}
	}
	services := ExecutionServices{Reference: func(directory string) (workflow.NativeHandle, error) {
		if resolveNativePath(directory) != resolveNativePath(source.Directory) {
			return workflow.NativeHandle{}, fmt.Errorf("source reference belongs to another execution")
		}
		return source.Reference, nil
	}}
	var thread host.InvocationThread
	var turn host.InvocationTurn
	if isHostExecution(source.Directory, services) {
		var observed hostWorkerRead
		if saved, readErr := readJSONFile(filepath.Join(source.Directory, "source.json")); readErr == nil {
			observed, err = hostWorkerSource(request.Provider, source.Directory, jsondoc.Object(saved), services)
		} else if os.IsNotExist(readErr) {
			observed, err = readHostWorker(source.Directory, services)
		} else {
			err = readErr
		}
		thread, turn = observed.thread, observed.turn
	} else {
		var identity string
		identity, err = NativeStartEvidence(request.Provider, source.Directory, services)
		if err == nil {
			if saved, readErr := readJSONFile(filepath.Join(source.Directory, "source.json")); readErr == nil {
				if jsondoc.Get(saved, "provider") != request.Provider || jsondoc.Text(jsondoc.Get(saved, "identity")) != identity {
					err = fmt.Errorf("source identity differs from its original native start")
				} else if jsondoc.Get(saved, "source") == "managed" {
					files := jsondoc.Object(jsondoc.Get(saved, "files"))
					err = verifyNativeSourceProofs(source.Directory, files)
					for _, name := range []string{"native-request.json", worker.ToolCallsFile, nativeToolContextFile} {
						if files[name] == nil {
							err = fmt.Errorf("managed source original %s proof is missing", name)
						}
					}
				} else {
					_, err = verifyNativeSourceFiles(source.Directory, saved, request.Provider)
				}
			} else if !os.IsNotExist(readErr) {
				err = readErr
			}
			if err == nil && section == "nativeCalls" && source.ToolCalls {
				var implementation nativeImplementation
				implementation, err = nativeImplementationFor(request.Provider)
				if err == nil {
					thread.NativeCalls, err = implementation.toolCalls(source.Directory, identity)
				}
			}
		}
	}
	if err != nil {
		if record == 0 && errors.Is(err, os.ErrNotExist) {
			return map[string]any{"unavailable": fmt.Sprintf("Original evidence for execution %s at %s is unavailable: %v", source.Execution.ExecutionID, source.Directory, err)}, nil
		}
		return nil, err
	}
	if section == "nativeCalls" {
		return workerPublicRecords(thread.NativeCalls, record)
	}
	if section == "toolCalls" {
		if !public {
			return workerManagedRecords(source, record, false)
		}
		return workerPublicRecords(turn.Tools, record)
	}
	if !isHostExecution(source.Directory, services) {
		return workerNativeInputs(source.Directory, request.Provider, record)
	}
	return workerManagedRecords(source, record, true)
}

func workerPublicRecords(calls []host.InvocationToolCall, record int) (any, error) {
	visible := func(call host.InvocationToolCall) bool {
		return !call.Private && !privatePublicCall(call)
	}
	if record > 0 {
		if record > len(calls) || !visible(calls[record-1]) {
			return nil, fmt.Errorf("select an original public tool record")
		}
		return calls[record-1], nil
	}
	index := []any{}
	for i, call := range calls {
		if visible(call) {
			index = append(index, map[string]any{"record": i + 1, "type": call.Type, "callId": call.CallID, "itemId": call.ItemID, "namespace": call.Namespace, "name": call.Name})
		}
	}
	return map[string]any{"records": index}, nil
}

func workerManagedRecords(source workflow.WorkerSourceRef, selected int, inputs bool) (any, error) {
	index := []any{}
	ordinal := 0
	for call, err := range worker.ToolCalls(source.Directory, 0) {
		if err != nil {
			return nil, err
		}
		ordinal++
		isInput := call.Method == "workflow/worker" && call.Operation == hostWorkerInputOperation
		if inputs != isInput {
			continue
		}
		if call.Method == "workflow/worker" && call.Execution != source.Execution {
			return nil, fmt.Errorf("input receipt belongs to another original execution")
		}
		if !inputs && managedContextCall(call) {
			continue
		}
		if ordinal == selected {
			return call.Record, nil
		}
		var result struct {
			IsError bool      `json:"isError"`
			Form    *mcp.Form `json:"form"`
		}
		if err := json.Unmarshal(call.Record["result"], &result); err != nil {
			return nil, err
		}
		entry := map[string]any{"record": ordinal, "method": call.Method, "operation": call.Operation, "isError": result.IsError}
		if call.Method == "tools/call" {
			entry["name"] = call.Name
		}
		if result.Form != nil {
			entry["requestId"], entry["action"], entry["hostAction"] = result.Form.RequestID, result.Form.Action, result.Form.HostAction
		}
		index = append(index, entry)
	}
	if selected > 0 {
		return nil, fmt.Errorf("select an original input receipt record")
	}
	return map[string]any{"records": index}, nil
}

func sourceContextSection(section string) bool {
	return section == "inputs" || section == "toolCalls" || section == "nativeCalls"
}

func workerNativeInputs(directory, provider string, selected int) (any, error) {
	records, err := readNativePendings(directory)
	if err != nil {
		return nil, err
	}
	implementation, err := nativeImplementationFor(provider)
	if err != nil {
		return nil, err
	}
	index := []any{}
	for ordinal, raw := range records {
		original := jsondoc.Object(raw)
		projection := implementation.projectInteraction(original)
		if projection.permission {
			continue
		}
		if selected != ordinal+1 {
			index = append(index, map[string]any{"record": ordinal + 1, "requestId": original["request_id"], "method": original["method"], "status": original["status"]})
			continue
		}
		value := map[string]any{"request": original}
		answer, err := readNativeConsumedAnswer(directory, original)
		if err == nil {
			digest, err := nativeAnswerDigest(answer)
			if err != nil {
				return nil, err
			}
			value["answer"] = answer
			if err := nativeAnswerSendFailure(directory, original, digest); err != nil {
				value["deliveryError"] = err.Error()
			}
			return value, nil
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		if original["status"] == "delivered" {
			value["unavailable"] = "The native sender recorded delivery, but its original answer payload is unavailable."
		}
		return value, nil
	}
	if selected > 0 {
		return nil, fmt.Errorf("select an original native question record")
	}
	return map[string]any{"records": index}, nil
}

// managedContextCall reports a recorded call whose content stays private to the
// worker. It reads the record's decoded method, tool name and operation, and
// decodes the original parameters only when they decide.
func managedContextCall(call worker.ToolCall) bool {
	if call.Method != "workflow/worker" && call.Name == nativeSemanticTool {
		return true
	}
	if call.Method == "workflow/worker" && call.Operation != "workspace" {
		return privateWorkerOperation(call.Operation, nil)
	}
	var params struct {
		Tool      any `json:"tool"`
		Arguments any `json:"arguments"`
		Input     any `json:"input"`
	}
	if json.Unmarshal(call.Params, &params) != nil {
		return false
	}
	if call.Method == "workflow/worker" {
		return privateWorkerOperation(call.Operation, params.Arguments)
	}
	if params.Tool == nativeSemanticTool {
		return true
	}
	if params.Arguments == nil {
		params.Arguments = params.Input
	}
	return privateWorkerOperation("workspace", params.Arguments)
}

func privateWorkerOperation(operation string, arguments any) bool {
	switch operation {
	case hostWorkerSubmitOperation:
		return true
	case "workspace":
		switch jsondoc.Get(arguments, "action") {
		case "context", "message", "payload", "requirement":
			return true
		}
	}
	return false
}

func privatePublicCall(call host.InvocationToolCall) bool {
	name := call.Name
	if call.Namespace != "formal-gates" {
		var recognized bool
		name, recognized = host.FormalGatesTool(name)
		if !recognized {
			return false
		}
	}
	if name == nativeSemanticTool {
		return true
	}
	arguments, err := jsondoc.Decode([]byte(call.Arguments))
	if err != nil {
		return false
	}
	if name == host.WorkerTool {
		return privateWorkerOperation(jsondoc.Text(jsondoc.Get(arguments, "operation")), jsondoc.Get(arguments, "arguments"))
	}
	if name == nativeWorkspaceTool {
		return privateWorkerOperation("workspace", arguments)
	}
	return false
}
