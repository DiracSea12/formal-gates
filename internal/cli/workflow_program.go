package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"formal-gates/internal/harness"
)

const (
	// connectedWorkflowProgram carries the original host's process ID to a
	// program that is started by its predecessor instead of the host.
	connectedWorkflowProgram    = "FORMAL_GATES_CONNECTED_WORKFLOW_PROGRAM"
	workflowProgramCallMethod   = "formal-gates/programCall"
	workflowProgramOwnerMethod  = "formal-gates/programOwner"
	workflowProgramDisplayRelay = "formal-gates/confirmationDisplayRelay"
)

type workflowProgramCall struct {
	Launcher  string          `json:"launcher"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Metadata  json.RawMessage `json:"metadata"`
}

// workflowProgramReply reads the reply of the program that ran a call. A
// failure keeps the facts its reply carries.
func workflowProgramReply(raw json.RawMessage, err error) (harness.MCPToolResult, error) {
	if err != nil {
		return harness.MCPToolResult{}, err
	}
	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		Metadata   map[string]any  `json:"_meta"`
		IsError    bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return harness.MCPToolResult{}, err
	}
	reply := harness.MCPToolResult{Metadata: result.Metadata}
	for _, part := range result.Content {
		reply.Text += part.Text
	}
	if len(result.Structured) != 0 {
		reply.Program = result.Structured
	}
	if result.IsError {
		err := errors.New(reply.Text)
		reply.Text = ""
		return reply, err
	}
	return reply, nil
}

func workflowProgramRelaysDisplay(channel *harness.HostChannel) bool {
	var params map[string]json.RawMessage
	return json.Unmarshal(channel.Initialization(), &params) == nil &&
		string(params[workflowProgramDisplayRelay]) == "true"
}

type workflowProgramOwner struct {
	Scope      string `json:"scope"`
	Generation uint64 `json:"generation"`
	Release    bool   `json:"release,omitempty"`
}

// workflowPrograms belongs to the host connection. Its programs never start
// another serve. A replaced image stays attached while it owns work.
type workflowPrograms struct {
	ctx          context.Context
	channel      *harness.HostChannel
	hostProcess  int
	diagnostics  io.Writer
	root, target string
	start        sync.Mutex
	mu           sync.Mutex
	current      map[string]*workflowProgram
	live         map[*workflowProgram]bool
}

func (programs *workflowPrograms) owner(scope string, generation uint64, relation string) *workflowProgram {
	programs.mu.Lock()
	defer programs.mu.Unlock()
	for program := range programs.live {
		if program.pin(scope, generation, relation) {
			return program
		}
	}
	return nil
}

func (programs *workflowPrograms) hasPrograms() bool {
	programs.mu.Lock()
	defer programs.mu.Unlock()
	return len(programs.live) != 0
}

func (programs *workflowPrograms) latest(ctx context.Context, launcher string) (*workflowProgram, error) {
	programs.start.Lock()
	defer programs.start.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := programs.ctx.Err(); err != nil {
		return nil, err
	}
	launcher = filepath.Clean(launcher)
	key := launcher
	if os.PathSeparator == '\\' {
		key = strings.ToLower(key)
	}
	programs.mu.Lock()
	current := programs.current[key]
	programs.mu.Unlock()
	image := workflowExecutableInfo(launcher)
	if current != nil && current.image != nil && image != nil && os.SameFile(current.image, image) && current.pin("", 0, "") {
		return current, nil
	}
	program, err := programs.startProgram(launcher)
	if err != nil {
		return nil, err
	}
	program.image = image
	if !program.pin("", 0, "") {
		return nil, fmt.Errorf("installed successor program exited")
	}
	programs.mu.Lock()
	programs.current[key] = program
	programs.live[program] = true
	programs.mu.Unlock()
	if current != nil {
		current.retire()
	}
	go func() {
		<-program.done
		programs.mu.Lock()
		delete(programs.live, program)
		programs.mu.Unlock()
	}()
	return program, nil
}

func (programs *workflowPrograms) call(ctx context.Context, sender *workflowProgram, request workflowProgramCall) (json.RawMessage, error) {
	program, err := programs.latest(ctx, request.Launcher)
	if err != nil {
		return nil, err
	}
	if program == sender {
		program.release()
		return nil, fmt.Errorf("installed successor still uses the requesting program image")
	}
	return program.callPinned(ctx, request)
}

func (programs *workflowPrograms) forward(ctx context.Context, sender *workflowProgram, method string, params json.RawMessage) (json.RawMessage, error) {
	switch method {
	case workflowProgramOwnerMethod:
		var owner workflowProgramOwner
		if err := json.Unmarshal(params, &owner); err != nil {
			return nil, err
		}
		sender.setOwner(owner)
		return json.RawMessage("{}"), nil
	case workflowProgramCallMethod:
		var request workflowProgramCall
		if err := json.Unmarshal(params, &request); err != nil {
			return nil, err
		}
		return programs.call(ctx, sender, request)
	default:
		return programs.channel.Forward(ctx, method, params)
	}
}

func (programs *workflowPrograms) close() {
	programs.start.Lock()
	programs.mu.Lock()
	var remaining []*workflowProgram
	for program := range programs.live {
		remaining = append(remaining, program)
	}
	programs.mu.Unlock()
	programs.start.Unlock()
	for _, program := range remaining {
		program.Close()
	}
}

func workflowControlIdentity(metadata json.RawMessage) string {
	var fields struct {
		Relation struct {
			Request json.RawMessage `json:"request"`
			Control string          `json:"control"`
		} `json:"formal-gates/related-request-id"`
	}
	if relation := &fields.Relation; json.Unmarshal(metadata, &fields) == nil && relation.Control != "" {
		return string(relation.Request) + "\x00" + relation.Control
	}
	return ""
}

// workflowProgram keeps the installed successor on the original host channel.
// IDs are local to this pipe; host requests and answers retain their real owner.
type workflowProgram struct {
	input       io.WriteCloser
	encoder     *json.Encoder
	writeMu     sync.Mutex
	mu          sync.Mutex
	pending     map[uint64]chan programFrame
	forwarded   map[string]programForward
	sequence    atomic.Uint64
	done        chan struct{}
	command     *exec.Cmd
	forward     func(context.Context, *workflowProgram, string, json.RawMessage) (json.RawMessage, error)
	owners      map[string]uint64
	ctx         context.Context
	stopOnClose func() bool
	image       os.FileInfo
	calls       int
	retiring    bool
	closing     bool
}

type programForward struct {
	cancel  context.CancelFunc
	control string
}

type programFrame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

func (programs *workflowPrograms) startProgram(binary string) (*workflowProgram, error) {
	initialization := programs.channel.Initialization()
	if programs.channel.SupportsConfirmationDisplay() {
		var params map[string]json.RawMessage
		if err := json.Unmarshal(initialization, &params); err != nil {
			return nil, err
		}
		params[workflowProgramDisplayRelay] = json.RawMessage("true")
		initialization, _ = json.Marshal(params)
	}
	command := exec.Command(binary, "workflow", "serve", "--root", programs.root, "--package-root", programs.target)
	command.Env = append(os.Environ(), fmt.Sprintf("%s=%d", connectedWorkflowProgram, programs.hostProcess))
	input, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := command.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	command.Stderr = programs.diagnostics
	if err := command.Start(); err != nil {
		input.Close()
		output.Close()
		return nil, err
	}
	p := &workflowProgram{input: input, encoder: json.NewEncoder(input), pending: map[uint64]chan programFrame{}, forwarded: map[string]programForward{}, owners: map[string]uint64{}, done: make(chan struct{}), command: command, forward: programs.forward, ctx: programs.ctx}
	p.stopOnClose = context.AfterFunc(programs.ctx, func() { _ = input.Close() })
	go p.read(output)
	if _, err := p.request(programs.ctx, "initialize", initialization); err != nil {
		p.Close()
		return nil, err
	}
	if err := p.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func (p *workflowProgram) send(value any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.encoder.Encode(value)
}

func (p *workflowProgram) read(output io.Reader) {
	defer close(p.done)
	defer p.command.Wait()
	defer p.input.Close()
	defer p.stopOnClose()
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, pending := range p.forwarded {
			pending.cancel()
		}
	}()
	decoder := json.NewDecoder(output)
	for {
		var frame programFrame
		if err := decoder.Decode(&frame); err != nil {
			return
		}
		if frame.Method != "" {
			if frame.Method == "notifications/cancelled" {
				var cancellation struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				if json.Unmarshal(frame.Params, &cancellation) == nil {
					p.mu.Lock()
					cancel := p.forwarded[string(cancellation.RequestID)].cancel
					p.mu.Unlock()
					if cancel != nil {
						cancel()
					}
				}
				continue
			}
			if len(frame.ID) == 0 {
				continue
			}
			requestCtx, cancel := context.WithCancel(p.ctx)
			var control string
			if frame.Method == "formal-gates/nativeControl" {
				var params struct {
					Metadata json.RawMessage `json:"_meta"`
				}
				_ = json.Unmarshal(frame.Params, &params)
				control = workflowControlIdentity(params.Metadata)
			}
			p.mu.Lock()
			p.forwarded[string(frame.ID)] = programForward{cancel: cancel, control: control}
			p.mu.Unlock()
			go func(frame programFrame) {
				defer cancel()
				defer func() {
					p.mu.Lock()
					delete(p.forwarded, string(frame.ID))
					p.closeIfIdle()
					p.mu.Unlock()
				}()
				value, err := p.forward(requestCtx, p, frame.Method, frame.Params)
				response := map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": value}
				if err != nil {
					delete(response, "result")
					response["error"] = harness.ForwardedHostError(err)
				}
				_ = p.send(response)
			}(frame)
			continue
		}
		var id uint64
		if json.Unmarshal(frame.ID, &id) != nil {
			continue
		}
		p.mu.Lock()
		reply := p.pending[id]
		delete(p.pending, id)
		p.closeIfIdle()
		p.mu.Unlock()
		if reply != nil {
			reply <- frame
		}
	}
}

func (p *workflowProgram) pin(scope string, generation uint64, relation string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing || !p.running() {
		return false
	}
	if relation != "" {
		for _, pending := range p.forwarded {
			if pending.control == relation {
				p.calls++
				return true
			}
		}
		return false
	}
	if scope != "" {
		if current, ok := p.owners[scope]; !ok || current != generation {
			return false
		}
	}
	p.calls++
	return true
}

func (p *workflowProgram) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *workflowProgram) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls--
	p.closeIfIdle()
}

func (p *workflowProgram) setOwner(owner workflowProgramOwner) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if owner.Release {
		delete(p.owners, owner.Scope)
	} else {
		p.owners[owner.Scope] = owner.Generation
	}
}

func (p *workflowProgram) retire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retiring = true
	p.closeIfIdle()
}

func (p *workflowProgram) closeIfIdle() {
	if p.retiring && !p.closing && p.calls == 0 && len(p.owners) == 0 && len(p.pending) == 0 && len(p.forwarded) == 0 {
		p.closing = true
		_ = p.input.Close()
	}
}

func (p *workflowProgram) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := p.sequence.Add(1)
	reply := make(chan programFrame, 1)
	p.mu.Lock()
	p.pending[id] = reply
	p.mu.Unlock()
	if err := p.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		p.mu.Lock()
		delete(p.pending, id)
		p.closeIfIdle()
		p.mu.Unlock()
		return nil, err
	}
	select {
	case frame := <-reply:
		if len(frame.Error) > 0 {
			return nil, fmt.Errorf("successor program: %s", frame.Error)
		}
		return frame.Result, nil
	case <-ctx.Done():
		_ = p.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
		return nil, ctx.Err()
	case <-p.done:
		return nil, fmt.Errorf("installed successor program exited")
	}
}

func (p *workflowProgram) callPinned(ctx context.Context, request workflowProgramCall) (json.RawMessage, error) {
	defer p.release()
	return p.request(ctx, "tools/call", map[string]any{"name": request.Tool, "arguments": request.Arguments, "_meta": request.Metadata})
}

func (p *workflowProgram) Close() {
	p.stopOnClose()
	_ = p.input.Close()
	<-p.done
}
