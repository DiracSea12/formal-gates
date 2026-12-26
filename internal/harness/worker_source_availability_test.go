package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"

	"formal-gates/internal/engine/worker"
)

func claudeSourceFixture(t *testing.T) (workflow.WorkerSourceRef, host.Invocation, []byte) {
	t.Helper()
	directory := t.TempDir()
	execution := sourceExecutionFixture(directory)
	request := map[string]any{"provider": "claude", "workspace": directory, "model": "claude-model", "reasoning_effort": "high", "engine": map[string]any{"execution": execution}}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	ref := host.Invocation{Provider: host.Claude, Parent: "parent", Session: "original-child", Turn: "original-turn", Transcript: filepath.Join(directory, "original.jsonl"), UsageTranscript: filepath.Join(directory, "native-events.jsonl")}
	transcript := append(mustJSON(t, map[string]any{"type": "user", "uuid": "input", "sessionId": ref.Parent, "agentId": ref.Session, "isSidechain": true, "cwd": directory}), '\n')
	if err := os.WriteFile(ref.Transcript, transcript, 0600); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(ref)
	source := sourceRefFixture(t, directory, execution, workflow.NativeHandle{Provider: host.Claude, Payload: payload})
	events := []byte(`{"type":"turn.step","event":{"agentId":"original-child","turnId":"original-turn","index":0,"model":"claude-model","effort":"high"}}` + "\n")
	return source, ref, events
}

func TestWorkerSourceIndexReportsMissingOriginalEvidence(t *testing.T) {
	for _, missing := range []string{"events", "transcript"} {
		t.Run(missing, func(t *testing.T) {
			source, ref, events := claudeSourceFixture(t)
			if missing == "transcript" {
				if err := os.Remove(ref.Transcript); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ref.UsageTranscript, events, 0600); err != nil {
					t.Fatal(err)
				}
			}
			originalRequest := readTestFileBytes(t, filepath.Join(source.Directory, "native-request.json"))
			var expected any
			for range 2 {
				encoded, _ := json.Marshal(source)
				var reopened workflow.WorkerSourceRef
				if err := json.Unmarshal(encoded, &reopened); err != nil {
					t.Fatal(err)
				}
				for _, section := range []string{"inputs", "nativeCalls", "toolCalls"} {
					value, err := workerSourceRecords(reopened, section, 0, false)
					if err != nil {
						t.Fatal("missing historical source was reported as a current caller failure", err)
					}
					result := jsondoc.Object(value)
					reason := jsondoc.Text(result["unavailable"])
					if !strings.Contains(reason, source.Directory) || !strings.Contains(reason, source.Execution.ExecutionID) || result["records"] != nil || result["model"] != nil || len(result) != 1 {
						t.Fatal("source index lost the original location or manufactured source facts", value)
					}
					if expected != nil && !reflect.DeepEqual(expected, value) {
						t.Fatal("reopening a source changed its missing-evidence projection", value, expected)
					}
					expected = value
					if _, err := workerSourceRecords(reopened, section, 1, false); err == nil {
						t.Fatal("missing original evidence satisfied a concrete record request", section)
					}
				}
			}
			consumer := sourceContextFixture(t, source)
			result := callWorkspace(t, consumer, `{"action":"context","section":"inputs","entry":1,"to":0}`)
			if lines := strings.Join(result["lines"].([]string), "\n"); !strings.Contains(lines, "unavailable") || !strings.Contains(lines, source.Execution.ExecutionID) || strings.Contains(lines, `"records"`) {
				t.Fatal("managed context hid the unavailable original source", result)
			}
			if !reflect.DeepEqual(originalRequest, readTestFileBytes(t, filepath.Join(source.Directory, "native-request.json"))) {
				t.Fatal("source indexing rewrote the original request")
			}
		})
	}
}

func TestWorkerSourceMissingEvidencePreservesQualification(t *testing.T) {
	source, ref, events := claudeSourceFixture(t)
	wrongRequest := source
	wrongRequest.RequestDigest = "sha256:other"
	wrongExecution := source
	wrongExecution.Execution.ExecutionID = "other"
	withoutCalls := source
	withoutCalls.ToolCalls = false
	wrongParent := source
	other := ref
	other.Parent = "other"
	wrongParent.Reference.Payload, _ = json.Marshal(other)
	wrongProvider := source
	wrongProvider.Reference.Provider = host.Codex
	for _, test := range []struct {
		name    string
		source  workflow.WorkerSourceRef
		section string
	}{
		{"different request", wrongRequest, "inputs"},
		{"different execution", wrongExecution, "inputs"},
		{"native calls outside role", withoutCalls, "nativeCalls"},
		{"managed calls outside role", withoutCalls, "toolCalls"},
		{"different parent", wrongParent, "inputs"},
		{"different provider", wrongProvider, "inputs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := workerSourceRecords(test.source, test.section, 0, false); err == nil {
				t.Fatal("missing evidence relaxed original source qualification")
			}
		})
	}
	for _, body := range []string{"{\"type\":\n", `{"type":!}`, "{}\n"} {
		if err := os.WriteFile(ref.UsageTranscript, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := workerSourceRecords(source, "inputs", 0, false); err == nil {
			t.Fatal("complete invalid or insufficient native evidence became an unavailable index", body)
		}
	}
	if err := os.WriteFile(ref.UsageTranscript, []byte(strings.ReplaceAll(string(events), "claude-model", "other-model")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := workerSourceRecords(source, "inputs", 0, false); err == nil {
		t.Fatal("wrong native model became an unavailable index")
	}
}

func TestWorkerSourceInputReceiptsRequireTheirOriginalEvidence(t *testing.T) {
	source, ref, events := claudeSourceFixture(t)
	receipt := map[string]any{
		"request": map[string]any{"method": "workflow/worker", "params": map[string]any{"operation": "input", "execution": source.Execution}},
		"result":  map[string]any{"isError": false, "value": map[string]any{"content": map[string]any{"label": "  North dock  ", "note": "原说明\n保留"}}},
	}
	body, _ := json.Marshal(receipt)
	path := filepath.Join(source.Directory, worker.ToolCallsFile)
	if err := os.WriteFile(path, append(body, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if value, err := workerSourceRecords(source, "inputs", 0, false); err != nil || jsondoc.Object(value)["unavailable"] == nil || jsondoc.Object(value)["records"] != nil {
		t.Fatal("unproved native source exposed a managed input receipt", value, err)
	}
	if _, err := workerSourceRecords(source, "inputs", 1, false); err == nil {
		t.Fatal("managed receipt bypassed missing native proof")
	}
	if err := os.WriteFile(ref.UsageTranscript, events, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		index, err := workerSourceRecords(source, "inputs", 0, false)
		if err != nil || len(jsondoc.Object(index)["records"].([]any)) != 1 || jsondoc.Object(index)["unavailable"] != nil {
			t.Fatal("original source did not recover through the same read path", index, err)
		}
		value, err := workerSourceRecords(source, "inputs", 1, false)
		actual, _ := json.Marshal(value)
		if err != nil || !hostEvidenceEqual(json.RawMessage(actual), json.RawMessage(body)) {
			t.Fatal("source read changed its exact original input receipt", string(actual), err)
		}
	}
	if got := readTestFileBytes(t, path); string(got) != string(body)+"\n" {
		t.Fatal("source observation rewrote its original receipt")
	}
}
