package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"formal-gates/internal/panel"
)

// Registering the same window before forwarding suppresses only browser launch.
type panelContextTransport struct {
	base     http.RoundTripper
	server   *panel.Server
	opened   chan panel.Window
	packages chan string
}

func (p *panelContextTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var opened *panel.Window
	packageRoot := ""
	if r.Method == "POST" && r.URL.Path == "/api/windows/open" {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		var request struct {
			Root        string `json:"root"`
			Intake      string `json:"intake"`
			RunID       string `json:"runId"`
			PackageRoot string `json:"packageRoot"`
		}
		if err = json.Unmarshal(data, &request); err != nil {
			return nil, err
		}
		if request.PackageRoot == "" || request.RunID == "" {
			return nil, fmt.Errorf("caller omitted window context")
		}
		window, err := p.server.NewWindow(request.Root, request.Intake, request.RunID, request.PackageRoot)
		if err != nil {
			return nil, err
		}
		opened, packageRoot = &window, request.PackageRoot
	}
	response, err := p.base.RoundTrip(r)
	if opened != nil && err == nil {
		p.packages <- packageRoot
		p.opened <- *opened
	}
	return response, err
}

func TestWorkflowServeCarriesInstalledPackageToSharedWindows(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(key, home)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	service, err := panel.PrepareService(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- service.Serve(ctx) }()
	defer func() { cancel(); <-served; service.Release() }()
	base := http.DefaultClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport := &panelContextTransport{base: base, server: service.Server, opened: make(chan panel.Window, 3), packages: make(chan string, 3)}
	http.DefaultClient.Transport = transport
	defer func() { http.DefaultClient.Transport = base }()
	type caller struct {
		feed   *io.PipeWriter
		done   chan error
		window panel.Window
	}
	callers := []caller{}
	for i := 0; i < 2; i++ {
		selected, err := panel.CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		input, feed := io.Pipe()
		done := make(chan error, 1)
		var output, diagnostics lockedTestBuffer
		go func() {
			code, err := runWorkflowServe([]string{"--package-root", selected}, IO{Context: ctx, Stdin: input, Stdout: &output, Stderr: &diagnostics})
			if err == nil && code != 0 {
				err = fmt.Errorf("serve %d: %s", code, diagnostics.String())
			}
			done <- err
		}()
		fmt.Fprint(feed, `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}`+"\n")
		// Each caller opens its own run; one run keeps one window (see panel's
		// TestPanelWindowsKeepInstalledHostContext).
		runID := fmt.Sprintf("shared-run-window-%d", i)
		body, _ := json.Marshal(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "configure", "arguments": map[string]any{"root": root, "runId": runID, "force": true}}})
		fmt.Fprintf(feed, "%s\n", body)
		select {
		case window := <-transport.opened:
			if carried := <-transport.packages; carried != selected {
				t.Fatal("serve did not carry its installed package", carried, selected)
			}
			callers = append(callers, caller{feed, done, window})
		case <-ctx.Done():
			t.Fatal("serve did not open its window", output.String(), diagnostics.String())
		}
	}
	if callers[0].window.ID == callers[1].window.ID {
		t.Fatal("shared service gave two runs one window")
	}
	for _, current := range callers {
		if err := service.CloseWindow(ctx, current.window.ID); err != nil {
			t.Fatal(err)
		}
		current.feed.Close()
		if err := <-current.done; err != nil {
			t.Fatal(err)
		}
	}
	// The public config entry accepts the same explicit installed-package input.
	selected, _ := panel.CanonicalRoot(t.TempDir())
	result := make(chan error, 1)
	go func() {
		code, err := runConfig([]string{"--root", root, "--run-id", "config-window", "--package-root", selected}, IO{Context: ctx, Stdout: io.Discard, Stderr: io.Discard})
		if err == nil && code != 0 {
			err = fmt.Errorf("config exit %d", code)
		}
		result <- err
	}()
	select {
	case window := <-transport.opened:
		service.CloseWindow(ctx, window.ID)
	case <-ctx.Done():
		t.Fatal("config did not open its explicitly bound window")
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
