package facade

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/host"
)

// Worker observation must retain the original turn and the order of native
// identity, task delivery and selected-model checks across repeated reads.
func TestHostWorkerObservationPreservesTaskProofAndErrorOrder(t *testing.T) {
	requireEndToEnd(t)
	const parent = "11111111-1111-4111-8111-111111111111"
	const child = "22222222-2222-4222-8222-222222222222"
	const other = "33333333-3333-4333-8333-333333333333"
	const turn = "original-turn"
	f, root, material := hostWorkerFacade(t, parent)
	request, _, _, _, err := f.WorkerExecutionRequest(material, "")
	if err != nil {
		t.Fatal(err)
	}
	value, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	path := writeHostWorkerRollout(t, t.TempDir(), child, parent, turn, "worker-model", "high")
	base, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	prompt := HostWorkerDispatchPrompt(material, "")
	ref := host.Invocation{Transcript: path, Session: child, Parent: parent, Turn: turn, InputDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(prompt)))}
	statePath := filepath.Join(root, EngineNamespace, f.runID, "state.json")
	state, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, selectedTurn, observedSession, task, secondTask, secondID, model, want string
		missingSession, missingTurn, pending, retainsTurn                            bool
	}{
		{name: "original", task: prompt, retainsTurn: true},
		{name: "missing task", pending: true, retainsTurn: true},
		{name: "different task", task: prompt + " changed", pending: true, retainsTurn: true},
		{name: "different turn", selectedTurn: "missing-turn", want: "original Codex worker turn missing-turn is unavailable"},
		{name: "empty session", missingSession: true, pending: true},
		{name: "empty turn", missingTurn: true, pending: true},
		{name: "different entity before missing turn", selectedTurn: "missing-turn", observedSession: other, want: fmt.Sprintf("Codex rollout entity %q does not match thread %q", other, child)},
		{name: "duplicate delivery", task: prompt, secondTask: prompt, secondID: "another-input", want: "Codex native turn has multiple deliveries of the reserved task", retainsTurn: true},
		{name: "changed delivery identity", task: prompt, secondTask: prompt + " changed", secondID: "original-input", want: "Codex native message identity changes its original contents", retainsTurn: true},
		{name: "missing task before model", model: "another-model", pending: true, retainsTurn: true},
		{name: "different model", task: prompt, model: "another-model", want: "host worker native model/effort differs or is unavailable: observed another-model/high, issued worker-model/high", retainsTurn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := base
			if tc.observedSession != "" {
				body = bytes.ReplaceAll(body, []byte(child), []byte(tc.observedSession))
			}
			if tc.model != "" {
				body = bytes.ReplaceAll(body, []byte("worker-model"), []byte(tc.model))
			}
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
			if tc.task != "" {
				appendHostWorkerTask(t, path, turn, "/root/original-worker", tc.task, "original-input")
			}
			if tc.secondTask != "" {
				appendHostWorkerTask(t, path, turn, "/root/original-worker", tc.secondTask, tc.secondID)
			}
			candidate := ref
			if tc.missingSession {
				candidate.Session = ""
			}
			if tc.selectedTurn != "" {
				candidate.Turn = tc.selectedTurn
			}
			if tc.missingTurn {
				candidate.Turn = ""
			}
			request["host"] = candidate
			for range 2 {
				observed, actual, err := f.verifyHostWorker(request, value)
				message := ""
				if err != nil {
					message = err.Error()
				}
				if tc.pending {
					if !errors.Is(err, host.ErrInvocationPending) {
						t.Fatalf("want pending, got %v", err)
					}
				} else if message != tc.want {
					t.Fatalf("error order changed: got %q, want %q", message, tc.want)
				}
				if observed != candidate || tc.retainsTurn && (actual.ID != turn || actual.Effort != "high" || actual.Usage.OutputTokens != 3) || !tc.retainsTurn && actual.ID != "" {
					t.Fatalf("original reference/turn facts changed: %+v %+v", observed, actual)
				}
			}
		})
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(state, after) {
		t.Fatal("native observation wrote workflow state", err)
	}
}
