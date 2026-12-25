package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestCodexRegistrationUsesOriginalCreationAndCurrentNativeTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "original.jsonl")
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("first") + codexContext("first", "selected", "high")
	write := func() {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	thread, err := ReadCodexThread(path)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := thread.Registration(codexParentID, "worker")
	if err != nil || bound.Session != codexChildID || bound.AgentPath != "/root/worker" || bound.Turn != "" {
		t.Fatal(bound, err)
	}
	before, _ := json.Marshal(bound)
	_, current, err := bound.Observe()
	if err != nil || current.State != "running" || current.ID != "first" {
		t.Fatal(current, err)
	}
	raw += codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "first"})
	write()
	_, ended, err := bound.Observe()
	after, _ := json.Marshal(bound)
	if err != nil || ended.State != "completed" || string(before) != string(after) {
		t.Fatal(ended, err)
	}
	for _, pair := range [][2]string{{codexChildID, "worker"}, {codexParentID, "other"}} {
		if _, err := thread.Registration(pair[0], pair[1]); err == nil {
			t.Fatal("accepted another creation identity", pair)
		}
	}
}
