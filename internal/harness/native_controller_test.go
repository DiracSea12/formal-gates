package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestControllerSourceDistinguishesCodexRootAndChildCalls(t *testing.T) {
	home := t.TempDir()
	parent, child := "01900000-0000-7000-8000-000000000002", "01900000-0000-7000-8000-000000000001"
	values := settings.Values{Native: map[string]string{"codexConfigRoot": home}}
	for _, identity := range []string{parent, child} {
		var source any = "vscode"
		if identity == child {
			source = map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": parent, "agent_path": "/root/worker"}}}
		}
		path := filepath.Join(home, "sessions", "2026", "11", "14", "rollout-controller-"+identity+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range []any{
			map[string]any{"type": "session_meta", "payload": map[string]any{"id": identity, "source": source}},
			map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": identity + "-turn"}},
		} {
			if err := json.NewEncoder(file).Encode(row); err != nil {
				file.Close()
				t.Fatal(err)
			}
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		body, _ := os.ReadFile(path)
		metadata, _ := json.Marshal(map[string]any{"thread_id": identity, "callId": identity + "-call", "x-codex-turn-metadata": map[string]string{"thread_id": identity, "turn_id": identity + "-turn"}})
		call, err := host.ReadCall(metadata, &host.CallSource{Transport: host.CodexCodeModeTransport})
		if err != nil || !call.ManagedChild {
			t.Fatal("original call metadata was not decoded", call, err)
		}
		for range 2 {
			controller, err := VerifyController(call, values)
			if err != nil || controller != (identity == parent) {
				t.Fatal("metadata hint replaced the original thread identity", call, controller, err)
			}
		}
		if identity == parent {
			if controller, err := VerifyController(host.Call{Provider: host.Codex, Session: parent}, values); err != nil || !controller {
				t.Fatal("original hook parent required an invented turn", controller, err)
			}
			call.Turn = "absent-turn"
			if controller, err := VerifyController(call, values); err == nil || controller {
				t.Fatal("absent original turn supplied controller evidence", controller, err)
			}
		}
		after, _ := os.ReadFile(path)
		if string(after) != string(body) {
			t.Fatal("controller verification changed the original source")
		}
	}
	if controller, err := VerifyController(host.Call{Provider: host.Codex, Session: parent}, settings.Values{Native: map[string]string{"codexConfigRoot": t.TempDir()}}); err == nil || controller {
		t.Fatal("missing original source supplied controller evidence", controller, err)
	}
}

func TestControllerSourceUsesClaudeRootTranscriptIdentity(t *testing.T) {
	home := t.TempDir()
	values := settings.Values{Native: map[string]string{"claudeConfigRoot": home}}
	path := filepath.Join(home, "projects", "project", "parent.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"type":"user","sessionId":"parent","cwd":"project","message":{"content":"original request"}}` + "\n")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	call, err := host.ReadCall(json.RawMessage(`{"claudecode/toolUseId":"root-call"}`), &host.CallSource{Session: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	if controller, err := VerifyController(call, values); err != nil || !controller {
		t.Fatal("original root transcript unavailable", controller, err)
	}
	child, err := host.ReadCall(json.RawMessage(`{"claudecode/toolUseId":"child-call"}`), &host.CallSource{Session: "parent", Agent: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if controller, err := VerifyController(child, values); err != nil || controller {
		t.Fatal("original child gained controller identity", controller, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if controller, err := VerifyController(call, values); err == nil || controller {
		t.Fatal("missing transcript gained controller identity", controller, err)
	}
}

func TestUndeclaredControllerSourceRemainsUnknown(t *testing.T) {
	if controller, err := VerifyController(host.Call{Provider: host.DeepSeek, Session: "session", CallID: "call", Turn: "turn"}, settings.Values{}); err != nil || controller {
		t.Fatal("undeclared source supplied controller evidence", controller, err)
	}
}
