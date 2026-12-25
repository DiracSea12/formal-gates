package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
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
		response, err := p.base.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		window, err := panelWindowResponse(response)
		if err != nil {
			return nil, err
		}
		p.packages <- request.PackageRoot
		p.opened <- window
		return response, nil
	}
	return p.base.RoundTrip(r)
}

func TestWorkflowServeCarriesInstalledPackageToSharedWindows(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(key, home)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	service, err := panel.PrepareService(ctx, home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- service.Serve(ctx)
	}()
	defer func() {
		cancel()
		<-served
		service.Release()
	}()
	base := http.DefaultClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport := &panelContextTransport{base: base, server: service.Server, opened: make(chan panel.Window, 3), packages: make(chan string, 3)}
	http.DefaultClient.Transport = transport
	defer func() {
		http.DefaultClient.Transport = base
	}()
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
			code, err := runWorkflowServe([]string{"--package-root", selected}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdin: input, Stdout: &output, Stderr: &diagnostics})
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
	// The public config entry accepts the same explicit installed-package input.
	// It joins the shared service, which ends once its last window has closed.
	selected, _ := panel.CanonicalRoot(t.TempDir())
	result := make(chan error, 1)
	go func() {
		code, err := runConfig([]string{"--root", root, "--run-id", "config-window", "--package-root", selected}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdout: io.Discard, Stderr: io.Discard})
		if err == nil && code != 0 {
			err = fmt.Errorf("config exit %d", code)
		}
		result <- err
	}()
	select {
	case window := <-transport.opened:
		if err := closePanelTestWindow(ctx, service.Instance, window.ID); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("config did not open its explicitly bound window")
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	for _, current := range callers {
		if err := closePanelTestWindow(ctx, service.Instance, current.window.ID); err != nil {
			t.Fatal(err)
		}
		current.feed.Close()
		if err := <-current.done; err != nil {
			t.Fatal(err)
		}
	}
}

func panelWindowResponse(response *http.Response) (panel.Window, error) {
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return panel.Window{}, err
	}
	response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(body))
	var desc panel.WindowDescriptor
	if err := json.Unmarshal(body, &desc); err != nil {
		return panel.Window{}, err
	}
	if response.StatusCode != http.StatusOK {
		return panel.Window{}, fmt.Errorf("window open: %s", body)
	}
	return panel.Window{ID: desc.Window, URL: desc.URL}, nil
}

type panelPackageCapture struct {
	base        http.RoundTripper
	packageRoot string
}

func (capture *panelPackageCapture) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == "POST" && request.URL.Path == "/api/windows/open" {
		var window struct{ PackageRoot string }
		if err := json.NewDecoder(request.Body).Decode(&window); err != nil {
			return nil, err
		}
		capture.packageRoot = window.PackageRoot
		return nil, fmt.Errorf("window request captured before browser launch")
	}
	return capture.base.RoundTrip(request)
}

func TestConfigureSelectsTheCallingHostsInstalledPackage(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	installed := installConfirmationHosts(t, root, false, "claude", "codex")
	claude, codex := installed["claude"], installed["codex"]
	base := http.DefaultClient.Transport
	capture := &panelPackageCapture{base: http.DefaultTransport}
	http.DefaultClient.Transport = capture
	t.Cleanup(func() { http.DefaultClient.Transport = base })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for _, test := range []struct {
		name, packageRoot, runID, caller, want string
	}{
		{"current host without a package", "", "", host.Codex, codex},
		{"current host from a sibling package", claude, "", host.Codex, codex},
		{"original run", claude, "original-run", host.Codex, claude},
		{"old connection without a caller", claude, "", "", claude},
		{"current host without an installation", "", "", host.Cursor, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			capture.packageRoot = ""
			controller, err := newPanelController(test.packageRoot)
			if err != nil {
				t.Fatal(err)
			}
			defer controller.Close()
			caller := host.Call{Provider: test.caller, Session: "original-controller"}
			args := mustJSON(t, map[string]any{"root": root, "runId": test.runID, "force": true})
			result, err := callConfirmationTool("configure", args, IO{Application: testDependencies(), Context: ctx, panelCtl: controller, nativeCall: &caller}, nil, root, test.packageRoot)
			if test.want == "" {
				if text := result.(harness.MCPToolResult).Text; err != nil || !strings.HasPrefix(text, "配置面板没有打开：") || !strings.Contains(text, "calling host cursor") || capture.packageRoot != "" {
					t.Fatalf("unregistered caller selected a window: %+v %q %v", result, capture.packageRoot, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want, err := panel.CanonicalRoot(test.want)
			if err != nil {
				t.Fatal(err)
			}
			if capture.packageRoot != want {
				t.Fatalf("open window package = %q, want %q", capture.packageRoot, want)
			}
			t.Logf("window request uses installed package %s", capture.packageRoot)
		})
	}
}
