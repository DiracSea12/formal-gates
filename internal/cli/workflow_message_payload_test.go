package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
)

func TestWorkflowMessageExplicitReferencePreservesOriginalTextPayloadMode(t *testing.T) {
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(run.WorkerMaterials))
	for id := range run.WorkerMaterials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		t.Fatal("original run has no issued worker")
	}
	material := run.WorkerMaterials[ids[0]]
	var request facade.StartRequest
	if err := readJSONFileInto(filepath.Join(root, facade.EngineNamespace, run.RunID, "request.json"), &request); err != nil {
		t.Fatal(err)
	}
	started, err := protocol.NewSpawnReceiptEvent("original-message-worker", material.ActionID, request.Provider, "original-native-session", protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Submit(started); err != nil {
		t.Fatal(err)
	}
	text := "原保存字节\r\n保留末行和空格  "
	var output, diagnostics bytes.Buffer
	arguments := []string{"workflow", "message", "--root", root, "--run-id", run.RunID, "--worker", "1"}
	if code := Run("formal-gates", append(arguments, "--prepare-text"), IO{Stdin: strings.NewReader(text), Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatal(diagnostics.String())
	}
	directory, err := workerTextDirectory(f, root, run.RunID, 1)
	if err != nil || directory != f.WorkerTextDirectory(material.ActionID, material.AttemptID) {
		t.Fatal("CLI and managed reader do not share the original archive owner", err)
	}
	output.Reset()
	if code := Run("formal-gates", append(arguments, "--reference-text-payload", "1"), IO{Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatal(diagnostics.String())
	}
	var reference protocol.TaskMessage
	if err := json.Unmarshal(output.Bytes(), &reference); err != nil || reference.Text == text || strings.Contains(reference.Text, text) || reference.ActionID != material.ActionID || reference.AttemptID != material.AttemptID || reference.Status != "PENDING" || !strings.Contains(reference.Text, "action=payload") {
		t.Fatal("explicit reference lost source identity or claimed delivery", reference, err)
	}
	output.Reset()
	if code := Run("formal-gates", append(arguments, "--text-payload", "1"), IO{Stdout: &output, Stderr: &diagnostics}); code != 0 {
		t.Fatal(diagnostics.String())
	}
	var inline protocol.TaskMessage
	if err := json.Unmarshal(output.Bytes(), &inline); err != nil || inline.Text != text || inline.ActionID != material.ActionID || inline.AttemptID != material.AttemptID {
		t.Fatal("original --text-payload no longer sends complete original bytes", inline, err)
	}
	statePath := filepath.Join(root, facade.EngineNamespace, run.RunID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]string{{"--reference-text-payload", "0"}, {"--reference-text-payload", "2"}, {"--reference-text-payload", "1", "--text-payload", "1"}, {"--reference-text-payload", "1", "--text", "inline"}} {
		output.Reset()
		if code := Run("formal-gates", append(arguments, invalid...), IO{Stdout: &output, Stderr: &diagnostics}); code == 0 {
			t.Fatal("invalid explicit archive selection was accepted", invalid)
		}
		after, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("invalid explicit archive selection changed original state", invalid, err)
		}
	}
}
