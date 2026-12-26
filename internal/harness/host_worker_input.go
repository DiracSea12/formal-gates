package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

// HostWorkerInputSchema exposes the existing form payload on the worker entry.
// Property names retain question identities; groups associate choices and notes.
func HostWorkerInputSchema() map[string]any {
	text := map[string]any{"type": "string", "minLength": 1}
	return map[string]any{"type": "object", "properties": map[string]any{
		"message": text,
		"requestedSchema": map[string]any{"type": "object", "description": "Original MCP object schema with scalar properties and optional string enums. Each title states its question, and each option carries a label (oneOf const and title, or enum with enumNames), in words the user understands without your code names: the label says what choosing it means. Required names retain their original identities.", "properties": map[string]any{
			"type": map[string]any{"type": "string", "const": "object"}, "properties": map[string]any{"type": "object", "minProperties": 1}, "required": map[string]any{"type": "array", "items": text},
		}, "required": []string{"type", "properties"}},
		"questions": map[string]any{"type": "array", "description": "Omit unless a choice has its own note field. Each item shows one such pair as a single question.", "items": map[string]any{"type": "object", "properties": map[string]any{
			"choice":       map[string]any{"type": "string", "minLength": 1, "description": "Name of the choice field in requestedSchema.properties, not its title or an option; with optionFields, any new name for the group."},
			"text":         map[string]any{"type": "string", "minLength": 1, "description": "Name of that choice's note field in requestedSchema.properties, not the note or question itself."},
			"optionFields": map[string]any{"type": "array", "items": text, "description": "Multiple choice only: names of its boolean fields in requestedSchema.properties."},
		}, "required": []string{"choice", "text"}, "additionalProperties": false}},
	}, "required": []string{"message", "requestedSchema"}, "additionalProperties": false}
}

// InvokeInput holds the child's question for its controlling conversation and
// returns only an actual answer to this original call. Waiting holds neither an
// execution write window nor a parent call.
func (read *hostWorkerRead) InvokeInput(ctx context.Context, arguments json.RawMessage, verify func() (workflow.ExecutionOperation, error), services ExecutionServices) (any, error) {
	caller := read.caller
	var request struct {
		Message         string
		RequestedSchema map[string]any
		Questions       []mcp.FormChoiceText
	}
	if err := jsondoc.StrictDecode(arguments, &request); err != nil {
		return nil, err
	}
	if request.Message == "" || request.RequestedSchema["type"] != "object" || len(jsondoc.Object(request.RequestedSchema["properties"])) == 0 {
		return nil, fmt.Errorf("worker input requires its original message and object schema fields")
	}
	invocation, _ := ctx.Value(mcp.ToolCallKey{}).(*mcp.ToolCall)
	if invocation == nil {
		return nil, fmt.Errorf("original worker call connection is unavailable")
	}
	form := &mcp.Form{Message: request.Message, RequestedSchema: request.RequestedSchema, Questions: request.Questions}
	if _, err := form.StandardSchema(); err != nil {
		return nil, err
	}
	if err := form.CheckTitles(); err != nil {
		return nil, err
	}
	tools, err := newNativeWorkspaceTools(read.directory, withHostWorkerRead(*read, services))
	if err != nil {
		return nil, err
	}
	defer tools.leaveExecutionWindow()
	if err := tools.enterExecutionWindow(); err != nil {
		return nil, err
	}
	tools.leaveExecutionWindow()
	tools.services = services
	var answer map[string]json.RawMessage
	afterReply, callErr := read.holdHostWorkerForm(ctx, caller, form, invocation.ConnectionDone)
	invocation.AfterReply = afterReply
	if callErr == nil {
		answer, callErr = nativeFormAnswer(form)
	}
	if callErr == nil && form.Action != "accept" {
		callErr = fmt.Errorf("worker input requires the original host's accepted form content")
	}
	if callErr == nil {
		callErr = validateNativeInputValues(form.RequestedSchema, answer)
	}
	var operation workflow.ExecutionOperation
	if callErr == nil {
		operation, callErr = verify()
	}
	if callErr == nil {
		var current *hostWorkerRead
		current, callErr = OpenHostWorker(operation, caller)
		if callErr == nil && (current.directory != read.directory || current.reference != read.reference || current.turn.ID != read.turn.ID || current.requestDigest != read.requestDigest) {
			callErr = fmt.Errorf("host worker form requires its original running turn and request")
		}
		if callErr == nil {
			tools.services = withHostWorkerRead(*current, services)
		}
	}
	if callErr == nil {
		callErr = context.Cause(ctx)
	}
	if callErr == nil {
		callErr = tools.enterExecutionWindow()
	}
	var value any
	if callErr == nil {
		value = map[string]any{"action": form.Action, "content": form.Content}
	} else if len(form.Content) != 0 {
		form.UnacceptedContent = form.Content
		form.Content = nil
	}
	return value, recordHostWorkerCall(tools, hostWorkerInputOperation, caller, arguments, value, callErr, form)
}

const hostWorkerFormMethod = "workflow/worker/input"

type hostWorkerFormOwner struct {
	Caller host.Call `json:"caller"`
	processIdentity
	Form mcp.Form `json:"form"`
}

var hostWorkerFormSpec = nativeInteractionSpec{
	method: hostWorkerFormMethod,
	requestID: func(_ map[string]any, id any) (string, error) {
		if call, ok := id.(string); ok && call != "" {
			return call, nil
		}
		return "", fmt.Errorf("original worker call identity is unavailable")
	},
	summary: func(params map[string]any) string {
		return jsondoc.Text(jsondoc.Get(jsondoc.Get(params, "form"), "Message"))
	},
	options: func(map[string]any) any { return nil },
	body:    func(params map[string]any) map[string]any { return map[string]any{"workerForm": params} },
	reply: func(_ map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
		answer := jsondoc.Object(choice.Answers)
		if action := jsondoc.Get(answer, "Action"); action == "accept" || action == "decline" {
			return map[string]any{"form": answer}, nil
		}
		return nil, fmt.Errorf("expected the original worker form response")
	},
}

// The original child tool call remains open while the controller presents its form
// through the same answer owner used by other live native requests.
func (read *hostWorkerRead) holdHostWorkerForm(ctx context.Context, caller host.Call, form *mcp.Form, connectionDone <-chan struct{}) (func(error, error), error) {
	connection, ok := identifyProcess(os.Getpid())
	if !ok {
		return nil, fmt.Errorf("original worker form connection identity is unavailable")
	}
	owner := hostWorkerFormOwner{Caller: caller, processIdentity: connection, Form: *form}
	body, err := json.Marshal(owner)
	if err != nil {
		return nil, err
	}
	var params map[string]any
	if err := json.Unmarshal(body, &params); err != nil {
		return nil, err
	}
	client := newNativeInteractionClient(read.directory)
	finish := func(error) {
		close(client.answerStop)
		client.invalidatePendings(caller.CallID)
	}
	settled := make(chan struct{})
	delivered := func(err error) {
		finish(err)
		close(settled)
	}
	responses := make(chan mcp.Form)
	written := make(chan error, 1)
	if err := client.holdInteractionWithReply(&hostWorkerFormSpec, map[string]any{"id": caller.CallID, "method": hostWorkerFormMethod}, params, func(payload map[string]any) (func(error), error) {
		var answered mcp.Form
		body, err := json.Marshal(payload["form"])
		if err == nil {
			err = json.Unmarshal(body, &answered)
		}
		if err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case responses <- answered:
		}
		select {
		case err := <-written:
			return delivered, err
		case <-connectionDone:
			select {
			case err := <-written:
				return delivered, err
			default:
				return delivered, fmt.Errorf("original worker connection ended before its form response was written")
			}
		}
	}); err != nil {
		finish(err)
		return nil, err
	}
	select {
	case <-ctx.Done():
		finish(context.Cause(ctx))
		return nil, context.Cause(ctx)
	case answered := <-responses:
		*form = answered
		// The original call ends only after its answer's delivery is recorded.
		return func(callErr, writeErr error) {
			var action mcp.FormActionError
			if answered.Action == "decline" && errors.As(callErr, &action) && action == "decline" {
				callErr = nil
			}
			written <- errors.Join(callErr, writeErr)
			<-settled
		}, nil
	}
}

func readHostWorkerFormOwner(record map[string]any) (hostWorkerFormOwner, error) {
	var owner hostWorkerFormOwner
	body, err := json.Marshal(record["workerForm"])
	if err == nil {
		err = json.Unmarshal(body, &owner)
	}
	return owner, err
}

func validateNativeInputValues(schema map[string]any, answer map[string]json.RawMessage) error {
	for name, raw := range answer {
		property := jsondoc.Object(jsondoc.Object(schema["properties"])[name])
		if options := mcp.FormOptions(property); len(options) != 0 {
			value, err := jsondoc.Decode(raw)
			if err != nil {
				return err
			}
			offered := false
			for _, option := range options {
				offered = offered || jsondoc.ValuesEqual(value, jsondoc.Get(option, "value"))
			}
			if !offered {
				return fmt.Errorf("native response for %q does not select an original option", name)
			}
			continue
		}
		text := string(raw)
		if property["type"] == "string" {
			if err := json.Unmarshal(raw, &text); err != nil {
				return err
			}
		}
		if _, err := mcp.FormValue(property, text); err != nil {
			return err
		}
	}
	return nil
}
