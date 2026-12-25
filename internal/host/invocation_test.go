package host

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestInvocationSelectionUsesNativeConfiguration(t *testing.T) {
	for _, test := range []struct {
		name, provider, wantedModel, wantedEffort, model, effort string
		valid                                                    bool
	}{
		{"codex exact", Codex, "worker-model", "high", "worker-model", "high", true},
		{"codex different model", Codex, "worker-model", "high", "another-model", "high", false},
		{"codex different effort", Codex, "worker-model", "high", "worker-model", "low", false},
		{"codex missing effort", Codex, "worker-model", "high", "worker-model", "", false},
		{"codex missing model", Codex, "worker-model", "high", "", "high", false},
		{"claude native alias", Claude, "sonnet", "high", "claude-sonnet-4-5", "", true},
		{"claude different model", Claude, "sonnet", "high", "claude-opus-4-5", "", false},
		{"claude reported effort", Claude, "sonnet", "high", "claude-sonnet-4-5", "low", false},
		{"dsh exact", DeepSeek, "provider/model", "high", "provider/model", "high", true},
		{"dsh different effort", DeepSeek, "provider/model", "high", "provider/model", "low", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := (InvocationTurn{Model: test.model, Effort: test.effort}).CheckSelection(test.provider, test.wantedModel, test.wantedEffort)
			if (err == nil) != test.valid {
				t.Fatalf("selection valid=%v, error=%v", test.valid, err)
			}
		})
	}
}

func TestInvocationPreservesCodexNativeEvidenceAndReference(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("original-turn") + codexContext("original-turn", "model", "high") +
		codexTool("function_call", "original-call", "original-turn", map[string]any{"name": "workspace", "arguments": `{"operation":"read"}`}) +
		codexResponseUsage(codexChildID, "original-turn", "response", 20, 7, 4) +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "original-turn"}) +
		codexStarted("later-turn") + codexContext("later-turn", "other-model", "low")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	original, err := ReadCodexThread(path)
	if err != nil {
		t.Fatal(err)
	}
	ref := Invocation{Provider: Codex, Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: "original-turn"}
	thread, turn, err := ref.Observe()
	if err != nil || thread.ID != original.ID || thread.ParentThreadID != original.ParentThreadID || thread.SourceSubagent != original.SourceSubagent || !reflect.DeepEqual(thread.Turns, original.Turns) || !reflect.DeepEqual(turn, original.Turns[0]) {
		t.Fatalf("native identity, turn, calls or metering changed: %+v, %+v, %v", thread, turn, err)
	}
	transcript, _ := json.Marshal(path)
	wantBytes := []byte(`{"transcript":` + string(transcript) + `,"session":"` + codexChildID + `","parent":"` + codexParentID + `","turn":"original-turn","provider":"codex"}`)
	newBytes, _ := json.Marshal(ref)
	if !bytes.Equal(wantBytes, newBytes) {
		t.Fatalf("original reference bytes changed: %s / %s", wantBytes, newBytes)
	}
	for _, invalid := range []Invocation{
		{Provider: Codex, Transcript: path, Session: codexChildID, Parent: codexChildID, Turn: "original-turn"},
		{Provider: Codex, Transcript: path, Session: codexParentID, Parent: codexParentID, Turn: "original-turn"},
		{Provider: Codex, Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: "missing-turn"},
	} {
		if _, _, err := invalid.Observe(); err == nil {
			t.Fatalf("accepted another native identity: %+v", invalid)
		}
	}
}

func TestInvocationReferenceJSONPreservesOptionalBindings(t *testing.T) {
	ref := Invocation{Transcript: "original.jsonl", Session: "session", Parent: "parent", Turn: "turn", Provider: Codex, UsageTranscript: "usage.jsonl"}
	body, err := json.Marshal(ref)
	want := `{"transcript":"original.jsonl","session":"session","parent":"parent","turn":"turn","provider":"codex","usageTranscript":"usage.jsonl"}`
	if err != nil || string(body) != want {
		t.Fatalf("reference wire fields changed: %s %v", body, err)
	}
	var decoded Invocation
	if err := json.Unmarshal(body, &decoded); err != nil || decoded != ref {
		t.Fatalf("reference lost its exact binding on reopen: %+v %v", decoded, err)
	}
}
