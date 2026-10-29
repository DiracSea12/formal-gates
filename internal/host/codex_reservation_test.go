package host

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func codexIncomingTask(id, turn, author, recipient, prompt string) string {
	return codexRecord("response_item", map[string]any{"type": "agent_message", "id": id, "author": author, "recipient": recipient, "content": []any{map[string]any{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: " + recipient + "\nSender: " + author + "\nPayload:\n" + prompt}}, "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": turn}})
}

func TestCodexReservationRequiresOriginalParentTaskInSelectedTurn(t *testing.T) {
	home := t.TempDir()
	directory := filepath.Join(home, "sessions", "2026", "10", "25")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(directory, "rollout-original-"+codexChildID+".jsonl")
	parent := codexIdentity(codexParentID, "") + codexStarted("parent") + codexContext("parent", "selected", "high") + codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "parent", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": codexChildID, "agent_path": "/root/worker"}})
	if err := os.WriteFile(filepath.Join(directory, "rollout-original-"+codexParentID+".jsonl"), []byte(parent), 0600); err != nil {
		t.Fatal(err)
	}
	prompt := "Original issued material and signed continuation"
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))
	base := codexIdentity(codexChildID, codexParentID) + codexStarted("first") + codexContext("first", "selected", "high")
	reservation := Invocation{Provider: Codex, Parent: codexParentID, InputDigest: digest}
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(child, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, message := range map[string]string{
		"missing":          "",
		"different text":   codexIncomingTask("message", "first", "/root", "/root/worker", prompt+" changed"),
		"different turn":   codexIncomingTask("message", "another", "/root", "/root/worker", prompt),
		"different parent": codexIncomingTask("message", "first", "/other", "/root/worker", prompt),
		"different child":  codexIncomingTask("message", "first", "/root", "/root/other", prompt),
	} {
		write(base + message)
		if _, err := FindCodexInvocation(home, reservation, "/root/worker"); !errors.Is(err, ErrInvocationPending) {
			t.Fatal("missing original native input was accepted", name, err)
		}
	}
	first := codexIncomingTask("original-input", "first", "/root", "/root/worker", prompt)
	write(base + first)
	bound, err := FindCodexInvocation(home, reservation, "/root/worker")
	if err != nil || bound.Session != codexChildID || bound.Turn != "first" {
		t.Fatal("exact original native input was not bound", bound, err)
	}
	resume := "Original issued material and resume-action-1"
	reservation.Session, reservation.AfterTurn = codexChildID, "first"
	reservation.InputDigest = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(resume)))
	continued := base + first + codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "first"}) + codexStarted("second") + codexContext("second", "selected", "high")
	write(continued + codexIncomingTask("unrelated", "second", "/root", "/root/worker", "A different followup"))
	if _, err := FindCodexInvocation(home, reservation, ""); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("another followup was mistaken for the signed continuation", err)
	}
	message := codexIncomingTask("resume-input", "second", "/root", "/root/worker", resume)
	write(continued + message)
	bound, err = FindCodexInvocation(home, reservation, "")
	if err != nil || bound.Session != codexChildID || bound.Turn != "second" {
		t.Fatal("exact original continuation was not bound", bound, err)
	}
	write(continued + message + codexIncomingTask("duplicate-input", "second", "/root", "/root/worker", resume))
	if _, err := FindCodexInvocation(home, reservation, ""); err == nil {
		t.Fatal("multiple deliveries were accepted as one native input")
	}
}

func TestCodexReservationSelectsUniqueOriginalInputAcrossNativeTurns(t *testing.T) {
	home := t.TempDir()
	directory := filepath.Join(home, "sessions", "2026", "10", "25")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	parent := codexIdentity(codexParentID, "") + codexStarted("parent") + codexContext("parent", "selected", "high") + codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "parent", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": codexChildID, "agent_path": "/root/worker"}})
	if err := os.WriteFile(filepath.Join(directory, "rollout-parent-"+codexParentID+".jsonl"), []byte(parent), 0600); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(directory, "rollout-child-"+codexChildID+".jsonl")
	prompt := "The exact issued material and signed resume"
	reservation := Invocation{Provider: Codex, Parent: codexParentID, Session: codexChildID, AfterTurn: "original", InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))}
	turn := func(id, text string) string {
		return codexStarted(id) + codexContext(id, "selected", "high") + codexIncomingTask("input-"+id, id, "/root", "/root/worker", text) + codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": id})
	}
	base := codexIdentity(codexChildID, codexParentID) + turn("original", "Prior task")
	before := turn("before", "An unrelated followup before the original input")
	after := turn("after", "An unrelated followup after the original input")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(child, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(base + before + after)
	if _, err := FindCodexInvocation(home, reservation, ""); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("unrelated native turns established the original dispatch", err)
	}
	write(base + before + turn("matching", prompt) + after)
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			bound, err := FindCodexInvocation(home, reservation, "")
			if err == nil && (bound.Session != codexChildID || bound.Turn != "matching") {
				err = fmt.Errorf("unexpected original invocation: %+v", bound)
			}
			results <- err
		}()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatal("parallel observation did not identify the original input", err)
		}
	}
	withoutDigest := reservation
	withoutDigest.InputDigest = ""
	if _, err := FindCodexInvocation(home, withoutDigest, ""); err == nil || !strings.Contains(err.Error(), "multiple unbound native turns") {
		t.Fatal("a reservation without input evidence selected among multiple turns", err)
	}
	write(base + before + turn("matching", prompt) + after + turn("matching-again", prompt))
	if _, err := FindCodexInvocation(home, reservation, ""); err == nil || !strings.Contains(err.Error(), "multiple matching native turns") {
		t.Fatal("multiple matching native deliveries were not kept ambiguous", err)
	}
}

func TestCodexReservationRecoversNativePathAndOrderedContinuation(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "10", "25", "rollout-original-"+codexChildID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	raw := codexIdentity(codexChildID, codexParentID) + codexStarted("original")
	write := func() {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	parent := codexIdentity(codexParentID, "") + codexStarted("parent") + codexContext("parent", "selected", "high") + codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "parent", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": codexChildID, "agent_path": "/root/worker"}})
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "rollout-original-"+codexParentID+".jsonl"), []byte(parent), 0600); err != nil {
		t.Fatal(err)
	}
	reservation := Invocation{Provider: Codex, Parent: codexParentID}
	if _, err := FindCodexInvocation(home, reservation, "/root/worker"); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("task_started without native model context was prematurely bound", err)
	}
	raw += codexContext("original", "selected", "high")
	write()
	bound, err := FindCodexInvocation(home, reservation, "/root/worker")
	if err != nil || bound.Session != codexChildID || bound.Turn != "original" || bound.Transcript != path {
		t.Fatal("native path/turn was not recovered", bound, err)
	}
	if _, err := FindCodexInvocation(home, reservation, "/root/foreign"); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("unrelated child supplied native facts", err)
	}
	reservation.Session, reservation.AfterTurn = bound.Session, bound.Turn
	if _, err := FindCodexInvocation(home, reservation, ""); !errors.Is(err, ErrInvocationPending) {
		t.Fatal("old turn was reused as a continuation", err)
	}
	raw += codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "original"}) + codexStarted("continuation") + codexContext("continuation", "selected", "high")
	write()
	continued, err := FindCodexInvocation(home, reservation, "")
	if err != nil || continued.Session != bound.Session || continued.Turn != "continuation" || continued.AfterTurn != "original" {
		t.Fatal("continuation replaced its actual child or reused its old turn", continued, err)
	}
	reservation.AfterTurn = "missing"
	if _, err := FindCodexInvocation(home, reservation, ""); err == nil {
		t.Fatal("continuation lost its original turn boundary")
	}
}

func TestCodexMCPNativeItemKeepsOriginalScopeAndDeduplicates(t *testing.T) {
	base := codexIdentity(codexChildID, codexParentID) + codexStarted("native-turn") + codexContext("native-turn", "selected", "high")
	item := map[string]any{"type": "McpToolCall", "id": "exec-native", "server": "formal-gates", "tool": "worker", "arguments": map[string]any{"material": "original-material", "operation": "claim"}, "status": "completed", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"claimed":true}`}}}}
	row := codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexChildID, "turn_id": "native-turn", "item": item})
	thread, err := parseCodexThread([]byte(base + row + row))
	if err != nil || len(thread.Turns[0].Tools) != 1 {
		t.Fatal("native MCP item was lost or duplicated", thread, err)
	}
	call := thread.Turns[0].Tools[0]
	if call.Type != "McpToolCall" || call.CallID != "exec-native" || call.Namespace != "formal-gates" || call.Name != "worker" || call.Output == nil || call.Arguments != `{"material":"original-material","operation":"claim"}` {
		t.Fatal("native protocol facts changed", call)
	}
	foreign := codexRecord("event_msg", map[string]any{"type": "item_completed", "thread_id": codexParentID, "turn_id": "native-turn", "item": item})
	if _, err := parseCodexThread([]byte(base + foreign)); err == nil {
		t.Fatal("foreign native MCP item entered the child turn")
	}
}
