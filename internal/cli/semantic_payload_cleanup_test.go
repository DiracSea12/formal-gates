package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestWorkflowTerminalCleanupRetiresProgramPayloads(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, status := range []string{"ABORTED"} {
		t.Run(status, func(t *testing.T) {
			fixture := t.TempDir()
			startAdmittedEngineRun(t, fixture)
			root, runID := fixture, "writer-exclusive"
			payloadKind, payloadPosition := "control", 0
			call := func(args ...string) []byte {
				t.Helper()
				var out, stderr bytes.Buffer
				args = append(append([]string{"workflow"}, args...), "--root", root)
				if code := runWithHostConfirmation(t, args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
					t.Fatalf("original CLI %v exit %d: %s", args, code, &stderr)
				}
				return out.Bytes()
			}
			{
				// 中断与处置都是用户专属控制；--conversation 表示用户已在对话中决定。
				position := preparedCandidate(t, string(call("next", "--request", "ABORT")))
				payloadPosition = position
				submit := func() workflow.Acceptance {
					t.Helper()
					body := call("submit", "--confirmation-candidate", strconv.Itoa(position), "--conversation", "--single-step", "--machine")
					var result struct {
						Acceptance workflow.Acceptance `json:"acceptance"`
					}
					if err := json.Unmarshal(body, &result); err != nil || result.Acceptance.Status != "ACCEPTED" || result.Acceptance.EventID == "" {
						t.Fatalf("single-step did not return an original acceptance: %s, %v", body, err)
					}
					return result.Acceptance
				}
				receipt := submit()
				before := snapshotEngineRunTree(t, root, runID)
				for range 2 {
					if replay := submit(); !reflect.DeepEqual(receipt, replay) {
						t.Fatal("repeated original confirmation changed its acceptance", receipt, replay)
					}
					if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, runID)) {
						t.Fatal("repeated original confirmation changed its accepted projection")
					}
				}
			}
			directory := filepath.Join(root, app.EngineNamespace, runID)
			payloads, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, runID, payloadKind))
			if err != nil || payloadPosition < 1 || payloadPosition > len(payloads) {
				t.Fatal("public CLI did not create its original owned payload", payloads, err)
			}
			original, err := os.ReadFile(payloads[payloadPosition-1])
			if err != nil || !json.Valid(original) || !bytes.Contains(original, []byte(`"runId"`)) {
				t.Fatal("program payload lost its original run content", err)
			}
			if payloadKind == "progress" {
				var progress app.Progress
				if err := json.Unmarshal(original, &progress); err != nil || progress.Root != root || progress.RunID != runID {
					t.Fatal("original progress belongs to another project or run", err, progress)
				}
			}
			unrelated := filepath.Join(root, "payloads", "user-data")
			mustWriteCLI(t, unrelated, "unrelated user bytes\r\n原文  ")
			call("drive")
			if _, err := os.Stat(filepath.Join(directory, "payloads")); !os.IsNotExist(err) {
				t.Fatal("terminal cleanup retained the program payload tree", err)
			}
			receiptPath := filepath.Join(directory, "cleanup.receipt.json")
			receipt, err := os.ReadFile(receiptPath)
			if err != nil || string(receipt) != "{\"entries\":[],\"residue\":false,\"status\":\"reconciled\"}\n" {
				t.Fatal("terminal receipt does not prove physical cleanup", string(receipt), err)
			}
			summaryPath := filepath.Join(directory, "terminal-summary.json")
			summary, err := os.ReadFile(summaryPath)
			if err != nil {
				t.Fatal(err)
			}
			var terminal app.TerminalSummary
			if err := json.Unmarshal(summary, &terminal); err != nil || terminal.RunID != runID || terminal.Status != status {
				t.Fatal("terminal content differs from original run", err)
			}
			for _, command := range []string{"show", "status", "next", "drive", "drive"} {
				call(command, "--run-id", runID)
			}
			for path, expected := range map[string][]byte{receiptPath: receipt, summaryPath: summary, unrelated: []byte("unrelated user bytes\r\n原文  ")} {
				actual, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(actual, expected) {
					t.Fatal("terminal replay changed receipt, summary or unrelated bytes", path, err)
				}
			}
			if _, err := os.Stat(filepath.Join(directory, "state.json")); !os.IsNotExist(err) {
				t.Fatal("terminal replay recreated active state", err)
			}
		})
	}
}
