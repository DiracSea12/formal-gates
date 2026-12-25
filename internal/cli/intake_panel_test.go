package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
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

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

// The original service, window endpoints, candidate and selection are real.
// Reusing a registered test window substitutes only browser process launch.
type intakePanelTransport struct {
	base        http.RoundTripper
	server      *panel.Server
	output      *lockedTestBuffer
	opens       atomic.Int32
	early       atomic.Bool
	window      panel.Window
	packageRoot string
	waiting     chan struct{}
}

func (p *intakePanelTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if waitsForIntakePanel(r) {
		p.waiting <- struct{}{}
	}
	if r.Method == "POST" && r.URL.Path == "/api/windows/open" {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var input struct {
			Root        string `json:"root"`
			PackageRoot string `json:"packageRoot"`
			Intake      string `json:"intake"`
			RunID       string `json:"runId"`
		}
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		if input.PackageRoot != p.packageRoot {
			return nil, fmt.Errorf("initial window lost the explicit installed package root: %q", input.PackageRoot)
		}
		if input.Intake == "" {
			return nil, fmt.Errorf("automatic opening selected the library instead of the original intake")
		}
		var receipt app.IntakeConfirmationReceipt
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
		response, err := p.base.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		window, err := panelWindowResponse(response)
		if err != nil {
			return nil, err
		}
		p.window = window
		return response, nil
	}
	return p.base.RoundTrip(r)
}

func TestInitialIntakePanelPrecedesPublicationAndConversationSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, mode := range []string{"numbered", "exact", "close then select"} {
		t.Run(mode, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", home)
			t.Setenv("XDG_CACHE_HOME", home)
			source := writeInstallSource(t, "Original precheck package")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			launcher := filepath.Join(home, ".local", "bin", installTestBinaryName())
			previous := os.Args[0]
			os.Args[0] = launcher
			t.Cleanup(func() {
				os.Args[0] = previous
			})
			option := installation.InstallOptions{Source: source, Host: "zcode", Scope: "global", BinaryTarget: launcher, Force: true}
			report, err := installation.Install(option)
			if err != nil {
				t.Fatal(err)
			}
			option.Bootstrap = true
			if _, err := installation.Install(option); err != nil {
				t.Fatal(err)
			}
			setIntakePanelPreference(t, root, true)
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Keep the original input and return the documented result."))
			commitWorkflowInputs(t, root)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			service, err := panel.PrepareService(ctx, home, testDependencies())
			if err != nil {
				t.Fatal(err)
			}
			served := make(chan error, 1)
			go func() {
				served <- service.Serve(ctx)
			}()
			t.Cleanup(func() {
				cancel()
				<-served
				service.Release()
			})
			var output, stderr lockedTestBuffer
			base := http.DefaultClient.Transport
			if base == nil {
				base = http.DefaultTransport
			}
			selected, err := panel.CanonicalRoot(report.Targets[0].TargetPath)
			if err != nil {
				t.Fatal(err)
			}
			peer := &intakePanelTransport{base: base, server: service.Server, output: &output, packageRoot: selected, waiting: make(chan struct{}, 1)}
			http.DefaultClient.Transport = peer
			defer func() {
				http.DefaultClient.Transport = base
			}()
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdout: &output, Stderr: &stderr}
			arguments := []string{"--root", root, "--package-root", selected, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}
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
				if err != nil {
					t.Logf("precheck failed: %v", err)
				}
				finished <- err
			}()
			waitSelectionOutput(t, &output, "预检通过")
			if peer.opens.Load() != 1 || !peer.early.Load() {
				t.Fatal("program published a ready candidate before opening its initial panel", peer.opens.Load())
			}
			select {
			case err := <-finished:
				t.Fatal("precheck abandoned its window owner", err)
			default:
			}
			if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
				t.Fatal("precheck created a workflow", err)
			}
			if mode == "close then select" {
				if err := closePanelTestWindow(ctx, service.Instance, peer.window.ID); err != nil {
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
				_, position := repliedIntake(t, root, output.String())
				selectArgs = append(selectArgs, "--intake", strconv.Itoa(position))
			}
			form := acceptIntakeForm
			clicked := make(chan error, 1)
			if mode != "close then select" {
				form = func(any) error {
					t.Error("selection opened a form beside its open panel")
					return nil
				}
				go func() {
					<-peer.waiting
					clicked <- selectPanelTestWindow(ctx, service.Instance, root, home, peer.window.ID, settings.DefaultConfigurationName)
				}()
			}
			var selection, selectionErr bytes.Buffer
			if code, err := presentIntakeSelection(t, func(streams IO) (any, error) {
				return runWorkflowSelect(selectArgs, streams)
			}, IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: form, Context: ctx, Stdout: &selection, Stderr: &selectionErr}); err != nil || code != 0 {
				t.Fatal("conversation choice did not use the original intake", code, err, selectionErr.String())
			}
			if strings.Contains(selectionErr.String(), openPanelNotice) != (mode != "close then select") {
				t.Fatal("selection notice does not match its open panel", selectionErr.String())
			}
			if mode != "close then select" {
				if err := <-clicked; err != nil {
					t.Fatal(err)
				}
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
			}
			if _, result, err := panel.WaitWindowOn(ctx, service.Instance, peer.window.ID); err != nil || result == nil {
				t.Fatal("original window did not resolve", result, err)
			}

			if peer.opens.Load() != 1 {
				t.Fatal("conversation choice automatically reopened a panel")
			}
			if strings.Count(output.String(), "预检通过") != 1 {
				t.Fatal("precheck told its result twice", output.String())
			}
			next := "用户已选择配置「" + settings.DefaultConfigurationName + "」，这也是启动决定。用 workflow start 启动，加上 --intake 1。"
			switch mode {
			case "exact":
				next = strings.Replace(next, "--intake 1", "--intake-receipt 和保存的文件", 1)
			case "close then select":
				next = "用 workflow select 请用户选择配置，加上 --intake 1。"
			}
			if !strings.HasSuffix(output.String(), next+"\n") {
				t.Fatalf("precheck did not end with its panel's result and next step %q: %s", next, output.String())
			}
			if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
				t.Fatal("selection created a workflow", err)
			}
		})
	}
}

func TestInitialIntakePanelRespectsPreviewAndDisabledPreference(t *testing.T) {
	for _, test := range []struct{ complete, enabled bool }{{false, true}, {true, false}} {
		t.Run(fmt.Sprint(test), func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", home)
			t.Setenv("XDG_CACHE_HOME", home)
			setIntakePanelPreference(t, root, test.enabled)
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Read the selected input."))
			commitWorkflowInputs(t, root)
			var out, stderr bytes.Buffer
			args := []string{"--root", root, "--precheck", "--requirement", "requirements.md"}
			if test.complete {
				args = append(args, "--clarification-complete")
			}
			if code, err := runWorkflowStart(args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); err != nil || code != 0 {
				t.Fatal(code, err, stderr.String())
			}
			repliedIntake(t, root, out.String())
			if _, err := os.Stat(panelRecord(t)); !os.IsNotExist(err) {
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
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	setIntakePanelPreference(t, root, true)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Preserve each independent intake selection."))
	mustWriteCLI(t, filepath.Join(root, "other-requirements.md"), cliStructuredRequirement("Preserve the other independent intake selection."))
	commitWorkflowInputs(t, root)
	configurations := [2]string{settings.DefaultConfigurationName, "另一套"}
	if _, err := settings.WriteConfiguration(root, home, "project", configurations[1], settings.DefaultConfiguration(), false, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	base := http.DefaultClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	observed := &intakeWindowObserver{base: base, opened: make(chan panel.WindowDescriptor, 2)}
	http.DefaultClient.Transport = observed
	defer func() {
		http.DefaultClient.Transport = base
	}()
	var outputs [2]lockedTestBuffer
	results := [2]chan error{make(chan error, 1), make(chan error, 1)}
	var previews [2]app.IntakePreview
	var positions [2]int
	var windows [2]panel.WindowDescriptor
	for i := range outputs {
		go func(i int) {
			requirement := "requirements.md"
			if i != 0 {
				requirement = "other-requirements.md"
			}
			code, err := runWorkflowStart([]string{"--root", root, "--precheck", "--clarification-complete", "--requirement", requirement}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdout: &outputs[i], Stderr: io.Discard})
			if err == nil && code != 0 {
				err = fmt.Errorf("precheck returned %d", code)
			}
			results[i] <- err
		}(i)
		waitSelectionOutput(t, &outputs[i], "预检通过")
		previews[i], positions[i] = repliedIntake(t, root, outputs[i].String())
		windows[i] = <-observed.opened
	}
	body, err := os.ReadFile(panelRecord(t))
	if err != nil {
		t.Fatal(err)
	}
	var instance panel.Instance
	if err := json.Unmarshal(body, &instance); err != nil {
		t.Fatal(err)
	}
	choose := func(index int) {
		t.Helper()
		if err := selectPanelTestWindow(ctx, instance, root, home, windows[index].Window, configurations[index]); err != nil {
			t.Fatal("original intake choice", err)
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
	open, result, err := panelTestWindowStatus(ctx, handle.Instance, windows[1].Window)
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
		if want := intakeSelectedText(IO{}, configurations[index], positions[index]); !strings.Contains(outputs[index].String(), want) {
			t.Fatalf("precheck did not return its own window's choice %q: %s", want, outputs[index].String())
		}
	}
	if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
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

type unresolvedPrecheck struct {
	root     string
	service  *panel.ServiceHandle
	peer     *intakePanelTransport
	stdout   *lockedTestBuffer
	stderr   *lockedTestBuffer
	finished chan error
	ctx      context.Context
}

// startUnresolvedPrecheck runs a real initial-panel precheck against a live
// window service and returns once the preview is published with its window open.
func startUnresolvedPrecheck(t *testing.T) *unresolvedPrecheck {
	t.Helper()
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	setIntakePanelPreference(t, root, true)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Keep the original input and return the documented result."))
	commitWorkflowInputs(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	service, err := panel.PrepareService(ctx, home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- service.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-served
		service.Release()
	})
	run := &unresolvedPrecheck{root: root, service: service, stdout: &lockedTestBuffer{}, stderr: &lockedTestBuffer{}, finished: make(chan error, 1), ctx: ctx}
	base := http.DefaultClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	run.peer = &intakePanelTransport{base: base, server: service.Server, output: run.stdout}
	http.DefaultClient.Transport = run.peer
	t.Cleanup(func() {
		http.DefaultClient.Transport = base
	})
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdout: run.stdout, Stderr: run.stderr}
	go func() {
		code, err := runWorkflowStart([]string{"--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, streams)
		if err == nil && code != 0 {
			err = fmt.Errorf("precheck returned %d", code)
		}
		run.finished <- err
	}()
	waitSelectionOutput(t, run.stdout, "预检通过")
	return run
}

func (r *unresolvedPrecheck) wait(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-r.ctx.Done():
		t.Fatal("precheck did not return after its window ended")
	}
}

func requirePanelResult(t *testing.T, run *unresolvedPrecheck, parts ...string) {
	t.Helper()
	stdout := run.stdout.String()
	for _, want := range append([]string{"预检通过，已存为受理材料 1（intake）"}, parts...) {
		if !strings.Contains(stdout, want) {
			t.Fatalf("precheck result lacks %q: %q", want, stdout)
		}
	}
	if stderr := run.stderr.String(); stderr != "" {
		t.Fatalf("precheck split its result across outputs: %q", stderr)
	}
}

func TestInitialIntakePanelReturnsSupersededIntake(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	run := startUnresolvedPrecheck(t)
	mustWriteCLI(t, filepath.Join(run.root, "requirements.md"), cliStructuredRequirement("Another session changed the bound requirement."))
	run.wait(t)
	requirePanelResult(t, run, "状态 superseded", "请重新预检")
	if strings.Contains(run.stdout.String(), "用 workflow select") {
		t.Fatalf("precheck offered to select an intake that no longer holds: %q", run.stdout.String())
	}
}

func TestInitialIntakePanelReturnsNextStepWhenClosedUnselected(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	run := startUnresolvedPrecheck(t)
	if err := closePanelTestWindow(run.ctx, run.service.Instance, run.peer.window.ID); err != nil {
		t.Fatal(err)
	}
	run.wait(t)
	requirePanelResult(t, run, "状态 cancelled", panel.ReasonWindowClosed, "用 workflow select 请用户选择配置，加上 --intake 1。")
}

func TestInitialIntakePanelReturnsSelectedConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	run := startUnresolvedPrecheck(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := selectPanelTestWindow(run.ctx, run.service.Instance, run.root, home, run.peer.window.ID, settings.DefaultConfigurationName); err != nil {
		t.Fatal(err)
	}
	run.wait(t)
	requirePanelResult(t, run, "用户已选择配置「"+settings.DefaultConfigurationName+"」", "用 workflow start 启动，加上 --intake 1。")
}

func TestRepairReturnsItsPanelSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	run := startUnresolvedPrecheck(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(run.root, app.EngineNamespace, "run-original")
	mustWriteCLI(t, filepath.Join(original, "request.json"), `{"runId":"run-original"}`)
	mustWriteCLI(t, filepath.Join(original, "state.json"), `{}`)
	source := filepath.Join(run.root, "findings.md")
	mustWriteCLI(t, source, "1. The original run needs this repair.\n")
	var output lockedTestBuffer
	finished := make(chan error, 1)
	go func() {
		_, err := runWorkflowRepair([]string{"--root", run.root, "--run-id", "run-original", "--source", source + "#1"}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: run.ctx, Stdout: &output})
		finished <- err
	}()
	waitSelectionOutput(t, &output, "预检通过")
	if err := selectPanelTestWindow(run.ctx, run.service.Instance, run.root, home, run.peer.window.ID, settings.DefaultConfigurationName); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if want := intakeSelectedText(IO{}, settings.DefaultConfigurationName, 2); !strings.HasSuffix(output.String(), want+"\n") {
		t.Fatalf("repair did not end with its panel's choice %q: %s", want, output.String())
	}
}

func TestIntakePanelTextDiffersOnlyInTheEntryToCall(t *testing.T) {
	selected := panel.Result{Status: "selected", Configuration: "方案甲"}
	closed := panel.Result{Status: "cancelled", Reason: panel.ReasonWindowClosed}
	unavailable := panel.Result{Status: "unavailable", Reason: "no browser"}
	superseded := panel.Result{Status: "superseded", Reason: "bound file changed"}
	for _, test := range []struct {
		result       panel.Result
		outcome      string
		command, mcp string
	}{
		{selected, "用户已选择配置「方案甲」，这也是启动决定。", "用 workflow start 启动，加上 --intake 3。", "用 select_intake 启动，intake = 3。"},
		{closed, "配置选择面板没有产生选择：状态 cancelled，原因：窗口已被关闭。\n", "用 workflow select 请用户选择配置，加上 --intake 3。", "用 select_intake 请用户选择配置并启动，intake = 3。"},
		{unavailable, "配置选择面板没有产生选择：状态 unavailable，原因：no browser。\n", "用 workflow select 请用户选择配置，加上 --intake 3。", "用 select_intake 请用户选择配置并启动，intake = 3。"},
		{superseded, "配置选择面板没有产生选择：状态 superseded，原因：bound file changed。\n", "这份受理材料已失效，请重新预检，再请用户选择配置。", "这份受理材料已失效，请重新预检，再请用户选择配置。"},
	} {
		if got := intakePanelText(IO{}, test.result, 3); got != test.outcome+test.command {
			t.Errorf("command result = %q", got)
		}
		if got := intakePanelText(IO{nativeTool: "configure"}, test.result, 3); got != test.outcome+test.mcp {
			t.Errorf("tool result = %q", got)
		}
	}
}
