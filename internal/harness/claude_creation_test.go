package harness

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func claudeCreationSource(t *testing.T, parent, locator, child string) (workflow.ExecutionOperation, workflow.ExecutionObservation, host.Invocation, map[string]any) {
	t.Helper()
	op := fixtureOperation(t.TempDir())
	op.Provider, op.Parent, op.Locator = host.Claude, parent, locator
	op.Workspace = op.Directory
	op.Choice.Model, op.Choice.ReasoningEffort = "opus", "max"
	home := t.TempDir()
	op.Request = mustJSON(t, map[string]any{"provider": host.Claude, "model": "opus", "reasoning_effort": "max", "binding": map[string]any{"environment": map[string]string{"CLAUDE_CONFIG_DIR": home}}})
	op.RequestDigest = definition.Digest(op.Request)
	parentPath := filepath.Join(home, "projects", "workspace", parent+".jsonl")
	ref := host.Invocation{Provider: host.Claude, Parent: parent, Session: child, AgentType: "formal-gates:" + locator,
		Transcript: filepath.Join(strings.TrimSuffix(parentPath, ".jsonl"), "subagents", "agent-"+child+".jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
	for path, value := range map[string]any{
		parentPath:     map[string]any{"type": "user", "sessionId": parent, "cwd": op.Workspace},
		ref.Transcript: map[string]any{"type": "user", "sessionId": parent, "agentId": child, "isSidechain": true, "cwd": op.Workspace},
		strings.TrimSuffix(ref.Transcript, ".jsonl") + ".meta.json": map[string]any{"agentType": ref.AgentType, "pluginSteered": true, "finished": true},
		filepath.Join(op.Directory, "native-request.json"):          json.RawMessage(op.Request),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(mustJSON(t, value), '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, EventID: "original-sdk-event", Kind: workflow.ExecutionEnded, Cause: workflow.ExecutionCompleted,
		Reference: workflow.NativeHandle{Provider: host.Claude, Payload: json.RawMessage(`{}`)}, Source: op.Directory + "/native-observation-ended.json"}
	native := map[string]any{"session": parent, "agent": map[string]any{"id": child, "type": ref.AgentType, "status": "completed", "spawnedBy": "formal-gates"}, "event": map[string]any{}}
	return op, fact, ref, native
}

func writeClaudeCreationSource(t *testing.T, fact workflow.ExecutionObservation, native map[string]any) []byte {
	t.Helper()
	body := mustJSON(t, struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, native})
	if err := os.WriteFile(fact.Source, body, 0600); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestClaudeCreationSourceRestoresIdentityWithoutAcknowledgement(t *testing.T) {
	op, fact, ref, native := claudeCreationSource(t, "parent-alpha", "worker-alpha", "native-alpha")
	body := writeClaudeCreationSource(t, fact, native)
	caller := host.Call{Provider: host.Claude, Session: op.Parent}
	verified, err := VerifyExecutionObservation(op, fact, caller, ExecutionServices{})
	if err != nil || verified.Kind != workflow.ExecutionEnded || verified.Cause != workflow.ExecutionCompleted || !hostEvidenceEqual(verified.Reference, workflow.NativeHandle{Provider: host.Claude, Payload: mustJSON(t, ref)}) {
		t.Fatal("original SDK identity was not restored", verified, err)
	}
	if verified.SourceResult != "" || !strings.Contains(verified.Reason, "native source:") {
		t.Fatal("original lifetime fabricated a semantic result", verified)
	}
	op.Reference = verified.Reference
	for _, input := range []workflow.ExecutionObservation{fact, {}} {
		replayed, err := VerifyExecutionObservation(op, input, caller, ExecutionServices{})
		if err != nil || !hostEvidenceEqual(replayed, verified) {
			t.Fatal("same original source changed after identity binding or reload", replayed, err)
		}
	}
	if string(readBytes(t, fact.Source)) != string(body) {
		t.Fatal("restoring identity changed the original source")
	}
	for _, path := range []string{ref.UsageTranscript, filepath.Join(op.Directory, "source.json")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("restoring lifetime fabricated model or result evidence", path, err)
		}
	}
}

func TestClaudeCreationSourceRejectsDifferentIdentity(t *testing.T) {
	for _, changed := range []string{"scope", "type", "plugin", "nested", "child", "source provider", "bound child", "bound provider", "request", "execution", "cause", "missing plugin", "missing status", "meta type", "meta parent", "transcript parent", "transcript child"} {
		t.Run(changed, func(t *testing.T) {
			op, fact, ref, native := claudeCreationSource(t, "parent-alpha", "worker-alpha", "native-alpha")
			agent := native["agent"].(map[string]any)
			switch changed {
			case "scope":
				native["session"] = "other-parent"
			case "type":
				agent["type"] = "formal-gates:other-worker"
			case "plugin":
				agent["spawnedBy"] = "other-plugin"
			case "nested":
				agent["parentId"] = "other-agent"
			case "child":
				agent["id"] = "other-child"
			case "source provider":
				fact.Reference.Provider = host.Codex
			case "bound child", "bound provider":
				bound := ref
				if changed == "bound child" {
					bound.Session = "other-child"
				} else {
					bound.Provider = host.Codex
				}
				op.Reference = workflow.NativeHandle{Provider: host.Claude, Payload: mustJSON(t, bound)}
			case "request":
				fact.RequestDigest = "other-request"
			case "execution":
				fact.Ref.ExecutionID = "other-execution"
			case "cause":
				fact.Cause = workflow.ExecutionFailed
			case "missing plugin":
				delete(agent, "spawnedBy")
			case "missing status":
				delete(agent, "status")
			case "meta type", "meta parent":
				meta := map[string]any{"agentType": ref.AgentType, "pluginSteered": true, "finished": true}
				if changed == "meta type" {
					meta["agentType"] = "formal-gates:other-worker"
				} else {
					meta["parentAgentId"] = "other-agent"
				}
				if err := os.WriteFile(strings.TrimSuffix(ref.Transcript, ".jsonl")+".meta.json", mustJSON(t, meta), 0600); err != nil {
					t.Fatal(err)
				}
			case "transcript parent", "transcript child":
				row := map[string]any{"type": "user", "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "cwd": op.Workspace}
				if changed == "transcript parent" {
					row["sessionId"] = "other-parent"
				} else {
					row["agentId"] = "other-child"
				}
				if err := os.WriteFile(ref.Transcript, append(mustJSON(t, row), '\n'), 0600); err != nil {
					t.Fatal(err)
				}
			}
			body := writeClaudeCreationSource(t, fact, native)
			if got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: host.Claude, Session: op.Parent}, ExecutionServices{}); err == nil {
				t.Fatal("different or insufficient original identity was accepted", got)
			}
			if changed == "source provider" {
				if got, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{Provider: host.Claude, Session: op.Parent}, ExecutionServices{}); err == nil {
					t.Fatal("persisted reread discarded the original wrong provider", got)
				}
			}
			if string(readBytes(t, fact.Source)) != string(body) {
				t.Fatal("rejection rewrote original evidence")
			}
		})
	}
}

func TestClaudeCreationSourceRequiresModelEvidenceForRunning(t *testing.T) {
	op, fact, _, native := claudeCreationSource(t, "parent-alpha", "worker-alpha", "native-alpha")
	fact.Kind, fact.Cause = workflow.ExecutionRunning, ""
	native["agent"].(map[string]any)["status"] = "running"
	writeClaudeCreationSource(t, fact, native)
	if got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: host.Claude, Session: op.Parent}, ExecutionServices{}); err == nil {
		t.Fatal("restored identity acquired model qualification without a model step", got)
	}
}

func TestClaudeCreationSourceRereadUsesConsistentNativeLifetime(t *testing.T) {
	for _, scenario := range []string{"terminal", "conflicting terminal", "other child", "metadata only"} {
		t.Run(scenario, func(t *testing.T) {
			op, fact, ref, native := claudeCreationSource(t, "parent-alpha", "worker-alpha", "native-alpha")
			caller := host.Call{Provider: host.Claude, Session: op.Parent}
			if scenario == "metadata only" {
				if _, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{}); !errors.Is(err, host.ErrInvocationPending) {
					t.Fatal("metadata guessed a native completion or concrete plugin name", err)
				}
				return
			}
			writeClaudeCreationSource(t, fact, native)
			other := fact
			other.Source = filepath.Join(op.Directory, "native-observation-started.json")
			other.Kind, other.Cause = workflow.ExecutionStarted, ""
			native["agent"].(map[string]any)["status"] = "running"
			writeClaudeCreationSource(t, other, native)
			switch scenario {
			case "conflicting terminal":
				other.Kind, other.Cause = workflow.ExecutionEnded, workflow.ExecutionInterrupted
				native["agent"].(map[string]any)["status"] = "killed"
			case "other child":
				child := "native-beta"
				path := filepath.Join(filepath.Dir(ref.Transcript), "agent-"+child+".jsonl")
				if err := os.WriteFile(path, append(mustJSON(t, map[string]any{"type": "user", "sessionId": op.Parent, "agentId": child, "isSidechain": true}), '\n'), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(strings.TrimSuffix(path, ".jsonl")+".meta.json", mustJSON(t, map[string]any{"agentType": ref.AgentType, "pluginSteered": true}), 0600); err != nil {
					t.Fatal(err)
				}
				native["agent"].(map[string]any)["id"] = child
			}
			writeClaudeCreationSource(t, other, native)
			got, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
			if scenario != "terminal" {
				if err == nil || !strings.Contains(err.Error(), "disagree") {
					t.Fatal("contradictory creation or termination was chosen", got, err)
				}
				return
			}
			if err != nil || got.Kind != workflow.ExecutionEnded || got.Cause != workflow.ExecutionCompleted || got.Source != fact.Source {
				t.Fatal("reread discarded the original terminal in favor of a live snapshot", got, err)
			}
		})
	}
}

// startHostProcess runs a separate process until the returned function ends it.
func startHostProcess(t *testing.T) (int, func()) {
	t.Helper()
	process := exec.Command(os.Args[0], "-test.run=^TestExecutionProcessPeer$")
	process.Env = append(os.Environ(), "FORMAL_GATES_EXECUTION_PROCESS_PEER=1")
	input, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	end := func() {
		input.Close()
		process.Wait()
	}
	t.Cleanup(end)
	return process.Process.Pid, end
}

// recordClaudeEvent appends one native event through a service of the given
// host and returns the next offset.
func recordClaudeEvent(t *testing.T, op workflow.ExecutionOperation, kind, child string, offset int64, hostProcess int) int64 {
	t.Helper()
	event := mustJSON(t, map[string]any{"type": kind, "event": map[string]any{"turnId": "turn", "agentId": child, "index": 0, "model": "claude-opus-model", "effort": "max"}})
	services := ExecutionServices{HostProcess: hostProcess, EvidenceWindow: func(string, string, bool) (worker.WorkspaceAccess, error) {
		return worker.WorkspaceAccess{Release: func() {}}, nil
	}}
	saved, err := RecordNativeEvidence(op, host.Call{Provider: host.Claude, Session: op.Parent}, NativeEvidenceRecord{RequestDigest: op.RequestDigest, Event: event, Offset: &offset}, services)
	if err != nil {
		t.Fatal(err)
	}
	return saved["offset"].(int64)
}

func TestClaudeChildEndsWithItsRecordedHost(t *testing.T) {
	for _, test := range []struct {
		name     string
		saved    workflow.ExecutionObservationKind
		admitted bool
		cause    workflow.ExecutionEndCause
	}{
		{"admitted creation", workflow.ExecutionStarted, true, workflow.ExecutionInterrupted},
		{"unadmitted creation", workflow.ExecutionStarted, false, workflow.ExecutionInterrupted},
		{"running child", workflow.ExecutionRunning, true, workflow.ExecutionInterrupted},
		{"completed child", workflow.ExecutionEnded, true, workflow.ExecutionCompleted},
	} {
		t.Run(test.name, func(t *testing.T) {
			op, fact, ref, native := claudeCreationSource(t, "parent-alpha", "worker-alpha", "native-alpha")
			handle := workflow.NativeHandle{Provider: host.Claude, Payload: mustJSON(t, ref)}
			if test.admitted {
				op.Reference = handle
			}
			if test.saved != workflow.ExecutionEnded {
				fact.Kind, fact.Cause = test.saved, ""
				native["agent"].(map[string]any)["status"] = "running"
			}
			writeClaudeCreationSource(t, fact, native)
			request := mustJSON(t, map[string]any{"type": "api-request", "id": "request", "sessionId": op.Parent, "agentId": ref.Session, "params": map[string]any{"model": "claude-opus-model", "output_config": map[string]any{"effort": "max"}}})
			if err := os.WriteFile(ref.Transcript, append(append(readBytes(t, ref.Transcript), request...), '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			observe := func() workflow.ExecutionObservation {
				t.Helper()
				observed, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
				if err != nil {
					t.Fatal(err)
				}
				return observed
			}
			pid, end := startHostProcess(t)
			offset := recordClaudeEvent(t, op, "turn.start", ref.Session, 0, pid)
			original := readBytes(t, hostProcessPath(op.Directory))
			recordClaudeEvent(t, op, "turn.step", ref.Session, offset, os.Getpid())
			if string(readBytes(t, hostProcessPath(op.Directory))) != string(original) {
				t.Fatal("a later event changed the host that runs the child")
			}
			if live := observe(); live.Kind != "" {
				t.Fatal("a running host ended its child", live)
			}
			end()
			ended := observe()
			if ended.Kind != workflow.ExecutionEnded || ended.Cause != test.cause || ended.SourceResult != "" || !hostEvidenceEqual(ended.Reference, handle) {
				t.Fatal("the ended host did not end its original child", ended)
			}
			if test.cause == workflow.ExecutionInterrupted && (ended.Source != hostProcessPath(op.Directory) || !strings.Contains(ended.Reason, "host process")) {
				t.Fatal("the interruption does not name the ended host", ended)
			}
			if test.cause == workflow.ExecutionCompleted && ended.Source != fact.Source {
				t.Fatal("the ended host replaced the child's own termination", ended)
			}
			if repeated := observe(); !hostEvidenceEqual(repeated, ended) {
				t.Fatal("the same ended host produced another fact", repeated)
			}
		})
	}
}

// The first event a child records identifies it, whether or not its creation
// reached the workflow.
func TestClaudeChildEndsWithItsHostBeforeItsCreationIsReported(t *testing.T) {
	op, _, ref, _ := claudeCreationSource(t, "parent-alpha", "worker-alpha", "native-alpha")
	pid, end := startHostProcess(t)
	var offset int64
	for _, kind := range []string{"classic.SubagentStart", "agent.spawn", "turn.start"} {
		offset = recordClaudeEvent(t, op, kind, ref.Session, offset, pid)
	}
	observe := func() workflow.ExecutionObservation {
		t.Helper()
		observed, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		return observed
	}
	if live := observe(); live.Kind != "" {
		t.Fatal("a running host ended its child", live)
	}
	end()
	ended := observe()
	if ended.Kind != workflow.ExecutionEnded || ended.Cause != workflow.ExecutionInterrupted || ended.Source != hostProcessPath(op.Directory) {
		t.Fatal("the ended host did not end the child it had created", ended)
	}
	if !hostEvidenceEqual(ended.Reference, workflow.NativeHandle{Provider: host.Claude, Payload: mustJSON(t, ref)}) {
		t.Fatal("the end does not name the child that recorded the first event", ended.Reference)
	}
	if repeated := observe(); !hostEvidenceEqual(repeated, ended) {
		t.Fatal("the same ended host produced another fact", repeated)
	}
}

func TestClaudeChildWithoutRecordedHostRemainsUnknown(t *testing.T) {
	op, fact, ref, native := claudeCreationSource(t, "parent-alpha", "worker-alpha", "native-alpha")
	op.Reference = workflow.NativeHandle{Provider: host.Claude, Payload: mustJSON(t, ref)}
	fact.Kind, fact.Cause = workflow.ExecutionStarted, ""
	native["agent"].(map[string]any)["status"] = "running"
	writeClaudeCreationSource(t, fact, native)
	recordClaudeEvent(t, op, "turn.start", ref.Session, 0, 0)
	if _, err := os.Stat(hostProcessPath(op.Directory)); !os.IsNotExist(err) {
		t.Fatal("a service without a known host recorded one", err)
	}
	observed, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
	if err != nil || observed.Kind != "" {
		t.Fatal("an unknown host ended its child", observed, err)
	}
}
