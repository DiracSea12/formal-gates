package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func savedWorkerText(t *testing.T, f *Application, material workflow.WorkerMaterial, body []byte) (string, int) {
	t.Helper()
	path, position, err := SaveOriginalPayload(f.WorkerTextDirectory(material.ActionID, material.AttemptID), body)
	if err != nil {
		t.Fatal(err)
	}
	return path, position
}

func TestSavedTextReferenceKeepsMessageLiteralAndOriginalPayloadBytes(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, _, _ := messageHostWorker(t)
	body := []byte("第一行  \r\n\n最后一行没有换行")
	_, position := savedWorkerText(t, f, material, body)
	message, err := f.QueueWorkerPayloadReference(1, position)
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	if strings.Join(page["lines"].([]string), "") != message.Text || strings.Contains(message.Text, string(body)) {
		t.Fatal("message implicitly followed a saved payload instead of returning literal text")
	}
	read := page["read"]
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	payload := callHostMessage(t, f, directory, map[string]any{"action": "payload", "read": read})
	if !bytes.Equal([]byte(strings.Join(payload["lines"].([]string), "")), body) || payload["contentDigest"] != fmt.Sprintf("sha256:%x", sha256.Sum256(body)) {
		t.Fatal("explicit original payload lost UTF-8, CRLF, trailing bytes or digest", payload)
	}
	after, err := f.engine.Load()
	if err != nil || before.State.TaskMessages[message.ID].Read || !after.State.TaskMessages[message.ID].Read || after.State.TaskMessages[message.ID].Status != "SENDING" {
		t.Fatal("successful payload read lost its independent read or fabricated native delivery", err)
	}
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": read})
	callHostMessage(t, f, directory, map[string]any{"action": "payload", "read": read, "from": 2, "to": 3})
	// The same literal text through the inline API remains a literal message.
	inline, err := f.QueueWorkerMessage(1, message.Text)
	if err != nil || inline.Text != message.Text {
		t.Fatal("reference-looking inline text changed", err)
	}
	inlinePage := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 2})
	if strings.Join(inlinePage["lines"].([]string), "") != message.Text {
		t.Fatal("inline reference-looking text was implicitly reinterpreted")
	}
	for _, text := range []string{"ordinary user text\r\n保持空格  ", taskPayloadNotice + "not JSON"} {
		ordinary, err := f.QueueWorkerMessage(1, text)
		if err != nil || ordinary.Text != text {
			t.Fatal("ordinary inline original bytes changed", err)
		}
		messages, err := f.dependencies.NativeTaskMessages(directory, messageChild, 0)
		if err != nil {
			t.Fatal(err)
		}
		ordinaryPage := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": len(messages)})
		if strings.Join(ordinaryPage["lines"].([]string), "") != text {
			t.Fatal("ordinary inline API changed literal content")
		}
		before, _ := f.engine.Load()
		if _, err := workertest.Tool(directory, "workspace", messageChild, mustPayloadJSON(t, map[string]any{"action": "payload", "read": ordinaryPage["read"]}), messageServices(f)); err == nil {
			t.Fatal("ordinary text became an archived payload")
		}
		after, _ := f.engine.Load()
		if after.Revision != before.Revision {
			t.Fatal("failed payload read changed control state")
		}
	}
	before, _ = f.engine.Load()
	for _, text := range []string{"", " \r\n"} {
		if _, err := f.QueueWorkerMessage(1, text); err == nil {
			t.Fatal("empty inline input no longer follows its original rejection contract")
		}
	}
	after, _ = f.engine.Load()
	if before.Revision != after.Revision {
		t.Fatal("rejected empty inline input wrote control state")
	}
}

func mustPayloadJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestSavedTextPayloadRejectsChangedMissingForeignAndUnavailableSources(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, _, _ := messageHostWorker(t)
	body := []byte("Original saved bytes\r\nwith final spaces  ")
	path, position := savedWorkerText(t, f, material, body)
	message, err := f.QueueWorkerPayloadReference(1, position)
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	read := page["read"]
	for _, scenario := range []string{"changed", "missing", "foreign caller", "wrong attempt", "wrong action", "wrong message", "unavailable capability", "foreign read", "out of range", "path argument"} {
		t.Run(scenario, func(t *testing.T) {
			before, _ := f.engine.Load()
			var actualErr error
			switch scenario {
			case "changed", "missing":
				if scenario == "changed" {
					actualErr = os.WriteFile(path, []byte("different original payload"), 0600)
				} else {
					actualErr = os.Remove(path)
				}
				if actualErr != nil {
					t.Fatal(actualErr)
				}
				_, actualErr = f.dependencies.NativeMessagePayload(directory, messageChild, message)
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
			case "foreign caller", "wrong attempt", "wrong action", "wrong message":
				selected := message
				identity := messageChild
				switch scenario {
				case "foreign caller":
					identity = messageParent
				case "wrong attempt":
					selected.AttemptID = "another-original-attempt"
				case "wrong action":
					selected.ActionID = "another-original-action"
				case "wrong message":
					selected.ID = "another-original-message"
				}
				_, actualErr = f.dependencies.NativeMessagePayload(directory, identity, selected)
			default:
				services := messageServices(f)
				arguments := map[string]any{"action": "payload", "read": read}
				switch scenario {
				case "unavailable capability":
					services.Payload = nil
				case "foreign read":
					arguments["read"] = 100000
				case "out of range":
					arguments["to"] = 3
				case "path argument":
					arguments["name"] = filepath.Join(f.root, "requirements.md")
				}
				_, actualErr = workertest.Tool(directory, "workspace", messageChild, mustPayloadJSON(t, arguments), services)
			}
			if actualErr == nil {
				t.Fatal("invalid original payload source was accepted")
			}
			after, _ := f.engine.Load()
			if before.Revision != after.Revision || after.State.TaskMessages[message.ID].Status != "SENDING" {
				t.Fatal("failed payload access acknowledged or changed original control state")
			}
		})
	}
	before, _ := f.engine.Load()
	for _, bad := range []int{0, -1, position + 1} {
		if _, err := f.QueueWorkerPayloadReference(1, bad); err == nil {
			t.Fatal("unpublished payload position was queued")
		}
	}
	after, _ := f.engine.Load()
	if before.Revision != after.Revision {
		t.Fatal("invalid payload queue wrote control state")
	}
}

func TestSavedTextPayloadKeepsOriginalOwnerAcrossReplacementAndParallelReads(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, path, _ := messageHostWorker(t)
	body := []byte("Original payload across recovery\r\n")
	_, position := savedWorkerText(t, f, material, body)
	message, err := f.QueueWorkerPayloadReference(1, position)
	if err != nil {
		t.Fatal(err)
	}
	originalPage := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	callHostMessage(t, f, directory, map[string]any{"action": "payload", "read": originalPage["read"]})
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	original := snapshot.State.TaskMessages[message.ID]
	operation, err := f.ExecutionOperation(original.Execution)
	if err != nil {
		t.Fatal(err)
	}
	var reference host.Invocation
	if err := json.Unmarshal(operation.Reference.Payload, &reference); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	recordedHostWorker(t, f, operation, reference)
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	current := codexWorkerSource(t, replacement, "99999999-aaaa-4999-8999-999999999999", "replacement-payload-turn")
	recordedHostWorker(t, f, replacement, current)
	page, err := workertest.Tool(replacement.Directory, "workspace", current.Session, mustPayloadJSON(t, map[string]any{"action": "message", "entry": 1}), messageServices(f))
	if err != nil {
		t.Fatal(err)
	}
	read := page.(map[string]any)["read"]
	var group sync.WaitGroup
	failures := make(chan error, 3)
	for _, arguments := range []map[string]any{{"action": "payload", "read": read}, {"action": "message", "entry": 1}} {
		group.Add(1)
		go func(arguments map[string]any) {
			defer group.Done()
			value, err := workertest.Tool(replacement.Directory, "workspace", current.Session, mustPayloadJSON(t, arguments), messageServices(f))
			if err == nil && arguments["action"] == "payload" && strings.Join(value.(map[string]any)["lines"].([]string), "") != string(body) {
				err = fmt.Errorf("original payload bytes changed")
			}
			failures <- err
		}(arguments)
	}
	group.Add(1)
	go func() { defer group.Done(); _, err := f.QueueWorkerPayloadReference(1, position); failures <- err }()
	group.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err = f.engine.Load()
	if err != nil || !reflect.DeepEqual(snapshot.State.TaskMessages[message.ID], original) || len(snapshot.State.TaskMessages) != 2 {
		t.Fatal("parallel history read changed original delivery or read ownership", err)
	}
}

func TestExplicitPayloadSelectionRejectsForeignArchiveBinding(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, _, _ := messageHostWorker(t)
	_, position := savedWorkerText(t, f, material, []byte("Original first payload"))
	savedWorkerText(t, f, material, []byte("Different second payload"))
	message, err := f.QueueWorkerPayloadReference(1, position)
	if err != nil {
		t.Fatal(err)
	}
	var original taskPayloadReference
	if err := json.Unmarshal([]byte(strings.TrimPrefix(message.Text, taskPayloadNotice)), &original); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"foreign action", "old attempt", "different archive entry", "unpublished path field"} {
		reference := original
		switch scenario {
		case "foreign action":
			reference.ActionID += "/another"
		case "old attempt":
			reference.AttemptID += "/previous"
		case "different archive entry":
			reference.Position = 2
		}
		encoded := mustPayloadJSON(t, reference)
		if scenario == "unpublished path field" {
			var fields map[string]any
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			fields["path"] = filepath.Join(f.root, "requirements.md")
			encoded = mustPayloadJSON(t, fields)
		}
		inline, err := f.QueueWorkerMessage(1, taskPayloadNotice+string(encoded))
		if err != nil {
			t.Fatal(err)
		}
		messages, err := f.dependencies.NativeTaskMessages(directory, messageChild, 0)
		if err != nil {
			t.Fatal(err)
		}
		page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": len(messages)})
		if strings.Join(page["lines"].([]string), "") != inline.Text {
			t.Fatal("literal message was reinterpreted before an explicit payload selection")
		}
		before, _ := f.engine.Load()
		if _, err := workertest.Tool(directory, "workspace", messageChild, mustPayloadJSON(t, map[string]any{"action": "payload", "read": page["read"]}), messageServices(f)); err == nil {
			t.Fatal("explicit source selection followed a foreign archive binding", scenario)
		}
		after, _ := f.engine.Load()
		if before.Revision != after.Revision {
			t.Fatal("invalid archive binding changed original control state")
		}
	}
}

func TestSavedPayloadReadAfterTaskClosurePreservesMessageAndArchive(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, _, _ := messageHostWorker(t)
	body := []byte("Original payload kept after task closure\r\n")
	path, position := savedWorkerText(t, f, material, body)
	message, err := f.QueueWorkerPayloadReference(1, position)
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	ended := fixtureExecutionFact(t, f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, "original-execution-ended")
	if _, _, err := f.Submit(ended); err != nil {
		t.Fatal(err)
	}
	before, _ := f.engine.Load()
	if _, err := f.dependencies.NativeMessagePayload(directory, messageChild, message); err == nil {
		t.Fatal("closed original worker read archived source")
	}
	if _, err := workertest.Tool(directory, "workspace", messageChild, mustPayloadJSON(t, map[string]any{"action": "payload", "read": page["read"]}), messageServices(f)); err == nil {
		t.Fatal("closed managed operation read archived source")
	}
	after, _ := f.engine.Load()
	if before.Revision != after.Revision || after.State.TaskMessages[message.ID].Status != "SENDING" {
		t.Fatal("closed payload access rewrote or acknowledged the original message")
	}
	preserved, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(preserved, body) {
		t.Fatal("original payload archive was altered on closure", err)
	}
}

func TestSavedTextReferenceMeasuresOriginalMaterialWithoutInflatingState(t *testing.T) {
	original := supplementaryText(t)
	f, material, directory, _, _ := messageHostWorker(t)
	_, position := savedWorkerText(t, f, material, original)
	timings := map[string]float64{}
	start := time.Now()
	message, err := f.QueueWorkerPayloadReference(1, position)
	if err != nil {
		t.Fatal(err)
	}
	timings["queue"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	timings["messageHint"] = float64(time.Since(start).Microseconds()) / 1000
	read := page["read"]
	start = time.Now()
	payload, _ := readWholeText(t, f, directory, map[string]any{"action": "payload", "read": read})
	timings["completeOriginalPayload"] = float64(time.Since(start).Microseconds()) / 1000
	if payload != string(original) {
		t.Fatal("original reference payload was not delivered byte for byte")
	}
	start = time.Now()
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": read})
	timings["acknowledge"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	callHostMessage(t, f, directory, map[string]any{"action": "list"})
	timings["subsequentWorkspaceMetadata"] = float64(time.Since(start).Microseconds()) / 1000
	state, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := json.MarshalIndent(map[string]any{"originalTextBytes": len(original), "referenceTextBytes": len(message.Text), "stateBytes": len(state), "timingsMilliseconds": timings, "fixtureOnly": true}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if output := os.Getenv("FORMAL_GATES_SUPPLEMENTARY_MEASUREMENTS"); output != "" {
		if err := os.WriteFile(output, append(report, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Log(string(report))
}
