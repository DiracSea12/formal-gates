package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"formal-gates/internal/installation"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/cli"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
)

func isolatedPackageAdmission(t *testing.T, source string) app.Admission {
	t.Helper()
	home := testkit.ShortRoot(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, source, "claude")
	binaryName := "formal-gates"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	options := installation.InstallOptions{Source: source, Host: "claude", Scope: "global", RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", binaryName), Force: true, SkipHooks: true}
	t.Cleanup(func() {
		if destination := os.Getenv("FORMAL_GATES_TEST_EVIDENCE"); destination != "" {
			for _, name := range []string{"registry.json", "registry.json.install.json"} {
				target := filepath.Join(destination, t.Name(), name)
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Error(err)
					continue
				}
				if err := os.WriteFile(target, repairBytes(t, filepath.Join(home, name)), 0600); err != nil {
					t.Error(err)
				}
			}
		}
	})
	report, err := installation.Install(options)
	if err != nil {
		t.Fatal(err)
	}
	document, err := installation.LoadRegistry(options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	originalArg := os.Args[0]
	os.Args[0] = document.Records[0].LauncherPath
	t.Cleanup(func() { os.Args[0] = originalArg })
	identity, err := installation.ResolveEngineAdmission(source, report.Targets[0].TargetPath, options.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	admission := app.Admission{LauncherPath: identity.LauncherPath, Root: source, RegistryPath: identity.RegistryPath, Target: identity.Target, Provider: identity.Provider, PackageDigest: identity.PackageDigest, InstalledTargetIdentity: identity.RecordID, Generation: identity.Generation, Lease: identity.Lease, Token: identity.Token}
	return admission
}
func TestCompletedRepairInstallsAndResumesThroughPublicApplication(t *testing.T) {
	source := repairPackage(t)
	admission := isolatedPackageAdmission(t, source)
	dependencies := app.Dependencies{ResolveInstallation: installation.ResolveRunInstallation, InstallCompletedRepair: installation.InstallCompletedRepair, NativeConfigRoot: harness.NativeConfigRoot, NativeJobAlive: harness.NativeJobAlive, NativeStartVerifier: harness.VerifyNativeStart, WorkerTools: harness.WorkerToolDeclarations}
	f := app.RepairPromotionFixture(t, source, &admission, dependencies)
	originalState := filepath.Join(source, app.EngineNamespace, "validation", "state.json")
	before := repairBytes(t, originalState)
	result, err := f.AdmitAndAdvance(context.Background(), app.Session{ObserveOnly: true})
	if err != nil || !strings.Contains(result.Blocked[result.Run.RunID], "WORKFLOW_CONTINUATION_REQUIRED") || result.Run.Status != "COMPLETE" {
		t.Fatalf("installed repair without receiver lost its original obligation: %s %v %v", result.Run.Status, result.Blocked, err)
	}
	if !bytes.Equal(before, repairBytes(t, originalState)) {
		t.Fatal("install mutated the original business state")
	}
	document, err := installation.LoadRegistry(admission.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	generation := document.Records[0].Generation
	if generation <= admission.Generation || document.Records[0].VCSIdentity != "git:"+result.Run.PromotedSnapshot {
		t.Fatal("installer did not bind the actual promoted candidate", document.Records[0])
	}
	var request app.StartRequest
	if err := json.Unmarshal(repairBytes(t, filepath.Join(filepath.Dir(originalState), "request.json")), &request); err != nil || request.AdmissionGeneration != generation {
		t.Fatal("installation did not rebind the original request", request.AdmissionGeneration, generation, err)
	}
	if _, err := os.Stat(filepath.Join(source, ".gates", "tmp", "repair-workspaces", "program-repair")); !os.IsNotExist(err) {
		t.Fatal("completed repair workspace remained", err)
	}
	terminalPath := filepath.Join(source, app.EngineNamespace, "program-repair", "terminal-summary.json")
	terminal := repairBytes(t, terminalPath)
	for i := 0; i < 2; i++ {
		opened, err := dependencies.Open(source, "program-repair")
		if err != nil {
			t.Fatal(err)
		}
		resumed := false
		_, err = opened.AdmitAndAdvance(context.Background(), app.Session{ObserveOnly: true, ResumeRepair: func(_ context.Context, binding *app.RepairBinding, result app.AdvanceResult) (bool, error) {
			resumed = true
			if binding.Root != source || binding.RunID != "validation" || result.Run.Status != "COMPLETE" {
				t.Fatal("continuation lost the original binding", binding, result.Run.Status)
			}
			program, err := installation.InstalledWorkflowProgram(binding.Root, binding.Admission.InstalledTargetIdentity, binding.Admission.RegistryPath)
			if err != nil {
				return true, err
			}
			command := exec.Command(program.LauncherPath, "workflow", "show", "--root", source, "--run-id", binding.RunID, "--machine")
			output, err := command.CombinedOutput()
			var view app.Run
			if err != nil || json.Unmarshal(output, &view) != nil || view.RunID != binding.RunID {
				t.Fatalf("installed program cannot reopen original run: %s %v", output, err)
			}
			return true, nil
		}})
		if err != nil || !resumed {
			t.Fatal("reopened repair did not resume", resumed, err)
		}
		document, err = installation.LoadRegistry(admission.RegistryPath)
		if err != nil || document.Records[0].Generation != generation || !bytes.Equal(terminal, repairBytes(t, terminalPath)) {
			t.Fatal("reopening installed again or changed the terminal receipt", err)
		}
	}
	t.Run("ordinary-command", func(t *testing.T) {
		var output, diagnostic bytes.Buffer
		code := cli.Run("formal-gates", []string{"workflow", "drive", "--root", source, "--run-id", "program-repair", "--machine"}, cli.IO{Application: dependencies, Stdout: &output, Stderr: &diagnostic})
		var value struct {
			Run      app.Run                    `json:"run"`
			Children map[string]json.RawMessage `json:"children"`
		}
		if err := json.Unmarshal(output.Bytes(), &value); err != nil || code != 0 || diagnostic.Len() != 0 || value.Run.RunID != "validation" || len(value.Children["program-repair"]) == 0 {
			t.Fatalf("ordinary command discarded successor: code=%d body=%s diagnostic=%s error=%v", code, output.Bytes(), diagnostic.Bytes(), err)
		}
	})
	t.Run("cancelled-call-and-later-receiver", func(t *testing.T) {
		repairConnectionContinuation(t, source, admission.Target, dependencies)
	})
	document, err = installation.LoadRegistry(admission.RegistryPath)
	if err != nil || document.Records[0].Generation != generation || !bytes.Equal(terminal, repairBytes(t, terminalPath)) {
		t.Fatal("continuation consumers repeated installation or rewrote terminal facts", err)
	}
}

func repairConnectionContinuation(t *testing.T, root, target string, dependencies app.Dependencies) {
	t.Helper()
	// Only the program that holds the host connection resumes an installed run.
	t.Setenv("FORMAL_GATES_CONNECTED_WORKFLOW_PROGRAM", strconv.Itoa(os.Getpid()))
	started, release := make(chan struct{}), make(chan struct{})
	var installations atomic.Int32
	dependencies.InstallCompletedRepair = func(ctx context.Context, root string, run app.Run) (*app.RepairBinding, error) {
		if installations.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return installation.InstallCompletedRepair(ctx, root, run)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	input, send := io.Pipe()
	output, reply := io.Pipe()
	defer send.Close()
	defer output.Close()
	done := make(chan int, 1)
	go func() {
		defer reply.Close()
		done <- cli.Run("formal-gates", []string{"workflow", "serve", "--root", root, "--package-root", target}, cli.IO{Application: dependencies, Context: ctx, Stdin: input, Stdout: reply, Stderr: io.Discard})
	}()
	responses := make(chan map[string]json.RawMessage, 8)
	var writing sync.Mutex
	encoder := json.NewEncoder(send)
	write := func(value any) error {
		writing.Lock()
		defer writing.Unlock()
		return encoder.Encode(value)
	}
	go func() {
		defer close(responses)
		decoder := json.NewDecoder(output)
		for {
			var message map[string]json.RawMessage
			if decoder.Decode(&message) != nil {
				return
			}
			// The holding program records which runs its successor owns and
			// runs the installed program for it.
			var result any
			switch string(message["method"]) {
			case `"formal-gates/programOwner"`:
				result = map[string]any{}
			case `"formal-gates/programCall"`:
				var call struct {
					Launcher  string `json:"launcher"`
					Arguments struct {
						RunID string `json:"runId"`
					} `json:"arguments"`
				}
				if err := json.Unmarshal(message["params"], &call); err != nil {
					t.Error(err)
				}
				view, err := exec.CommandContext(ctx, call.Launcher, "workflow", "drive", "--root", root, "--run-id", call.Arguments.RunID, "--machine").Output()
				if err != nil {
					t.Error(err)
				}
				result = map[string]any{"content": []any{}, "structuredContent": json.RawMessage(view)}
			default:
				responses <- message
				continue
			}
			_ = write(map[string]any{"jsonrpc": "2.0", "id": message["id"], "result": result})
		}
	}()
	writeCall := func(value any) {
		t.Helper()
		if err := write(value); err != nil {
			t.Fatal(err)
		}
	}
	readCall := func(id string) map[string]json.RawMessage {
		t.Helper()
		for {
			select {
			case value, ok := <-responses:
				if !ok {
					t.Fatal("connection closed before response", id)
				}
				if string(value["id"]) == id {
					return value
				}
				t.Fatalf("unexpected native request: %s", value)
			case <-ctx.Done():
				t.Fatal("response timed out", id)
			}
		}
	}
	writeCall(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "repair-test", "version": "1"}}})
	readCall("1")
	request := func(id int) any {
		return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "resume_installed_run", "arguments": map[string]string{"root": root, "runId": "program-repair"}}}
	}
	writeCall(request(2))
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("installation was not reached")
	}
	writeCall(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 2, "reason": "caller withdrew during installation"}})
	cancelled := readCall("2")
	if len(cancelled["error"]) == 0 && !bytes.Contains(cancelled["result"], []byte("cancel")) {
		t.Fatal("cancelled call did not return its own diagnostic", cancelled)
	}
	writeCall(request(3))
	close(release)
	resumed := readCall("3")
	var result struct {
		IsError bool `json:"isError"`
		Value   struct {
			Run      app.Run                    `json:"run"`
			Children map[string]json.RawMessage `json:"children"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(resumed["result"], &result); err != nil || result.IsError || result.Value.Run.RunID != "validation" || len(result.Value.Children["program-repair"]) == 0 {
		t.Fatalf("later receiver lost original continuation: %s %v", resumed, err)
	}
	if installations.Load() != 2 {
		t.Fatal("unexpected completion attempts", installations.Load())
	}
	_ = send.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatal("serve exit", code)
		}
	case <-ctx.Done():
		t.Fatal("serve retained successor after EOF")
	}
}

func repairBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func repairPackage(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	repository := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	source := testkit.ShortRoot(t)
	var manifest struct {
		Parts []string `json:"package_parts"`
	}
	if err := json.Unmarshal(repairBytes(t, filepath.Join(repository, "formal-gates.manifest.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	for _, part := range append(manifest.Parts, "go.sum", "install.command", "install.ps1", "install.bat") {
		if part == "bin/" {
			continue
		}
		path := filepath.Join(repository, filepath.FromSlash(part))
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(source, filepath.FromSlash(part))
		if info.IsDir() {
			if err := os.CopyFS(target, os.DirFS(path)); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, repairBytes(t, path), info.Mode()); err != nil {
				t.Fatal(err)
			}
		}
	}
	files := map[string]string{".gitignore": ".gates/\n.claude/\nCLAUDE.md\nbin/\n", "app.go": "package main\nfunc main() {}\n", "app": "#!/bin/sh\n[ \"$1\" = run ] && [ \"$2\" = valid ]\n"}
	if runtime.GOOS == "windows" {
		delete(files, "app")
		files["app.cmd"] = "@echo off\r\nif \"%~1\"==\"run\" if \"%~2\"==\"valid\" exit /b 0\r\nexit /b 1\r\n"
	}
	for path, body := range files {
		if err := os.WriteFile(filepath.Join(source, path), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	binary := "formal-gates"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	command := exec.Command("go", "build", "-o", filepath.Join(source, "bin", binary), "./cmd/formal-gates")
	command.Dir = source
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build isolated package: %s %v", output, err)
	}
	for _, args := range [][]string{{"init"}, {"config", "user.name", "Repair fixture"}, {"config", "user.email", "repair@example.invalid"}, {"config", "core.autocrlf", "false"}, {"add", "."}, {"commit", "-m", "Plugin fixture"}} {
		if output, err := (vcs.ExecRunner{}).Run(source, "git", args...); err != nil {
			t.Fatalf("git %v: %s %v", args, output, err)
		}
	}
	return source
}
