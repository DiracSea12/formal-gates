package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func TestCodexChildObservationCommitsVerifiedLiveTranscriptPrefix(t *testing.T) {
	requireEndToEnd(t)
	for _, scenario := range []struct {
		name     string
		terminal bool
		change   func([]byte) []byte
		accept   bool
	}{
		{"appended usage", false, func(original []byte) []byte {
			return append(original, []byte(`"output_tokens":4}}}}`+"\n")...)
		}, true},
		{"rewritten record", false, func(original []byte) []byte {
			return bytes.Replace(original, []byte(`"model":"worker-model"`), []byte(`"model":"other-model"`), 1)
		}, false},
		{"truncated record", false, func(original []byte) []byte {
			return original[:bytes.LastIndexByte(bytes.TrimSuffix(original, []byte("\n")), '\n')+1]
		}, false},
		{"terminal transcript changed", true, func(original []byte) []byte {
			return append(original, []byte(`{"type":"event_msg","payload":{"type":"token_count"}}`+"\n")...)
		}, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f, _, material := hostWorkerFacade(t, messageParent)
			operation, err := fixtureExecution(t, f, material.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			ref := codexWorkerSource(t, operation, messageChild, messageTurn)
			if scenario.terminal {
				appendHostWorkerRecord(t, ref.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": messageTurn})
			}
			original := readWorkerFile(t, ref.Transcript)
			if scenario.accept {
				original = append(original, []byte(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{`)...)
				if err := os.WriteFile(ref.Transcript, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			caller := host.Call{Provider: ref.Provider, Session: ref.Parent, Turn: ref.Turn}
			handle, err := json.Marshal(ref)
			if err != nil {
				t.Fatal(err)
			}
			fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
				Reference: workflow.NativeHandle{Provider: ref.Provider, Payload: handle}}
			event, err := f.ExecutionObservation(operation.Ref, fact, caller)
			wantKind := workflow.ExecutionRunning
			if scenario.terminal {
				wantKind = workflow.ExecutionEnded
			}
			if err != nil || event.Execution.Kind != wantKind {
				t.Fatal("native observation differs from the original turn", event.Execution, err)
			}
			before, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			changedBody := scenario.change(original)
			if bytes.Equal(original, changedBody) {
				t.Fatal("fixture did not change the transcript")
			}
			observed := []workflow.ExecutionObservation{*event.Execution}
			materialSamples, err := f.executionSamples(observed, material.Path)
			if err != nil {
				t.Fatal(err)
			}
			wholeTranscript, err := f.executionSamples(observed, ref.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			accepted, _, changed, err := f.submitBound(event, "", false, func() (workflow.Event, error) {
				return event, os.WriteFile(ref.Transcript, changedBody, 0600)
			}, nil)
			if scenario.accept {
				if err != nil || !changed || accepted.Status != "ACCEPTED" {
					t.Fatal("appended usage blocked the original live observation", accepted, err)
				}
				child := host.Call{Provider: ref.Provider, Session: ref.Session, Turn: messageTurn, ManagedChild: true}
				if bound, err := f.WorkerExecution(operation.Ref, child); err != nil || bound.Material != material {
					t.Fatal("registered child could not read its original material", bound.Material, err)
				}
				if replay, _, changed, err := f.submit(event, "", false); err != nil || changed || !reflect.DeepEqual(replay, accepted) {
					t.Fatal("accepted observation was not replayed", replay, err)
				}
				whole, err := wholeTranscript.Facts.Digest()
				current, readErr := wholeTranscript.Fingerprint()
				if err != nil || readErr != nil || whole == current {
					t.Fatal("explicit whole transcript sampling accepted the append", err, readErr)
				}
				expected, err := materialSamples.Facts.Digest()
				current, readErr = materialSamples.Fingerprint()
				if err != nil || readErr != nil || expected != current {
					t.Fatal("live transcript growth changed the independent fact fingerprint", err, readErr)
				}
				if err := os.WriteFile(material.Path, append(readWorkerFile(t, material.Path), '\n'), 0600); err != nil {
					t.Fatal(err)
				}
				current, readErr = materialSamples.Fingerprint()
				if readErr != nil || expected == current {
					t.Fatal("independent sampled file append was ignored", readErr)
				}
				return
			}
			var fingerprint *persistence.FingerprintChangedError
			if !errors.As(err, &fingerprint) || fingerprint.Committed || changed {
				t.Fatal("changed original evidence was not rejected before writing", accepted, err)
			}
			after, err := f.engine.Load()
			if err != nil || after.Revision != before.Revision {
				t.Fatal("rejected observation changed the revision", after.Revision, err)
			}
		})
	}
}

func TestCodexHostWorkerReservationClaimAndManagedResultSurviveReopen(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(filepath.Join(operation.Directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	uncertain := harness.ExecutionOperationErrorFact(operation, errors.New("original native creation error"))
	for range 2 {
		if _, err := f.ObserveExecution(context.Background(), Session{ObserveOnly: true}, operation.Ref, uncertain, host.Call{Provider: host.Codex, Session: operation.Parent}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, _ := f.engine.Load()
	attempt, execution, err := snapshot.State.Execution(operation.Ref)
	if err != nil || attempt.BusinessFailures != 0 || execution.Observed.Kind != workflow.ExecutionStartUncertain || execution.Observed.Reason != "original native creation error" {
		t.Fatal("unknown native creation changed original duty or error", err)
	}
	source, err := os.ReadFile(execution.Observed.Source)
	if err != nil || !bytes.Contains(source, []byte("original native creation error")) {
		t.Fatal("original native error evidence missing", err)
	}
	f, err = f.dependencies.Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := fixtureExecution(t, f, material.ActionID)
	if err != nil || repeated.Kind != workflow.ExecutionObserve || repeated.Ref != operation.Ref {
		t.Fatal("reopen dispatched an unknown original execution", repeated, err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	nativeCwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(nativeCwd, "native-only.txt"), []byte("native cwd"), 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, reference.Transcript, "turn_context", map[string]any{"turn_id": messageTurn, "model": "worker-model", "effort": "high", "cwd": nativeCwd})
	recordedHostWorker(t, f, operation, reference)
	handle, err := f.dependencies.ExecutionReference(operation.Directory)
	if err != nil {
		t.Fatal(err)
	}
	var registered host.Invocation
	if err := json.Unmarshal(handle.Payload, &registered); err != nil {
		t.Fatal(err)
	}
	thread, _, err := registered.Observe()
	if err != nil || !vcs.SamePath(thread.Workspace, nativeCwd) || !vcs.SamePath(operation.Workspace, root) {
		t.Fatal("native cwd or managed workspace lost its owner", err)
	}
	listed, err := workertest.Tool(operation.Directory, "workspace", messageChild, json.RawMessage(`{"action":"list"}`), hostWorkerServices(f))
	if err != nil {
		t.Fatal(err)
	}
	listing, _ := json.Marshal(listed)
	if !strings.Contains(string(listing), "app.go") || strings.Contains(string(listing), "native-only.txt") {
		t.Fatal("managed operation used native cwd", string(listing))
	}
	if _, err := workertest.Tool(operation.Directory, "submit", messageChild, json.RawMessage(`{"findings":[]}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	staged, _ := f.engine.Load()
	_, active, _ := staged.State.Execution(operation.Ref)
	if active.Termination() != nil {
		t.Fatal("managed semantic submission fabricated terminal native execution")
	}
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": messageTurn})
	recordedHostWorker(t, f, operation, reference)
	before, _ := f.engine.Load()
	recordedHostWorker(t, f, operation, reference)
	after, _ := f.engine.Load()
	if before.Revision != after.Revision || after.State.Results[material.ActionID].Execution != operation.Ref {
		t.Fatal("original result replay lost idempotency or execution identity")
	}
	if current, err := os.ReadFile(filepath.Join(operation.Directory, "native-request.json")); err != nil || !bytes.Equal(original, current) {
		t.Fatal("original signed request changed", err)
	}
	for _, name := range []string{"owner", "process.json", "exit.json", "identity.json"} {
		if _, err := os.Stat(filepath.Join(operation.Directory, name)); !os.IsNotExist(err) {
			t.Fatal("native child fabricated independent execution facts", name, err)
		}
	}
}
