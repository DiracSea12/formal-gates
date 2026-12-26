package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type outboundCall struct {
	method  string
	reply   chan inboundFrame
	control *nativeControlTool
}

const relatedRequestKey = "formal-gates/related-request-id"

type nativeControlRelation struct {
	Request json.RawMessage `json:"request"`
	Control string          `json:"control"`
}

type nativeControlTool struct {
	requestID any
	controlID string
	name      string
	arguments map[string]any
	done      <-chan struct{}
}

func nestedNativeControl(ctx context.Context, params any) *nativeControlTool {
	wire, err := json.Marshal(params)
	if err != nil {
		return nil
	}
	value, err := jsondoc.Decode(wire)
	if err != nil {
		return nil
	}
	arguments, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	relation := jsondoc.Get(arguments["_meta"], relatedRequestKey)
	requestID := jsondoc.Get(relation, "request")
	controlID, _ := jsondoc.Get(relation, "control").(string)
	if requestID == nil || controlID == "" {
		return nil
	}
	delete(arguments, "_meta")
	name := "confirm_control"
	if material, _ := arguments["material"].(string); material != "" {
		name = "confirm_native"
	}
	return &nativeControlTool{requestID: requestID, controlID: controlID, name: name, arguments: arguments, done: ctx.Done()}
}

const (
	confirmationIDPrefix = "formal-gates-confirmation-"
	pingIDPrefix         = "formal-gates-ping-"
	requestIDPrefix      = "formal-gates-request-"
)

// waitHostReply preserves replies routed before EOF. Explicit cancellation
// rejects execution, returning any received frame for the caller to retain.
func (s *server) waitHostReply(ctx context.Context, reply <-chan inboundFrame) (frame inboundFrame, received bool, err error) {
	select {
	case frame = <-reply:
		received = true
	case <-ctx.Done():
	case <-s.ctx.Done():
	}
	if !received {
		select {
		case frame = <-reply:
			received = true
		default:
		}
	}
	if err = s.ctx.Err(); err != nil {
		return
	}
	if ctx.Err() != nil && (!received || !errors.Is(context.Cause(ctx), io.EOF)) {
		err = ctx.Err()
	}
	return
}

type nativeControlRejection struct {
	error
	reply json.RawMessage
}

func (nativeControlRejection) Unwrap() error { return ErrHostPermissionRejected }

// ForwardedHostError preserves the original permission decision across the
// JSON-RPC connection to an installed successor.
func ForwardedHostError(err error) any {
	if rejection, ok := err.(nativeControlRejection); ok {
		return rejection.reply
	}
	return map[string]any{"code": -32603, "message": err.Error()}
}

// outboundRequest sends the host a request of the server's own and waits for
// its reply.
func (s *server) outboundRequest(reqCtx context.Context, method string, params any) (json.RawMessage, error) {
	beforeWrite := func(err error) error {
		if method == "formal-gates/nativeChild" {
			return NativeChildBeforeWrite(params, err)
		}
		return err
	}
	if err := reqCtx.Err(); err != nil {
		return nil, beforeWrite(err)
	}
	prefix := pingIDPrefix
	if method != "ping" {
		prefix = requestIDPrefix
	}
	id := prefix + strconv.FormatInt(s.outboundID.Add(1), 10)
	reply := make(chan inboundFrame, 1)
	invocation, _ := reqCtx.Value(ToolCallKey{}).(*ToolCall)
	control := method == nativeControlMethod && invocation != nil
	if control {
		if err := s.waitConfirmation(reqCtx, invocation); err != nil {
			return nil, err
		}
		defer func() {
			s.confirmMu.Lock()
			s.releaseConfirmation(invocation)
			s.confirmMu.Unlock()
		}()
	}
	pending := outboundCall{method: method, reply: reply}
	if method == nativeControlMethod {
		if control && len(invocation.relatedRequestID) != 0 {
			arguments := maps.Clone(jsondoc.Object(params))
			arguments["_meta"] = map[string]any{relatedRequestKey: nativeControlRelation{Request: invocation.relatedRequestID, Control: id}}
			params = arguments
		}
		pending.control = nestedNativeControl(reqCtx, params)
	}
	if method == NativeCommandMethod {
		arguments := maps.Clone(jsondoc.Object(params))
		arguments["_meta"] = map[string]any{relatedRequestKey: nativeControlRelation{Request: invocation.relatedRequestID, Control: id}}
		params = arguments
	}
	if method == "formal-gates/nativeChild" {
		if operation, ok := params.(workflow.ExecutionOperation); ok && operation.Kind == workflow.ExecutionStart {
			if descriptor, err := host.Lookup(operation.Provider); err == nil && descriptor.Children != nil && descriptor.Children.RequiresRootToolAuthority {
				owner, _ := reqCtx.Value(nativeChildStartCaller{}).(*ToolCall)
				if owner == nil {
					owner = invocation
				}
				if owner == nil || len(owner.nativeChildStart) == 0 {
					return nil, fmt.Errorf("HOST_CHILD_PERMISSION_UNAVAILABLE: the original parent call cannot authorize a new child")
				}
				if owner.caller.Provider != operation.Provider || owner.caller.Session != operation.Parent {
					return nil, fmt.Errorf("native child start differs from its original live parent")
				}
				params = struct {
					workflow.ExecutionOperation
					Metadata map[string]json.RawMessage `json:"_meta"`
				}{operation, map[string]json.RawMessage{relatedRequestKey: owner.nativeChildStart}}
			}
		}
	}
	s.confirmMu.Lock()
	if s.transportEOF {
		s.confirmMu.Unlock()
		return nil, beforeWrite(io.EOF)
	}
	s.pendingOutbound[id] = pending
	s.confirmMu.Unlock()
	defer func() {
		s.confirmMu.Lock()
		delete(s.pendingOutbound, id)
		s.confirmMu.Unlock()
	}()
	if err := reqCtx.Err(); err != nil {
		return nil, beforeWrite(err)
	}
	// JSON-RPC params is an object when present; a request without them omits
	// the member, since hosts reject a null params as a malformed frame.
	request := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		request["params"] = params
	}
	if err := s.encode(request); err != nil {
		return nil, err
	}
	frame, _, err := s.waitHostReply(reqCtx, reply)
	if err != nil {
		if reqCtx.Err() != nil && method != "ping" {
			_ = s.encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
		}
		return nil, err
	}
	if len(frame.Error) != 0 {
		failure := fmt.Errorf("host %s failed: %s", method, frame.Error)
		var detail struct{ Data struct{ Code string } }
		if method == nativeControlMethod && json.Unmarshal(frame.Error, &detail) == nil && detail.Data.Code == "HOST_PERMISSION_REJECTED" {
			failure = nativeControlRejection{failure, frame.Error}
		}
		return nil, failure
	}
	return frame.Result, nil
}

// confirmNumber reads the sequence suffix of our own form IDs; the boolean
// answers whether the ID was issued this serve run at all.
func confirmNumber(raw json.RawMessage) (int64, bool) {
	var id string
	if json.Unmarshal(raw, &id) != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(id, confirmationIDPrefix), 10, 64)
	return n, err == nil
}

// routeResponse delivers a host response to the confirmation or outbound
// request that owns its ID. Our own form IDs can arrive before their waiter
// registers (prebuffered input), so the next exact ID is held until its waiter
// asks. A foreign reply rejects a confirmation only when its owner is unambiguous.
func (s *server) routeResponse(frame inboundFrame) {
	var id string
	_ = json.Unmarshal(frame.ID, &id)
	s.confirmMu.Lock()
	defer s.confirmMu.Unlock()
	switch {
	case strings.HasPrefix(id, confirmationIDPrefix):
		n, _ := confirmNumber(frame.ID)
		if waiter, ok := s.pendingConfirm[id]; ok {
			delete(s.pendingConfirm, id)
			waiter <- frame
		} else if n == int64(s.confirmationID.Load())+1 {
			for _, call := range s.calls() {
				call.earlyReplies[id] = frame
			}
		}
	case strings.HasPrefix(id, pingIDPrefix) || strings.HasPrefix(id, requestIDPrefix):
		// A stale reply to our own request is still ours, never foreign.
		if call, waiting := s.pendingOutbound[id]; waiting {
			delete(s.pendingOutbound, id)
			call.reply <- frame
		}
	default:
		calls := s.calls()
		if len(calls) != 1 {
			return
		}
		if len(s.pendingConfirm) == 1 {
			for waitingID, waiter := range s.pendingConfirm {
				delete(s.pendingConfirm, waitingID)
				waiter <- inboundFrame{Error: json.RawMessage(strconv.Quote("native confirmation response belongs to another request"))}
			}
		} else if len(s.pendingConfirm) == 0 {
			calls[0].foreignReply = true
		}
	}
}

// takeNativeControlTool admits the one nested tool prepared for an awaiting
// reverse request while the original foreground call still owns it.
func (s *server) takeNativeControlTool(call *toolCallRequest) bool {
	relation := call.controlRelation
	requestID, err := jsondoc.Decode(relation.Request)
	if err != nil {
		return false
	}
	arguments, err := jsondoc.Decode(call.Arguments)
	if err != nil {
		return false
	}
	s.confirmMu.Lock()
	defer s.confirmMu.Unlock()
	var live bool
	for _, original := range s.calls() {
		if bytes.Equal(original.relatedRequestID, relation.Request) {
			select {
			case <-original.done:
			default:
				live = true
			}
		}
	}
	if !live {
		return false
	}
	for id, awaiting := range s.pendingOutbound {
		expected := awaiting.control
		if expected == nil || expected.controlID != relation.Control || expected.name != call.Name ||
			!jsondoc.ValuesEqual(expected.requestID, requestID) || !jsondoc.ValuesEqual(expected.arguments, arguments) {
			continue
		}
		select {
		case <-expected.done:
			return false
		default:
		}
		awaiting.control = nil
		s.pendingOutbound[id] = awaiting
		return true
	}
	return false
}
