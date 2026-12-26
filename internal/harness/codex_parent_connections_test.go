package harness

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// codexThreadGate holds a peer's thread request until the test answers it.
type codexThreadGate struct{ net.Listener }

func newCodexThreadGate(t *testing.T) codexThreadGate {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return codexThreadGate{listener}
}

// arrival returns once a peer waits at the gate. The returned function either
// lets its thread open or ends the peer without a response.
func (gate codexThreadGate) arrival(t *testing.T) func(pass bool) {
	t.Helper()
	if err := gate.Listener.(*net.TCPListener).SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	held, err := gate.Accept()
	if err != nil {
		t.Fatal("no peer reached its thread request", err)
	}
	answer := func(pass bool) {
		if !pass {
			_, _ = held.Write([]byte{0})
		}
		held.Close()
	}
	t.Cleanup(func() { held.Close() })
	return answer
}

func codexThreadGatePassed(address string) bool {
	held, err := net.Dial("tcp", address)
	if err != nil {
		panic(err)
	}
	defer held.Close()
	refused, _ := io.Copy(io.Discard, held)
	return refused == 0
}

func awaitSignal[T any](t *testing.T, signal <-chan T, failure string) T {
	t.Helper()
	select {
	case value := <-signal:
		return value
	case <-time.After(20 * time.Second):
		t.Fatal(failure)
		panic("unreachable")
	}
}

// newCodexParents stops its connections before their directories are removed.
func newCodexParents(t *testing.T) *CodexParents {
	t.TempDir()
	parents := &CodexParents{}
	t.Cleanup(parents.Close)
	return parents
}

type codexConnectionFixture struct {
	stateDir, workspace string
	binding             map[string]any
}

func newCodexConnectionFixture(t *testing.T, gate string) codexConnectionFixture {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture := codexConnectionFixture{stateDir: t.TempDir(), workspace: t.TempDir()}
	fixture.binding, err = NativeBinding(host.Codex, settings.Values{Native: map[string]string{
		"codexExecutable": executable, "codexHome": fixture.stateDir, "codexConfigRoot": fixture.stateDir,
	}})
	if err != nil {
		t.Fatal(err)
	}
	environment := jsondoc.Object(fixture.binding["environment"])
	environment["FORMAL_GATES_CODEX_PROFILE_PEER"] = filepath.Join(fixture.stateDir, "peer.jsonl")
	if gate != "" {
		environment["FORMAL_GATES_CODEX_PROFILE_GATE"] = gate
	}
	return fixture
}

type codexConnectResult struct {
	parent *codexParent
	err    error
}

func (fixture codexConnectionFixture) connect(ctx context.Context, parents *CodexParents) <-chan codexConnectResult {
	result := make(chan codexConnectResult, 1)
	go func() {
		p, err := parents.connect(ctx, fixture.workspace, fixture.stateDir, "", fixture.binding, "profile-model", "low")
		result <- codexConnectResult{p, err}
	}()
	return result
}

func (fixture codexConnectionFixture) open(t *testing.T, parents *CodexParents) *codexParent {
	t.Helper()
	opened := awaitSignal(t, fixture.connect(t.Context(), parents), "the connection did not open")
	if opened.err != nil {
		t.Fatal(opened.err)
	}
	return opened.parent
}

// observedContext reports when its holder checks the context or waits on it.
type observedContext struct {
	context.Context
	checked, waited chan struct{}
}

func newObservedContext(ctx context.Context) observedContext {
	return observedContext{ctx, make(chan struct{}, 1), make(chan struct{}, 1)}
}

func (ctx observedContext) Err() error {
	select {
	case ctx.checked <- struct{}{}:
	default:
	}
	return ctx.Context.Err()
}

func (ctx observedContext) Done() <-chan struct{} {
	select {
	case ctx.waited <- struct{}{}:
	default:
	}
	return ctx.Context.Done()
}

// openedConnection is the signal of a connection whose thread is established.
func openedConnection() chan struct{} {
	opened := make(chan struct{})
	close(opened)
	return opened
}

func inBackground(action func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		action()
	}()
	return done
}

func TestCodexParentSlowConnectionLeavesOtherRunsAvailable(t *testing.T) {
	parents := newCodexParents(t)
	op, _ := issuedCodexParentOperation(t)
	op.Kind = workflow.ExecutionStart
	creationRollout(t, op.Workspace, op.Parent, parentCellRollout("parent-turn", codexDispatchCell)+creationActivity(op.Parent, "/root/worker", creationChild))
	creationRollout(t, op.Workspace, creationChild, creationIdentity(creationChild, op.Parent, "/root/worker")+
		creationRecord("event_msg", map[string]string{"type": "task_started", "turn_id": "child-turn"})+
		creationRecord("turn_context", map[string]string{"turn_id": "child-turn", "model": op.Choice.Model, "effort": op.Choice.ReasoningEffort, "cwd": op.Workspace}))
	other := newCodexConnectionFixture(t, "")
	connected := other.open(t, parents)

	gate := newCodexThreadGate(t)
	slow := newCodexConnectionFixture(t, gate.Addr().String())
	opening := slow.connect(t.Context(), parents)
	answer := gate.arrival(t)

	awaitSignal(t, inBackground(func() {
		if fact, err := parents.Perform(t.Context(), op); err != nil || fact.Kind != workflow.ExecutionRunning {
			t.Error("another run lost its registered child", fact.Kind, err)
		}
	}), "another run's dispatch waited for the slow connection")
	if again := other.open(t, parents); again != connected {
		t.Fatal("another run replaced its live connection")
	}
	awaitSignal(t, inBackground(func() { parents.Release(other.stateDir) }), "another run's cleanup waited for the slow connection")

	answer(true)
	if result := awaitSignal(t, opening, "the slow connection did not finish"); result.err != nil {
		t.Fatal(result.err)
	}
}

// Workspace cleanup holds the run's write window while it releases the
// connection. A worker reply already admitted to that connection waits for the
// same window, so nobody may hold up the release until the reply has settled.
func TestCodexParentReleaseProceedsWhileReplyNeedsItsWindow(t *testing.T) {
	for _, stopping := range []string{"reconnect", "close"} {
		t.Run(stopping, func(t *testing.T) {
			var window sync.Mutex
			admitted := make(chan struct{})
			parents := newCodexParents(t)
			parents.Services = ExecutionServices{
				ResolveWorker: func(context.Context, string, string, host.Call) (workflow.ExecutionOperation, error) {
					close(admitted)
					window.Lock()
					defer window.Unlock()
					return workflow.ExecutionOperation{}, errors.New("the execution has ended")
				},
			}
			fixture := newCodexConnectionFixture(t, "")
			p := fixture.open(t, parents)

			window.Lock()
			leaveWindow := sync.OnceFunc(window.Unlock)
			t.Cleanup(leaveWindow)
			p.client.messages.put(map[string]any{"id": "worker-call", "method": "item/tool/call", "params": map[string]any{
				"threadId": creationChild, "turnId": "child-turn", "callId": "call", "tool": "worker",
				"arguments": map[string]any{"operation": "workspace", "arguments": map[string]any{"action": "context"}},
			}})
			awaitSignal(t, admitted, "the worker call did not reach its run")

			var settled func()
			if stopping == "close" {
				closed := inBackground(parents.Close)
				awaitSignal(t, p.ctx.Done(), "shutdown did not stop the connection")
				settled = func() { awaitSignal(t, closed, "shutdown did not finish") }
			} else {
				p.client.close()
				awaitSignal(t, p.ctx.Done(), "the lost transport kept its connection")
				ctx := newObservedContext(t.Context())
				reconnected := fixture.connect(ctx, parents)
				awaitSignal(t, ctx.checked, "the reconnection did not start")
				settled = func() {
					result := awaitSignal(t, reconnected, "the reconnection did not finish")
					if result.err != nil || result.parent == p || result.parent.id != p.id {
						t.Fatal("the original thread was not resumed", result.err)
					}
				}
			}
			awaitSignal(t, inBackground(func() { parents.Release(fixture.stateDir) }), "cleanup waited for a reply that needs its window")
			leaveWindow()
			settled()
		})
	}
}

func TestCodexParentConcurrentCallersShareOneConnection(t *testing.T) {
	parents := newCodexParents(t)
	gate := newCodexThreadGate(t)
	fixture := newCodexConnectionFixture(t, gate.Addr().String())
	// share returns the results of three callers of one attempt. A fourth one
	// leaves before the attempt is answered.
	share := func(pass bool) []codexConnectResult {
		t.Helper()
		results := []<-chan codexConnectResult{fixture.connect(t.Context(), parents)}
		answer := gate.arrival(t)
		join := func(ctx context.Context) <-chan codexConnectResult {
			t.Helper()
			observed := newObservedContext(ctx)
			result := fixture.connect(observed, parents)
			awaitSignal(t, observed.waited, "a concurrent caller did not wait for the attempt")
			return result
		}
		canceled, cancel := context.WithCancel(t.Context())
		leaving := join(canceled)
		results = append(results, join(t.Context()), join(t.Context()))
		cancel()
		if left := awaitSignal(t, leaving, "a canceled caller kept waiting"); !errors.Is(left.err, context.Canceled) {
			t.Fatal("a canceled caller did not report its cancellation", left.err)
		}
		foreign := fixture
		foreign.binding = map[string]any{"provider": host.Codex, "environment": map[string]any{"CODEX_HOME": t.TempDir()}}
		if result := awaitSignal(t, foreign.connect(t.Context(), parents), "a different binding waited for the attempt"); !errors.Is(result.err, errCodexParentBinding) {
			t.Fatal("a different binding joined the attempt", result.err)
		}
		answer(pass)
		var shared []codexConnectResult
		for _, result := range results {
			shared = append(shared, awaitSignal(t, result, "a caller did not receive the attempt's result"))
		}
		return shared
	}
	requireShared := func(results []codexConnectResult) *codexParent {
		t.Helper()
		for _, result := range results {
			if result.err != nil || result.parent != results[0].parent {
				t.Fatal("concurrent callers did not share one connection", result.err)
			}
		}
		return results[0].parent
	}
	requireFailed := func(results []codexConnectResult) {
		t.Helper()
		for _, result := range results {
			if result.parent != nil || !errors.Is(result.err, errNativeOutputClosed) {
				t.Fatal("concurrent callers did not share the failed attempt", result.err)
			}
		}
	}

	requireFailed(share(false))
	first := requireShared(share(true))
	first.client.close()
	awaitSignal(t, first.done, "the lost connection did not finish")
	requireFailed(share(false))
	second := requireShared(share(true))
	wire := readTestFileBytes(t, filepath.Join(fixture.stateDir, "peer.jsonl"))
	if second == first || second.id != first.id || !bytes.Contains(wire, []byte(`"method":"thread/resume"`)) {
		t.Fatalf("a failed reconnection lost the original thread: %s", wire)
	}
}

func TestCodexParentStopsConnectionBeingOpened(t *testing.T) {
	for name, stop := range map[string]func(*CodexParents, string){
		"close":   func(parents *CodexParents, _ string) { parents.Close() },
		"release": (*CodexParents).Release,
	} {
		t.Run(name, func(t *testing.T) {
			parents := newCodexParents(t)
			gate := newCodexThreadGate(t)
			fixture := newCodexConnectionFixture(t, gate.Addr().String())
			opening := fixture.connect(t.Context(), parents)
			answer := gate.arrival(t)
			parents.mu.Lock()
			p := parents.runs[fixture.stateDir]
			parents.mu.Unlock()

			stopped := inBackground(func() { stop(parents, fixture.stateDir) })
			awaitSignal(t, p.ctx.Done(), "the connection being opened was not stopped")
			answer(true)
			awaitSignal(t, stopped, "stopping did not finish")
			if err := os.Remove(fixture.workspace); err != nil {
				t.Fatal("the stopped transport still holds its workspace", err)
			}
			awaitSignal(t, opening, "the opening caller did not return")
			awaitSignal(t, p.done, "the stopped connection did not finish")
			if name == "close" {
				if result := awaitSignal(t, fixture.connect(t.Context(), parents), "a closed owner kept its caller"); result.err == nil {
					t.Fatal("a connection opened after shutdown")
				}
			}
		})
	}
}
