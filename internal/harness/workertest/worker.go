// Package workertest reconstructs issued worker calls from native fixtures.
package workertest

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
)

func Tool(directory, operation, session string, arguments json.RawMessage, service harness.ExecutionServices) (any, error) {
	op, caller, err := testkit.IssuedWorkerCall(directory, host.Call{Session: session}, service.Reference)
	if err != nil {
		return nil, err
	}
	read, err := harness.OpenHostWorker(op, caller)
	if err != nil {
		return nil, err
	}
	return read.InvokeTool(context.Background(), operation, arguments, service)
}

// Input serves the child's question on an MCP connection while its controlling
// conversation answers the held form of the same run.
func Input(ctx context.Context, run, directory string, caller host.Call, arguments json.RawMessage, confirm func(any) error, verify func() error, service harness.ExecutionServices) (any, error) {
	op, caller, err := testkit.IssuedWorkerCall(directory, caller, service.Reference)
	if err != nil {
		return nil, err
	}
	read, err := harness.OpenHostWorker(op, caller)
	if err != nil {
		return nil, err
	}
	reference, err := host.ReadChildInvocation(op.Reference.Provider, op.Reference.Payload)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	in, requests := io.Pipe()
	done := make(chan struct{})
	var value any
	var callErr error
	go func() {
		defer close(done)
		mcp.ServeToolsWithContext(ctx, in, io.Discard, io.Discard, nil, func(callCtx context.Context, _ string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
			defer cancel()
			value, callErr = read.InvokeInput(callCtx, arguments, testkit.ReloadWorkerAfterInput(directory, service.Reference, verify), service)
			return value, callErr
		}, nil, nil)
	}()
	encoder := json.NewEncoder(requests)
	for _, frame := range []map[string]any{
		{"id": 1, "method": "initialize", "params": map[string]any{}},
		{"id": 2, "method": "tools/call", "params": map[string]any{"name": host.WorkerTool, "arguments": map[string]any{}}},
	} {
		if err := encoder.Encode(frame); err != nil {
			return nil, err
		}
	}
	for {
		answered, err := harness.RelayNativeInteractions(run, "controller", nil, confirm, nil, host.Call{Provider: reference.Provider, Session: reference.Parent})
		if err != nil {
			return nil, err
		}
		if answered {
			break
		}
		select {
		case <-done:
			return value, callErr
		case <-time.After(10 * time.Millisecond):
		}
	}
	<-done
	return value, callErr
}
