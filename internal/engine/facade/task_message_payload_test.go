package facade

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/harness"
)

func savedWorkerText(t *testing.T, f *Facade, material WorkerMaterial, body []byte) (string, int) {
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
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	if strings.Join(page["lines"].([]string), "") != message.Text || strings.Contains(message.Text, string(body)) {
		t.Fatal("message implicitly followed a saved payload instead of returning literal text")
	}
	read := page["read"]
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	payload := callHostMessage(t, directory, map[string]any{"action": "payload", "read": read})
	if !bytes.Equal([]byte(strings.Join(payload["lines"].([]string), "")), body) || payload["contentDigest"] != fmt.Sprintf("sha256:%x", sha256.Sum256(body)) {
		t.Fatal("explicit original payload lost UTF-8, CRLF, trailing bytes or digest", payload)
	}
	after, err := f.engine.Load()
	if err != nil || after.Revision != before.Revision || after.State.TaskMessages[message.ID].Status != "SENDING" {
		t.Fatal("payload read fabricated a message acknowledgement", err)
	}
	callHostMessage(t, directory, map[string]any{"action": "message", "read": read})
	callHostMessage(t, directory, map[string]any{"action": "payload", "read": read, "from": 2, "to": 3})
	// The same literal text through the inline API remains a literal message.
	inline, err := f.QueueWorkerMessage(1, message.Text)
	if err != nil || inline.Text != message.Text {
		t.Fatal("reference-looking inline text changed", err)
	}
	inlinePage := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 2})
	if strings.Join(inlinePage["lines"].([]string), "") != message.Text {
		t.Fatal("inline reference-looking text was implicitly reinterpreted")
	}
	for _, text := range []string{"ordinary user text\r\n保持空格  ", taskPayloadNotice + "not JSON"} {
		ordinary, err := f.QueueWorkerMessage(1, text)
		if err != nil || ordinary.Text != text {
			t.Fatal("ordinary inline original bytes changed", err)
		}
		messages, err := NativeTaskMessages(directory, messageChild, 0)
		if err != nil {
			t.Fatal(err)
		}
		ordinaryPage := callHostMessage(t, directory, map[string]any{"action": "message", "entry": len(messages)})
		if strings.Join(ordinaryPage["lines"].([]string), "") != text {
			t.Fatal("ordinary inline API changed literal content")
		}
		before, _ := f.engine.Load()
		if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, mustPayloadJSON(t, map[string]any{"action": "payload", "read": ordinaryPage["read"]}), messageServices()); err == nil {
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
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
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
				_, actualErr = NativeMessagePayload(directory, messageChild, message)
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
				_, actualErr = NativeMessagePayload(directory, identity, selected)
			default:
				services := messageServices()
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
				_, actualErr = harness.InvokeHostWorkerTool(directory, "workspace", messageChild, mustPayloadJSON(t, arguments), services)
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

func TestSavedTextPayloadReferenceKeepsSameOwnerAcrossSignedResumeAndParallelCalls(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, path, home := messageHostWorker(t)
	body := []byte("Original payload across recovery\r\n")
	_, position := savedWorkerText(t, f, material, body)
	message, err := f.QueueWorkerPayloadReference(1, position)
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	read := page["read"]
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlRecovery), Choice: "resume", Reason: "Continue the original payload-reading child"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, decision)
	if err != nil {
		t.Fatal(err)
	}
	resume := ""
	for _, intent := range run.AdapterIntents {
		if intent.Resume != nil && intent.Resume.Identity == messageChild {
			resume = intent.ActionID
		}
	}
	if resume == "" {
		t.Fatal("original recovery did not issue its same-child continuation")
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": "continued-payload-turn"})
	appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": "continued-payload-turn", "model": "worker-model", "effort": "high"})
	_, _, directory, current, err := f.WorkerExecutionRequest(material, resume)
	if err != nil {
		t.Fatal(err)
	}
	recordedHostWorker(t, f, current, resume, messageChild, home)
	if _, err := f.ClaimHostWorker(current, resume, messageChild, home, ""); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	failures := make(chan error, 3)
	for _, arguments := range []map[string]any{{"action": "payload", "read": read}, {"action": "message", "read": read}} {
		group.Add(1)
		go func(arguments map[string]any) {
			defer group.Done()
			value, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, mustPayloadJSON(t, arguments), messageServices())
			if err == nil && arguments["action"] == "payload" && strings.Join(value.(map[string]any)["lines"].([]string), "") != string(body) {
				err = fmt.Errorf("continued original payload bytes changed")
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
	snapshot, _ := f.engine.Load()
	if snapshot.State.TaskMessages[message.ID].Status != "ACCEPTED" || len(snapshot.State.TaskMessages) != 2 {
		t.Fatal("parallel payload/read/queue/ack changed original message ownership")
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
		messages, err := NativeTaskMessages(directory, messageChild, 0)
		if err != nil {
			t.Fatal(err)
		}
		page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": len(messages)})
		if strings.Join(page["lines"].([]string), "") != inline.Text {
			t.Fatal("literal message was reinterpreted before an explicit payload selection")
		}
		before, _ := f.engine.Load()
		if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, mustPayloadJSON(t, map[string]any{"action": "payload", "read": page["read"]}), messageServices()); err == nil {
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
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	issued, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	ended, err := protocol.NewTaskEvent("original-payload-task-ended", issued.Input.Pending.Task, issued.Input.Pending.AttemptID, runtime.TaskTerminal)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Submit(ended); err != nil {
		t.Fatal(err)
	}
	before, _ := f.engine.Load()
	if _, err := NativeMessagePayload(directory, messageChild, message); err == nil {
		t.Fatal("closed original worker read archived source")
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, mustPayloadJSON(t, map[string]any{"action": "payload", "read": page["read"]}), messageServices()); err == nil {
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
	path := os.Getenv("FORMAL_GATES_SUPPLEMENTARY_TEXT")
	if path == "" {
		t.Skip("requires a selected original supplementary text file")
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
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
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	timings["messageHint"] = float64(time.Since(start).Microseconds()) / 1000
	read := page["read"]
	start = time.Now()
	totalLines := bytes.Count(original, []byte{'\n'})
	if len(original) != 0 && original[len(original)-1] != '\n' {
		totalLines++
	}
	payload := callHostMessage(t, directory, map[string]any{"action": "payload", "read": read, "to": totalLines})
	timings["completeOriginalPayload"] = float64(time.Since(start).Microseconds()) / 1000
	if strings.Join(payload["lines"].([]string), "") != string(original) {
		t.Fatal("original reference payload was not delivered byte for byte")
	}
	if output := os.Getenv("FORMAL_GATES_SUPPLEMENTARY_RESPONSE"); output != "" {
		response, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(output, response, 0600); err != nil {
			t.Fatal(err)
		}
	}
	start = time.Now()
	callHostMessage(t, directory, map[string]any{"action": "message", "read": read})
	timings["acknowledge"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	callHostMessage(t, directory, map[string]any{"action": "list"})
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
