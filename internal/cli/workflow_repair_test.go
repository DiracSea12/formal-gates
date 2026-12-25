package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestRepairCommandPublishesOriginalIntakeWithoutStartingWorkers(t *testing.T) {
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	dir := filepath.Join(root, app.EngineNamespace, "run-original")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"request.json": `{"runId":"run-original"}`, "state.json": `{}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	source := filepath.Join(root, "findings.md")
	if err := os.WriteFile(source, []byte("8. Original scope\n   Owner: 全自动派发、门审、安装和恢复。\n9. Excluded\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if code, err := runWorkflowRepair([]string{"--root", root, "--run-id", "run-original", "--source", source + "#8"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output}); err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	preview, _ := repliedIntake(t, root, output.String())
	if !strings.Contains(preview.Content, "Owner: 全自动派发、门审、安装和恢复。") || strings.Contains(preview.Content, "9. Excluded") {
		t.Fatal(preview.Content)
	}
	if preview.IntakeCandidate.IntakeID == "" {
		t.Fatal("no original intake identity")
	}
	entries, err := os.ReadDir(filepath.Join(root, app.EngineNamespace))
	if err != nil || len(entries) != 1 {
		t.Fatal("preparation started repair execution", err)
	}
	for _, source := range []string{"findings.md", "findings.md#bad", "findings.md#-1"} {
		if _, err := runWorkflowRepair([]string{"--root", root, "--run-id", "run-original", "--source", source}, IO{Application: testDependencies(), Services: testExecutionServices()}); err == nil {
			t.Fatal(source)
		}
	}
}

// Selecting the configuration for a repair starts it, and the program goes on
// to its first review in the same call.
func TestSelectionStartsAndContinuesARepair(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	target := installConfirmationHost(t, root, host.Codex)
	configureStartHomes(t, root, t.TempDir(), "")
	original := hostPermissionProject(t, root)
	setIntakePanelPreference(t, root, false)
	streams := testIO()
	streams.nativeTool = "select_intake"
	streams.nativeCall, _ = projectConfirmationFixture(t, root)
	start := func(position int) string {
		t.Helper()
		value, err := callConfirmationTool("select_intake", mustJSON(t, map[string]any{"root": root, "intake": position}), streams, noStartConfirmation(t), root, target)
		if err != nil {
			t.Fatal(err)
		}
		return value.(harness.MCPToolResult).Text
	}
	blocked := repliedRun(t, start(original))
	mustWriteCLI(t, filepath.Join(root, "findings.md"), "1. The blocked run needs this repair.\n")
	commitWorkflowInputs(t, root)
	var output bytes.Buffer
	repair := testIO()
	repair.Stdout = &output
	if _, err := runWorkflowRepair([]string{"--root", root, "--run-id", blocked, "--source", filepath.Join(root, "findings.md") + "#1"}, repair); err != nil {
		t.Fatal(err)
	}
	intake, position := repliedIntake(t, root, output.String())
	chooseCLIIntake(t, root, &intake.IntakeCandidate, settings.DefaultConfigurationName)
	reply := start(position)
	runs, _, err := app.RunIDs(root, false)
	if err != nil || len(runs) != 2 || !strings.Contains(reply, "用户选定配置「"+settings.DefaultConfigurationName+"」") {
		t.Fatal("the selection did not start the repair", runs, reply, err)
	}
	for _, id := range runs {
		if id == blocked {
			continue
		}
		f, err := testDependencies().Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if run := currentRun(t, f); len(run.WorkerMaterials) == 0 {
			t.Fatal("the repair stopped before issuing its first work", run.Status, reply)
		}
		if err := app.RetireRepairWorkspace(root, id); err != nil {
			t.Fatal(err)
		}
	}
}
