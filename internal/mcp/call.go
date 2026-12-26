package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"formal-gates/internal/host"
)

// ToolCall keeps cancellation and completion tied to the original request.
// name and session identify an observation a newer call may take over; duty
// is what the call currently waits on, for its progress notifications.
type ToolCall struct {
	id               json.RawMessage
	relatedRequestID json.RawMessage
	nativeChildStart json.RawMessage
	done             <-chan struct{}
	ConnectionDone   <-chan struct{}    // Closed once the call's own connection ends.
	AfterReply       func(error, error) // Runs with the call's error and its reply's delivery error.

	cancel       context.CancelCauseFunc
	name         string
	session      string
	caller       host.Call
	scope        string
	earlyReplies map[string]inboundFrame
	foreignReply bool
	confirming   chan struct{}
	// slotFree retains the original call's control-slot qualification.
	slotFree bool
	// takeover waits for this observation to finish before its replacement starts.
	takeover *inboundFrame
	duty     atomic.Pointer[string]
}

// ToolCallKey holds the running *ToolCall in its context.
type ToolCallKey struct{}

// observationTool is the tool whose call only continues and observes the
// original workflow consumer; a newer call of it from the same session takes
// over the older one.
const observationTool = "drive"

// errObservationTakenOver ends an observation a newer call took over. Only the
// wait ends: issued native executions keep running and are observed again.
var errObservationTakenOver = errors.New("a newer drive call from the same session took over this observation; the native execution continues and that call observes it")

// progressInterval is how often a long tool call tells a host that asked for
// progress that it is still working.
const progressInterval = time.Minute

type nativeChildStartCaller struct{}

// WithNativeChildStartCaller retains the call selected by the application even
// when dispatch runs on a consumer shared with other callers.
func WithNativeChildStartCaller(ctx, caller context.Context) context.Context {
	if caller != nil {
		if call, _ := caller.Value(ToolCallKey{}).(*ToolCall); call != nil {
			return context.WithValue(ctx, nativeChildStartCaller{}, call)
		}
	}
	return ctx
}

// NativeChildStartReady reports whether the original root call can supply its
// current tool authority for a new child.
func NativeChildStartReady(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	call, _ := ctx.Value(ToolCallKey{}).(*ToolCall)
	if call == nil || len(call.nativeChildStart) == 0 {
		return false
	}
	select {
	case <-call.done:
		return false
	default:
		return true
	}
}

// NativeCall returns the same original calling facts used to route this request.
func NativeCall(ctx context.Context) (host.Call, bool) {
	if call, ok := ctx.Value(ToolCallKey{}).(*ToolCall); ok {
		return call.caller, true
	}
	return host.Call{}, false
}

type resolvedWorkflowScopeKey struct{}

// ResolvedWorkflowScope returns the scope used to admit a concurrent tool call.
func ResolvedWorkflowScope(ctx context.Context) (string, bool) {
	scope, resolved := ctx.Value(resolvedWorkflowScopeKey{}).(string)
	return scope, resolved
}

// NoteDuty names what the current serve tool call is waiting on; its progress
// notifications report it. Outside a serve call it does nothing.
func NoteDuty(ctx context.Context, duty string) {
	if call, ok := ctx.Value(ToolCallKey{}).(*ToolCall); ok {
		call.duty.Store(&duty)
	}
}

// busyMessage names why the waiting call holds the control slot.
func (s *server) busyMessage(waiting *ToolCall, confirming bool) string {
	if confirming {
		return busyConfirmation
	}
	return fmt.Sprintf("the previous %s call is still waiting for its result; retry this request after it returns", waiting.name)
}

// callIdentity is a tools/call request's tool name and conversation session.
func callIdentity(frame inboundFrame) (name, session string) {
	call := frame.readToolCall()
	return call.Name, call.caller.Session
}

// observationOwner finds the original observation in the same session and scope.
func (s *server) observationOwner(frame inboundFrame) *ToolCall {
	name, session := callIdentity(frame)
	if frame.Method != "tools/call" || name != observationTool {
		return nil
	}
	for _, call := range s.calls() {
		if call.name == observationTool && session == call.session && workflowCallScope(frame) == call.scope {
			return call
		}
	}
	return nil
}

// workflowCallScope identifies the original project/run selection, independently
// of the tool that submits or observes it. The workflow validates the selection.
func workflowCallScope(frame inboundFrame) string {
	if frame.scope != "" {
		return frame.scope
	}
	var params struct {
		Arguments struct {
			Root string
			Run  int
		}
	}
	_ = json.Unmarshal(frame.Params, &params)
	root := params.Arguments.Root
	if root != "" {
		root = filepath.Clean(root)
	}
	return root + "\x00" + strconv.Itoa(params.Arguments.Run)
}

// concurrentWorkflowCall permits original workflow calls beside another wait.
// Configuration and qualified managed workers do not use a control slot.
func concurrentWorkflowCall(frame inboundFrame) bool {
	call := frame.readToolCall()
	switch call.Name {
	case "drive", "workflow_next", "confirm_control", "confirm_conversation", "confirm_native":
		return frame.Method == "tools/call"
	case host.WorkerTool:
		return frame.Method == "tools/call" && (call.operation == "observe" || call.operation == "operations" || call.operation == "hook")
	}
	return false
}

// slotFreeCall identifies calls that do not occupy the ordinary control slot.
func (s *server) slotFreeCall(frame inboundFrame) bool {
	call := frame.readToolCall()
	// The visible card can return while its originating tool is still active.
	display := call.Name == NativeConfirmationReceiptTool && s.channel != nil && s.channel.NativeConfirmationDisplayVersion(call.caller.Provider) == 2
	return !s.queueOrdinary && frame.Method == "tools/call" && (display || call.Name == "configure" || call.Name == host.WorkerTool && call.operation == "record" || s.managedWorkerCall(frame))
}

// reportProgress sends notifications/progress to a host that asked for it
// until the call ends: the elapsed time and the duty the call waits on.
func (s *server) reportProgress(ctx context.Context, token json.RawMessage, call *ToolCall) {
	started := time.Now()
	ticker := time.NewTicker(s.progressInterval)
	defer ticker.Stop()
	for progress := 1; ; progress++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		message := fmt.Sprintf("%s has been running for %s", call.name, time.Since(started).Round(time.Second))
		if duty := call.duty.Load(); duty != nil && *duty != "" {
			message += "; current duty: " + *duty
		}
		if err := s.encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{"progressToken": token, "progress": progress, "message": message}}); err != nil {
			fmt.Fprintln(s.errout, err)
		}
	}
}

// managedWorkerCall reports a worker call from a native child the host
// manages, which runs beside the controlling call.
func (s *server) managedWorkerCall(frame inboundFrame) bool {
	if s.queueOrdinary || frame.Method != "tools/call" {
		return false
	}
	call := frame.readToolCall()
	return call.err == nil && call.Name == host.WorkerTool && call.caller.ManagedChild
}
