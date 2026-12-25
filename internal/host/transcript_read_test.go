package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

func TestCompleteTranscriptPrefixPreservesRecordBoundaries(t *testing.T) {
	for _, test := range []struct {
		name, body, want, last string
	}{
		{"empty", "", "", ""},
		{"terminated", "{}\n", "{}\n", "{}\n"},
		{"complete tail", "{}\n{\"value\":1}", "{}\n{\"value\":1}", "{\"value\":1}"},
		{"blank tail", "{}\n  \n ", "{}\n  \n ", "{}\n"},
		{"unfinished object", "{}\n{\"value\":", "{}\n", "{}\n"},
		{"unfinished first record", "{\"value\":", "", ""},
		{"unfinished string", "{}\n{\"value\":\"原", "{}\n", "{}\n"},
		{"invalid tail", "{}\n{\"value\":!}", "{}\n{\"value\":!}", "{\"value\":!}"},
		{"invalid terminated record", "{}\n{\"value\":\n", "{}\n{\"value\":\n", "{\"value\":\n"},
		{"invalid interior record", "{\"value\":\n{}\n", "{\"value\":\n{}\n", "{}\n"},
		{"extra tail value", "{}\n{} {", "{}\n{} {", "{} {"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte(test.body)
			if got := CompleteTranscriptPrefix(body); string(got) != test.want || string(body) != test.body {
				t.Fatalf("record boundary changed: got %q want %q, source %q", got, test.want, body)
			}
			records := newTranscriptRecords(iotest.OneByteReader(strings.NewReader(test.body)), nil)
			var streamed []byte
			for records.Scan() {
				streamed = append(streamed, records.Bytes()...)
			}
			if records.Err() != nil || string(streamed) != test.want {
				t.Fatalf("streamed records differ from the complete prefix: got %q want %q, %v", streamed, test.want, records.Err())
			}
			scanned := NewTranscriptMeter()
			for records := newTranscriptRecords(strings.NewReader(test.body), scanned); records.Scan(); {
			}
			chunked, whole := NewTranscriptMeter(), NewTranscriptMeter()
			io.Copy(chunked, iotest.OneByteReader(strings.NewReader(test.body)))
			whole.Write(body)
			for _, measured := range []*TranscriptMeter{scanned, chunked, whole} {
				measured.Close()
				size, digest := measured.Prefix()
				offset, last := measured.Last()
				if size != int64(len(test.want)) || digest != sha256.Sum256([]byte(test.want)) || test.body[offset:offset+last] != test.last {
					t.Fatalf("meter differs from the complete prefix: prefix %d last %q, want %q last %q", size, test.body[offset:offset+last], test.want, test.last)
				}
			}
			if chunked.Size() != int64(len(body)) || whole.Size() != int64(len(body)) {
				t.Fatal("meter lost written bytes", chunked.Size(), whole.Size(), len(body))
			}
		})
	}
}

func TestCodexRolloutPrefixCoversExactlyTheParsedRecords(t *testing.T) {
	complete := codexIdentity(codexChildID, codexParentID) + codexStarted("turn") + codexContext("turn", "model", "high")
	for _, tail := range []string{"", `{"type":"response_item","payload":`} {
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		if err := os.WriteFile(path, []byte(complete+tail), 0600); err != nil {
			t.Fatal(err)
		}
		thread, err := ReadCodexThread(path)
		if err != nil {
			t.Fatal(err)
		}
		if size, digest := thread.TranscriptPrefix(); size != len(complete) || digest != sha256.Sum256([]byte(complete)) || len(thread.Turns) != 1 {
			t.Fatal("rollout prefix differs from its complete parsed records", size, thread.Turns)
		}
	}
}

// liveHeapRollout supplies a rollout record by record and samples the live
// heap while the parser consumes it.
type liveHeapRollout struct {
	pending             []byte
	record              func(int) []byte
	records             int
	remaining, produced int
	sampled             int
	peak                uint64
}

func (rollout *liveHeapRollout) Read(p []byte) (int, error) {
	if len(rollout.pending) == 0 {
		if rollout.remaining <= 0 {
			return 0, io.EOF
		}
		rollout.pending = rollout.record(rollout.records)
		rollout.records++
		rollout.remaining -= len(rollout.pending)
	}
	n := copy(p, rollout.pending)
	rollout.pending = rollout.pending[n:]
	rollout.produced += n
	if rollout.produced-rollout.sampled >= 4<<20 {
		rollout.sampled = rollout.produced
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		rollout.peak = max(rollout.peak, stats.HeapAlloc)
	}
	return n, nil
}

func TestCodexRolloutReadRetainsOnlyParsedFacts(t *testing.T) {
	const size = 64 << 20
	header := codexIdentity(codexChildID, codexParentID) + codexStarted("turn") + codexContext("turn", "model", "high")
	record := []byte(codexRecord("response_item", map[string]any{"type": "reasoning", "encrypted_content": strings.Repeat("x", 64<<10)}))
	rollout := &liveHeapRollout{pending: []byte(header), record: func(int) []byte { return record }, remaining: size}
	thread, err := readCodexThread("rollout.jsonl", rollout, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prefix, _ := thread.TranscriptPrefix(); prefix != rollout.produced || len(thread.Turns) != 1 {
		t.Fatal("streamed rollout lost complete records", prefix, rollout.produced)
	}
	if rollout.peak > size/4 {
		t.Fatalf("live heap reached %d bytes while reading a %d-byte rollout", rollout.peak, rollout.produced)
	}
}

func TestCodexTopLevelRolloutReadRetainsNoToolOutput(t *testing.T) {
	const size = 64 << 20
	header := codexIdentity(codexParentID, "") + codexStarted("turn") + codexContext("turn", "model", "high")
	output := strings.Repeat("x", 64<<10)
	rollout := &liveHeapRollout{pending: []byte(header), remaining: size, record: func(i int) []byte {
		call := fmt.Sprint("call-", i)
		return []byte(codexTool("function_call", call, "turn", map[string]any{"name": "read_object", "arguments": `{}`}) +
			codexTool("function_call_output", call, "turn", map[string]any{"output": output}))
	}}
	thread, err := readCodexThread("rollout.jsonl", rollout, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(thread.Turns) != 1 || len(thread.Turns[0].Tools) != rollout.records || thread.Turns[0].Tools[0].OutputLen() != len(output)+2 {
		t.Fatal("top-level rollout lost its tool facts", len(thread.Turns), rollout.records)
	}
	if rollout.peak > size/4 {
		t.Fatalf("live heap reached %d bytes while reading a %d-byte top-level rollout", rollout.peak, rollout.produced)
	}
}

func TestCodexHookCallerObservesTheRolloutItRead(t *testing.T) {
	body := codexIdentity(codexChildID, codexParentID) + codexStarted("turn") + codexContext("turn", "model", "high")
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"session_id": codexChildID, "turn_id": "turn", "transcript_path": path})
	if err != nil {
		t.Fatal(err)
	}
	hook, err := ReadHookCall(Codex, payload)
	if err != nil || hook.Session != codexChildID || hook.Parent != codexParentID {
		t.Fatal("native child hook unavailable", hook.Call, err)
	}
	// A later conflicting turn context fails every fresh read of the rollout.
	malformed := body + codexContext("turn", "other-model", "low")
	other := filepath.Join(t.TempDir(), "rollout.jsonl")
	for _, target := range []string{path, other} {
		if err := os.WriteFile(target, []byte(malformed), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ref := Invocation{Provider: Codex, Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: "turn", AgentPath: "/root/worker"}
	if _, _, err := ref.Observe(); err == nil {
		t.Fatal("fresh read accepted a malformed rollout")
	}
	if _, turn, err := hook.Observe(ref); err != nil || turn.ID != "turn" {
		t.Fatal("hook caller read its rollout again", turn, err)
	}
	for name, changed := range map[string]Invocation{
		"other file":   {Provider: Codex, Transcript: other, Session: codexChildID, Parent: codexParentID, Turn: "turn", AgentPath: "/root/worker"},
		"other parent": {Provider: Codex, Transcript: path, Session: codexChildID, Parent: codexChildID, Turn: "turn", AgentPath: "/root/worker"},
		"other path":   {Provider: Codex, Transcript: path, Session: codexChildID, Parent: codexParentID, Turn: "turn", AgentPath: "/root/other"},
	} {
		if _, _, err := hook.Observe(changed); err == nil {
			t.Fatal("hook caller observed an execution it did not read", name)
		}
	}
}

func TestCodexHookCallReadsOnlyCreationMetadataOfTopLevelRollout(t *testing.T) {
	record := codexRecord("response_item", map[string]any{"type": "reasoning", "encrypted_content": strings.Repeat("x", 64<<10)})
	body := codexIdentity(codexParentID, "") + codexStarted("turn") + strings.Repeat(record, 128)
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"session_id": codexParentID, "turn_id": "turn", "transcript_path": path})
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = ReadHookCall(Codex, payload)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "not a native child") {
		t.Fatal("top-level Codex rollout acquired a managed child hook", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(len(body)/8) {
		t.Fatalf("hook allocated %d bytes for a %d-byte top-level rollout", allocated, len(body))
	}
}

func claudeAppendFixture(t *testing.T) (Invocation, []byte, []byte) {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "projects", "workspace", "parent", "subagents", "agent-child.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	ref := Invocation{Provider: Claude, Parent: "parent", Session: "child", Turn: "turn", AgentType: "formal-gates:worker", Transcript: path, UsageTranscript: filepath.Join(home, "events.jsonl")}
	rows := []string{
		`{"type":"user","uuid":"input","sessionId":"parent","agentId":"child","isSidechain":true,"cwd":"workspace","message":{"content":"original input"}}`,
		`{"type":"api-request","id":"request","sessionId":"parent","agentId":"child","params":{"model":"claude-model","output_config":{"effort":"high"}}}`,
		`{"type":"assistant","uuid":"calls","sessionId":"parent","agentId":"child","isSidechain":true,"requestRef":"request","message":{"model":"claude-model","content":[{"type":"tool_use","id":"original-call","name":"mcp__plugin_formal-gates_formal-gates__worker","input":{"operation":"workspace","arguments":{"action":"context"}}}]}}`,
	}
	transcript := []byte(strings.Join(rows, "\n") + "\n")
	events := []byte(`{"type":"turn.step","event":{"agentId":"child","turnId":"turn","index":0,"model":"claude-model","effort":"high"}}` + "\n")
	for path, body := range map[string][]byte{
		ref.Transcript: transcript, ref.UsageTranscript: events,
		filepath.Join(home, "projects", "workspace", "parent.jsonl"): []byte(`{"type":"user","uuid":"parent-input","sessionId":"parent","cwd":"workspace","message":{"content":"original request"}}` + "\n"),
		strings.TrimSuffix(ref.Transcript, ".jsonl") + ".meta.json":  []byte(`{"agentType":"formal-gates:worker","pluginSteered":true}`),
	} {
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return ref, transcript, events
}

func TestClaudeInvocationReadsCompleteRecordsDuringAppend(t *testing.T) {
	for _, target := range []string{"transcript", "events"} {
		t.Run(target, func(t *testing.T) {
			ref, transcript, events := claudeAppendFixture(t)
			_, expected, err := ref.Observe()
			if err != nil {
				t.Fatal(err)
			}
			path, prefix, tail := ref.Transcript, transcript, `{"type":"api-request-blob","message":`
			if target == "events" {
				path, prefix, tail = ref.UsageTranscript, events, `{"type":"turn.step","event":`
			}
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err := file.WriteString(tail); err != nil {
				t.Fatal(err)
			}
			reference, _ := json.Marshal(ref)
			var readers sync.WaitGroup
			for range 4 {
				readers.Add(1)
				go func() {
					defer readers.Done()
					for range 2 {
						var reopened Invocation
						if err := json.Unmarshal(reference, &reopened); err != nil {
							t.Error(err)
							return
						}
						_, turn, err := reopened.Observe()
						if err != nil || !reflect.DeepEqual(turn, expected) {
							t.Error("complete original facts changed during append", turn, err)
						}
						if err := VerifyTool(t.Context(), Call{Provider: Claude, CallID: "original-call"}, reference, "worker", json.RawMessage(`{"operation":"workspace","arguments":{"action":"context"}}`)); err != nil {
							t.Error("original completed input became unavailable", err)
						}
					}
				}()
			}
			readers.Wait()
			if body, err := os.ReadFile(path); err != nil || !bytes.Equal(body, append(append([]byte{}, prefix...), tail...)) {
				t.Fatal("observation rewrote native transport", err)
			}
			if target == "events" {
				if _, err := file.WriteString(`{"agentId":"child","turnId":"turn","index":1,"model":"claude-model","effort":"high"}}` + "\n"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := file.WriteString(`{}}` + "\n"); err != nil {
				t.Fatal(err)
			}
			if _, turn, err := ref.Observe(); err != nil || !reflect.DeepEqual(turn, expected) {
				t.Fatal("completed append or fresh observation changed the original turn", turn, err)
			}
		})
	}
}

func TestClaudeInvocationKeepsCompleteEvidenceChecksDuringAppend(t *testing.T) {
	ref, transcript, events := claudeAppendFixture(t)
	reference, _ := json.Marshal(ref)
	for _, test := range []struct {
		name, path, body string
	}{
		{"wrong child", ref.Transcript, string(transcript) + `{"type":"user","agentId":"other","sessionId":"parent","isSidechain":true}`},
		{"wrong model", ref.Transcript, string(transcript) + `{"type":"api-request","id":"other","sessionId":"parent","agentId":"child","params":{"model":"other","output_config":{"effort":"high"}}}`},
		{"wrong effort", ref.Transcript, string(transcript) + `{"type":"api-request","id":"other","sessionId":"parent","agentId":"child","params":{"model":"claude-model","output_config":{"effort":"low"}}}`},
		{"invalid terminated transcript", ref.Transcript, string(transcript) + "{\"type\":\n"},
		{"invalid complete transcript", ref.Transcript, string(transcript) + `{"type":!}`},
		{"wrong event child", ref.UsageTranscript, string(events) + `{"type":"turn.step","event":{"agentId":"other","turnId":"turn","model":"claude-model","effort":"high"}}`},
		{"wrong terminal", ref.UsageTranscript, string(events) + `{"type":"turn.complete","event":{"agentId":"child","turnId":"other","reason":"answer"}}`},
		{"invalid terminated events", ref.UsageTranscript, string(events) + "{\"type\":\n"},
		{"missing transcript identity", ref.Transcript, `{"type":`},
		{"missing native turn", ref.UsageTranscript, `{"type":`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(test.path, []byte(test.body), 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ref.Observe(); err == nil {
				t.Fatal("incomplete later transport relaxed a complete evidence check")
			}
			original := transcript
			if test.path == ref.UsageTranscript {
				original = events
			}
			if err := os.WriteFile(test.path, original, 0600); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, test := range []struct{ call, input string }{
		{"missing-call", `{"operation":"workspace","arguments":{"action":"context"}}`},
		{"original-call", `{"operation":"workspace","arguments":{"action":"list"}}`},
	} {
		expired, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if err := VerifyTool(expired, Call{Provider: Claude, CallID: test.call}, reference, "worker", json.RawMessage(test.input)); err == nil {
			t.Fatal("another call or different original input acquired the invocation", test.call)
		}
	}
	if err := os.WriteFile(ref.Transcript, bytes.TrimSuffix(transcript, []byte{'\n'}), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ref.Observe(); err != nil {
		t.Fatal("complete final native record required a newline", err)
	}
}

func TestClaudeRegistrationReadsCompleteHistoryDuringAppend(t *testing.T) {
	ref, transcript, _ := claudeAppendFixture(t)
	home := filepath.Dir(ref.UsageTranscript)
	parent := filepath.Join(home, "projects", "workspace", "parent.jsonl")
	for _, path := range []string{parent, ref.Transcript} {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := file.WriteString(`{"type":"api-request-blob","message":`)
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatal(writeErr, closeErr)
		}
	}
	if _, err := ClaudeTranscript(home, ref.Parent); err != nil {
		t.Fatal("parent scope was lost while later native history appended", err)
	}
	if registered, err := ValidateClaudeRegistration(home, ref.Parent, ref.Session, ref.AgentType); err != nil || registered.Transcript != ref.Transcript || registered.Session != ref.Session {
		t.Fatal("original child registration was lost while later native history appended", registered, err)
	}
	if err := os.WriteFile(ref.Transcript, append(transcript, []byte(`{"type":"user","sessionId":"parent","agentId":"other","isSidechain":true}`)...), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateClaudeRegistration(home, ref.Parent, ref.Session, ref.AgentType); err == nil {
		t.Fatal("complete foreign child acquired registration")
	}
}

func TestClaudeRowsKeepMalformedRecordsPendingAfterARejectedRow(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "projects", "workspace", "parent.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	rejected := `{"type":"user","uuid":"other","sessionId":"other","cwd":"workspace"}` + "\n"
	for body, pending := range map[string]bool{rejected: false, rejected + "{\"type\":\n": true} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ClaudeTranscript(home, "parent"); err == nil || errors.Is(err, ErrInvocationPending) != pending {
			t.Fatalf("conversation %q: got %v, want pending=%v", body, err, pending)
		}
	}
}

func TestInvocationMissingSourcesRetainOriginalPath(t *testing.T) {
	for _, provider := range []string{Claude, Codex, DeepSeek} {
		t.Run(provider, func(t *testing.T) {
			ref := Invocation{Provider: provider, Parent: "parent", Session: "child", Transcript: filepath.Join(t.TempDir(), "missing.jsonl")}
			if _, _, err := ref.Observe(); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), ref.Transcript) {
				t.Fatal("missing original evidence lost its path or missing-file cause", err)
			}
		})
	}
}

func TestCodexInvocationReadsCompleteRecordsDuringAppend(t *testing.T) {
	prefix := codexIdentity(codexChildID, codexParentID) + codexStarted("turn") + codexContext("turn", "model", "high") + codexTool("function_call", "original-call", "turn", map[string]any{"namespace": "functions", "name": "exec_command", "arguments": `{"cmd":"pwd"}`})
	for _, suffix := range []string{"", `{"type":"response_item","payload":`, `{"type":"token_usage_record","payload":`} {
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		if err := os.WriteFile(path, []byte(prefix+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		ref := Invocation{Provider: Codex, Parent: codexParentID, Session: codexChildID, Turn: "turn", Transcript: path}
		for range 2 {
			_, turn, err := ref.Observe()
			if err != nil || len(turn.Tools) != 1 || turn.ID != "turn" || turn.Model != "model" || turn.Effort != "high" || turn.Tools[0].CallID != "original-call" {
				t.Fatal("complete original invocation lost during native append", turn, err)
			}
		}
	}
	want, err := parseCodexThread(strings.NewReader(prefix))
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"{\"type\":\n", `{"type":!}`} {
		if got, err := parseCodexThread(strings.NewReader(prefix + suffix)); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("an abandoned native write changed the rollout facts", suffix, err)
		}
	}
	if _, err := parseCodexThread(strings.NewReader(prefix + codexContext("turn", "other-model", "low"))); err == nil {
		t.Fatal("conflicting complete evidence was ignored")
	}
}

func TestCodexRolloutSkipsAbandonedWritesBeforeTheirRetry(t *testing.T) {
	record := func(ordinal int, payload map[string]any) string {
		raw, err := json.Marshal(map[string]any{"timestamp": "t", "ordinal": ordinal, "type": "response_item", "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw) + "\n"
	}
	for _, rollout := range []struct{ thread, parent string }{{codexChildID, codexParentID}, {codexParentID, ""}} {
		thread := rollout.thread
		head := codexIdentity(thread, rollout.parent) + codexStarted("turn") + codexContext("turn", "model", "high") +
			codexTool("custom_tool_call", "exec", "turn", map[string]any{"name": "exec", "input": "code"})
		output := record(7, map[string]any{"type": "custom_tool_call_output", "call_id": "exec", "output": strings.Repeat("x", 4096),
			"internal_chat_message_metadata_passthrough": map[string]string{"turn_id": "turn"}})
		tail := codexResponseUsage(thread, "turn", "response", 9, 3, 2) + codexRecord("event_msg", map[string]string{"type": "task_complete", "turn_id": "turn"})
		// Two abandoned attempts of the output: cut inside the record, then terminated.
		retried := head + output[:2048] + "\n" + output[:1024] + "\n" + output + tail
		clean := head + output + tail
		want, err := parseCodexThread(strings.NewReader(clean))
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseCodexThread(strings.NewReader(retried))
		if err != nil || !reflect.DeepEqual(got.Turns, want.Turns) || !reflect.DeepEqual(got.NativeCalls, want.NativeCalls) || got.ID != want.ID || got.ParentThreadID != want.ParentThreadID {
			t.Fatal("abandoned writes changed the rollout facts", got.Turns, err)
		}
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		if err := os.WriteFile(path, []byte(retried), 0600); err != nil {
			t.Fatal(err)
		}
		read, err := ReadCodexThread(path)
		if size, digest := read.TranscriptPrefix(); err != nil || size != len(retried) || digest != sha256.Sum256([]byte(retried)) {
			t.Fatal("rollout prefix does not cover the abandoned writes", size, len(retried), err)
		}
		cleanUsage, cleanErr := parseCodexTranscript(strings.NewReader(clean))
		usage, err := parseCodexTranscript(strings.NewReader(retried))
		if err != nil || cleanErr != nil || usage != cleanUsage {
			t.Fatal("abandoned writes changed the rollout usage", usage, cleanUsage, err, cleanErr)
		}
	}
}

func TestTranscriptTailVisitsRecordsSpanningManyBlocksNewestFirst(t *testing.T) {
	type visit struct {
		head   string
		offset int64
	}
	var records []string
	for i, size := range []int{10, 1 << 20, 3, 200 << 10, 64 << 10, 70 << 10, 5} {
		records = append(records, fmt.Sprintf("%d:%s", i, strings.Repeat("x", size)))
	}
	content := strings.Join(records, "\n") + "\n{\"partial\":"
	var want []visit
	offset := int64(0)
	for _, record := range records {
		want = append([]visit{{record[:min(len(record), 16)], offset}}, want...)
		offset += int64(len(record)) + 1
	}
	var visited []visit
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := scanTranscriptTail(strings.NewReader(content), int64(len(content)), func(line []byte, offset int64) bool {
		if len(visited) < len(records) {
			visited = append(visited, visit{string(line[:min(len(line), 16)]), offset})
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if !reflect.DeepEqual(visited, want) {
		t.Fatalf("tail visited %v, want the terminated records newest first at their offsets %v", visited, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4*uint64(len(content)) {
		t.Fatalf("tail allocated %d bytes for a %d-byte transcript", allocated, len(content))
	}
}

func TestTranscriptTailFinalRecordFollowsCompleteTranscriptPrefix(t *testing.T) {
	for name, test := range map[string]struct {
		content string
		want    []string
	}{
		"complete unterminated final": {"{\"a\":1}\n{\"b\":2}", []string{`{"b":2}`, `{"a":1}`}},
		"unfinished final":            {"{\"a\":1}\n{\"b\":", []string{`{"a":1}`}},
		"only complete record":        {`{"a":1}`, []string{`{"a":1}`}},
		"only unfinished record":      {`{"a":`, nil},
		"terminated final":            {"{\"a\":1}\n{\"b\":2}\n", []string{`{"b":2}`, `{"a":1}`}},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			offsets := map[string]int64{}
			if err := scanTranscriptTail(strings.NewReader(test.content), int64(len(test.content)), func(line []byte, offset int64) bool {
				record := strings.TrimSuffix(string(line), "\n")
				got = append(got, record)
				offsets[record] = offset
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("tail visited %q, want %q", got, test.want)
			}
			for record, offset := range offsets {
				if !strings.HasPrefix(test.content[offset:], record) {
					t.Fatalf("record %q reported at offset %d", record, offset)
				}
			}
		})
	}
}
