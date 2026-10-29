package host

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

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
	ref := Invocation{Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: "original-turn"}
	thread, turn, err := ref.Observe()
	if err != nil || thread.ID != original.ID || thread.ParentThreadID != original.ParentThreadID || thread.SourceSubagent != original.SourceSubagent || thread.InheritedHistory != original.InheritedHistory || !reflect.DeepEqual(thread.Turns, original.Turns) || !reflect.DeepEqual(turn, original.Turns[0]) {
		t.Fatalf("native identity, turn, calls or metering changed: %+v, %+v, %v", thread, turn, err)
	}
	transcript, _ := json.Marshal(path)
	wantBytes := []byte(`{"transcript":` + string(transcript) + `,"session":"` + codexChildID + `","parent":"` + codexParentID + `","turn":"original-turn"}`)
	newBytes, _ := json.Marshal(ref)
	if !bytes.Equal(wantBytes, newBytes) {
		t.Fatalf("original reference bytes changed: %s / %s", wantBytes, newBytes)
	}
	for _, invalid := range []Invocation{
		{Transcript: path, Session: codexChildID, Parent: codexChildID, Turn: "original-turn"},
		{Transcript: path, Session: codexParentID, Parent: codexParentID, Turn: "original-turn"},
		{Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: "missing-turn"},
	} {
		if _, _, err := invalid.Observe(); err == nil {
			t.Fatalf("accepted another native identity: %+v", invalid)
		}
	}
}

func TestInvocationCodexTaskObservationRequiresExactDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	const turn = "worker-turn"
	const prompt = "Read the original issued worker material"
	ref := Invocation{Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: turn, InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))}
	base := codexIdentity(codexChildID, codexParentID) + codexStarted(turn) + codexContext(turn, "model", "high")
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, message := range map[string]string{
		"missing":   "",
		"text":      codexIncomingTask("input", turn, "/root", "/root/worker", prompt+" changed"),
		"turn":      codexIncomingTask("input", "another-turn", "/root", "/root/worker", prompt),
		"author":    codexIncomingTask("input", turn, "/other", "/root/worker", prompt),
		"recipient": codexIncomingTask("input", turn, "/root", "/root/other", prompt),
	} {
		t.Run(name, func(t *testing.T) {
			write(base + message)
			for range 2 {
				_, observed, err := ref.Observe()
				if !errors.Is(err, ErrInvocationPending) || observed.ID != turn || observed.Model != "model" {
					t.Fatalf("different delivery supplied original task proof: %+v %v", observed, err)
				}
			}
			controller := ref
			controller.InputDigest = ""
			if _, observed, err := controller.Observe(); err != nil || observed.ID != turn {
				t.Fatalf("identity-only observation required task proof: %+v %v", observed, err)
			}
		})
	}
	message := codexIncomingTask("input", turn, "/root", "/root/worker", prompt)
	write(base + message)
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			thread, observed, err := ref.Observe()
			if err == nil && (thread.ID != codexChildID || observed.ID != turn || observed.State != "running") {
				err = fmt.Errorf("original running task facts changed: %+v %+v", thread, observed)
			}
			results <- err
		}()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	write(base + message + codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": turn}))
	if _, observed, err := ref.Observe(); err != nil || observed.State != "completed" {
		t.Fatalf("new terminal evidence was not observed: %+v %v", observed, err)
	}
	for _, tc := range []struct{ message, want string }{
		{codexIncomingTask("another-input", turn, "/root", "/root/worker", prompt), "Codex native turn has multiple deliveries of the reserved task"},
		{codexIncomingTask("input", turn, "/root", "/root/worker", prompt+" changed"), "Codex native message identity changes its original contents"},
	} {
		write(base + message + tc.message)
		if _, observed, err := ref.Observe(); err == nil || err.Error() != tc.want || observed.ID != turn {
			t.Fatalf("ambiguous task proof changed: %+v %v", observed, err)
		}
	}
}

func TestInvocationReferenceJSONPreservesOptionalBindings(t *testing.T) {
	ref := Invocation{Transcript: "original.jsonl", Session: "session", Parent: "parent", Turn: "turn", AfterTurn: "prior", Provider: Codex, InputDigest: "sha256:original", UsageTranscript: "usage.jsonl"}
	body, err := json.Marshal(ref)
	want := `{"transcript":"original.jsonl","session":"session","parent":"parent","turn":"turn","afterTurn":"prior","provider":"codex","inputDigest":"sha256:original","usageTranscript":"usage.jsonl"}`
	if err != nil || string(body) != want {
		t.Fatalf("reference wire fields changed: %s %v", body, err)
	}
	var decoded Invocation
	if err := json.Unmarshal(body, &decoded); err != nil || decoded != ref {
		t.Fatalf("reference lost its exact binding on reopen: %+v %v", decoded, err)
	}
}
