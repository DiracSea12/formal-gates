package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
)

func TestStartUsesRegisteredProjectAndControllerProfile(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	serveRoot, root := t.TempDir(), t.TempDir()
	servingTarget := installConfirmationHost(t, serveRoot, host.Codex)
	installed := installation.InstallOptions{Source: servingTarget, Host: host.Codex, Scope: "project", Project: root, BinaryTarget: os.Args[0], Force: true, SkipHooks: true}
	report, err := installation.Install(installed)
	if err != nil {
		t.Fatal(err)
	}
	installed.Bootstrap = true
	if _, err := installation.Install(installed); err != nil {
		t.Fatal(err)
	}
	global := installed
	global.Scope, global.Project, global.Bootstrap = "global", "", false
	if _, err := installation.Install(global); err != nil {
		t.Fatal(err)
	}
	global.Bootstrap = true
	if _, err := installation.Install(global); err != nil {
		t.Fatal(err)
	}
	controllerHome, workerHome := t.TempDir(), t.TempDir()
	configureStartHomes(t, serveRoot, controllerHome, "")
	configureStartHomes(t, root, "", workerHome)
	position := hostPermissionProject(t, root)
	caller := startControllerCall()
	writeStartControllerRollout(t, filepath.Join(controllerHome, ".codex"), caller)
	streams := testIO()
	streams.nativeCall = &caller
	streams.nativeSource = &caller.Source
	unregisteredRoot := t.TempDir()
	for _, rejected := range []struct {
		root, target string
		intake       int
	}{
		{root: root, target: t.TempDir(), intake: position},
		{root: unregisteredRoot, target: servingTarget, intake: hostPermissionProject(t, unregisteredRoot)},
	} {
		arguments := mustJSON(t, map[string]any{"root": rejected.root, "intake": rejected.intake})
		if _, err := callConfirmationTool("select_intake", arguments, streams, noStartConfirmation(t), serveRoot, rejected.target); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
			t.Fatalf("an unregistered source or project scope was accepted: %v", err)
		}
		if _, err := os.Stat(filepath.Join(rejected.root, app.EngineNamespace)); !os.IsNotExist(err) {
			t.Fatalf("rejected installation wrote startup state: %v", err)
		}
	}
	value, err := callConfirmationTool("select_intake", mustJSON(t, map[string]any{"root": root, "intake": position}), streams, noStartConfirmation(t), serveRoot, servingTarget)
	if err != nil {
		t.Fatal(err)
	}
	runID := repliedRun(t, value.(harness.MCPToolResult).Text)
	var request app.StartRequest
	if err := readJSONFileInto(filepath.Join(root, app.EngineNamespace, runID, "request.json"), &request); err != nil {
		t.Fatal(err)
	}
	dependencies := testDependencies()
	dependencies.ResolveInstallation = installation.ResolveRunInstallation
	dependencies.NativeConfigRoot = harness.NativeConfigRoot
	owner, err := dependencies.Open(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	started := currentRun(t, owner)
	if request.IntakeSelection == nil || request.InstalledTargetIdentity != report.Targets[0].RegistryRecordID || !vcs.SamePath(started.Settings.Values.Native["codexConfigRoot"], filepath.Join(controllerHome, ".codex")) || !vcs.SamePath(started.Settings.Values.Native["claudeHome"], workerHome) {
		t.Fatal("startup did not retain the original choice, controller profile and independent worker settings", request.InstalledTargetIdentity, started.Settings)
	}
	caller = codexControllerCall(t, owner, caller.Session)
	streams.nativeCall = &caller
	streams.nativeSource = &caller.Source
	advanced, err := consumeWorkflow(streams, owner, root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(advanced.Operations) == 0 {
		t.Fatalf("reconnected original driver could not claim the pending duty: %v", advanced.Blocked)
	}
	start := originalOperation(t, advanced.Operations, workflow.ExecutionStart)
	creationHome, err := host.CodexCreationHome(start.Request)
	if err != nil || start.Parent != caller.Session || !vcs.SamePath(creationHome, filepath.Join(controllerHome, ".codex")) {
		t.Fatalf("original driver authority and child creation used different profiles: %q %v", creationHome, err)
	}
}

func TestStartWithoutControllerProofKeepsIntakeChoice(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, entry := range []string{"MCP", "CLI"} {
		t.Run(entry, func(t *testing.T) {
			root := t.TempDir()
			target := installConfirmationHost(t, root, host.Codex)
			controllerHome := t.TempDir()
			configureStartHomes(t, root, controllerHome, "")
			position := hostPermissionProject(t, root)
			caller := startControllerCall()
			streams := testIO()
			var start func() error
			if entry == "MCP" {
				streams.nativeCall, streams.nativeTool = &caller, "select_intake"
				arguments := mustJSON(t, map[string]any{"intake": position})
				start = func() error {
					_, err := callConfirmationTool("select_intake", arguments, streams, noStartConfirmation(t), root, target)
					return err
				}
			} else {
				t.Setenv("CODEX_THREAD_ID", caller.Session)
				args := []string{"--root", root, "--package-root", target, "--run-id", "controlled-start", "--intake", strconv.Itoa(position)}
				streams.Stdout, streams.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
				start = func() error {
					_, err := runWorkflowStart(args, streams)
					return err
				}
			}
			if err := start(); err == nil || !strings.Contains(err.Error(), "HOST_CONTEXT_UNAVAILABLE") {
				t.Fatalf("missing original controller facts did not stop startup: %v", err)
			} else if entry == "MCP" {
				assertKeptSelection(t, err, "HOST_CONTEXT_UNAVAILABLE", "仅评审")
			}
			if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
				t.Fatalf("missing original controller facts left startup state: %v", err)
			}
			other := caller
			other.Session = "22222222-2222-4222-8222-222222222222"
			writeStartControllerRollout(t, filepath.Join(controllerHome, ".codex"), other)
			if err := start(); err == nil || !strings.Contains(err.Error(), "HOST_CONTEXT_UNAVAILABLE") {
				t.Fatalf("another conversation's evidence authorized startup: %v", err)
			}
			writeStartControllerRollout(t, filepath.Join(controllerHome, ".codex"), caller)
			if err := start(); err != nil {
				t.Fatalf("reconnected controller could not use the original choice: %v", err)
			}
		})
	}
}

func configureStartHomes(t *testing.T, root, codexHome, claudeHome string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"codexExecutable": executable}
	if codexHome != "" {
		values["codexHome"] = codexHome
	}
	if claudeHome != "" {
		values["claudeHome"] = claudeHome
	}
	writeJSONFile(t, filepath.Join(root, ".gates", "config.json"), values)
}

func startControllerCall() host.Call {
	const session = "11111111-1111-4111-8111-111111111111"
	return host.Call{Provider: host.Codex, Session: session, Turn: "controller-turn", Source: host.CallSource{Session: session, Transport: host.CodexCodeModeTransport}}
}

// writeStartControllerRollout records the running turn of the conversation
// that starts a run.
func writeStartControllerRollout(t *testing.T, codexHome string, caller host.Call) {
	t.Helper()
	var body strings.Builder
	for _, record := range codexControllerTurn(caller.Session, caller.Turn) {
		body.Write(mustJSON(t, record))
		body.WriteByte('\n')
	}
	name := "rollout-2026-10-25T12-00-00-" + caller.Session + ".jsonl"
	mustWriteCLI(t, filepath.Join(codexHome, "sessions", "2026", "10", "25", name), body.String())
}

func noStartConfirmation(t *testing.T) func(any) error {
	t.Helper()
	return func(value any) error {
		t.Fatalf("startup requested another confirmation: %+v", value)
		return nil
	}
}
