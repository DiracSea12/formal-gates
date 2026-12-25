package testkit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// ControllerCall is session calling as the conversation that controls state's
// run, with the full-access permission its host records for the turn in
// progress: a Codex rollout, or the DSH permission file of the run's owner
// transcript.
func ControllerCall(t testing.TB, state *workflow.State, session string) host.Call {
	t.Helper()
	caller := host.Call{Provider: state.RunProvider, Session: session}
	switch caller.Provider {
	case host.Codex:
		WriteCodexControllerRollout(t, state.Settings.Values.Native["codexConfigRoot"], session)
	case host.DeepSeek:
		caller.Owner.Transcript, caller.NativeCommandPolicy = state.OwnerTranscript, WriteDSHControllerPolicy(t, session, state.OwnerTranscript)
	}
	return caller
}

// WriteCodexControllerRollout records, under configRoot, a turn of session in
// progress with full access, unless the session already has a rollout there.
// Its turn is "parent-turn"; later records of that turn append to the file.
func WriteCodexControllerRollout(t testing.TB, configRoot, session string) {
	t.Helper()
	existing, err := filepath.Glob(filepath.Join(configRoot, "sessions", "*", "*", "*", "rollout-*-"+session+"*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(existing) != 0 {
		return
	}
	var lines []byte
	for _, record := range []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": session, "source": "cli"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "parent-turn"}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": "parent-turn", "model": "controller-model", "effort": "high", "approval_policy": "never", "permission_profile": map[string]string{"type": "disabled"}}},
	} {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, append(line, '\n')...)
	}
	rollout := filepath.Join(configRoot, "sessions", "2026", "10", "25", "rollout-controller-"+session+"_01900000-0000-7000-8000-000000001234.jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, lines, 0600); err != nil {
		t.Fatal(err)
	}
}

// WriteDSHControllerPolicy records the full-access permission DSH keeps for
// the turn of session in progress on transcript, and returns its path.
func WriteDSHControllerPolicy(t testing.TB, session, transcript string) string {
	t.Helper()
	record, err := json.Marshal(map[string]any{"session": session, "transcript": transcript, "mode": "danger-full-access", "pid": os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(t.TempDir(), "permissions.json")
	if err := os.WriteFile(policy, record, 0600); err != nil {
		t.Fatal(err)
	}
	return policy
}
