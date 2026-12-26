package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/installation/registry"
	"formal-gates/internal/mcp"
)

// The native parent and its children share a tool declaration. The first prompt
// of each child carries the tools and schemas of its own duty.
func codexWorkerDeclaration() map[string]any {
	return map[string]any{
		"type":        "function",
		"name":        host.WorkerTool,
		"description": "For the assigned child only. Its first prompt lists the tools. Pass a listed tool name as operation and the input object of that tool as arguments.",
		"inputSchema": map[string]any{
			"type": "object", "required": []string{"operation", "arguments"}, "additionalProperties": false,
			"properties": map[string]any{
				"operation": map[string]any{"type": "string", "enum": []string{nativeWorkspaceTool, hostWorkerSubmitOperation, hostWorkerInputOperation, nativeCommandTool}},
				"arguments": map[string]any{"type": "object", "additionalProperties": true},
			},
		},
	}
}

func (p *codexParent) workerReply(caller host.Call, request map[string]any) *nativeReply {
	services := p.services
	if services.ResolveWorker == nil {
		return codexToolResult(false, "Codex worker has no issued operation")
	}
	resolve := func() (workflow.ExecutionOperation, error) {
		return services.ResolveWorker(p.ctx, p.root, p.runID, caller)
	}
	operation, err := resolve()
	if err != nil {
		return codexToolResult(false, err.Error())
	}
	caller.Workspace = operation.Workspace
	read, err := OpenHostWorker(operation, caller)
	if err != nil {
		return codexToolResult(false, err.Error())
	}
	ctx := p.registerWorker(caller.Session)
	if err := context.Cause(ctx); err != nil {
		return codexToolResult(false, err.Error())
	}
	raw, err := json.Marshal(request)
	if err == nil {
		_, err = DeclaredArguments(raw, codexWorkerDeclaration()["inputSchema"].(map[string]any))
	}
	if err != nil {
		return codexToolResult(false, err.Error())
	}
	name, _ := request["operation"].(string)
	arguments, ok := request["arguments"].(map[string]any)
	if !ok || name == "" {
		return codexToolResult(false, "worker requires operation and its arguments object")
	}
	raw, err = json.Marshal(arguments)
	if err != nil {
		return codexToolResult(false, err.Error())
	}
	var value any
	invocation := &mcp.ToolCall{ConnectionDone: ctx.Done()}
	switch name {
	case hostWorkerInputOperation:
		value, err = read.InvokeInput(context.WithValue(ctx, mcp.ToolCallKey{}, invocation), raw, resolve, services)
	default:
		value, err = read.InvokeTool(ctx, name, raw, services)
	}
	var content []byte
	if err == nil {
		content, err = json.Marshal(value)
	}
	if err != nil {
		content = []byte(err.Error())
	}
	reply := codexToolResult(err == nil, string(content))
	if invocation.AfterReply != nil {
		reply.afterWrite = func(writeErr error) { invocation.AfterReply(err, writeErr) }
	}
	return reply
}

func codexChildObservation(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, ref host.Invocation, sampled *hostWorkerRead, raw []byte) (workflow.ExecutionObservation, error) {
	message := fact
	var thread host.CodexThread
	var err error
	if ref.Session == "" {
		var home string
		home, err = host.CodexCreationHome(operation.Request)
		if err != nil {
			return fact, err
		}
		thread, err = host.FindCodexChildThread(home, operation.Parent, operation.Locator)
	} else {
		thread, err = host.ReadCodexThread(ref.Transcript)
	}
	if err != nil {
		return fact, err
	}
	registered, err := thread.Registration(operation.Parent, operation.Locator)
	if err != nil {
		return fact, fmt.Errorf("Codex original creation binding: %w", err)
	}
	if ref.Session == "" {
		ref = registered
	} else if registered.Session != ref.Session || ref.AgentPath != "" && registered.AgentPath != ref.AgentPath {
		return fact, fmt.Errorf("Codex original creation binding differs from the supplied child identity")
	}
	fact = executionFact(operation, "", "", nil)
	if operation.Reference.Provider == "" {
		fact.Reference.Provider = operation.Provider
		fact.Reference.Payload, _ = json.Marshal(registered)
	}
	if operation.Kind == workflow.ExecutionSend || operation.Kind == workflow.ExecutionStop {
		return codexDelivery(operation, message, fact, ref.AgentPath, raw)
	}
	fact.Kind, fact.Source = workflow.ExecutionStarted, ref.Transcript
	if len(thread.Turns) != 0 {
		turn := thread.Turns[len(thread.Turns)-1]
		if operation.ControlRequestID != "" {
			original, active, err := thread.OriginalStopTurn(ref.Turn)
			if err != nil {
				return fact, err
			}
			turn = original
			if turn.State == "running" && !active {
				return fact, fmt.Errorf("original Codex stop target turn is no longer observable as current")
			}
		}
		if turn.Model != "" && turn.State == "running" {
			if err := turn.CheckSelection(operation.Provider, operation.Choice.Model, operation.Choice.ReasoningEffort); err != nil {
				return fact, err
			}
			fact = fact.WithCurrentRead(true)
		}
		if turn.Model != "" {
			fact.Kind = workflow.ExecutionRunning
		}
		switch turn.State {
		case "completed":
			fact.Kind, fact.Cause = workflow.ExecutionEnded, workflow.ExecutionCompleted
			if reason := codexWorkerInterruption(turn, operation.Ref); reason != "" {
				fact.FailureClass, fact.TurnID, fact.Reason = definition.FailureTransientEngine, turn.ID, reason
			}
		case "failed":
			fact.Kind, fact.Cause, fact.Reason = workflow.ExecutionEnded, workflow.ExecutionFailed, nativeTurnFailure(turn)
		case "aborted", "interrupted", "forked":
			fact.Kind, fact.Cause, fact.Reason = workflow.ExecutionEnded, workflow.ExecutionInterrupted, turn.Reason
		}
	}
	fact.InheritedReviewContext = operation.IndependentReview && thread.InheritedParentConversation
	if fact.Kind == workflow.ExecutionStarted || fact.Kind == workflow.ExecutionRunning {
		size, digest := thread.TranscriptPrefix()
		fact = fact.WithSourcePrefix(thread.Path, size, fmt.Sprintf("sha256:%x", digest))
	}
	if fact.Kind == workflow.ExecutionEnded {
		observed, turn, err := thread.InvocationTurn(ref.Turn)
		*sampled = hostWorkerRead{reference: ref, thread: observed, turn: turn, nativeError: err}
	}
	return fact, nil
}

func codexDelivery(operation workflow.ExecutionOperation, message, fact workflow.ExecutionObservation, target string, raw []byte) (workflow.ExecutionObservation, error) {
	inline := raw == nil
	if inline {
		raw = []byte(message.Source)
	}
	var receipt struct {
		Method           string
		Arguments        struct{ Target, Message string }
		Returned         bool
		Result           json.RawMessage
		MessageID        string
		ControlRequestID string
		StopDelivery     uint64
	}
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Arguments.Target != target || !receipt.Returned || inline && message.Kind == "" {
		return fact, fmt.Errorf("Codex original operation acceptance differs from its issued target")
	}
	prefix := "native-observation-"
	if operation.Kind == workflow.ExecutionSend {
		prefix = "native-message-"
		if message.Kind != "" && (message.Kind != workflow.ExecutionMessageAccepted || message.MessageID != operation.MessageID || message.DeliveryID != "") {
			return fact, fmt.Errorf("Codex message callback differs from its issued delivery")
		}
		if receipt.Method != "send_message" || receipt.Arguments.Message != operation.Message || !codexEmptySuccess(receipt.Result) ||
			receipt.MessageID != operation.MessageID && (receipt.MessageID != "" || message.Kind == "") {
			return fact, fmt.Errorf("Codex original send acceptance differs from its issued operation")
		}
		fact.Kind, fact.MessageID = workflow.ExecutionMessageAccepted, operation.MessageID
		fact.Source = messageEvidencePath(operation)
		if receipt.MessageID == "" && message.Source != fact.Source {
			fact.Source = ""
		}
	} else {
		var result struct {
			PreviousStatus json.RawMessage `json:"previous_status"`
		}
		if receipt.Method != "interrupt_agent" || json.Unmarshal(receipt.Result, &result) != nil ||
			len(result.PreviousStatus) == 0 || bytes.Equal(result.PreviousStatus, []byte("null")) ||
			message.Kind != "" && message.Kind != workflow.ExecutionStopAccepted ||
			operation.StopDelivery != 0 && (receipt.ControlRequestID != operation.ControlRequestID || receipt.StopDelivery != operation.StopDelivery) {
			return fact, fmt.Errorf("Codex original stop acceptance differs from its issued operation")
		}
		fact.Kind, fact.ControlRequestID, fact.StopDelivery = workflow.ExecutionStopAccepted, operation.ControlRequestID, operation.StopDelivery
		if operation.StopDelivery != 0 {
			fact.Source = stopEvidencePath(operation.Directory, operation.StopDelivery)
		}
	}
	if fact.Source == "" {
		fact.Source = filepath.Join(operation.Directory, prefix+strings.TrimPrefix(definition.Digest(raw), "sha256:")+".json")
	}
	return fact, retainNativeEvidence(message.Source, fact.Source, raw, inline)
}

func codexWorkerInterruption(turn host.CodexTurn, ref workflow.ExecutionRef) string {
	fenced := map[string]bool{}
	var registered, registrationFailed bool
	for _, call := range turn.Tools {
		if call.Type != "McpToolCall" || call.Namespace != "formal-gates" || call.Name != host.WorkerTool {
			continue
		}
		var input struct {
			Operation string                `json:"operation"`
			RunID     string                `json:"runId"`
			Execution workflow.ExecutionRef `json:"execution"`
		}
		if json.Unmarshal([]byte(call.Arguments), &input) != nil || !IsHostWorkerOperation(input.Operation) ||
			input.RunID != "" && input.RunID != ref.RunID || input.Execution != (workflow.ExecutionRef{}) && input.Execution != ref {
			continue
		}
		var result struct {
			IsError *bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(call.Output, &result) != nil || len(result.Content) != 1 || result.Content[0].Type != "text" {
			continue
		}
		text := result.Content[0].Text
		if call.NativeStatus == "completed" && (result.IsError == nil || !*result.IsError) {
			registered, registrationFailed = true, false
			delete(fenced, input.Operation)
		} else if call.NativeStatus == "failed" && result.IsError != nil && *result.IsError {
			switch text {
			case registry.ErrInactiveInstallation.Error():
				fenced[input.Operation] = true
			case host.ErrUnregisteredWorkerExecution.Error():
				// A call that names its own run can fail for that name alone.
				var fields map[string]json.RawMessage
				if err := json.Unmarshal([]byte(call.Arguments), &fields); err != nil {
					continue
				}
				delete(fields, "operation")
				delete(fields, "arguments")
				if !registered && len(fields) == 0 {
					registrationFailed = true
				}
			}
		}
	}
	if len(fenced) != 0 {
		return registry.ErrInactiveInstallation.Error()
	}
	if registrationFailed {
		return host.ErrUnregisteredWorkerExecution.Error()
	}
	return ""
}

// codexRecordedMessage reads the native return saved under its message ID.
func codexRecordedMessage(operation workflow.ExecutionOperation) (workflow.ExecutionObservation, []byte, error) {
	path := messageEvidencePath(operation)
	body, err := atomicfile.ReadFile(path)
	return workflow.ExecutionObservation{Source: path}, body, err
}

func codexEmptySuccess(raw json.RawMessage) bool {
	if bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
		return true
	}
	var result struct {
		Content []struct{ Type, Text string }
		IsError bool
		Deny    string
	}
	if json.Unmarshal(raw, &result) != nil || result.IsError || result.Deny != "" || len(result.Content) == 0 {
		return false
	}
	for _, block := range result.Content {
		if block.Type != "text" || block.Text != "" {
			return false
		}
	}
	return true
}

func messageEvidencePath(operation workflow.ExecutionOperation) string {
	return filepath.Join(operation.Directory, "native-message-"+strings.TrimPrefix(operation.MessageID, "sha256:")+".json")
}
