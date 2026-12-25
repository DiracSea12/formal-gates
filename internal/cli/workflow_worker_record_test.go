package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func nativeEvidenceRows(t *testing.T, path string) []json.RawMessage {
	t.Helper()
	var rows []json.RawMessage
	for _, line := range bytes.Split(bytes.TrimSpace(readNativeConsumerFile(t, path)), []byte{'\n'}) {
		rows = append(rows, append(json.RawMessage{}, line...))
	}
	return rows
}

func nativeEvidenceBody(t *testing.T, rows []json.RawMessage) []byte {
	t.Helper()
	var body bytes.Buffer
	for _, row := range rows {
		if err := json.Compact(&body, row); err != nil {
			t.Fatal(err)
		}
		body.WriteByte('\n')
	}
	return body.Bytes()
}

func nativeEvidenceObservation(t *testing.T, op workflow.ExecutionOperation, ref host.Invocation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause, status string) (workflow.ExecutionObservation, json.RawMessage) {
	t.Helper()
	payload := mustJSON(t, ref)
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Reference: workflow.NativeHandle{Provider: op.Provider, Payload: payload}, Kind: kind, Cause: cause}
	native := map[string]any{"session": op.Parent, "agent": map[string]any{"id": ref.Session, "type": ref.AgentType, "status": status, "spawnedBy": "formal-gates", "parentId": ""}, "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "detail": strings.Repeat("original callback ", 16000)}}
	digest := sha256.Sum256(mustJSON(t, map[string]any{"observation": fact, "native": native}))
	hash := hex.EncodeToString(digest[:])
	fact.EventID = op.Ref.ExecutionID + ":sha256:" + hash
	fact.Source = op.Directory + "/native-observation-" + hash + ".json"
	return fact, mustJSON(t, struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, native})
}

func recordEvidenceCall(t *testing.T, root string, streams IO, op workflow.ExecutionOperation, record harness.NativeEvidenceRecord) (string, error) {
	t.Helper()
	value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{"operation": "record", "root": root, "runId": op.Ref.RunID, "execution": op.Ref, "arguments": record}), streams, nil, root, "")
	if err != nil {
		return "", err
	}
	result, ok := value.(map[string]any)
	if !ok || len(result) != 1 || result["operations"] != nil || result["feedback"] != nil || result["presentation"] != nil {
		t.Fatal("evidence transport received workflow operations or feedback", value)
	}
	source, ok := result["source"].(string)
	if !ok || source == "" {
		t.Fatal("evidence transport lost its original source", value)
	}
	return source, nil
}

func TestClaudeWorkerPublishesOnlyNewOriginalEvent(t *testing.T) {
	_, root, streams, op, ref := workerBindingFixture(t, host.Claude)
	prefix := readNativeConsumerFile(t, ref.UsageTranscript)
	state := readNativeConsumerFile(t, filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json"))
	row := mustJSON(t, map[string]any{"type": "turn.step", "event": map[string]any{
		"agentId": ref.Session, "turnId": ref.Turn, "index": 7, "model": "claude-opus-model", "effort": "max", "detail": "原始事件 😀"}})
	offset := int64(len(prefix))
	invoke := func(receiver IO, current harness.NativeEvidenceRecord) (map[string]any, error) {
		t.Helper()
		value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{"operation": "record", "root": root,
			"runId": op.Ref.RunID, "execution": op.Ref, "arguments": current}), receiver, nil, root, "")
		if err != nil {
			return nil, err
		}
		return value.(map[string]any), nil
	}
	record := harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Event: row, Offset: &offset}
	want := append(append([]byte(nil), prefix...), nativeEvidenceBody(t, []json.RawMessage{row})...)
	for range 2 {
		reply, err := invoke(streams, record)
		if err != nil || reply["source"] != op.Directory+"/native-events.jsonl" || reply["offset"] != int64(len(want)) ||
			!bytes.Equal(readNativeConsumerFile(t, ref.UsageTranscript), want) {
			t.Fatalf("incremental evidence or lost-receipt retry lost original bytes: %v %v", reply, err)
		}
	}
	foreign := streams
	foreign.nativeCall = &host.Call{Provider: host.Claude, Session: "another-parent"}
	if _, err := invoke(foreign, record); err == nil {
		t.Fatal("another parent wrote original native evidence")
	}
	badOffset := offset + 1
	for _, invalid := range []harness.NativeEvidenceRecord{
		{RequestDigest: op.RequestDigest, Event: row, Offset: &badOffset},
		{RequestDigest: op.RequestDigest, Event: bytes.Replace(row, []byte(`"index":7`), []byte(`"index":8`), 1), Offset: &offset},
	} {
		if bytes.Equal(invalid.Event, row) && *invalid.Offset == offset {
			t.Fatal("negative control did not change the native event")
		}
		if _, err := invoke(streams, invalid); err == nil {
			t.Fatal("offset or event replacement changed existing evidence")
		}
	}
	restored, err := invoke(streams, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Read: "events"})
	if err != nil || restored["offset"] != len(want) || restored["text"] != string(want) ||
		!bytes.Equal(readNativeConsumerFile(t, filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")), state) {
		t.Fatalf("original reload lost evidence or advanced workflow state: %v %v", restored["offset"], err)
	}
	next := bytes.Replace(row, []byte(`"index":7`), []byte(`"index":8`), 1)
	line := nativeEvidenceBody(t, []json.RawMessage{next})
	partial := append(append([]byte(nil), want...), line[:len(line)/2]...)
	if err := os.WriteFile(ref.UsageTranscript, partial, 0600); err != nil {
		t.Fatal(err)
	}
	restored, err = invoke(streams, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Read: "events"})
	if err != nil || restored["offset"] != len(want) || restored["text"] != string(want) {
		t.Fatalf("reload changed the last complete evidence prefix: %v %v", restored["offset"], err)
	}
	offset = int64(len(want))
	want = append(want, line...)
	reply, err := invoke(streams, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Event: next, Offset: &offset})
	if err != nil || reply["offset"] != int64(len(want)) || !bytes.Equal(readNativeConsumerFile(t, ref.UsageTranscript), want) {
		t.Fatalf("interrupted original event could not complete at its existing offset: %v %v", reply["offset"], err)
	}
}

func writeClaudeSession(t *testing.T, session, root string) {
	t.Helper()
	mustWriteCLI(t, filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "workspace", session+".jsonl"), string(mustJSON(t, map[string]any{"type": "user", "sessionId": session, "cwd": root}))+"\n")
}

func claudeTurnStart(t *testing.T) json.RawMessage {
	t.Helper()
	return mustJSON(t, map[string]any{"type": "turn.start", "event": map[string]any{"agentId": "original-child", "turnId": "original-turn"}})
}

func claudeRecordCall(root string, op workflow.ExecutionOperation, evidence harness.NativeEvidenceRecord) map[string]any {
	return map[string]any{"name": "worker", "arguments": map[string]any{
		"operation": "record", "root": root, "runId": op.Ref.RunID, "execution": op.Ref,
		"source": map[string]any{"session": op.Parent}, "arguments": evidence}}
}

// recordedHostProcess is the host process kept with a child's first event.
func recordedHostProcess(t *testing.T, op workflow.ExecutionOperation) int {
	t.Helper()
	readNativeConsumerFile(t, filepath.Join(op.Directory, "native-events.jsonl"))
	var recorded struct{ PID int }
	if err := json.Unmarshal(readNativeConsumerFile(t, filepath.Join(op.Directory, "native-host.json")), &recorded); err != nil {
		t.Fatal(err)
	}
	return recorded.PID
}

func TestClaudeWorkerRecordsTheOriginalHost(t *testing.T) {
	// A connected service is started by its predecessor, which names the host.
	for service, original := range map[string]int{"started by the host": os.Getppid(), "started by its predecessor": os.Getpid()} {
		t.Run(service, func(t *testing.T) {
			f, root, streams := claudeConsumer(t)
			view, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, view)
			writeClaudeSession(t, op.Parent, root)
			if original != os.Getppid() {
				t.Setenv(connectedWorkflowProgram, strconv.Itoa(original))
			}
			request, read, _, finish := workflowConfirmationWire(t, root, "", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}})
			request(2, "tools/call", claudeRecordCall(root, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Event: claudeTurnStart(t), Offset: new(int64)}))
			reply := read()
			finish()
			if result, _ := reply["result"].(map[string]any); result == nil || result["isError"] == true {
				t.Fatal("the service did not record the original event", reply)
			}
			if recorded := recordedHostProcess(t, op); recorded != original {
				t.Fatalf("the service recorded %d as the host instead of %d", recorded, original)
			}
		})
	}
}

func TestClaudeWorkerRecordsNativeEvidence(t *testing.T) {
	f, root, streams, op, ref := workerBindingFixture(t, host.Claude)
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	rows := nativeEvidenceRows(t, ref.UsageTranscript)
	rows = append(rows, mustJSON(t, map[string]any{"type": "turn.step", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "index": 1, "model": "claude-opus-model", "effort": "max", "detail": strings.Repeat("native ", 150000)}}))
	expected := nativeEvidenceBody(t, rows)
	readErrors := make(chan error, 4)
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 12 {
				body, err := atomicfile.ReadFile(ref.UsageTranscript)
				if err != nil {
					readErrors <- err
					return
				}
				for _, row := range bytes.Split(bytes.TrimSpace(body), []byte{'\n'}) {
					if !json.Valid(row) {
						readErrors <- fmt.Errorf("reader saw a partial original event")
						return
					}
				}
				if _, turn, err := ref.Observe(); err != nil || turn.Model != "claude-opus-model" || turn.Effort != "max" {
					readErrors <- fmt.Errorf("publication discarded complete original qualification: %v", err)
					return
				}
			}
		}()
	}
	defer readers.Wait()
	for range 2 {
		source, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows})
		if err != nil || source != op.Directory+"/native-events.jsonl" {
			t.Fatal("original native snapshot publication failed", source, err)
		}
	}
	readers.Wait()
	close(readErrors)
	for err := range readErrors {
		t.Error(err)
	}
	if body := readNativeConsumerFile(t, ref.UsageTranscript); !bytes.Equal(body, expected) {
		t.Fatal("native snapshot changed its original event bytes")
	}
	if _, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows[:1]}); err == nil {
		t.Fatal("native snapshot omitted an already published event")
	}
	fact, observation := nativeEvidenceObservation(t, op, ref, workflow.ExecutionRunning, "", "running")
	var writers sync.WaitGroup
	defer writers.Wait()
	publicationErrors := make(chan error, 2)
	for range 2 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			source, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Observation: observation})
			if err != nil || source != fact.Source {
				publicationErrors <- fmt.Errorf("original duplicate observation failed: %s %v", source, err)
			}
		}()
	}
	for range 24 {
		body, err := atomicfile.ReadFile(fact.Source)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !json.Valid(body) || !bytes.Equal(bytes.TrimSpace(body), observation) {
			t.Fatal("reader saw a partial original observation", err)
		}
	}
	writers.Wait()
	close(publicationErrors)
	for err := range publicationErrors {
		t.Error(err)
	}
	if body := readNativeConsumerFile(t, fact.Source); !bytes.Equal(body, append(append([]byte{}, observation...), '\n')) {
		t.Fatal("observation publication changed the original payload")
	}
	if _, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Observation: bytes.Replace(observation, []byte("original callback"), []byte("changed callback"), 1)}); err == nil {
		t.Fatal("duplicate event rewrote its original observation")
	}
	if !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
		t.Fatal("evidence publication changed workflow state")
	}
	if _, err := streams.Application.Open(root, op.Ref.RunID); err != nil {
		t.Fatal("original publication prevented reopening", err)
	}
	raw := json.RawMessage(workerContextCall)
	current := workerBindingCall(t, streams, op, ref, "published-context", raw)
	if _, err := callConfirmationTool("worker", raw, current, nil, root, ""); err != nil || !workerCallReached(t, op, "published-context") {
		t.Fatal("published original evidence lost its existing semantic qualification", err)
	}
	if _, err := f.ExecutionObservation(op.Ref, fact, *streams.nativeCall); err != nil {
		t.Fatal("published callback did not enter the original verifier", err)
	}
	nativeConsumerObserve(t, streams, root, op, fact)
	if _, turn, err := ref.Observe(); err != nil || turn.ID != ref.Turn {
		t.Fatal("normal observation changed the original turn", err)
	}
}

func TestClaudeWorkerRecordsPreserveOriginalQualification(t *testing.T) {
	_, root, streams, op, ref := workerBindingFixture(t, host.Claude)
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	original := readNativeConsumerFile(t, ref.UsageTranscript)
	rows := nativeEvidenceRows(t, ref.UsageTranscript)
	fact, observation := nativeEvidenceObservation(t, op, ref, workflow.ExecutionRunning, "", "running")
	for _, test := range []struct {
		name   string
		caller host.Call
		record harness.NativeEvidenceRecord
	}{
		{"different parent", host.Call{Provider: host.Claude, Session: "other"}, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows}},
		{"different provider", host.Call{Provider: host.Codex, Session: op.Parent}, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows}},
		{"calling child", host.Call{Provider: host.Claude, Session: ref.Session, Parent: op.Parent}, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows}},
		{"different request", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: "sha256:other", Events: rows}},
		{"no payload", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest}},
		{"two payloads", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows, Observation: observation}},
		{"empty snapshot", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: []json.RawMessage{}}},
		{"changed child", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: []json.RawMessage{json.RawMessage(`{"type":"turn.step","event":{"agentId":"other"}}`)}}},
		{"changed history", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: []json.RawMessage{mustJSON(t, map[string]any{"type": "turn.step", "event": map[string]any{"agentId": ref.Session, "turnId": "other"}})}}},
		{"wrong observation source", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Observation: bytes.Replace(observation, []byte("native-observation-"), []byte("outside-"), 1)}},
		{"wrong observation event", *streams.nativeCall, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Observation: bytes.Replace(observation, []byte(fact.EventID), []byte(strings.Repeat("a", 64)), 1)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := streams
			current.nativeCall = &test.caller
			if _, err := recordEvidenceCall(t, root, current, op, test.record); err == nil {
				t.Fatal("record transport relaxed the original binding")
			}
		})
	}
	withoutWindow := streams
	withoutWindow.Services.EvidenceWindow = nil
	if _, err := recordEvidenceCall(t, root, withoutWindow, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows}); err == nil {
		t.Fatal("evidence transport bypassed its original injected execution window")
	}
	for _, binding := range []map[string]any{{"runId": "other"}, {"root": t.TempDir()}, {"execution": workflow.ExecutionRef{RunID: op.Ref.RunID, ExecutionID: "other"}}} {
		input := map[string]any{"operation": "record", "root": root, "runId": op.Ref.RunID, "execution": op.Ref, "arguments": harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows}}
		for key, value := range binding {
			input[key] = value
		}
		if _, err := callConfirmationTool("worker", mustJSON(t, input), streams, nil, root, ""); err == nil {
			t.Fatal("record transport selected a different original run or execution", binding)
		}
	}
	if !bytes.Equal(original, readNativeConsumerFile(t, ref.UsageTranscript)) || !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
		t.Fatal("rejected evidence changed original files or workflow state")
	}
	if _, err := os.Stat(fact.Source); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected observation reached its original evidence path", err)
	}
}

func TestClaudeWorkerRecordsRetainEndedExecutionEvidence(t *testing.T) {
	_, root, streams, op, ref := workerBindingFixture(t, host.Claude)
	nativeConsumerComplete(t, ref, "aborted")
	rows := nativeEvidenceRows(t, ref.UsageTranscript)
	fact, observation := nativeEvidenceObservation(t, op, ref, workflow.ExecutionEnded, workflow.ExecutionInterrupted, "killed")
	if _, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Observation: observation}); err != nil {
		t.Fatal(err)
	}
	view := nativeConsumerObserve(t, streams, root, op, fact)
	replacement := nativeConsumerOperation(t, view)
	if replacement.Ref.ExecutionID == op.Ref.ExecutionID {
		t.Fatal("terminal observation did not replace the interrupted execution")
	}
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	for range 2 {
		for _, record := range []harness.NativeEvidenceRecord{{RequestDigest: op.RequestDigest, Events: rows}, {RequestDigest: op.RequestDigest, Observation: observation}} {
			if _, err := recordEvidenceCall(t, root, streams, op, record); err != nil {
				t.Fatal("ended original execution lost its existing evidence window", err)
			}
		}
	}
	value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{"operation": "record", "root": root, "runId": op.Ref.RunID, "execution": op.Ref, "arguments": harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Read: "events"}}), streams, nil, root, "")
	if err != nil || value.(map[string]any)["text"] != string(nativeEvidenceBody(t, rows)) {
		t.Fatal("ended execution lost its original evidence read window", err)
	}
	if !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
		t.Fatal("historical publication advanced or revived the ended execution")
	}
	raw := json.RawMessage(workerContextCall)
	current := workerBindingCall(t, streams, op, ref, "ended-context", raw)
	if _, err := callConfirmationTool("worker", raw, current, nil, root, ""); err == nil {
		t.Fatal("historical evidence publication revived old worker qualification")
	}
}

func TestClaudeWorkerRecordsThroughNativeModule(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	f, root, streams, op, ref := workerBindingFixture(t, host.Claude)
	op, err = f.ExecutionOperation(op.Ref)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	mustWriteCLI(t, filepath.Join(home, "projects", "workspace", op.Parent+".jsonl"), string(mustJSON(t, map[string]any{"type": "user", "sessionId": op.Parent, "cwd": root, "message": map[string]any{"content": "original request"}}))+"\n")
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	events := nativeEvidenceRows(t, ref.UsageTranscript)
	events = append(events, mustJSON(t, map[string]any{"type": "turn.step", "event": map[string]any{"agentId": ref.Session, "turnId": ref.Turn, "index": 1, "model": "claude-opus-model", "effort": "max", "prompt": strings.Repeat("完整", 800000)}}))
	if _, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: events}); err != nil {
		t.Fatal("could not restore the original large evidence prefix", err)
	}
	var saved sync.Map
	responses := &workflowNativeResponses{}
	t.Cleanup(func() {
		if err := responses.close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var frame struct {
			Method string
			Params struct {
				Name      string
				Arguments json.RawMessage
			}
		}
		respond := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		if err := json.NewDecoder(r.Body).Decode(&frame); err != nil || frame.Method != "tools/call" || frame.Params.Name != "worker" {
			respond(map[string]any{"error": "original MCP method or tool differs"})
			return
		}
		body, source, owner, err := workflowRequestSource(r.Context(), "worker", frame.Params.Arguments, nil)
		if err != nil {
			respond(map[string]any{"error": err.Error()})
			return
		}
		caller, err := host.ReadCall(nil, &host.CallSource{Session: source.Session, Agent: source.Agent})
		if err != nil {
			respond(map[string]any{"error": err.Error()})
			return
		}
		current := streams
		current.nativeCall, current.nativeSource, current.owner = &caller, source, owner
		current.nativeTool, current.nativeArguments = "worker", frame.Params.Arguments
		value, err := callConfirmationTool("worker", body, current, nil, root, "")
		if err != nil {
			respond(map[string]any{"error": err.Error()})
			return
		}
		var request struct {
			Operation string
			Arguments harness.NativeEvidenceRecord
		}
		if err := json.Unmarshal(body, &request); err != nil || request.Operation != "record" {
			respond(map[string]any{"error": "native module issued a non-record request"})
			return
		}
		result := value.(map[string]any)
		if result["source"] == nil || result["operations"] != nil || result["feedback"] != nil {
			respond(map[string]any{"error": "record returned workflow operations or feedback"})
			return
		}
		if len(request.Arguments.Observation) != 0 {
			saved.Store(result["source"].(string), request.Arguments.Observation)
		}
		reply, err := workflowTypedReply(value, nil)
		if err != nil {
			respond(map[string]any{"error": err.Error()})
			return
		}
		transport, err := responses.present(reply, nil, scriptCall, caller)
		if err != nil {
			respond(map[string]any{"error": err.Error()})
			return
		}
		respond(map[string]any{"result": transport})
	}))
	defer server.Close()
	input := filepath.Join(t.TempDir(), "native-record.json")
	mustWriteCLI(t, input, string(mustJSON(t, map[string]any{"url": server.URL, "operation": op, "events": events})))
	command := exec.Command(node, filepath.Join("..", "validate", "testdata", "claude_worker_evidence.test.mjs"), input)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("native module publication through original worker: %v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
	if rows := nativeEvidenceRows(t, ref.UsageTranscript); len(rows) != len(events)+2 {
		t.Fatal("native module omitted or duplicated original callback events", len(rows), len(events))
	}
	observations := 0
	saved.Range(func(key, value any) bool {
		observations++
		var expected bytes.Buffer
		if err := json.Compact(&expected, value.(json.RawMessage)); err != nil {
			t.Error(err)
		}
		expected.WriteByte('\n')
		if !bytes.Equal(expected.Bytes(), readNativeConsumerFile(t, key.(string))) {
			t.Error("native module changed its original observation payload")
		}
		return true
	})
	if observations == 0 || !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
		t.Fatal("native publication omitted original facts or advanced workflow state", observations)
	}
}

func TestClaudeWorkerRecordsReadOriginalEvidence(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	read := func(kind string) (map[string]any, error) {
		value, err := callConfirmationTool("worker", mustJSON(t, map[string]any{"operation": "record", "root": root, "runId": op.Ref.RunID, "execution": op.Ref, "arguments": harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Read: kind}}), streams, nil, root, "")
		if err != nil {
			return nil, err
		}
		return value.(map[string]any), nil
	}
	for _, kind := range []string{"events", "start-failed"} {
		value, err := read(kind)
		if err != nil || len(value) != 1 || value["source"] == nil || value["text"] != nil {
			t.Fatal("missing original source fabricated text or workflow feedback", kind, err)
		}
	}
	for _, kind := range []string{"state.json", "../native-events.jsonl", "observation"} {
		if _, err := read(kind); err == nil {
			t.Fatal("evidence read selected an arbitrary path or a different source", kind)
		}
	}
	var issued struct{ Prompt string }
	if err := json.Unmarshal(op.Request, &issued); err != nil {
		t.Fatal(err)
	}
	reason := strings.Repeat("完整", 800000)
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionStartFailed, Operation: workflow.ExecutionStart, Reason: reason, Reference: workflow.NativeHandle{Payload: json.RawMessage("null")}}
	native := map[string]any{"session": op.Parent, "request": map[string]any{"subagentType": "formal-gates:" + op.Locator, "prompt": issued.Prompt, "description": op.Material.ActionID, "cwd": op.Workspace}, "result": map[string]any{"deny": reason}}
	digest := sha256.Sum256(mustJSON(t, map[string]any{"observation": fact, "native": native}))
	fact.EventID = op.Ref.ExecutionID + ":sha256:" + hex.EncodeToString(digest[:])
	fact.Source = op.Directory + "/native-observation-start.json"
	observation := mustJSON(t, struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, native})
	if source, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Observation: observation}); err != nil || source != fact.Source {
		t.Fatal("large original creation refusal was truncated or rejected by transport", source, err)
	}
	responses := &workflowNativeResponses{}
	defer responses.close()
	for range 2 {
		value, err := read("start-failed")
		if err != nil || value["source"] != fact.Source || value["text"] != string(observation)+"\n" || len(value) != 2 {
			t.Fatal("original source read changed text, source, absence or workflow responsibility", err)
		}
		caller, err := host.ReadCall(nil, &host.CallSource{Session: op.Parent})
		if err != nil {
			t.Fatal(err)
		}
		reply, err := workflowTypedReply(value, nil)
		if err != nil {
			t.Fatal(err)
		}
		transport, err := responses.present(reply, nil, scriptCall, caller)
		if err != nil {
			t.Fatal(err)
		}
		reference := transport.(workflowNativeResult)
		if len(reference.Payloads) < 2 {
			t.Fatal("large original source did not use the existing response fragments")
		}
		for _, path := range reference.Payloads {
			if body := readNativeConsumerFile(t, path); len(body) > claudeReadLimit {
				t.Fatal("one native response fragment exceeded the original SDK read limit", len(body))
			}
		}
		if restored := savedResponse(t, transport); !bytes.Equal(restored.Result, mustJSON(t, value)) {
			t.Fatal("existing response transport did not restore the complete original evidence")
		}
		if _, err := streams.Application.Open(root, op.Ref.RunID); err != nil {
			t.Fatal("evidence read could not reopen the same original execution", err)
		}
	}
	if _, err := f.ExecutionObservation(op.Ref, fact, *streams.nativeCall); err != nil {
		t.Fatal("large original creation refusal lost its original native proof", err)
	}
	if !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
		t.Fatal("native evidence reading or publication advanced workflow state")
	}
}

func TestClaudeWorkerRecordsBeforeOriginalSourceBecomesObservable(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	view, err := consumeWorkflow(streams, f, root, "native-consumer")
	if err != nil {
		t.Fatal(err)
	}
	op := nativeConsumerOperation(t, view)
	statePath := filepath.Join(root, app.EngineNamespace, op.Ref.RunID, "state.json")
	state := readNativeConsumerFile(t, statePath)
	ref := host.Invocation{Provider: host.Claude, Parent: op.Parent, Session: "starting-child", Turn: "starting-turn", AgentType: "formal-gates:" + op.Locator, Transcript: filepath.Join(op.Directory, "original-session.jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
	var issued struct{ Prompt string }
	if err := json.Unmarshal(op.Request, &issued); err != nil {
		t.Fatal(err)
	}
	spawn := map[string]any{"agentId": ref.Session, "request": map[string]any{"subagentType": ref.AgentType, "prompt": issued.Prompt, "description": op.Material.ActionID, "cwd": op.Workspace}, "result": map[string]any{"agentId": ref.Session}}
	rows := []json.RawMessage{mustJSON(t, map[string]any{"type": "agent.spawn", "event": spawn})}
	if _, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Events: rows}); err != nil {
		t.Fatal("first native spawn evidence required later registry or transcript facts", err)
	}
	fact, observation := nativeEvidenceObservation(t, op, ref, workflow.ExecutionRunning, "", "running")
	for range 2 {
		if _, err := recordEvidenceCall(t, root, streams, op, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Observation: observation}); err != nil {
			t.Fatal("original callback evidence required later transcript facts", err)
		}
	}
	if _, err := f.ExecutionObservation(op.Ref, fact, *streams.nativeCall); !errors.Is(err, host.ErrInvocationPending) {
		t.Fatal("evidence transport supplied missing original model or transcript qualification", err)
	}
	if !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
		t.Fatal("early evidence transport advanced the original execution")
	}
	if got := nativeConsumerSource(t, op, ref.Session, ref.Turn); got != ref {
		t.Fatal("later source changed its original child reference", got, ref)
	}
	if _, err := f.ExecutionObservation(op.Ref, fact, *streams.nativeCall); err != nil {
		t.Fatal("original callback did not become observable through the same admission", err)
	}
	if !bytes.Equal(state, readNativeConsumerFile(t, statePath)) {
		t.Fatal("checking original evidence advanced control state")
	}
}
