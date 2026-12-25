package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"

	"formal-gates/internal/installation"
	"formal-gates/internal/panel"
	"formal-gates/internal/processowner"
)

// panelController owns the machine-wide panel service child for one MCP
// server across configure calls. The service is not tied to a project: each
// window carries its own project root. A service it spawns runs as
// `config --serve --owned` with a parent-kept stdin pipe; cancelling one
// configure cancels only its result wait, never the service. A service owned
// by another process is reused as a delegate without taking its ownership.
type panelController struct {
	binary      string
	packageRoot string
	mu          sync.Mutex
	service     *controlledService
	closed      bool
	owned       func(panel.Instance, <-chan struct{})
}

type controlledService struct {
	proc       *processowner.OwnedProcess
	stdin      io.Closer
	descriptor panel.Instance
}

// lockedBuffer keeps a spawned service's stderr for failure reporting.
type lockedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) < 8192 {
		b.buf = append(b.buf, p...)
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func newPanelController(packageRoot string) (*panelController, error) {
	binary, err := os.Executable()
	if err != nil {
		return nil, err
	}
	selected := ""
	if packageRoot != "" {
		selected, err = panel.CanonicalRoot(packageRoot)
		if err != nil {
			return nil, err
		}
	}
	return &panelController{binary: binary, packageRoot: selected}, nil
}

// Close ends every owned service by closing its stdin owner pipe, then joins
// all children exactly once. Browsers belong to the service process; they die
// with it through the owned-process tree.
func (c *panelController) Close() {
	c.mu.Lock()
	c.closed = true
	svc := c.service
	c.service = nil
	c.mu.Unlock()
	if svc != nil {
		_ = svc.stdin.Close()
		_ = svc.proc.Join()
	}
}

// ensureService returns the live panel service: an already-owned child, a
// delegate descriptor when another owner holds the lock, or a newly spawned
// `config --serve --owned` child this controller then owns.
func (c *panelController) ensureService(ctx context.Context) (panel.Instance, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return panel.Instance{}, fmt.Errorf("panel controller is closed")
	}
	if svc := c.service; svc != nil {
		select {
		case <-svc.proc.Done():
			// The owned child exited on its own (last window
			// closed); evict it and re-enter the normal ensure path.
			c.service = nil
			_ = svc.stdin.Close()
			_ = svc.proc.Join()

		default:
			c.mu.Unlock()
			return svc.descriptor, nil
		}
	}
	c.mu.Unlock()

	cmd := exec.Command(c.binary, "config", "--serve", "--owned")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return panel.Instance{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return panel.Instance{}, err
	}
	errbuf := &lockedBuffer{}
	cmd.Stderr = errbuf
	proc, err := processowner.StartOwnedProcess(cmd)
	if err != nil {
		return panel.Instance{}, err
	}
	svc := &controlledService{proc: proc, stdin: stdin}
	var descriptor panelServiceDescriptor
	decode := make(chan error, 1)
	go func() {
		decode <- json.NewDecoder(stdout).Decode(&descriptor)
	}()
	select {
	case err := <-decode:
		if err != nil {
			_ = stdin.Close()
			_ = proc.Join()
			return panel.Instance{}, fmt.Errorf("panel service did not report ready: %v %s", err, errbuf.String())
		}
	case <-ctx.Done():
		_ = stdin.Close()
		_ = proc.Join()
		return panel.Instance{}, ctx.Err()
	}
	instance := panel.Instance{PID: descriptor.PID, Addr: descriptor.Addr, Token: descriptor.Token}
	if descriptor.Delegated {
		// The spawned process delegated and is exiting on its own.
		_ = stdin.Close()
		_ = proc.Join()
		return instance, nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = stdin.Close()
		_ = proc.Join()
		return panel.Instance{}, fmt.Errorf("panel controller is closed")
	}
	svc.descriptor = instance
	c.service = svc
	c.mu.Unlock()
	if c.owned != nil {
		c.owned(instance, proc.Done())
	}
	return instance, nil
}

// configure implements the MCP configure tool: ensure the project service,
// open (or reuse) the intake/library window, launch its managed browser, and
// wait for the window's result. It never starts, resets, or authorizes a run.
func (c *panelController) configure(ctx context.Context, root string, intake int, runID string, force bool, provider string) (panel.Result, error) {
	canonical, err := panel.CanonicalRoot(root)
	if err != nil {
		return panel.Result{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return panel.Result{}, err
	}
	if !force {
		enabled, err := panelSelectionEnabled(canonical, home)
		if err != nil {
			return panel.Result{}, err
		}
		if !enabled {
			return panel.Result{Status: "disabled", Reason: "panelSelection is disabled; equivalent settings and conversation selection remain available, or run formal-gates config in a terminal"}, nil
		}
	}
	intakePath := ""
	if intake > 0 {
		selected, done, err := selectOriginalPayload(workflowPayloadDirectory(canonical, "", "intake"), intake, io.Discard)
		if err != nil {
			return panel.Result{}, err
		}
		if !done {
			return panel.Result{Status: "unavailable", Reason: "no saved intake candidates exist for this project"}, nil
		}
		intakePath = selected
	}
	packageRoot := c.packageRoot
	if runID == "" && provider != "" {
		if admission, err := installation.ResolveHostedEngineAdmission(canonical, packageRoot, provider); err == nil {
			packageRoot = admission.Target
		} else if packageRoot == "" {
			return panel.Result{Status: "unavailable", Reason: err.Error()}, nil
		}
	}
	instance, desc, err := c.openWindow(ctx, canonical, intakePath, runID, packageRoot)
	if err != nil {
		return panel.Result{Status: "unavailable", Reason: err.Error()}, nil
	}
	open, result, err := panel.WaitWindowOn(ctx, instance, desc.Window)
	if ctx.Err() != nil {
		// Request cancellation detaches the waiter, not the panel window.
		return panel.Result{Status: "cancelled", Reason: "configure call cancelled; panel window remains open"}, nil
	}
	if err != nil {
		return panel.Result{}, err
	}
	if result != nil {
		return *result, nil
	}
	if !open {
		return panel.Result{Status: "closed", Reason: panel.ReasonWindowClosed}, nil
	}
	return panel.Result{}, fmt.Errorf("panel wait ended without a window result")
}

// openWindow opens or reuses one project's window on the shared service. The
// service owns each browser and reuses the live window for the same run or
// intake candidate.
func (c *panelController) openWindow(ctx context.Context, root, intakePath, runID, packageRoot string) (panel.Instance, panel.WindowDescriptor, error) {
	instance, err := c.ensureService(ctx)
	if err != nil {
		return instance, panel.WindowDescriptor{}, err
	}
	descriptor, err := panel.OpenWindowOn(ctx, instance, root, intakePath, runID, packageRoot)
	return instance, descriptor, err
}
