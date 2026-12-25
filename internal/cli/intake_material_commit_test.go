package cli

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

func runPrecheckCLI(t *testing.T, root string, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	code, err := runWorkflowStart(append([]string{"--root", root, "--precheck"}, args...), IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
	if err == nil && code != 0 {
		t.Fatalf("precheck returned %d: %s", code, stderr.String())
	}
	return out.String(), err
}

func publishedMaterialPositions(t *testing.T, root string) map[string]int {
	t.Helper()
	out, err := runPrecheckCLI(t, root, "--materials")
	if err != nil {
		t.Fatal(err)
	}
	materials := repliedMaterials(t, string(out))
	positions := map[string]int{}
	for _, material := range materials {
		positions[material.Path] = material.Position
	}
	return positions
}

func headCommitFiles(t *testing.T, root string) (string, []string) {
	t.Helper()
	lines := strings.Split(cliGit(t, root, "show", "--name-only", "--format=%s", "HEAD"), "\n")
	files := slices.DeleteFunc(lines[1:], func(line string) bool { return strings.TrimSpace(line) == "" })
	slices.Sort(files)
	return lines[0], files
}

func TestPrecheckCommitsOnlySelectedMaterials(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "notes.txt"), "original notes\n")
	mustWriteCLI(t, filepath.Join(root, "other.md"), "original other\n")
	commitWorkflowInputs(t, root)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Commit the selected intake materials."))
	mustWriteCLI(t, filepath.Join(root, "solution.md"), "Separate solution.\n")
	mustWriteCLI(t, filepath.Join(root, "notes.txt"), "revised notes\n")
	mustWriteCLI(t, filepath.Join(root, "other.md"), "unrelated edit\n")
	mustWriteCLI(t, filepath.Join(root, "staged.md"), "unrelated staged file\n")
	cliGit(t, root, "add", "staged.md")
	positions := publishedMaterialPositions(t, root)
	if positions["requirements.md"] == 0 || positions["solution.md"] == 0 {
		t.Fatalf("published list lacks the new materials: %v", positions)
	}
	selection := []string{"--document", strconv.Itoa(positions["requirements.md"]), "--solution-document", strconv.Itoa(positions["solution.md"]), "--artifact-document", strconv.Itoa(positions["notes.txt"])}

	_, err := runPrecheckCLI(t, root, selection...)
	if err == nil || !strings.Contains(err.Error(), "unsubmitted") || !strings.Contains(err.Error(), "other.md") || !strings.Contains(err.Error(), "staged.md") {
		t.Fatalf("unrelated pending changes were not rejected: %v", err)
	}
	subject, files := headCommitFiles(t, root)
	if subject != "记录需求文档 requirements.md" || !slices.Equal(files, []string{"notes.txt", "requirements.md", "solution.md"}) {
		t.Fatalf("material commit = %q %v", subject, files)
	}
	status := cliGit(t, root, "status", "--porcelain", "--untracked-files=all")
	if !strings.Contains(status, "M other.md") || !strings.Contains(status, "A  staged.md") || strings.Contains(status, "requirements.md") {
		t.Fatalf("unrelated changes were absorbed or materials left pending: %q", status)
	}

	cliGit(t, root, "checkout", "--", "other.md")
	cliGit(t, root, "rm", "--cached", "-q", "staged.md")
	if err := os.Remove(filepath.Join(root, "staged.md")); err != nil {
		t.Fatal(err)
	}
	unchanged := cliGit(t, root, "rev-parse", "HEAD")
	if _, err := runPrecheckCLI(t, root, selection...); err != nil {
		t.Fatal(err)
	}
	if head := cliGit(t, root, "rev-parse", "HEAD"); head != unchanged {
		t.Fatal("unchanged committed materials produced another commit")
	}

	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Commit the revised intake materials."))
	if _, err := runPrecheckCLI(t, root, selection...); err != nil {
		t.Fatal(err)
	}
	if parent := cliGit(t, root, "rev-parse", "HEAD~1"); parent != unchanged {
		t.Fatal("revised material was not committed on the previous snapshot")
	}
	if _, files := headCommitFiles(t, root); !slices.Equal(files, []string{"requirements.md"}) {
		t.Fatalf("revision commit = %v", files)
	}
}

func TestMCPPrecheckPublishesTheCLIIntake(t *testing.T) {
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	mustWriteCLI(t, filepath.Join(root, "README.md"), "Project notes.\n")
	commitWorkflowInputs(t, root)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Publish the same intake through both entries."))
	precheckMCP := func(arguments map[string]any) string {
		t.Helper()
		arguments["root"] = root
		result, err := callConfirmationTool("precheck_intake", mustJSON(t, arguments), IO{Application: testDependencies(), Services: testExecutionServices(), Context: t.Context()}, nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return result.(harness.MCPToolResult).Text
	}

	viaMCP, mcpIntake := repliedIntake(t, root, precheckMCP(map[string]any{"clarificationComplete": true}))
	if viaMCP.IntakeCandidate.ClarificationDigest == "" || viaMCP.IntakeCandidate.RequirementSource != "requirements.md" {
		t.Fatalf("MCP precheck did not publish a completed intake: %+v", viaMCP)
	}
	if status := cliGit(t, root, "status", "--porcelain", "--", "requirements.md"); status != "" {
		t.Fatalf("MCP precheck left the requirement uncommitted: %q", status)
	}
	cliPreview, err := runPrecheckCLI(t, root, "--clarification-complete", "--document", strconv.Itoa(publishedMaterialPositions(t, root)["requirements.md"]))
	if err != nil {
		t.Fatal(err)
	}
	viaCLI, cliIntake := repliedIntake(t, root, cliPreview)
	if cliIntake != mcpIntake || viaCLI.IntakeCandidate.IntakeID != viaMCP.IntakeCandidate.IntakeID || viaCLI.IntakeCandidate.Digest != viaMCP.IntakeCandidate.Digest {
		t.Fatalf("CLI precheck published intake %d/%s, MCP %d/%s", cliIntake, viaCLI.IntakeCandidate.IntakeID, mcpIntake, viaMCP.IntakeCandidate.IntakeID)
	}

	mustWriteCLI(t, filepath.Join(root, "other.md"), cliStructuredRequirement("Offer the same choice through both entries."))
	listed := precheckMCP(map[string]any{})
	cliList, err := runPrecheckCLI(t, root)
	if err != nil || listed != strings.TrimSpace(cliList) || len(repliedMaterials(t, listed)) != 2 {
		t.Fatalf("MCP list %q differs from CLI list %q: %v", listed, cliList, err)
	}
}

func TestMCPPrecheckOpensControllerPanelForIntakeSelection(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	setIntakePanelPreference(t, root, true)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Select the configuration while the initial panel is open."))
	commitWorkflowInputs(t, root)
	position := publishedMaterialPositions(t, root)["requirements.md"]
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	service, err := panel.PrepareService(ctx, home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- service.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-served
		service.Release()
	})
	base := http.DefaultClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	peer := &intakePanelTransport{base: base, server: service.Server, output: &lockedTestBuffer{}, waiting: make(chan struct{}, 1)}
	http.DefaultClient.Transport = peer
	t.Cleanup(func() {
		http.DefaultClient.Transport = base
	})
	controller, err := newPanelController("")
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()

	arguments := mustJSON(t, map[string]any{"root": root, "document": position, "clarificationComplete": true})
	result, err := callConfirmationTool("precheck_intake", arguments, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, panelCtl: controller, nativeTool: "precheck_intake"}, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	text := result.(harness.MCPToolResult).Text
	preview, intake := repliedIntake(t, root, text)
	if intake != 1 || preview.IntakeCandidate.ClarificationDigest == "" {
		t.Fatalf("MCP precheck result: %+v", preview)
	}
	if peer.opens.Load() != 1 || !strings.Contains(text, openPanelNotice+"\n用 select_intake 等用户选择并启动，不填 configuration，intake = 1。") {
		t.Fatal("MCP precheck did not open its initial panel or say where to select", peer.opens.Load())
	}
	if open, ended, err := panelTestWindowStatus(ctx, service.Instance, peer.window.ID); err != nil || !open || ended != nil {
		t.Fatalf("initial window did not stay open after the call returned: %v %+v %v", open, ended, err)
	}
	selection := mustJSON(t, map[string]any{"root": root, "intake": intake})
	clicked := make(chan error, 1)
	go func() {
		<-peer.waiting
		clicked <- selectPanelTestWindow(ctx, service.Instance, root, home, peer.window.ID, settings.DefaultConfigurationName)
	}()
	_, err = callConfirmationTool("select_intake", selection, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, panelCtl: controller, nativeTool: "select_intake"}, func(any) error {
		t.Error("selection opened a form beside its open panel")
		return nil
	}, "", "")
	// The project has no installation to start a run with.
	assertKeptSelection(t, err, "UNREGISTERED_INSTALL", settings.DefaultConfigurationName)
	if err := <-clicked; err != nil {
		t.Fatal(err)
	}
	if _, ended, err := panel.WaitWindowOn(ctx, service.Instance, peer.window.ID); err != nil || ended == nil {
		t.Fatal("intake selection did not resolve the initial window", ended, err)
	}
	if peer.opens.Load() != 1 {
		t.Fatal("intake selection reopened a panel")
	}
}
