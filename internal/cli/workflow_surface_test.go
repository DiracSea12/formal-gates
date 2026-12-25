package cli

import (
	"bytes"
	"formal-gates/internal/app"
	"formal-gates/internal/requirement"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var retiredWorkflowCommands = []string{"resume", "abort", "reset", "requirement", "review-delta-preview", "requirement-impact-preview", "authorize-retry", "route-candidates", "slicing", "settle-findings", "route", "route-add", "qa-worktree", "prepare-gate", "prepare-action", "claim-dispatch", "record-action", "record-gate", "qa-design", "qa-review", "qa-execution", "qa-execution-scope", "qa-thaw", "qa-suggestion", "prepare-candidate", "prepare-review-wave", "adjudicate-wave", "resolve-wave-target", "snapshot", "cleanup", "candidate", "carry", "authorize-repair", "repair-preview", "complete-p2-repair", "seal"}

func TestWorkflowPublicSurface(t *testing.T) {
	actual := []string{}
	for entry := range workflowSubcommands {
		actual = append(actual, entry)
	}
	slices.Sort(actual)
	expected := []string{"diagnose", "drive", "events", "execution-options", "guard-preview", "handoff", "message", "next", "progress", "repair", "replan", "select", "serve", "show", "start", "status", "submit", "worker"}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("public workflow entries=%v want=%v", actual, expected)
	}
	for _, entry := range retiredWorkflowCommands {
		var out, err bytes.Buffer
		code := Run("formal-gates", []string{"workflow", entry, "--root", t.TempDir()}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &err})
		if code == 0 || !strings.Contains(err.String(), "unknown workflow subcommand: "+entry) {
			t.Fatalf("removed entry %s is still reachable: %d %s %s", entry, code, out.String(), err.String())
		}
	}
}

func TestWorkflowPrecheckSavesOriginalPayloadAndShowsExactConfirmationContent(t *testing.T) {
	root := t.TempDir()
	body := cliStructuredRequirement("Implement the documented command behavior.") + "\n## 方案\n\nImplement only the confirmed behavior and verify its public entry.\n"
	path := filepath.Join(root, "requirements.md")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	projection, err := requirement.ParseRequirementProjection("requirements.md", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	commitWorkflowInputs(t, root)
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "start", "--precheck", "--root", root, "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	report, _ := repliedIntake(t, root, out.String())
	if report.Content != projection.Content || report.Revision != projection.ContentDigest || report.RequirementDocument == nil || !reflect.DeepEqual(*report.RequirementDocument, projection) {
		t.Fatal("precheck changed the full content, revision or typed projection")
	}
	if len(report.Materials) != 1 || report.Materials[0].Content != report.Content || report.Materials[0].Revision != report.Revision || report.IntakeCandidate.RequirementRevision != report.Revision || report.IntakeCandidate.SolutionRevision != report.Revision || report.IntakeCandidate.Digest == "" {
		t.Fatal("precheck did not prepare its exact single-file intake candidate")
	}
	assertIntakePayloadWithoutRun(t, root, report.IntakeCandidate, out.Bytes(), nil)
	after, err := os.ReadFile(path)
	if err != nil || string(after) != body {
		t.Fatal("precheck changed the source bytes")
	}
}

func TestWorkflowPrecheckAssignsMissingIdentitiesWithoutChangingMaterial(t *testing.T) {
	root := t.TempDir()
	body := strings.ReplaceAll(strings.ReplaceAll(cliStructuredRequirement("Implement the documented behavior."), "REQ-001：", ""), "AC-001：", "")
	path := filepath.Join(root, "requirements.md")
	mustWriteCLI(t, path, body)
	commitWorkflowInputs(t, root)
	var out, stderr bytes.Buffer
	code := Run("formal-gates", []string{"workflow", "start", "--precheck", "--root", root, "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
	if code != 0 {
		t.Fatal(stderr.String())
	}
	preview, _ := repliedIntake(t, root, out.String())
	document := preview.RequirementDocument
	if document == nil || len(document.Requirements) != 1 || document.Requirements[0].ID != "REQ-001" || len(document.Requirements[0].AcceptanceConditions) != 1 || document.Requirements[0].AcceptanceConditions[0].ID != "AC-001" {
		t.Fatalf("precheck did not assign the semantic source identities: %+v", document)
	}
	if preview.Content != body || document.Content != body || preview.Revision != document.ContentDigest || preview.IntakeCandidate.RequirementRevision != preview.Revision {
		t.Fatal("assigned identities changed the original confirmation content/binding")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != body {
		t.Fatal("precheck rewrote the source material", err)
	}
	assertIntakePayloadWithoutRun(t, root, preview.IntakeCandidate, out.Bytes(), nil)
}

func TestWorkflowPrecheckMaterialSelectionDoesNotConfirmOrStart(t *testing.T) {
	root := t.TempDir()
	for path, content := range map[string]string{"request.md": cliStructuredRequirement("Actual request"), "design.md": "# Actual solution\n", "reference.md": "# Selected reference\n"} {
		mustWriteCLI(t, filepath.Join(root, path), content)
	}
	commitWorkflowInputs(t, root)
	var out, stderr bytes.Buffer
	args := []string{"workflow", "start", "--precheck", "--root", root, "--requirement", "request.md", "--solution", "design.md", "--artifact", "reference.md"}
	if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	preview, _ := repliedIntake(t, root, out.String())
	if len(preview.Materials) != 3 || preview.RequirementDocument == nil || preview.IntakeCandidate.RequirementSource != "request.md" || preview.IntakeCandidate.SolutionRevision != preview.Materials[0].Revision {
		t.Fatal("precheck lost explicit material selection")
	}
	assertIntakePayloadWithoutRun(t, root, preview.IntakeCandidate, out.Bytes(), nil)
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "start", "--root", t.TempDir(), "--run-id", "unconfirmed", "--intake", "1"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), "select an original displayed payload") {
		t.Fatalf("preview substituted for explicit confirmation receipt: %s", stderr.String())
	}
}

func TestWorkflowUnsupportedStateIsDiagnosticOnly(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".gates", "tmp", "unsupported", "state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"runId":"unsupported","status":"ACTIVE","actions":{}}`)
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"show", "status", "next", "drive", "submit"} {
		var out, stderr bytes.Buffer
		code := Run("formal-gates", []string{"workflow", entry, "--root", root, "--run-id", "unsupported"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
		if code == 0 || !strings.Contains(stderr.String(), "UNSUPPORTED_RUN_VERSION") {
			t.Fatalf("%s accepted unsupported state: %d %s", entry, code, stderr.String())
		}
	}
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "diagnose", "--root", root, "--run-id", "unsupported"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	if text := out.String(); !strings.Contains(text, "状态文件："+path+"\n") || !strings.Contains(text, "历史记录，当前程序不读写它") {
		t.Fatal("old state is not told apart", text)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(body, after) {
		t.Fatal("diagnostic or unsupported entry rewrote old state")
	}
}

func TestWorkflowPrecheckSavesExactCandidateWithoutStartingRun(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	body := cliStructuredRequirement("Implement only the documented command behavior.")
	mustWriteCLI(t, filepath.Join(root, "request.md"), body)
	saved := filepath.Join(root, "confirmation.json")
	commitWorkflowInputs(t, root)
	var out, stderr bytes.Buffer
	code := Run("formal-gates", []string{"workflow", "start", "--precheck", "--root", root, "--requirement", "request.md", "--save-candidate", saved}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
	if code != 0 {
		t.Fatal(stderr.String())
	}
	if preview := readIntake(t, root, saved); preview.Content != body || preview.IntakeCandidate.RequirementSource != "request.md" || !strings.Contains(out.String(), "需求：request.md") {
		t.Fatal("the saved candidate is not the checked requirement", preview.IntakeCandidate, out.String())
	}
	// An incomplete exact-save preview creates no workflow or admission evidence.
	for _, path := range []string{filepath.Join(root, ".gates"), filepath.Join(home, ".formal-gates", "registry.json"), filepath.Join(home, ".formal-gates", "registry.json.admission.json")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("saving an intake candidate started a run or wrote admission", path, err)
		}
	}
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "", "intake"))
	if err != nil || len(paths) != 0 {
		t.Fatal("unclarified exact preview published a numbered intake", paths, err)
	}
}
