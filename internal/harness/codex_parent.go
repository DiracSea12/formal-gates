package harness

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"formal-gates/internal/commandline"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// CodexParents owns the app-server connections of this application's cross-platform
// executions. Execution.Parent is the persistent identity across connections.
// mu guards only runs and closed: connections open, stop and settle their worker
// replies without it, because a reply may need the window of a caller of Release.
type CodexParents struct {
	Services ExecutionServices
	Check    func(root string, op workflow.ExecutionOperation) error
	mu       sync.Mutex
	runs     map[string]*codexParent
	closed   bool
}

var errCodexParentBinding = errors.New("Codex execution parent differs from its original native binding")

type codexParent struct {
	id, transcript string // set once the native thread is established
	root, runID    string
	services       ExecutionServices
	check          func(string, workflow.ExecutionOperation) error
	runtime        map[string]any
	client         *nativeClient
	ctx            context.Context
	cancel         context.CancelCauseFunc
	opened         chan struct{} // closed once opening succeeded or failed
	done           chan struct{}
	tasks          chan *codexDispatch
	workers        sync.Map       // original child thread id -> *codexWorker
	current        *codexDispatch // owned by the sole reader
	replies        sync.WaitGroup
}

type codexWorker struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (parents *CodexParents) Open(ctx context.Context, root, stateDir string, choice settings.ExecutionChoice, previous string, binding func() (map[string]any, error)) (string, error) {
	if choice.Provider != host.Codex {
		return "", nil
	}
	descriptor, err := host.Lookup(choice.Provider)
	if err != nil {
		return "", err
	}
	if err := descriptor.Children.CheckOptions(choice.Options); err != nil {
		return "", err
	}
	if binding == nil {
		return "", fmt.Errorf("Codex execution parent requires the original native binding")
	}
	original, err := binding()
	if err != nil {
		return "", err
	}
	parent, err := parents.connect(ctx, root, stateDir, previous, original, choice.Model, choice.ReasoningEffort)
	if err != nil {
		return "", err
	}
	return parent.id, nil
}

// connect returns the run's live connection. Concurrent callers share one
// attempt to open it, and a lost connection is replaced on its original thread.
func (parents *CodexParents) connect(ctx context.Context, root, stateDir, previous string, binding map[string]any, model, effort string) (*codexParent, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(stateDir) {
		return nil, fmt.Errorf("Codex execution parent needs its original project and run")
	}
	if binding["provider"] != host.Codex || codexBindingHome(binding) == "" {
		return nil, fmt.Errorf("Codex execution parent has no frozen configuration")
	}
	p := &codexParent{
		root: root, runID: filepath.Base(stateDir), services: parents.Services, check: parents.Check,
		runtime: binding, opened: make(chan struct{}), done: make(chan struct{}), tasks: make(chan *codexDispatch),
	}
	p.ctx, p.cancel = context.WithCancelCause(context.Background())
	var ended *codexParent
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		current, err := parents.claim(stateDir, ended, p)
		if err != nil {
			return nil, err
		}
		if current == p {
			if err := parents.establish(p, ended, stateDir, previous, model, effort); err != nil {
				return nil, err
			}
			return p, nil
		}
		if !jsondoc.ValuesEqual(binding, current.runtime) {
			return nil, errCodexParentBinding
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-current.opened:
		}
		// Every caller of a failed attempt receives its original cause.
		if current.id == "" {
			return nil, context.Cause(current.ctx)
		}
		if previous != "" && previous != current.id {
			return nil, errCodexParentBinding
		}
		if current.ctx.Err() == nil {
			return current, nil
		}
		// The lost connection owns the thread until its replies have settled.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-current.done:
		}
		ended, previous = current, current.id
	}
}

// claim publishes p as the run's connection unless another one than its ended
// predecessor is already published, which it returns instead.
func (parents *CodexParents) claim(stateDir string, ended, p *codexParent) (*codexParent, error) {
	parents.mu.Lock()
	defer parents.mu.Unlock()
	if parents.closed {
		return nil, fmt.Errorf("Codex execution parent is closed")
	}
	if current := parents.runs[stateDir]; current != nil && current != ended {
		return current, nil
	}
	if parents.runs == nil {
		parents.runs = make(map[string]*codexParent)
	}
	parents.runs[stateDir] = p
	return p, nil
}

// establish opens the claimed connection. A failure gives the run back to the
// ended predecessor, whose thread the next attempt resumes.
func (parents *CodexParents) establish(p, ended *codexParent, stateDir, previous, model, effort string) error {
	defer close(p.opened)
	dir := filepath.Join(stateDir, "payloads", "codex")
	release, err := coordination.AcquirePath(filepath.Join(dir, "owner.lock"), "Codex execution parent")
	if err == nil {
		if err = p.open(p.root, dir, previous, model, effort); err == nil {
			go p.serve(release)
			return nil
		}
		if p.client != nil {
			p.client.close()
		}
		release()
	}
	p.cancel(err)
	close(p.done)
	parents.mu.Lock()
	defer parents.mu.Unlock()
	if ended == nil {
		delete(parents.runs, stateDir)
	} else {
		parents.runs[stateDir] = ended
	}
	return err
}

// live returns the run's established connection to its original parent thread.
func (parents *CodexParents) live(stateDir, id string) *codexParent {
	parents.mu.Lock()
	p := parents.runs[stateDir]
	parents.mu.Unlock()
	if p == nil {
		return nil
	}
	select {
	case <-p.opened:
	default:
		return nil
	}
	if p.id != id || p.ctx.Err() != nil {
		return nil
	}
	return p
}

func (p *codexParent) open(root, dir, previous, model, effort string) error {
	request := map[string]any{"binding": p.runtime, "workspace": root, "read_only": true, "model": model}
	dispatch, err := newNativeDispatch(request, dir, codexPaths.capture)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	hook := commandline.QuoteArg(executable) + " harness codex-parent-permission"
	hooks := nativeHooks{
		respond:      p.respond,
		deferReverse: p.routeWorker,
		// The terminal turn, not an intermediate error notification, settles
		// dispatch. The child rollout separately owns its termination.
		observeError: func(params map[string]any) bool { return params["turnId"] != nil },
	}
	p.client, _, err = openCodexClient(dispatch, hooks, []string{"-c", codexPreToolUse(hook)})
	if err != nil {
		return err
	}
	params := codexThreadParams(dispatch, false)
	params["approvalPolicy"] = "never"
	config := params["config"].(map[string]any)
	config["features.multi_agent_v2.enabled"] = true
	config["features.multi_agent_v2.non_code_mode_only"] = false
	config["features.multi_agent_v2_dynamic_tools"] = true
	config["features.code_mode.enabled"] = true
	config["features.code_mode.direct_only_tool_namespaces"] = []string{"functions"}
	if effort != "" {
		config["model_reasoning_effort"] = effort
	}
	opened, err := openCodexThread(p.client, params, previous, []any{codexDispatchDeclaration(), codexWorkerDeclaration()})
	if err != nil {
		return err
	}
	thread := jsondoc.Get(opened, "thread")
	id, _ := jsondoc.Get(thread, "id").(string)
	transcript, _ := jsondoc.Get(thread, "path").(string)
	if id == "" || previous != "" && previous != id || transcript == "" || jsondoc.Get(thread, "source") != "vscode" {
		return fmt.Errorf("Codex did not return its original persistent parent")
	}
	if err = codexCheckConfiguration(request, opened, id); err != nil {
		return err
	}
	if jsondoc.Get(opened, "approvalPolicy") != "never" || effort != "" && jsondoc.Get(opened, "reasoningEffort") != effort {
		return fmt.Errorf("Codex parent approval policy or reasoning effort differs from its requested settings")
	}
	p.id, p.transcript = id, transcript
	return nil
}

func (p *codexParent) registerWorker(session string) context.Context {
	var worker codexWorker
	worker.ctx, worker.cancel = context.WithCancel(p.ctx)
	actual, exists := p.workers.LoadOrStore(session, &worker)
	if exists {
		worker.cancel()
	}
	return actual.(*codexWorker).ctx
}

func (p *codexParent) releaseWorker(session string) {
	if registered, ok := p.workers.LoadAndDelete(session); ok {
		registered.(*codexWorker).cancel()
	}
}

func (p *codexParent) stop() {
	p.cancel(context.Canceled)
	<-p.opened
	if p.client != nil {
		p.client.close()
	}
}

// Release stops the transport before workspace removal. Worker replies may
// need the cleanup window, so retire the connection asynchronously after done.
func (parents *CodexParents) Release(stateDir string) {
	parents.mu.Lock()
	p := parents.runs[stateDir]
	parents.mu.Unlock()
	if p == nil {
		return
	}
	p.stop()
	go func() {
		<-p.done
		parents.mu.Lock()
		defer parents.mu.Unlock()
		if parents.runs[stateDir] == p {
			delete(parents.runs, stateDir)
		}
	}()
}

func (parents *CodexParents) Close() {
	parents.mu.Lock()
	parents.closed = true
	connections := slices.Collect(maps.Values(parents.runs))
	parents.mu.Unlock()
	for _, p := range connections {
		p.stop()
		<-p.done
	}
}

// The reader accepts a new operation only after the previous parent turn
// completes. Worker requests stay on the same client and may outlive that turn.
func (p *codexParent) serve(release func()) {
	defer close(p.done)
	defer release()
	defer p.replies.Wait()
	defer p.client.close()
	for p.ctx.Err() == nil {
		select {
		case <-p.ctx.Done():
			return
		case <-p.client.messages.notify:
			if _, err := p.client.receive(nil); err != nil {
				p.cancel(err)
			}
		case task := <-p.tasks:
			p.run(task)
		}
	}
}

// A held user question cannot stall another child or the parent message stream.
func (p *codexParent) routeWorker(message map[string]any) bool {
	id, _ := jsondoc.Get(message["params"], "threadId").(string)
	task := p.current
	if id == p.id && task != nil && task.turn == "" {
		task.early = append(task.early, message)
		return true
	}
	if id == p.id || p.id == "" || id == "" {
		return false
	}
	p.replies.Add(1)
	go func() {
		defer p.replies.Done()
		if err := p.client.answerReverse(message); err != nil {
			p.cancel(err)
			p.client.messages.put(p.client.closureMessage(err.Error()))
		}
	}()
	return true
}

func (p *codexParent) respond(method string, raw any) (*nativeReply, error) {
	params := jsondoc.Object(raw)
	caller := host.Call{
		Provider: host.Codex,
		Session:  nativeSelectionString(params["threadId"]),
		Turn:     nativeSelectionString(params["turnId"]),
		CallID:   nativeSelectionString(params["callId"]),
	}
	if method != "item/tool/call" || caller.Session == "" || caller.Turn == "" || caller.CallID == "" {
		return nil, nil
	}
	if caller.Session == p.id {
		return p.dispatchReply(caller, params)
	}
	if params["tool"] != host.WorkerTool || params["namespace"] != nil && params["namespace"] != "" {
		return nil, nil
	}
	caller.Parent, caller.ManagedChild = p.id, true
	return p.workerReply(caller, jsondoc.Object(params["arguments"])), nil
}

func codexToolResult(success bool, content string) *nativeReply {
	result := map[string]any{"success": success, "contentItems": []any{map[string]any{"type": "inputText", "text": content}}}
	return &nativeReply{payload: map[string]any{"result": result}, status: "tool-result"}
}
