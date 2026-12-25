package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

// emptyServiceGrace bounds a spawned serve-only service that never received a
// window, so a disappeared caller cannot orphan it.
const emptyServiceGrace = 30 * time.Second

// runConfig is the public flow-configuration entry: it runs or delegates the
// shared panel service, opens a window in a managed browser, and
// waits for the window's result. --serve --owned is the internal service-only
// form that lifecycle hosts spawn; it exits when its stdin pipe closes.
func runConfig(args []string, streams IO) (int, error) {
	fs := newFlagSet("config", streams)
	root := fs.String("root", ".", "project root")
	packageRoot := fs.String("package-root", "", "installed formal-gates package root")
	runID := fs.String("run-id", "", "open the panel for this run")
	serve := fs.Bool("serve", false, "run only the panel service and print its ready descriptor")
	owned := fs.Bool("owned", false, "exit when the stdin owner pipe closes")
	if code, err, done := parseFlagSet(fs, args, streams.Stdout); done {
		return code, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 1, err
	}
	if *serve {
		return runConfigServe(home, *owned, streams)
	}
	return runConfigPanel(*root, *runID, home, streams, *packageRoot)
}

// serveContext is the owner's lifetime: Ctrl+C ends a foreground service, and
// --owned stdin EOF ends a spawned one. A terminal's plain stdin EOF is not a
// shutdown signal, so only --owned watches it.
func serveContext(streams IO, owned bool) (context.Context, context.CancelFunc) {
	parent := streams.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt)
	if owned {
		go func() {
			_, _ = io.Copy(io.Discard, streams.Stdin)
			cancel()
		}()
	}
	return ctx, cancel
}

// runConfigServe acquires-or-delegates the singleton. As delegate it prints
// the live descriptor and exits; as owner it prints its own descriptor and
// serves until the context ends or the empty-startup grace expires.
func runConfigServe(home string, owned bool, streams IO) (int, error) {
	ctx, cancel := serveContext(streams, owned)
	defer cancel()
	handle, err := panel.PrepareService(ctx, home, streams.Application)
	if err != nil {
		return 1, err
	}
	defer handle.Release()
	if code, err := printJSON(streams.Stdout, panelServiceDescriptor{
		Ready: true, Delegated: !handle.Owned(), PID: handle.Instance.PID, Addr: handle.Instance.Addr, Token: handle.Instance.Token,
	}); err != nil {
		return code, err
	}
	if !handle.Owned() {
		return 0, nil
	}
	handle.Server.SetEmptyTimeout(emptyServiceGrace)
	if err := handle.Serve(ctx); err != nil && ctx.Err() == nil {
		return 1, err
	}
	return 0, nil
}

// runConfigPanel is the public UX: a creator serves in the foreground, a
// repeated invocation delegates to the live instance and opens a fresh
// library/run window on it. The panelSelection switch does not apply here —
// running `config` is itself the explicit request.
func runConfigPanel(root, runID, home string, streams IO, packageRoot string) (int, error) {
	result, err := openPanelWindowAndWait(streams, root, home, "", runID, packageRoot, func(desc panel.WindowDescriptor, openErr error) error {
		if openErr == nil {
			fmt.Fprintf(streams.Stdout, "已打开配置面板：%s\n请查看本次候选与配置选择；选择时同时决定按当前需求、方案和配置版本启动。\n", desc.URL)
		}
		return openErr
	})
	if err != nil {
		return 1, err
	}
	if result != nil {
		return printJSON(streams.Stdout, result)
	}
	return 0, nil
}

// openPanelWindowAndWait owns the service lifetime and waits for its original window.
func openPanelWindowAndWait(streams IO, root, home, intake, runID, packageRoot string, opened func(panel.WindowDescriptor, error) error) (*panel.Result, error) {
	ctx, cancel := serveContext(streams, false)
	defer cancel()
	canonical, err := panel.CanonicalRoot(root)
	if err != nil {
		return nil, err
	}
	handle, err := panel.PrepareService(ctx, home, streams.Application)
	if err != nil {
		return nil, err
	}
	defer handle.Release()
	var serving chan error
	if handle.Owned() {
		serving = make(chan error, 1)
		go func() {
			serving <- handle.Serve(ctx)
		}()
		defer func() {
			if serving != nil {
				cancel()
				<-serving
			}
		}()
	}
	window, openErr := handle.OpenWindow(ctx, canonical, intake, runID, packageRoot)
	if err := opened(window, openErr); err != nil {
		return nil, err
	}
	if openErr != nil {
		return nil, nil
	}
	open, result, err := panel.WaitWindowOn(ctx, handle.Instance, window.Window)
	if err != nil {
		return nil, err
	}
	if serving != nil {
		err = <-serving
		serving = nil
		if err != nil && ctx.Err() == nil {
			return nil, err
		}
		if intake == "" {
			return nil, nil
		}
		return result, nil
	}
	if result != nil {
		return result, nil
	}
	if !open {
		return &panel.Result{Status: "closed", Reason: panel.ReasonWindowClosed}, nil
	}
	return nil, fmt.Errorf("panel wait ended without a window result")
}

type panelServiceDescriptor struct {
	Ready     bool   `json:"ready"`
	Delegated bool   `json:"delegated"`
	PID       int    `json:"pid"`
	Addr      string `json:"addr"`
	Token     string `json:"token"`
}

func panelSelectionEnabled(root, home string) (bool, error) {
	effective, err := settings.Load(root, home)
	return effective.Values.PanelSelection, err
}
