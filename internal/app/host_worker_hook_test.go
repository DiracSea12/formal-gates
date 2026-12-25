package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestHostWorkerDeveloperUsesNativeCommandsAndWorkflowTools(t *testing.T) {
	f := newHostHookFixture(t, definition.HandlerDevelopmentBatch)
	for _, tc := range []struct{ tool, command string }{
		{"functions.exec_command", "go version"},
		{"functions.write_stdin", ""},
		{"mcp__formal_gates__program_source", ""},
		{"mcp__formal_gates__confirm_conversation", ""},
	} {
		decision, err := Hook(testDependencies(), f.payload(tc.tool, tc.command, nil), "codex")
		if err != nil || decision.PermissionDecision != "allow" {
			t.Fatalf("issued developer lost %s: %+v %v", tc.tool, decision, err)
		}
	}
}

func TestHostWorkerDeveloperRespectsFrozenMaterial(t *testing.T) {
	f := newHostHookFixture(t, definition.HandlerDevelopmentBatch)
	f.cwd = f.root
	for _, tc := range []struct {
		tool, command string
		input         any
	}{
		{"Write", "", map[string]any{"file_path": "requirements.md"}},
		{"Edit", "", map[string]any{"file_path": "design.md"}},
		{"functions.apply_patch", "", "*** Begin Patch\n*** Update File: requirements.md\n@@\n-a\n+b\n*** End Patch"},
		{"functions.exec_command", `python -c "from pathlib import Path; Path('requirements.md').write_text('changed')"`, nil},
	} {
		payload := f.payload(tc.tool, tc.command, tc.input)
		for range 2 {
			decision, err := Hook(testDependencies(), payload, "codex")
			if err != nil || decision.PermissionDecision != "deny" || !strings.Contains(decision.Reason, "FROZEN_MATERIAL") {
				t.Fatalf("frozen material write through %s: %+v %v", tc.tool, decision, err)
			}
		}
	}
	if decision, err := Hook(testDependencies(), f.payload("Write", "", map[string]any{"file_path": "main.go"}), "codex"); err != nil || decision.PermissionDecision != "allow" {
		t.Fatalf("developer code write: %+v %v", decision, err)
	}
	f.state.PendingAsks["requirement-change"] = workflow.PendingAsk{RequestID: "requirement-change", Control: workflow.ControlRequestRequirementChange}
	f.saveState()
	if decision, err := Hook(testDependencies(), f.payload("Write", "", map[string]any{"file_path": "requirements.md"}), "codex"); err != nil || decision.PermissionDecision != "allow" {
		t.Fatalf("open requirement change: %+v %v", decision, err)
	}
}

func TestHostWorkerHookKeepsManagedToolBoundaryAcrossDirectories(t *testing.T) {
	f := newHostHookFixture(t)
	for _, tc := range []struct {
		name, tool, command string
		input               any
		want                string
	}{
		{"native patch", "functions.apply_patch", "", "*** Begin Patch\n*** End Patch", "deny"},
		{"native Python", "functions.exec_command", "python -c \"open('file.py','w').write('x')\"", nil, "deny"},
		{"native PowerShell", "functions.exec_command", "Set-Content -LiteralPath file.py -Value x", nil, "deny"},
		{"native read", "functions.exec_command", "Get-Content file.py", nil, "deny"},
		{"native worker", "worker", "", map[string]any{"operation": "workspace", "arguments": map[string]any{"action": "context"}}, "allow"},
		{"managed worker", "mcp__formal_gates__worker", "", map[string]any{"operation": "workspace"}, "allow"},
		{"managed semantic", "mcp__formal-gates__submit_semantics", "", map[string]any{}, "allow"},
		{"native control confirmation", "mcp__formal_gates__confirm_control", "", map[string]any{}, "allow"},
		{"native interaction confirmation", "mcp__formal_gates__confirm_native", "", map[string]any{}, "allow"},
		{"code mode container", "functions.exec", "", "await tools.mcp__formal_gates__worker({operation:'workspace'})", "allow"},
		{"code mode wait", "functions.wait", "", map[string]any{"cell_id": "original"}, "allow"},
		{"managed CLI", "functions.exec_command", `formal-gates workflow worker --operation workspace --root "project"`, nil, "allow"},
		{"PowerShell managed CLI", "functions.exec_command", `& 'C:/Program Files/formal-gates/formal-gates.exe' workflow worker --material 'C:/project/.gates/engine/run/materials/original.json' --operation workspace --arguments '{"action":"comparison"}'`, nil, "allow"},
		{"PowerShell managed submit", "functions.exec_command", `  & 'C:/tools/formal-gates.exe' workflow worker --operation submit --arguments '{"message":"quoted | data & text; retained"}'`, nil, "allow"},
		{"PowerShell other executable", "functions.exec_command", `& 'C:/tools/python.exe' -c "print(1)"`, nil, "deny"},
		{"PowerShell repeated call operator", "functions.exec_command", `& & 'C:/tools/formal-gates.exe' workflow worker --operation workspace`, nil, "deny"},
		{"PowerShell leading conjunction", "functions.exec_command", `&& 'C:/tools/formal-gates.exe' workflow worker --operation workspace`, nil, "deny"},
		{"PowerShell CLI then conjunction", "functions.exec_command", `& 'C:/tools/formal-gates.exe' workflow worker --operation workspace && Get-Date`, nil, "deny"},
		{"PowerShell CLI then semicolon", "functions.exec_command", `& 'C:/tools/formal-gates.exe' workflow worker --operation workspace; Get-Date`, nil, "deny"},
		{"PowerShell CLI then pipeline", "functions.exec_command", `& 'C:/tools/formal-gates.exe' workflow worker --operation workspace | Set-Content file.py`, nil, "deny"},
		{"PowerShell CLI redirected", "functions.exec_command", `& 'C:/tools/formal-gates.exe' workflow worker --operation workspace > file.py`, nil, "deny"},
		{"CLI followed by write", "functions.exec_command", `formal-gates workflow worker --operation workspace; Set-Content file.py x`, nil, "deny"},
		{"CLI redirected to code", "functions.exec_command", `formal-gates workflow worker --operation workspace > file.py`, nil, "deny"},
		{"other CLI command", "functions.exec_command", `formal-gates harness native job`, nil, "deny"},
		{"unrelated MCP workspace", "mcp__other__workspace", "", map[string]any{}, "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := f.payload(tc.tool, tc.command, tc.input)
			decision, err := Hook(testDependencies(), payload, "codex")
			if err != nil || decision.PermissionDecision != tc.want {
				t.Fatalf("tool=%s: decision=%+v, error=%v, want=%s", tc.tool, decision, err, tc.want)
			}
			if tc.want == "deny" {
				response, ok := host.HookResponse(host.Codex, decision).(host.CodexHookDecision)
				if !ok || response.Decision != "block" || response.Reason != worker.ManagedToolRefusal(definition.HandlerGate) {
					t.Fatal("native hook did not return the issued gate's worker guidance", response)
				}
			}
		})
	}
}

func TestHostWorkerHookDoesNotTreatOtherChildrenOrReferencesAsBindings(t *testing.T) {
	for _, change := range []string{"other turn", "other entity", "reference only", "other attempt", "terminal run", "parent only"} {
		t.Run(change, func(t *testing.T) {
			f := newHostHookFixture(t)
			switch change {
			case "other turn":
				f.turn = "another-turn"
			case "other entity":
				f.writeTranscript("22222222-2222-4222-8222-222222222222", f.parent)
			case "reference only":
				attempt := f.state.Attempts[f.ref.AttemptID]
				attempt.Executions[0].Reference = workflow.NativeHandle{}
				f.state.Attempts[attempt.ID] = attempt
				f.saveState()
			case "other attempt":
				task := f.state.Tasks[f.ref.Task]
				task.AttemptID = "another-attempt"
				f.state.Tasks[f.ref.Task] = task
				f.saveState()
			case "terminal run":
				f.state.Phase = workflow.PhaseTerminal
				f.saveState()
			case "parent only":
				f.writeTranscript(f.parent, "")
			}
			decision, err := Hook(testDependencies(), f.payload("functions.exec_command", "Set-Content file.py x", nil), "codex")
			if err != nil || decision.PermissionDecision != "allow" {
				t.Fatalf("unbound child was restricted: decision=%+v error=%v", decision, err)
			}
		})
	}
}

type hostHookFixture struct {
	t                                          *testing.T
	root, cwd, transcript, child, parent, turn string
	state                                      *workflow.State
	statePath                                  string
	ref                                        workflow.ExecutionRef
}

func newHostHookFixture(t *testing.T, handlers ...string) *hostHookFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	f := &hostHookFixture{t: t, root: t.TempDir(), cwd: t.TempDir(), transcript: filepath.Join(t.TempDir(), "rollout.jsonl"), child: "11111111-1111-4111-8111-111111111111", parent: "33333333-3333-4333-8333-333333333333", turn: "native-turn"}
	f.writeTranscript(f.child, f.parent)
	writeCurrentHookFixture(t, f.root, "host-hook", true, false, "", f.parent)
	f.statePath = filepath.Join(f.root, ".gates", "engine", "host-hook", "state.json")
	snapshot, err := readNativeRunState(f.root, "host-hook")
	if err != nil {
		t.Fatal(err)
	}
	f.state = snapshot.State
	handler := definition.HandlerGate
	if len(handlers) != 0 {
		handler = handlers[0]
	}
	f.ref = hookExecutionFixture(t, f.state, "issued-worker", f.child, handler, "codex")
	pending := f.state.PendingActions()["issued-worker"]
	material := worker.Material{Input: workflow.WorkerInput{Handler: handler, RunID: "host-hook", Provider: "codex", Pending: pending}, Prompt: "Original issued worker", ReadOnly: handler == definition.HandlerGate}
	body, _ := json.Marshal(material)
	materialPath := filepath.Join(filepath.Dir(f.statePath), "materials", "issued.json")
	f.write(materialPath, body)
	ref := workflow.WorkerMaterial{Path: materialPath, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(body)), ActionID: pending.ActionID, AttemptID: pending.AttemptID, ReadOnly: material.ReadOnly}
	job := ExecutionDirectory(ref, f.ref)
	attempt := f.state.Attempts[f.ref.AttemptID]
	attempt.Material = &ref
	attempt.Executions[0].Directory = job
	attempt.Executions[0].Locator = "worker"
	handle, _ := json.Marshal(host.Invocation{Provider: host.Codex, Transcript: f.transcript, Session: f.child, Parent: f.parent, Turn: f.turn, AgentPath: "/root/worker"})
	attempt.Executions[0].Reference.Payload = handle
	f.state.Attempts[attempt.ID] = attempt
	f.saveState()
	f.json(filepath.Join(job, "native-request.json"), map[string]any{"provider": "codex", "host": host.Invocation{Provider: host.Codex, Transcript: f.transcript, Session: f.child, Parent: f.parent, Turn: f.turn}, "workspace": f.root, "read_only": material.ReadOnly, "engine": map[string]any{"root": f.root, "runId": "host-hook", "workerMaterial": ref, "execution": f.ref}})
	return f
}

func (f *hostHookFixture) payload(tool, command string, input any) []byte {
	f.t.Helper()
	if command != "" {
		input = map[string]any{"cmd": command}
	}
	body, _ := json.Marshal(map[string]any{"cwd": f.cwd, "session_id": f.parent, "agent_id": f.child, "transcript_path": f.transcript, "turn_id": f.turn, "tool_name": tool, "tool_input": input, "agent_type": "development-worker"})
	return body
}

func (f *hostHookFixture) writeTranscript(child, parent string) {
	source := any("vscode")
	if parent != "" {
		source = map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": parent, "agent_path": "/root/worker"}}}
	}
	first, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": child, "source": source, "cwd": f.root}})
	inherited, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": f.parent, "source": "vscode"}})
	start, _ := json.Marshal(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": f.turn}})
	context, _ := json.Marshal(map[string]any{"type": "turn_context", "payload": map[string]any{"turn_id": f.turn, "model": "native-model", "effort": "high", "cwd": f.root}})
	f.write(f.transcript, []byte(fmt.Sprintf("%s\n%s\n%s\n%s\n", first, inherited, start, context)))
}

func (f *hostHookFixture) saveState() {
	body, err := os.ReadFile(f.statePath)
	if err != nil {
		f.t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		f.t.Fatal(err)
	}
	envelope["content"], _ = json.Marshal(f.state)
	f.json(f.statePath, envelope)
}

func (f *hostHookFixture) json(path string, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write(path, body)
}

func (f *hostHookFixture) write(path string, body []byte) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		f.t.Fatal(err)
	}
}

func TestHostWorkerHookRecordsTheLatestManagedToolRefusal(t *testing.T) {
	f := newHostHookFixture(t)
	directory := f.state.Attempts[f.ref.AttemptID].Executions[0].Directory
	refused := func() bool {
		t.Helper()
		refused, err := worker.ManagedToolJustRefused(directory)
		if err != nil {
			t.Fatal(err)
		}
		return refused
	}
	hook := func(tool string, input any) string {
		t.Helper()
		decision, err := Hook(testDependencies(), f.payload(tool, "", input), "codex")
		if err != nil {
			t.Fatal(err)
		}
		return decision.PermissionDecision
	}
	if hook("mcp__formal_gates__worker", map[string]any{"operation": "workspace"}) != "allow" || refused() {
		t.Fatal("a managed worker call was recorded as a refusal")
	}
	if hook("functions.exec_command", map[string]any{"cmd": "Get-Content file.py"}) != "deny" || !refused() {
		t.Fatal("a refused native tool left no refusal record")
	}
	if err := os.WriteFile(filepath.Join(directory, worker.ToolCallsFile), []byte(`{"request":{"method":"workflow/worker","params":{"operation":"workspace"}},"result":{"isError":false}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if refused() {
		t.Fatal("a worker call after the refusal did not supersede it")
	}
	if hook("functions.exec_command", map[string]any{"cmd": "Get-Content file.py"}) != "deny" || !refused() {
		t.Fatal("the latest refusal was not recorded")
	}
}
