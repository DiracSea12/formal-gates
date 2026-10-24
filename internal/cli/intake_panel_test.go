package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

// The original service, window endpoints, candidate and selection are real.
// Reusing a registered test window substitutes only browser process launch.
type intakePanelTransport struct {
	base   http.RoundTripper
	server *panel.Server
	output *lockedTestBuffer
	opens  atomic.Int32
	early  atomic.Bool
	window panel.Window
}

func (p *intakePanelTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "POST" && r.URL.Path == "/api/windows/open" {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var input struct {
			Intake string `json:"intake"`
		}
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		if input.Intake == "" {
			return nil, fmt.Errorf("automatic opening selected the library instead of the original intake")
		}
		var receipt facade.IntakeConfirmationReceipt
		body, err := os.ReadFile(input.Intake)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(body, &receipt); err != nil {
			return nil, err
		}
		if receipt.IntakeID == "" || receipt.ClarificationDigest == "" {
			return nil, fmt.Errorf("automatic opening preceded the original ready candidate")
		}
		if p.output.String() == "" {
			p.early.Store(true)
		}
		p.opens.Add(1)
		window, err := p.server.NewWindow(input.Intake)
		if err != nil {
			return nil, err
		}
		p.window = window
	}
	return p.base.RoundTrip(r)
}

func TestInitialIntakePanelPrecedesPublicationAndConversationSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, mode := range []string{"numbered", "exact", "close then select", "existing controller"} {
		t.Run(mode, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			setIntakePanelPreference(t, root, true)
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Keep the original input and return the documented result."))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			service, err := panel.PrepareService(ctx, panel.Backend{Root: root, Home: home})
			if err != nil {
				t.Fatal(err)
			}
			served := make(chan error, 1)
			go func() { served <- service.Serve(ctx) }()
			t.Cleanup(func() { cancel(); <-served; service.Release() })
			var output, stderr lockedTestBuffer
			base := http.DefaultClient.Transport
			if base == nil {
				base = http.DefaultTransport
			}
			peer := &intakePanelTransport{base: base, server: service.Server, output: &output}
			http.DefaultClient.Transport = peer
			defer func() { http.DefaultClient.Transport = base }()
			streams := IO{Context: ctx, Stdout: &output, Stderr: &stderr}
			if mode == "existing controller" {
				streams.panelCtl, err = newPanelController()
				if err != nil {
					t.Fatal(err)
				}
				defer streams.panelCtl.Close()
			}
			arguments := []string{"--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}
			candidate := ""
			if mode == "exact" {
				candidate = filepath.Join(t.TempDir(), "EXACT-Candidate.json")
				arguments = append(arguments, "--save-candidate", candidate)
			}
			finished := make(chan error, 1)
			go func() {
				code, err := runWorkflowStart(arguments, streams)
				if err == nil && code != 0 {
					err = fmt.Errorf("precheck returned %d", code)
				}
				finished <- err
			}()
			waitSelectionOutput(t, &output, "clarificationDigest")
			var preview struct {
				facade.IntakePreview
				Intake int `json:"intake"`
			}
			if err := json.Unmarshal(output.Bytes(), &preview); err != nil {
				t.Fatal("precheck mixed non-JSON output", err, output.String())
			}
			if peer.opens.Load() != 1 || !peer.early.Load() {
				t.Fatal("program published a ready candidate before opening its initial panel", peer.opens.Load())
			}
			if streams.panelCtl == nil {
				select {
				case err := <-finished:
					t.Fatal("standalone precheck abandoned its window owner", err)
				default:
				}
			} else if err := <-finished; err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace)); !os.IsNotExist(err) {
				t.Fatal("precheck created a workflow", err)
			}
			if mode == "close then select" {
				if err := service.CloseWindow(ctx, peer.window.ID); err != nil {
					t.Fatal(err)
				}
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
			}
			selectArgs := []string{"--root", root, "--configuration", settings.DefaultConfigurationName}
			if candidate != "" {
				if runtime.GOOS == "windows" {
					candidate = strings.ToUpper(candidate[:1]) + candidate[1:]
				}
				selectArgs = append(selectArgs, "--intake-receipt", candidate)
			} else {
				selectArgs = append(selectArgs, "--intake", strconv.Itoa(preview.Intake))
			}
			var selection, selectionErr bytes.Buffer
			if code, err := runWorkflowSelect(selectArgs, IO{Context: ctx, Stdout: &selection, Stderr: &selectionErr}); err != nil || code != 0 {
				t.Fatal("conversation choice did not use the original intake", code, err, selectionErr.String())
			}
			if mode != "existing controller" && mode != "close then select" {
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-peer.window.Done:
			default:
				t.Fatal("original intake window stayed open after its conversation choice")
			}
			if peer.opens.Load() != 1 {
				t.Fatal("conversation choice automatically reopened a panel")
			}
			decoder := json.NewDecoder(bytes.NewReader(output.Bytes()))
			var one any
			if err := decoder.Decode(&one); err != nil {
				t.Fatal(err)
			}
			if err := decoder.Decode(&one); err != io.EOF {
				t.Fatal("precheck emitted a second JSON value", err)
			}
			if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace)); !os.IsNotExist(err) {
				t.Fatal("selection created a workflow", err)
			}
		})
	}
}

func TestInitialIntakePanelRespectsPreviewAndDisabledPreference(t *testing.T) {
	for _, test := range []struct{ complete, enabled bool }{{false, true}, {true, false}} {
		t.Run(fmt.Sprint(test), func(t *testing.T) {
			root := t.TempDir()
			setIntakePanelPreference(t, root, test.enabled)
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Read the selected input."))
			var out, stderr bytes.Buffer
			args := []string{"--root", root, "--precheck", "--requirement", "requirements.md"}
			if test.complete {
				args = append(args, "--clarification-complete")
			}
			if code, err := runWorkflowStart(args, IO{Stdout: &out, Stderr: &stderr}); err != nil || code != 0 {
				t.Fatal(code, err, stderr.String())
			}
			var value facade.IntakePreview
			if err := json.Unmarshal(out.Bytes(), &value); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, ".gates", "panel-instance.json")); !os.IsNotExist(err) {
				t.Fatal("preview or disabled preference opened a panel", err)
			}
		})
	}
}

// This regression exercises actual browser windows and the standalone owner.
// Protocol-only fixtures cannot establish ownership of a newly created service.
func TestConcurrentIntakeWindowsShareForegroundService(t *testing.T) {
	if os.Getenv("FORMAL_GATES_VISUAL_PANEL") != "1" {
		t.Skip("requires explicitly enabled visual panel execution")
	}
	if _, err := panel.FindBrowser(); err != nil {
		t.Skip(err)
	}
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setIntakePanelPreference(t, root, true)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Preserve each independent intake selection."))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	base := http.DefaultClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	observed := &intakeWindowObserver{base: base, opened: make(chan panel.WindowDescriptor, 2)}
	http.DefaultClient.Transport = observed
	defer func() { http.DefaultClient.Transport = base }()
	var outputs [2]lockedTestBuffer
	results := [2]chan error{make(chan error, 1), make(chan error, 1)}
	var previews [2]struct {
		facade.IntakePreview
		Intake int `json:"intake"`
	}
	var windows [2]panel.WindowDescriptor
	for i := range outputs {
		go func(i int) {
			code, err := runWorkflowStart([]string{"--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Context: ctx, Stdout: &outputs[i], Stderr: io.Discard})
			if err == nil && code != 0 {
				err = fmt.Errorf("precheck returned %d", code)
			}
			results[i] <- err
		}(i)
		waitSelectionOutput(t, &outputs[i], "clarificationDigest")
		if err := json.Unmarshal(outputs[i].Bytes(), &previews[i]); err != nil {
			t.Fatal(err)
		}
		windows[i] = <-observed.opened
	}
	body, err := os.ReadFile(filepath.Join(root, ".gates", "panel-instance.json"))
	if err != nil {
		t.Fatal(err)
	}
	var instance panel.Instance
	if err := json.Unmarshal(body, &instance); err != nil {
		t.Fatal(err)
	}
	choose := func(index int) {
		t.Helper()
		code, err := runWorkflowSelect([]string{"--root", root, "--intake", strconv.Itoa(previews[index].Intake), "--configuration", settings.DefaultConfigurationName}, IO{Context: ctx, Stdout: io.Discard, Stderr: io.Discard})
		if err != nil || code != 0 {
			t.Fatal("original intake choice", code, err)
		}
	}
	choose(0)
	for index := range results {
		select {
		case err := <-results[index]:
			t.Fatalf("one selection ended an owner while the second intake remained unselected: owner=%d err=%v", index, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	handle := &panel.ServiceHandle{Instance: instance}
	open, result, err := handle.WindowStatus(ctx, windows[1].Window)
	if err != nil || !open || result != nil {
		t.Fatal("unselected original window lost its service", open, result, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".gates", "tmp", "intake-selection", previews[1].IntakeCandidate.IntakeID)); !os.IsNotExist(err) {
		t.Fatal("another intake selection approved the unselected candidate", err)
	}
	choose(1)
	for index := range results {
		select {
		case err := <-results[index]:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("foreground owner did not settle all original windows", ctx.Err())
		}
	}
	if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace)); !os.IsNotExist(err) {
		t.Fatal("concurrent selection created a workflow", err)
	}
}

type intakeWindowObserver struct {
	base   http.RoundTripper
	opened chan panel.WindowDescriptor
}

func (o *intakeWindowObserver) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := o.base.RoundTrip(r)
	if err == nil && r.Method == "POST" && r.URL.Path == "/api/windows/open" && response.StatusCode == http.StatusOK {
		body, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		response.Body = io.NopCloser(bytes.NewReader(body))
		if readErr != nil {
			return nil, readErr
		}
		var descriptor panel.WindowDescriptor
		if err := json.Unmarshal(body, &descriptor); err != nil {
			return nil, err
		}
		o.opened <- descriptor
	}
	return response, err
}
