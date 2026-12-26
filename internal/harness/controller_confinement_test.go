package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

// controllerSandboxState is a Codex codex/sandbox-state value as the host
// sends it; its spacing and key order must reach the launcher unchanged.
const controllerSandboxState = `{"permissionProfile": {"type": "managed", "network": "restricted"}, "useMxc": false, "sandboxCwd": "file:///C:/project"}`

// codexShell is the launch prefix a Codex controller lends through launcher.
func codexShell(launcher string) []string {
	return []string{launcher, "sandbox", "--sandbox-state-json", controllerSandboxState, "--"}
}

// sandboxLauncherPeer stands in for the controller's launcher: it records its
// arguments and answers like the sandboxed process, naming the lent
// environment it started with. With a heartbeat path it instead keeps running
// with a descendant that heartbeats into that file.
func sandboxLauncherPeer(log string) int {
	file, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	defer file.Close()
	if err := json.NewEncoder(file).Encode(os.Args[1:]); err != nil {
		panic(err)
	}
	if beat := os.Getenv("FORMAL_GATES_SANDBOX_LAUNCHER_BEAT"); beat != "" {
		executable, err := os.Executable()
		if err != nil {
			panic(err)
		}
		descendant := exec.Command(executable, "-test.run=^TestOwnedProcessStopKillsDescendants$")
		descendant.Env = append(slices.DeleteFunc(os.Environ(), func(entry string) bool {
			return strings.HasPrefix(entry, "FORMAL_GATES_SANDBOX_LAUNCHER_")
		}), "OWNED_HELPER_ROLE=grandchild", "OWNED_BEAT="+beat)
		if err := descendant.Start(); err != nil {
			panic(err)
		}
		time.Sleep(time.Hour)
	}
	fmt.Print("confined output" + os.Getenv("FORMAL_GATES_LENT_ENVIRONMENT"))
	return 3
}

// lendTestSandbox makes this test binary the controller's launcher and
// returns it with the log of its invocations.
func lendTestSandbox(t *testing.T) (launcher, log string) {
	t.Helper()
	launcher, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log = filepath.Join(t.TempDir(), "launcher.jsonl")
	t.Setenv("FORMAL_GATES_SANDBOX_LAUNCHER_LOG", log)
	return launcher, log
}

func launcherInvocations(t *testing.T, log string) [][]string {
	t.Helper()
	body, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var invocations [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			t.Fatal(err)
		}
		invocations = append(invocations, argv)
	}
	return invocations
}

// runTestJob executes a job request the way the supervisor and the managed
// tools do and returns its receipt.
func runTestJob(t *testing.T, request map[string]any) *workflowTestExit {
	t.Helper()
	directory := t.TempDir()
	value, err := jsondoc.Decode(mustJSON(t, request))
	if err != nil {
		t.Fatal(err)
	}
	job := jsondoc.Object(value)
	if err := claimJob(directory, job); err != nil {
		t.Fatal(err)
	}
	exit, err := executeRequest(directory, job, nil)
	if err != nil {
		t.Fatal(err)
	}
	stdout, _ := os.ReadFile(filepath.Join(directory, "stdout.log"))
	return &workflowTestExit{code: *exit.ExitCode, err: *exit.ErrorText, stdout: string(stdout)}
}

type workflowTestExit struct {
	code        int
	err, stdout string
}

func TestChecksRunThroughTheControllerLauncher(t *testing.T) {
	launcher, log := lendTestSandbox(t)
	tools := t.TempDir()
	missing, present := filepath.Join(tools, "missing"), filepath.Join(tools, "present")
	tool := filepath.Join(present, "fgtool")
	if runtime.GOOS == "windows" {
		tool += ".exe"
	}
	for _, directory := range []string{missing, present} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(tool, nil, 0700); err != nil {
		t.Fatal(err)
	}
	confinement := map[string]any{"argv": codexShell(launcher), "environment": map[string]any{"FORMAL_GATES_LENT_ENVIRONMENT": " under the lent environment"}}
	for _, kind := range []string{"approved-development-check", "approved-qa-check", confinedCommandKind} {
		exit := runTestJob(t, map[string]any{"kind": kind, "argv": []string{"fgtool", "original argument"}, "cwd": tools, "stdin": "",
			"environment": map[string]any{"PATH": missing + string(os.PathListSeparator) + present}, "confinement": confinement})
		if exit.code != 3 || exit.err != "" || exit.stdout != "confined output under the lent environment" {
			t.Fatalf("%s did not return the confined process result: %+v", kind, exit)
		}
		invocations := launcherInvocations(t, log)
		argv := invocations[len(invocations)-1]
		want := []string{"sandbox", "--sandbox-state-json", controllerSandboxState, "--"}
		if len(argv) != 6 || !slices.Equal(argv[:4], want) || !strings.EqualFold(argv[4], tool) || argv[5] != "original argument" {
			t.Fatalf("%s launcher argv = %q, want %q then %s", kind, argv, want, tool)
		}
	}
	if exit := runTestJob(t, map[string]any{"kind": "approved-development-check", "argv": []string{launcher}, "cwd": tools, "stdin": "", "environment": map[string]any{}}); exit.code != 3 {
		t.Fatalf("an unconfined check did not run as issued: %+v", exit)
	}
	if invocations := launcherInvocations(t, log); len(invocations) != 4 || len(invocations[3]) != 0 {
		t.Fatalf("an unconfined check was wrapped: %q", invocations)
	}
}

func TestMissingLauncherRefusesTheCheckWithoutRunningIt(t *testing.T) {
	tool, log := lendTestSandbox(t)
	for _, confinement := range []map[string]any{
		{"argv": codexShell(filepath.Join(t.TempDir(), "updated", "codex.exe"))},
		{"argv": []string{filepath.Base(tool), "--"}},
		{"argv": []string{}},
		{"state": controllerSandboxState, "launcher": tool},
	} {
		exit := runTestJob(t, map[string]any{"kind": "approved-development-check", "argv": []string{tool}, "cwd": t.TempDir(), "stdin": "", "environment": map[string]any{}, "confinement": confinement})
		if exit.code != 127 || !strings.Contains(exit.err, "HOST_PERMISSION_UNAVAILABLE") || exit.stdout != "" {
			t.Fatalf("a check without its launcher was not refused: %+v", exit)
		}
	}
	if invocations := launcherInvocations(t, log); len(invocations) != 0 {
		t.Fatalf("a check without its launcher ran unconfined: %q", invocations)
	}
}

func TestRefusedLauncherKeepsTheFileSystemCause(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "updated", "codex.exe")
	_, err := confinedArgv(host.Confinement{Argv: codexShell(missing)}, []string{"tool"})
	if err == nil || !strings.Contains(err.Error(), "HOST_PERMISSION_UNAVAILABLE") || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refusal lost why the launcher is unavailable: %v", err)
	}
}

func signTestGrant(request map[string]any, grant map[string]any) {
	binding, _ := request["binding"].(map[string]any)
	if binding == nil {
		binding = map[string]any{}
		request["binding"] = binding
	}
	grant["controller"] = map[string]any{"write": "workspace", "read": "all", "network": "off", "escalation": "ask"}
	binding["execution_grant"] = grant
}

func TestEditChecksTakeTheSignedControllerSandbox(t *testing.T) {
	confinement := map[string]any{"argv": codexShell(filepath.Join(t.TempDir(), "codex.exe"))}
	fact := nativeToolFact{Workspace: t.TempDir(), Content: json.RawMessage(`{}`), RequestDigest: "original"}
	check := developmentplan.DevelopmentCheck{ID: "edit", Purpose: developmentplan.CheckEdit, Command: "go vet ./..."}
	for _, scenario := range []struct {
		grant    map[string]any
		confined bool
	}{
		{map[string]any{"method": "confinement", "confinement": confinement}, true},
		{map[string]any{"method": "inherit", "confinement": confinement}, true},
		{map[string]any{"method": "executor", "executor": map[string]any{"sandbox": "read-only", "approval": "never"}}, false},
		{map[string]any{"method": "handoff", "handoff": map[string]any{"provider": "codex", "parent": "controller"}}, false},
	} {
		original := map[string]any{"engine": map[string]any{}}
		signTestGrant(original, scenario.grant)
		request, err := editCheckRequest(fact, check, original)
		if err != nil {
			t.Fatal(err)
		}
		if got := request["confinement"]; (got != nil) != scenario.confined || scenario.confined && !jsonEqual(t, got, confinement) {
			t.Fatalf("%s edit check confinement = %v", scenario.grant["method"], got)
		}
	}
}

func jsonEqual(t *testing.T, left, right any) bool {
	t.Helper()
	return string(mustJSON(t, left)) == string(mustJSON(t, right))
}

// confinedToolFixture signs the managed-tools fixture's development duty with
// the controller's lent sandbox.
func confinedToolFixture(t *testing.T, provider, launcher string) (string, string) {
	t.Helper()
	directory, workspace := nativeToolFixtureFor(t, definition.HandlerDevelopmentBatch)
	path := filepath.Join(directory, "native-request.json")
	value, err := readJSONFile(path)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	request["provider"] = provider
	signTestGrant(request, map[string]any{"method": "confinement", "confinement": map[string]any{"argv": codexShell(launcher)}})
	if err := writeAtomicJSON(path, request); err != nil {
		t.Fatal(err)
	}
	return directory, workspace
}

func TestConfinedRunnerOffersOnlyManagedToolsAndItsOwnCommand(t *testing.T) {
	directory, _ := confinedToolFixture(t, host.WorkBuddy, filepath.Join(t.TempDir(), "codex.exe"))
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if nativeCommands(request) || !signedGrant(request).ControllerCommands() {
		t.Fatal("a confined runner kept its native commands")
	}
	tools, _, err := loadNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission}, false)
	if err != nil {
		t.Fatal(err)
	}
	if tools.handsOffCommands() || !tools.offersControllerCommand() {
		t.Fatal("a confined runner hands its commands to the controller session")
	}
	schemas, err := tools.projectedSchemas(nil)
	if err != nil || len(schemas) != 3 || jsondoc.Get(schemas[2], "name") != nativeCommandTool || !strings.Contains(jsondoc.Text(jsondoc.Get(schemas[2], "description")), "sandbox") {
		t.Fatalf("a confined runner lost run_command: %v", schemas)
	}
	for _, schema := range schemas {
		if jsondoc.Get(jsondoc.Get(jsondoc.Get(schema, "inputSchema"), "properties"), workbuddyHookRequestField) != nil {
			t.Fatalf("a confined command declares the controller hook binding: %v", schema)
		}
	}
}

func TestConfinedRunCommandRunsInTheControllerSandbox(t *testing.T) {
	launcher, log := lendTestSandbox(t)
	directory, workspace := confinedToolFixture(t, host.DeepSeek, launcher)
	var recorded []map[string]any
	services := ExecutionServices{
		AdmitWorkspace: func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
			access, err := nativeToolAdmission(job, request)
			access.NativeCommand = func(string, string) (func() (json.RawMessage, error), error) {
				t.Fatal("a confined command was handed to the controller session")
				return nil, nil
			}
			return access, err
		},
		RecordToolWrite: func(job string, _, payload map[string]any) error {
			if job != directory {
				t.Fatalf("the command write was recorded for another job: %s", job)
			}
			recorded = append(recorded, payload)
			return nil
		},
	}
	const command = "go generate ./..."
	reply := callManagedNativeMCP(t, directory, nativeCommandTool, map[string]any{"command": command}, map[string]any{"formal-gates/native-call": "original-call"}, services)
	if !strings.Contains(reply, `\"exitCode\":3`) || !strings.Contains(reply, "confined output") {
		t.Fatalf("run_command did not return the confined result: %s", reply)
	}
	if len(recorded) != 1 || jsondoc.Get(jsondoc.Get(recorded[0], "tool_input"), "command") != command || recorded[0]["cwd"] != workspace || recorded[0]["tool_use_id"] != "original-call" {
		t.Fatalf("the write guard did not see the original command: %v", recorded)
	}
	invocations := launcherInvocations(t, log)
	_, shell := confinedShell()
	if len(invocations) != 1 {
		t.Fatalf("launcher invocations = %q", invocations)
	}
	argv := invocations[0]
	if len(argv) != 5+len(shell) || !slices.Equal(argv[:4], []string{"sandbox", "--sandbox-state-json", controllerSandboxState, "--"}) ||
		!strings.EqualFold(strings.TrimSuffix(filepath.Base(argv[4]), filepath.Ext(argv[4])), strings.TrimSuffix(filepath.Base(shell[0]), ".exe")) ||
		!slices.Equal(argv[5:], append(shell[1:], command)) {
		t.Fatalf("run_command launcher argv = %q, shell %q", argv, shell)
	}
}

func TestConfinedRunCommandWithoutItsLauncherIsRefused(t *testing.T) {
	launcher, log := lendTestSandbox(t)
	moved := filepath.Join(filepath.Dir(launcher), "updated", filepath.Base(launcher))
	directory, _ := confinedToolFixture(t, host.DeepSeek, moved)
	services := ExecutionServices{
		AdmitWorkspace: func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
			access, err := nativeToolAdmission(job, request)
			access.NativeCommand = func(string, string) (func() (json.RawMessage, error), error) {
				t.Fatal("a command without its launcher was handed to the controller session")
				return nil, nil
			}
			return access, err
		},
		RecordToolWrite: func(string, map[string]any, map[string]any) error { return nil },
	}
	reply := callManagedNativeMCP(t, directory, nativeCommandTool, map[string]any{"command": "go generate ./..."}, map[string]any{"formal-gates/native-call": "original-call"}, services)
	if !strings.Contains(reply, "HOST_PERMISSION_UNAVAILABLE") || strings.Contains(reply, "confined output") {
		t.Fatalf("run_command without its launcher was not refused: %s", reply)
	}
	if invocations := launcherInvocations(t, log); len(invocations) != 0 {
		t.Fatalf("run_command without its launcher ran: %q", invocations)
	}
}

func TestCancelledConfinedRunCommandReapsItsProcessTree(t *testing.T) {
	launcher, _ := lendTestSandbox(t)
	beat := filepath.Join(t.TempDir(), "heartbeat")
	t.Setenv("FORMAL_GATES_SANDBOX_LAUNCHER_BEAT", beat)
	directory, _ := confinedToolFixture(t, host.DeepSeek, launcher)
	services := ExecutionServices{AdmitWorkspace: nativeToolAdmission, RecordToolWrite: func(string, map[string]any, map[string]any) error { return nil }}
	tools, _, err := loadNativeWorkspaceTools(directory, services, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		_, err := tools.invokeNativeCommand(ctx, true, json.RawMessage(`{"command":"go generate ./..."}`))
		returned <- err
	}()
	heartbeat := func() string {
		body, _ := os.ReadFile(beat)
		return string(body)
	}
	for deadline := time.Now().Add(10 * time.Second); heartbeat() == ""; {
		if time.Now().After(deadline) {
			t.Fatal("the confined command's descendant never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-returned:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled run_command returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a cancelled run_command kept waiting for its command")
	}
	last := heartbeat()
	time.Sleep(1500 * time.Millisecond)
	if heartbeat() != last {
		t.Fatal("the cancelled command's descendant kept running")
	}
	jobs, err := filepath.Glob(filepath.Join(directory, "commands", "command-*"))
	if err != nil || len(jobs) != 1 {
		t.Fatalf("command jobs = %v %v", jobs, err)
	}
	if receipt := readReceipt(t, jobs[0]); receipt["exit_code"] != float64(130) || receipt["error"] != "owned job was cancelled" {
		t.Fatalf("the cancellation was not recorded: %v", receipt)
	}
}

func TestWorkflowServeAsksCodexForTheControllerSandbox(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		channel *mcp.HostChannel
	}{{"workflow serve", &mcp.HostChannel{}}, {"runner tools", nil}} {
		t.Run(scenario.name, func(t *testing.T) {
			input, feed := io.Pipe()
			var output, diagnostics testkit.OutputBuffer
			callers := make(chan host.Call, 1)
			ctx, stop := context.WithCancel(context.Background())
			served := make(chan int, 1)
			go func() {
				served <- mcp.ServeToolsWithContext(ctx, input, &output, &diagnostics, nil, func(callCtx context.Context, _ string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
					caller, _ := mcp.NativeCall(callCtx)
					callers <- caller
					return map[string]any{}, nil
				}, nil, scenario.channel)
			}()
			t.Cleanup(func() {
				stop()
				feed.Close()
				input.Close()
				select {
				case <-served:
				case <-time.After(3 * time.Second):
					t.Error("connection did not close")
				}
			})
			fmt.Fprintln(feed, `{"id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"codex-mcp-client"},"capabilities":{}}}`)
			testkit.WaitOutput(t, &output, `"id":1`)
			declared := strings.Contains(output.String(), `"experimental":{"codex/sandbox-state":{}}`)
			if declared != (scenario.channel != nil) {
				t.Fatalf("sandbox capability declared=%v: %s", declared, output.String())
			}
			fmt.Fprintln(feed, `{"id":2,"method":"tools/call","params":{"name":"drive","arguments":{},"_meta":{"x-codex-turn-metadata":{"thread_id":"thread","turn_id":"turn"},`+
				`"codex/sandbox-state":`+controllerSandboxState+`,"codex/sandbox-launcher":{"codexExecutable":"C:\\Codex\\codex.exe"}}}}`)
			select {
			case caller := <-callers:
				if caller.Provider != host.Codex || !caller.Sandbox.Equal(&host.Confinement{Argv: codexShell(`C:\Codex\codex.exe`)}) {
					t.Fatalf("the tools/call sandbox did not reach the call: %+v", caller)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("tools/call was not served")
			}
		})
	}
}
