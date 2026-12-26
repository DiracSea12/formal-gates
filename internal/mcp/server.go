// Package mcp serves the plugin's tools over the Model Context Protocol: frames,
// concurrent calls, cancellation, progress, forms and the host's own requests.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"formal-gates/internal/host"
)

// ServeToolsWithContext serves the workflow-control MCP surface with caller
// context and a dedicated reader: while one tool callback runs, the
// dispatcher still answers pings, routes notifications/cancelled by the
// exact original request ID, and replies busy to other tool requests instead
// of queueing workflow control calls behind a long configure. A request
// cancellation cancels only that callback's context; closing stdin (EOF)
// cancels the active call so the owner-facing cleanup runs. A non-nil channel
// stays bound for the serve's lifetime so the caller can probe the host.
func ServeToolsWithContext(ctx context.Context, in io.Reader, out, errout io.Writer, schemas []any, call func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error), record func(json.RawMessage, any) error, channel *HostChannel) int {
	return ServeTools(ctx, in, out, errout, func() ([]any, error) { return schemas, nil }, call, record, false, channel)
}

// ServeTools reads the declarations again for every tools/list. queueOrdinary
// queues ordinary requests behind the active call instead of refusing them.
func ServeTools(ctx context.Context, in io.Reader, out, errout io.Writer, schemas func() ([]any, error), call func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error), record func(json.RawMessage, any) error, queueOrdinary bool, channel *HostChannel) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := newServer(ctx, out, errout, schemas, call, record, queueOrdinary, channel)
	go s.readFrames(in)
	go s.resolveScopes()
	if channel != nil {
		forward := s.outboundRequest
		channel.forward.Store(&forward)
		channel.bind(func(ctx context.Context) error {
			_, err := s.outboundRequest(ctx, "ping", nil)
			return err
		})
		dispatchChild := func(ctx context.Context, request any) (json.RawMessage, error) {
			return s.outboundRequest(ctx, "formal-gates/nativeChild", request)
		}
		channel.child.Store(&dispatchChild)
		dispatchControl := func(ctx context.Context, request any) (json.RawMessage, error) {
			return s.outboundRequest(ctx, nativeControlMethod, request)
		}
		channel.control.Store(&dispatchControl)
		defer channel.unbind()
	}
	return s.serve()
}

func newServer(ctx context.Context, out, errout io.Writer, schemas func() ([]any, error), call func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error), record func(json.RawMessage, any) error, queueOrdinary bool, channel *HostChannel) *server {
	return &server{
		ctx: ctx, errout: errout, schemas: schemas, call: call, record: record, queueOrdinary: queueOrdinary, channel: channel,
		progressInterval: progressInterval,
		scopeRequests:    make(chan inboundFrame), scoped: make(chan inboundFrame), scopePending: map[string]bool{},
		frames: make(chan inboundFrame, 64), decodeDone: make(chan error, 1), encoder: json.NewEncoder(out),
		pendingConfirm: map[string]chan inboundFrame{}, independentCalls: map[string]*ToolCall{}, connectionForms: map[*ToolCall]struct{}{},
		pendingOutbound: map[string]outboundCall{}, callDone: make(chan toolCallResult, 1),
	}
}

// server is one MCP serve session: it answers the host's requests, runs one
// workflow-control tool call at a time beside independent calls, and routes
// the host's replies to the confirmations and outbound requests it sent.
type server struct {
	ctx              context.Context
	errout           io.Writer
	schemas          func() ([]any, error)
	call             func(context.Context, string, json.RawMessage, func(any) error, json.RawMessage) (any, error)
	record           func(json.RawMessage, any) error
	queueOrdinary    bool
	channel          *HostChannel
	progressInterval time.Duration

	scopeRequests chan inboundFrame
	scoped        chan inboundFrame
	scopeQueue    []inboundFrame
	scopePending  map[string]bool
	frames        chan inboundFrame
	decodeDone    chan error
	writeMu       sync.Mutex
	encoder       *json.Encoder

	formSupported, extendedFormSupported bool
	codexClient                          bool
	pagedForms                           bool // The host shows one field per page.
	confirmationID                       atomic.Int32
	outboundID                           atomic.Int64
	callDone                             chan toolCallResult

	// confirmMu guards the routing state below.
	confirmMu        sync.Mutex
	pendingConfirm   map[string]chan inboundFrame
	transportEOF     bool
	active           *ToolCall
	independentCalls map[string]*ToolCall
	connectionForms  map[*ToolCall]struct{}
	// Physical workspace calls wait for the active operation; workflow waits may take over.
	queued []inboundFrame
	// Server-initiated requests route their replies by their own IDs.
	pendingOutbound map[string]outboundCall
}

// Scope lookup runs outside transport routing so host replies remain responsive.
func (s *server) resolveScopes() {
	for {
		select {
		case frame := <-s.scopeRequests:
			name, _ := callIdentity(frame)
			var params struct{ Arguments json.RawMessage }
			if json.Unmarshal(frame.Params, &params) == nil {
				frame.scope = s.channel.WorkflowScope(name, params.Arguments, frame.readToolCall().caller)
			}
			frame.scopeResolved = true
			select {
			case s.scoped <- frame:
			case <-s.ctx.Done():
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// finishCall sends the prepared original reply and releases its routing slot.
func (s *server) finishCall(outcome toolCallResult) int {
	writeErr := outcome.recordErr
	if outcome.afterReply != nil {
		defer func() { outcome.afterReply(outcome.err, errors.Join(outcome.responseErr, writeErr)) }()
	}
	if writeErr != nil {
		fmt.Fprintln(s.errout, writeErr)
		return 1
	}
	response := map[string]any{"jsonrpc": "2.0", "id": outcome.id, "result": outcome.result}
	if outcome.responseErr != nil {
		delete(response, "result")
		response["error"] = map[string]any{"code": -32603, "message": outcome.responseErr.Error()}
	}
	if err := s.encode(response); err != nil {
		writeErr = err
		fmt.Fprintln(s.errout, err)
		return 1
	}
	s.confirmMu.Lock()
	finished := s.active
	if waiting, ok := s.independentCalls[string(outcome.id)]; ok {
		finished = waiting
		delete(s.independentCalls, string(outcome.id))
	} else {
		s.active = nil
	}
	if finished != nil && finished.takeover != nil {
		s.queued = append(s.queued, *finished.takeover)
	}
	s.confirmMu.Unlock()
	return -1
}

// initialize records the capabilities the host advertises.
func (s *server) initialize(raw json.RawMessage) (any, error) {
	var params struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
		ClientInfo      struct{ Name string }      `json:"clientInfo"`
	}
	err := json.Unmarshal(raw, &params)
	s.codexClient = params.ClientInfo.Name == "codex-mcp-client"
	s.pagedForms = host.ShowsFormPages(params.ClientInfo.Name)
	if s.channel != nil {
		s.channel.app.Store(false)
		initial := append(json.RawMessage(nil), raw...)
		s.channel.initial.Store(&initial)
		s.channel.childProvider.Store(nil)
		s.channel.wakeProvider.Store(nil)
		s.channel.controlProvider.Store(nil)
		s.channel.commandProvider.Store(nil)
		s.channel.display.Store(nil)
		var experimental map[string]nativeHostCapability
		if json.Unmarshal(params.Capabilities["experimental"], &experimental) == nil {
			capability := experimental["formal-gates/nativeChild"]
			if descriptor, err := host.Lookup(capability.Provider); err == nil && descriptor.Installable && descriptor.ID == capability.Provider && capability.Version == 1 {
				s.channel.childProvider.Store(&capability.Provider)
			}
			wake := experimental[NativeWakeMethod]
			if wake.Version == 1 && s.channel.SupportsNativeChild(wake.Provider) {
				s.channel.wakeProvider.Store(&wake.Provider)
			}
			control := experimental[nativeControlMethod]
			if descriptor, err := host.Lookup(control.Provider); err == nil && descriptor.Installable && descriptor.ID == control.Provider && control.Version == 2 {
				s.channel.controlProvider.Store(&control.Provider)
			}
			command := experimental[NativeCommandMethod]
			if descriptor, err := host.Lookup(command.Provider); err == nil && descriptor.DirectCommandTurn != nil && command.Version == 1 {
				s.channel.commandProvider.Store(&command.Provider)
			}
			display := experimental[NativeConfirmationDisplay]
			if descriptor, err := host.Lookup(display.Provider); err == nil && descriptor.DirectConfirmationPresentation &&
				descriptor.ID == display.Provider && (display.Version == 1 || display.Version == 2) {
				s.channel.display.Store(&display)
			}
		}
	}
	s.formSupported = false
	s.extendedFormSupported = false
	var extensions map[string]json.RawMessage
	capabilities := map[string]any{"tools": map[string]any{}}
	if s.channel != nil {
		// Codex then lends the controller's sandbox state and launcher in each
		// tools/call _meta (openai/codex codex-rs/rmcp-client/src/rmcp_client.rs).
		capabilities["experimental"] = map[string]any{"codex/sandbox-state": map[string]any{}}
	}
	if json.Unmarshal(params.Capabilities["extensions"], &extensions) == nil {
		if s.channel != nil && s.channel.App != nil && s.channel.App.Client == params.ClientInfo.Name {
			var ui struct{ MimeTypes []string }
			if json.Unmarshal(extensions["io.modelcontextprotocol/ui"], &ui) == nil &&
				slices.Contains(ui.MimeTypes, "text/html;profile=mcp-app") {
				s.channel.app.Store(true)
				capabilities["resources"] = map[string]any{}
			}
		}
		var elicitation map[string]json.RawMessage
		if json.Unmarshal(extensions["openai/elicitation"], &elicitation) == nil {
			var capability map[string]json.RawMessage
			s.extendedFormSupported = json.Unmarshal(elicitation["form"], &capability) == nil && capability != nil
		}
	}
	var elicitation map[string]json.RawMessage
	if raw, ok := params.Capabilities["elicitation"]; ok && json.Unmarshal(raw, &elicitation) == nil && elicitation != nil {
		_, s.formSupported = elicitation["form"]
		s.formSupported = s.formSupported || len(elicitation) == 0
	}
	if s.channel != nil {
		s.channel.confirm.Store(nil)
		if s.supportsConfirmation(true) {
			confirm := s.confirmOnConnection
			s.channel.confirm.Store(&confirm)
		}
	}
	return map[string]any{"protocolVersion": params.ProtocolVersion, "capabilities": capabilities, "serverInfo": map[string]any{"name": "formal-gates", "version": "1"}}, err
}

// startCall runs a tool call in the background; its outcome arrives on callDone.
func (s *server) startCall(frame inboundFrame) error {
	params := frame.readToolCall()
	if params.err != nil {
		return params.err
	}
	callCtx, cancel := context.WithCancelCause(s.ctx)
	s.confirmMu.Lock()
	invocation := &ToolCall{id: frame.ID, relatedRequestID: params.relatedRequestID, done: callCtx.Done(), ConnectionDone: s.ctx.Done(), cancel: cancel, earlyReplies: map[string]inboundFrame{}, scope: workflowCallScope(frame), caller: params.caller}
	if params.nativeChildStart && !params.caller.ManagedChild {
		invocation.nativeChildStart = params.relatedRequestID
		if len(invocation.nativeChildStart) == 0 {
			invocation.nativeChildStart = params.controlRelation.Request
		}
	}
	invocation.name, invocation.session = callIdentity(frame)
	invocation.slotFree = s.slotFreeCall(frame)
	callCtx = context.WithValue(callCtx, ToolCallKey{}, invocation)
	if frame.scopeResolved {
		callCtx = context.WithValue(callCtx, resolvedWorkflowScopeKey{}, frame.scope)
	}
	independent := invocation.slotFree || !s.queueOrdinary && s.active != nil && concurrentWorkflowCall(frame)
	if independent {
		s.independentCalls[string(frame.ID)] = invocation
	} else {
		s.active = invocation
	}
	s.confirmMu.Unlock()
	confirm := s.confirmation(callCtx)
	if invocation.slotFree && params.Name != NativeConfirmationReceiptTool {
		confirm = func(any) error { return fmt.Errorf("independent tool calls open no form") }
	}
	progressDone := make(chan struct{})
	if len(params.progressToken) != 0 && string(params.progressToken) != "null" {
		go func() {
			defer close(progressDone)
			s.reportProgress(callCtx, params.progressToken, invocation)
		}()
	} else {
		close(progressDone)
	}
	go func() {
		var value any
		err := params.callerErr
		if err == nil {
			value, err = s.call(callCtx, params.Name, params.Arguments, confirm, params.Metadata)
		}
		if errors.Is(context.Cause(callCtx), errObservationTakenOver) {
			value, err = nil, errObservationTakenOver
		}
		cancel(context.Canceled)
		<-progressDone
		result, responseErr := toolResult(value, err)
		outcome := toolCallResult{id: frame.ID, result: result, err: err, responseErr: responseErr, afterReply: invocation.AfterReply}
		if s.record != nil {
			outcome.recordErr = s.record(frame.Raw, result)
		}
		s.callDone <- outcome
	}()
	return nil
}

// dispatch answers one request, starting a tool call when free. Callers have
// already handled ping, cancellations, and ID-less notifications.
func (s *server) dispatch(frame inboundFrame) {
	var result any
	var err error
	errorCode := -32602
	switch frame.Method {
	case "initialize":
		result, err = s.initialize(frame.Params)
	case "tools/list":
		var tools []any
		if s.channel.SupportsMCPApp() {
			tools = s.channel.App.Tools
		} else if s.schemas != nil {
			tools, err = s.schemas()
		}
		result = map[string]any{"tools": tools}
	case "resources/list", "resources/read", "resources/templates/list":
		if !s.channel.SupportsMCPApp() {
			errorCode, err = -32601, fmt.Errorf("unsupported MCP method %s", frame.Method)
			break
		}
		result, err = s.channel.App.resource(frame.Method, frame.Params)
	case "tools/call":
		if err = s.startCall(frame); err == nil {
			return
		}
	default:
		errorCode = -32601
		err = fmt.Errorf("unsupported MCP method %s", frame.Method)
	}
	response := map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result}
	if err != nil {
		delete(response, "result")
		response["error"] = map[string]any{"code": errorCode, "message": err.Error()}
	}
	if err := s.encode(response); err != nil {
		fmt.Fprintln(s.errout, err)
	}
}

// closeTransport fails everything waiting on the host and cancels running
// calls so the owner's cleanup runs; it reports whether calls remain.
func (s *server) closeTransport() bool {
	// A dead transport can never deliver a pending confirmation reply;
	// buffered answers were already routed first.
	s.confirmMu.Lock()
	s.transportEOF = true
	for _, call := range s.calls() {
		call.takeover = nil
	}
	for id, waiter := range s.pendingConfirm {
		delete(s.pendingConfirm, id)
		waiter <- inboundFrame{Error: json.RawMessage(strconv.Quote("native confirmation was not received: transport closed"))}
	}
	for id, call := range s.pendingOutbound {
		delete(s.pendingOutbound, id)
		call.reply <- inboundFrame{Error: json.RawMessage(strconv.Quote("host " + call.method + " was not received: transport closed"))}
	}
	s.confirmMu.Unlock()
	if s.channel != nil && s.channel.Closed != nil {
		s.channel.Closed()
	}
	s.cancelCalls(io.EOF)
	return s.active != nil || len(s.independentCalls) != 0
}

func (s *server) cancelCalls(cause error) {
	s.confirmMu.Lock()
	defer s.confirmMu.Unlock()
	for _, waiting := range s.independentCalls {
		waiting.cancel(cause)
	}
	for owner := range s.connectionForms {
		owner.cancel(cause)
	}
	if s.active != nil {
		s.active.cancel(cause)
	}
}

// calls returns the existing foreground and independent call owners.
func (s *server) calls() []*ToolCall {
	calls := make([]*ToolCall, 0, len(s.independentCalls)+1)
	if s.active != nil {
		calls = append(calls, s.active)
	}
	for _, call := range s.independentCalls {
		calls = append(calls, call)
	}
	for owner := range s.connectionForms {
		calls = append(calls, owner)
	}
	return calls
}

// cancelRequest cancels the call or form a notifications/cancelled names.
func (s *server) cancelRequest(frame inboundFrame) {
	delete(s.scopePending, string(frame.RequestID))
	// A cancelled takeover never starts; the host already stopped waiting.
	s.confirmMu.Lock()
	calls := s.calls()
	s.confirmMu.Unlock()
	for _, call := range calls {
		if call.takeover != nil && bytes.Equal(frame.RequestID, call.takeover.ID) {
			call.takeover = nil
			return
		}
	}
	if waiting := s.independentCalls[string(frame.RequestID)]; waiting != nil {
		waiting.cancel(context.Canceled)
	}
	callCancelled := s.active != nil && bytes.Equal(frame.RequestID, s.active.id)
	if callCancelled {
		s.active.cancel(context.Canceled)
	}
	var cancelled string
	formID := json.Unmarshal(frame.RequestID, &cancelled) == nil
	s.confirmMu.Lock()
	for id, waiter := range s.pendingConfirm {
		if formID && cancelled == id {
			delete(s.pendingConfirm, id)
			waiter <- frame
		}
	}
	s.confirmMu.Unlock()
}

// receive handles one frame from the host; it reports a non-negative exit
// code when serving has to stop.
func (s *server) receive(frame inboundFrame) int {
	if frame.Method == "" && len(frame.ID) != 0 {
		s.routeResponse(frame)
		return -1
	}
	if frame.Method == "notifications/cancelled" {
		s.cancelRequest(frame)
		return -1
	}
	if len(frame.ID) == 0 {
		return -1
	}
	if frame.Method == "ping" {
		if err := s.encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{}}); err != nil {
			fmt.Fprintln(s.errout, err)
			return 1
		}
		return -1
	}
	if !frame.scopeResolved && (concurrentWorkflowCall(frame) || s.managedWorkerCall(frame)) && s.channel != nil && s.channel.WorkflowScope != nil {
		s.scopePending[string(frame.ID)] = true
		s.scopeQueue = append(s.scopeQueue, frame)
		return -1
	}

	if frame.Method == "tools/call" {
		call := frame.readToolCall()
		if call.controlRelation.Control != "" {
			if s.takeNativeControlTool(call) {
				s.dispatch(frame)
			} else if err := s.encodeBusy(frame.ID, errNativeControlRequestUnavailable.Error()); err != nil {
				fmt.Fprintln(s.errout, err)
				return 1
			}
			return -1
		}
	}
	if s.slotFreeCall(frame) {
		s.dispatch(frame)
		return -1
	}
	waiting := s.active
	if waiting == nil {
		for _, call := range s.independentCalls {
			// Independent calls also include concurrent workflow waits.
			if !call.slotFree && (waiting == nil || bytes.Compare(call.id, waiting.id) < 0) {
				waiting = call
			}
		}
	}
	if waiting != nil {
		s.confirmMu.Lock()
		confirming := s.nativeConfirmationPending()
		sameScopeConfirmation := false
		for _, current := range s.calls() {
			sameScopeConfirmation = sameScopeConfirmation || current.confirming != nil && workflowCallScope(frame) == current.scope
		}
		blockedConfirmation := sameScopeConfirmation || waiting.confirming != nil
		if s.queueOrdinary && !confirming {
			s.queued = append(s.queued, frame)
			s.confirmMu.Unlock()
			return -1
		}
		s.confirmMu.Unlock()
		// A host that gave up waiting may observe again: the newer call
		// replaces the older wait once that has returned. A pending native
		// confirmation is never taken over.
		if owner := s.observationOwner(frame); owner != nil && !sameScopeConfirmation {
			if owner.takeover != nil {
				if err := s.encodeBusy(owner.takeover.ID, errObservationTakenOver.Error()); err != nil {
					fmt.Fprintln(s.errout, err)
					return 1
				}
			}
			owner.takeover = &frame
			owner.cancel(errObservationTakenOver)
			return -1
		}
		if !s.queueOrdinary && concurrentWorkflowCall(frame) && !sameScopeConfirmation {
			s.dispatch(frame)
			return -1
		}
		if err := s.encodeBusy(frame.ID, s.busyMessage(waiting, blockedConfirmation)); err != nil {
			fmt.Fprintln(s.errout, err)
			return 1
		}
		return -1
	}
	s.dispatch(frame)
	return -1
}

// dispatchQueued starts the observation that took over the finished call, or
// the requests queued behind it, until one of them becomes the active call.
func (s *server) dispatchQueued() {
	for {
		s.confirmMu.Lock()
		if len(s.queued) == 0 {
			s.confirmMu.Unlock()
			return
		}
		next := s.queued[0]
		s.queued = s.queued[1:]
		s.confirmMu.Unlock()
		s.dispatch(next)
		if s.active != nil {
			return
		}
	}
}

// exit ends serving after the transport closed and every call finished.
func (s *server) exit() int {
	select {
	case err := <-s.decodeDone:
		fmt.Fprintln(s.errout, err)
		return 1
	default:
		return 0
	}
}

func (s *server) serve() int {
	frames, eof := s.frames, false
	for {
		var requests chan inboundFrame
		var next inboundFrame
		if len(s.scopeQueue) > 0 {
			requests, next = s.scopeRequests, s.scopeQueue[0]
		}
		select {
		case requests <- next:
			s.scopeQueue = s.scopeQueue[1:]
		case frame := <-s.scoped:
			if !s.scopePending[string(frame.ID)] {
				continue
			}
			delete(s.scopePending, string(frame.ID))
			if code := s.receive(frame); code >= 0 {
				return code
			}
			if eof {
				s.cancelCalls(io.EOF)
				if s.active == nil && len(s.independentCalls) == 0 && len(s.scopePending) == 0 {
					return s.exit()
				}
			}

		case frame, ok := <-frames:
			if !ok {
				frames, eof = nil, true
				if s.closeTransport() || len(s.scopePending) != 0 {
					continue
				}
				return s.exit()
			}
			if code := s.receive(frame); code >= 0 {
				return code
			}
		case outcome := <-s.callDone:
			if code := s.finishCall(outcome); code >= 0 {
				return code
			}
			s.dispatchQueued()
			if eof && s.active == nil && len(s.independentCalls) == 0 && len(s.scopePending) == 0 {
				return s.exit()
			}
		case <-s.ctx.Done():
			s.cancelCalls(context.Canceled)
			for s.active != nil || len(s.independentCalls) != 0 {
				if code := s.finishCall(<-s.callDone); code >= 0 {
					return code
				}
			}
			return 0
		}
	}
}
