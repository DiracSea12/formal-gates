package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

// A ready intake opens its initial selection before publishing its receipt.
// A standalone service owner retains all its original windows until resolved;
// an existing MCP controller retains its own lifetime independently.
func printInitialIntakePreview(streams IO, root, candidate string, preview facade.IntakePreview, position int, complete bool, packageRoot ...string) (int, error) {
	if !complete {
		return printPayloadValue(streams.Stdout, preview, "intake", position)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 1, err
	}
	effective, err := settings.Load(root, home)
	if err != nil {
		return 1, err
	}
	if !effective.Values.PanelSelection {
		return printPayloadValue(streams.Stdout, preview, "intake", position)
	}
	candidate, err = filepath.Abs(candidate)
	if err != nil {
		return 1, err
	}
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	var instance panel.Instance
	var window panel.WindowDescriptor
	var openErr error
	var serving chan error
	if streams.panelCtl != nil {
		instance, window, openErr = streams.panelCtl.openWindow(ctx, root, candidate, "", packageRoot...)
	} else {
		var cancel context.CancelFunc
		ctx, cancel = serveContext(streams, false)
		defer cancel()
		canonical, err := panel.CanonicalRoot(root)
		if err != nil {
			return 1, err
		}
		handle, err := panel.PrepareService(ctx, home)
		if err != nil {
			return 1, err
		}
		defer handle.Release()
		instance = handle.Instance
		if handle.Owned() {
			serving = make(chan error, 1)
			go func() { serving <- handle.Serve(ctx) }()
			defer func() {
				if serving != nil {
					cancel()
					<-serving
				}
			}()
		}
		window, openErr = handle.OpenWindow(ctx, canonical, candidate, "", packageRoot...)
		if openErr != nil && serving != nil {
			cancel()
			<-serving
			serving = nil
		}
	}
	if openErr != nil && streams.Stderr != nil {
		fmt.Fprintf(streams.Stderr, "配置选择面板暂不可用：%v。可回到对话选择本次配置；当前尚未批准配置选择或启动流程。\n", openErr)
	}
	code, err := printPayloadValue(streams.Stdout, preview, "intake", position)
	if err != nil || code != 0 || openErr != nil || streams.panelCtl != nil {
		return code, err
	}
	_, result, err := panel.WaitWindowOn(ctx, instance, window.Window)
	if err != nil {
		return 1, err
	}
	if result != nil && streams.Stderr != nil {
		if notice := result.Notice(); notice != "" {
			fmt.Fprintln(streams.Stderr, notice)
		}
	}
	if serving != nil {
		err = <-serving
		serving = nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}
