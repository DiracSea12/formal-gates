package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/validate/canary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"
)

func TestRunHookPrecheckMatchesStartCLI(t *testing.T) {
	root := t.TempDir()
	cliGit(t, root, "init", "-q")
	for _, flags := range [][]string{{"-precheck"}, {"--precheck=true"}, {"--precheck=false", "-precheck=1"}} {
		argv := append([]string{"workflow", "start"}, flags...)
		argv = append(argv, "--materials", "--root", root, "--run-id", "owner")
		payload, err := json.Marshal(map[string]any{"session_id": "preview-owner", "command": "formal-gates " + strings.Join(argv, " ")})
		if err != nil {
			t.Fatal(err)
		}
		var hookOut, hookErr, out, errOut bytes.Buffer
		if code := Run("formal-gates", []string{"hook", "decide", "--provider", "codex"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: bytes.NewReader(payload), Stdout: &hookOut, Stderr: &hookErr}); code != 0 {
			t.Fatalf("precheck hook failed: %s", hookErr.String())
		}
		if code := Run("formal-gates", argv, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errOut}); code != 0 || !strings.Contains(out.String(), "项目里没有可以选择的材料。") {
			t.Fatalf("precheck CLI failed: argv=%q code=%d stdout=%q stderr=%q", argv, code, out.String(), errOut.String())
		}
		if _, err := os.Stat(filepath.Join(root, ".gates", "tmp", "intake-materials")); err != nil {
			t.Fatalf("material listing did not save the published list: %v", err)
		}
		saved, err := filepath.Glob(filepath.Join(root, ".gates", "*", "*"))
		if err != nil || len(saved) != 1 || filepath.Base(saved[0]) != "intake-materials" {
			t.Fatalf("material listing wrote project state beyond its published list: %v %v", saved, err)
		}
	}
}

func TestRunHookUsesCodexJSONDecisionProtocol(t *testing.T) {
	payload := currentDeniedHookPayload(t)

	var codexOut, codexErr bytes.Buffer
	codexCode := Run("formal-gates", []string{"hook", "decide", "--provider", "codex"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(payload),
		Stdout: &codexOut,
		Stderr: &codexErr,
	})
	if codexCode != 0 {
		t.Fatalf("Codex denied hook should exit 0, code=%d stdout=%q stderr=%q", codexCode, codexOut.String(), codexErr.String())
	}
	if !strings.Contains(codexOut.String(), `"decision":"block"`) {
		t.Fatalf("Codex hook did not emit top-level decision:block: %q", codexOut.String())
	}
	if strings.Contains(codexOut.String(), `"hookSpecificOutput"`) || strings.Contains(codexOut.String(), `"permissionDecision"`) {
		t.Fatalf("Codex hook emitted the nested permission protocol: %q", codexOut.String())
	}

	var genericOut, genericErr bytes.Buffer
	genericCode := Run("formal-gates", []string{"hook", "decide"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(payload),
		Stdout: &genericOut,
		Stderr: &genericErr,
	})
	if genericCode != 2 {
		t.Fatalf("generic denied hook should keep exit code 2, code=%d stdout=%q stderr=%q", genericCode, genericOut.String(), genericErr.String())
	}
}

func TestRunHookUsesZCodeNestedDecisionProtocol(t *testing.T) {
	payload := currentDeniedHookPayload(t)
	var out, errOut bytes.Buffer
	code := Run("formal-gates", []string{"hook", "decide", "--provider", "zcode"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(payload),
		Stdout: &out,
		Stderr: &errOut,
	})
	if code != 2 {
		t.Fatalf("ZCode denied hook should use documented exit-2 block shortcut, code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
	for _, expected := range []string{`"hookSpecificOutput"`, `"hookEventName":"PreToolUse"`, `"permissionDecision":"deny"`} {
		if !strings.Contains(out.String(), expected) {
			t.Fatalf("ZCode hook response missing %s: %q", expected, out.String())
		}
	}
}

func currentDeniedHookPayload(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	runID := "hook-protocol"
	transcript, session := "", "owner"
	view, err := workflow.NewPlanningState(definition.DefinitionVersion(definition.WorkflowDefinitionVersion), workflow.PhaseDevelopmentParallel)
	if err != nil {
		t.Fatal(err)
	}
	state := workflow.NewState(*view)
	state.RunID = runID
	state.OwnerTranscript = transcript
	state.OwnerSession = session
	state.RequirementRevisions = []workflow.ConfirmedRevision{{Revision: "r1"}}
	state.IntakeConfirmationReceipt = &workflow.IntakeConfirmationReceipt{RequirementRevision: "r1", Artifacts: []workflow.IntakeArtifact{{Path: "requirements.md", Revision: "r1"}, {Path: "design.md", Revision: "r1"}}}
	state.DispatchBindings["development"] = workflow.WorkBinding{RequirementRevision: "r1", PlanRequest: "confirmed-plan", BatchID: "owned-work"}
	store, err := persistence.NewStore(filepath.Join(root, ".gates", "engine", runID), persistence.Config{PackageDigest: "sha256:hook-fixture", DefinitionSource: "definitions/workflow.json", InstalledTargetIdentity: "hook-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(persistence.Transaction{ExpectedFingerprint: "fixture", CollectFingerprint: func() (string, error) {
		return "fixture", nil
	}, Content: state}); err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(map[string]any{"cwd": root, "session_id": session, "tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(root, "app.go")}})
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}

func TestRunHookRecordsOriginalPayloadAndEmittedDecision(t *testing.T) {
	for _, provider := range []string{"codex", "zcode", ""} {
		t.Run(provider, func(t *testing.T) {
			payload := " " + currentDeniedHookPayload(t) + "\n"
			dir := t.TempDir()
			var out, errOut bytes.Buffer
			code := Run("formal-gates", []string{"hook", "decide", "--provider", provider, "--record-dir", dir}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(payload), Stdout: &out, Stderr: &errOut})
			paths, err := filepath.Glob(filepath.Join(dir, "*.decision.json"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("one decision receipt required: %v %v stderr=%s", paths, err, errOut.String())
			}
			data, err := os.ReadFile(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			var record canary.HookDecisionRecord
			if err := json.Unmarshal(data, &record); err != nil {
				t.Fatal(err)
			}
			if record.Provider != provider || record.Decision.PermissionDecision != "deny" || record.Response != out.String() || record.ExitCode != code {
				t.Fatalf("record must match emitted protocol: %+v stdout=%q exit=%d", record, out.String(), code)
			}
			raw, err := os.ReadFile(record.PayloadPath)
			if err != nil || string(raw) != payload {
				t.Fatalf("raw input bytes changed: %q %v", raw, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 2 {
				t.Fatalf("one raw/decision pair required: %v %v", entries, err)
			}
		})
	}
}

func TestRunHookRecordingPreservesAllowedInput(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	payload := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"exec","tool_input":{"command":%q},"transcript_path":"/owner.jsonl","session_id":"owner"}`, "formal-gates workflow show --root "+fmt.Sprintf("%q", root)) + "\n"
	var out, errOut bytes.Buffer
	code := Run("formal-gates", []string{"hook", "decide", "--provider", "codex", "--record-dir", dir}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(payload), Stdout: &out, Stderr: &errOut})
	if code != 0 || out.Len() != 0 {
		t.Fatalf("allow protocol changed: %d %q %s", code, out.String(), errOut.String())
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.decision.json"))
	if len(paths) != 1 {
		t.Fatalf("one actual decision required: %v", paths)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var record canary.HookDecisionRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.Decision.PermissionDecision != "allow" || record.Response != "" || record.ExitCode != 0 {
		t.Fatalf("allow receipt: %+v", record)
	}
	raw, err := os.ReadFile(record.PayloadPath)
	if err != nil || string(raw) != payload {
		t.Fatalf("raw input changed: %q %v", raw, err)
	}
}
