package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// HostChannel carries the serve's server-initiated requests to its host: a
// supervisor pings the host through it while the serve blocks, and workflow
// calls dispatch native children and native controls the host advertised.
// Ping fails when no serve holds the channel, the transport is closed, or the
// context expires.
type HostChannel struct {
	initial atomic.Pointer[json.RawMessage]
	forward atomic.Pointer[func(context.Context, string, any) (json.RawMessage, error)]
	App     *App
	app     atomic.Bool
	// WorkflowScope resolves a public root/run selection through its workflow owner.
	WorkflowScope   func(name string, arguments json.RawMessage, caller host.Call) string
	ping            atomic.Pointer[func(context.Context) error]
	child           atomic.Pointer[func(context.Context, any) (json.RawMessage, error)]
	childProvider   atomic.Pointer[string]
	wakeProvider    atomic.Pointer[string]
	control         atomic.Pointer[func(context.Context, any) (json.RawMessage, error)]
	controlProvider atomic.Pointer[string]
	commandProvider atomic.Pointer[string]
	display         atomic.Pointer[nativeHostCapability]
	confirm         atomic.Pointer[func(context.Context, string, any) error]

	// Closed ends the connection owner before outstanding calls are joined.
	Closed func()
}

const NativeWakeMethod = "formal-gates/wakeParent"
const NativeCommandMethod = "formal-gates/nativeCommand"
const nativeControlMethod = "formal-gates/nativeControl"
const NativeConfirmationDisplay = "formal-gates/confirmation-display"
const NativeConfirmationReceiptTool = "record_confirmation_display"

var errNativeControlUnavailable = errors.New("HOST_PERMISSION_UNAVAILABLE: this host connection has not advertised native control execution; the original Ask remains pending")
var errNativeControlRequestUnavailable = errors.New("HOST_PERMISSION_UNAVAILABLE: no original live host permission call is available; the original Ask remains pending")

// ErrHostPermissionRejected reports the host's explicit rejection of this
// permission request, by the user or the host's own policy. Adapters may
// wrap it, but must not map cancellation, timeout, disconnection, a missing
// channel, abort or validation failure to it.
var ErrHostPermissionRejected = errors.New("host rejected the permission request")

type nativeHostCapability struct {
	Provider string `json:"provider"`
	Version  int    `json:"version"`
}

// Forward retains the original host as the authority when an upgraded program
// takes over the same connection.
func (p *HostChannel) Forward(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == nativeControlMethod && p.controlProvider.Load() == nil {
		return nil, errNativeControlUnavailable
	}
	if method == NativeCommandMethod && !p.NativeCommandReady(ctx) {
		return nil, fmt.Errorf("HOST_COMMAND_UNAVAILABLE: the original live native command source is unavailable")
	}
	if impl := p.forward.Load(); impl != nil {
		return (*impl)(ctx, method, params)
	}
	return nil, io.EOF
}

func (p *HostChannel) NativeCommandReady(ctx context.Context) bool {
	call, _ := ctx.Value(ToolCallKey{}).(*ToolCall)
	provider := p.commandProvider.Load()
	return provider != nil && call != nil && call.caller.Provider == *provider && call.caller.DirectCommands &&
		len(call.relatedRequestID) != 0 && ctx.Err() == nil
}

func (p *HostChannel) Initialization() json.RawMessage {
	if raw := p.initial.Load(); raw != nil {
		return append(json.RawMessage(nil), (*raw)...)
	}
	return nil
}

// App is a local resource and its tool declarations for the same MCP service.
type App struct {
	Client    string
	URI, HTML string
	Tools     []any
}

func (p *HostChannel) SupportsMCPApp() bool {
	return p != nil && p.app.Load()
}

func (p *HostChannel) NativeConfirmationDisplayVersion(provider string) int {
	if display := p.display.Load(); display != nil && display.Provider == provider {
		return display.Version
	}
	return 0
}

func (p *HostChannel) SupportsConfirmationDisplay() bool {
	return p != nil && (p.app.Load() || p.display.Load() != nil)
}

func (p *HostChannel) NativeControl(ctx context.Context, request any) (json.RawMessage, error) {
	impl := p.control.Load()
	if impl == nil || p.controlProvider.Load() == nil {
		return nil, errNativeControlUnavailable
	}
	invocation, _ := ctx.Value(ToolCallKey{}).(*ToolCall)
	if invocation == nil || len(invocation.relatedRequestID) == 0 {
		return nil, errNativeControlRequestUnavailable
	}
	arguments, ok := request.(map[string]any)
	if !ok || arguments == nil {
		return nil, errors.New("native control requires object arguments")
	}
	return (*impl)(ctx, arguments)
}

func (p *HostChannel) SupportsForms() bool {
	return p.confirm.Load() != nil
}

// Confirm uses the live connection's form owner, independently of a tools/call.
// The original form encoder and reply decoder also serve foreground questions.
func (p *HostChannel) Confirm(ctx context.Context, scope string, value any) error {
	if impl := p.confirm.Load(); impl != nil {
		return (*impl)(ctx, scope, value)
	}
	return fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: the original host connection is unavailable")
}

func (p *HostChannel) SupportsNativeChild(provider string) bool {
	actual := p.childProvider.Load()
	return actual != nil && *actual == provider
}

func (p *HostChannel) SupportsNativeWake(provider string) bool {
	actual := p.wakeProvider.Load()
	return actual != nil && *actual == provider && p.SupportsNativeChild(provider)
}

// NativeStopNotSentError reports a stop that never reached the host.
type NativeStopNotSentError struct{ error }

func (err NativeStopNotSentError) Unwrap() error { return err.error }

// NativeChildBeforeWrite marks a stop request that failed before it was written.
func NativeChildBeforeWrite(request any, err error) error {
	if operation, ok := request.(workflow.ExecutionOperation); ok && operation.Kind == workflow.ExecutionStop && operation.StopDelivery != 0 {
		return NativeStopNotSentError{err}
	}
	return err
}

func (p *HostChannel) NativeChild(ctx context.Context, request any) (json.RawMessage, error) {
	if impl := p.child.Load(); impl != nil && p.childProvider.Load() != nil {
		return (*impl)(ctx, request)
	}
	return nil, NativeChildBeforeWrite(request, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: this host connection has not advertised native child dispatch"))
}

func (p *HostChannel) Ping(ctx context.Context) error {
	if impl := p.ping.Load(); impl != nil {
		return (*impl)(ctx)
	}
	return fmt.Errorf("the serve transport is not running")
}

func (p *HostChannel) bind(ping func(context.Context) error) { p.ping.Store(&ping) }

func (p *HostChannel) unbind() {
	p.forward.Store(nil)
	p.initial.Store(nil)
	p.ping.Store(nil)
	p.child.Store(nil)
	p.childProvider.Store(nil)
	p.wakeProvider.Store(nil)
	p.control.Store(nil)
	p.controlProvider.Store(nil)
	p.commandProvider.Store(nil)
	p.display.Store(nil)
	p.confirm.Store(nil)
	p.app.Store(false)
}

func (app *App) resource(method string, raw json.RawMessage) (any, error) {
	if method == "resources/list" {
		return map[string]any{"resources": []any{}}, nil
	}
	if method == "resources/templates/list" {
		return map[string]any{"resourceTemplates": []any{}}, nil
	}
	var params struct{ URI string }
	if err := json.Unmarshal(raw, &params); err != nil || params.URI != app.URI {
		return nil, fmt.Errorf("unknown MCP App resource")
	}
	return map[string]any{"contents": []any{map[string]any{
		"uri": app.URI, "mimeType": "text/html;profile=mcp-app", "text": app.HTML,
	}}}, nil
}
