package host

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexInvocationKeepsUnfinishedBindingAcrossNativeStarts(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "10", "25", "rollout-original-"+codexChildID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("unfinished") + codexContext("unfinished", "selected", "high") +
		codexResponseUsage(codexChildID, "unfinished", "original-response", 9, 3, 2) +
		codexTool("function_call", "pending-call", "unfinished", map[string]any{"name": "read_object", "arguments": `{}`})
	write := func() {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	reservation := Invocation{Provider: Codex, Session: codexChildID, Parent: codexParentID}
	bound, err := FindCodexInvocation(home, reservation, "")
	if err != nil || bound.Turn != "unfinished" {
		t.Fatal("original reservation was not bound", bound, err)
	}
	_, original, err := bound.Observe()
	if err != nil {
		t.Fatal(err)
	}
	raw += codexStarted("resumed") + codexContext("resumed", "selected", "high") +
		codexResponseUsage(codexChildID, "resumed", "resumed-response", 20, 7, 5) +
		codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "resumed"})
	write()
	thread, observed, err := bound.Observe()
	if err != nil || len(thread.Turns) != 2 || !reflect.DeepEqual(original, observed) || observed.State != "running" || observed.Reason != "" {
		t.Fatal("later completion changed the bound unfinished worker", observed, err)
	}
	if _, err := FindCodexInvocation(home, reservation, ""); err == nil || !strings.Contains(err.Error(), "multiple unbound native turns") {
		t.Fatal("unbound reservation selected a later turn", err)
	}
	reservation.Transcript = path
	if _, _, err := reservation.Observe(); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("unbound invocation observed a completed turn", err)
	}
	missing := bound
	missing.Turn = "missing"
	if _, _, err := missing.Observe(); err == nil {
		t.Fatal("missing binding used a later completed turn")
	}
}
