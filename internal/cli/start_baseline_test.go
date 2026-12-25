package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/settings"
)

func TestWorkflowPrecheckRejectsUncommittedBaselineFiles(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("All delivery files belong to the declared baseline."))
	commitWorkflowInputs(t, root)
	name := "uncommitted delivery.txt"
	mustWriteCLI(t, filepath.Join(root, name), "delivery content\n")
	var stdout, stderr bytes.Buffer
	code, err := runWorkflowStart([]string{"--root", root, "--precheck", "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr})
	if code == 0 || err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "unsubmitted") {
		t.Fatalf("precheck = %d, %v, %s%s", code, err, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(root, ".gates", "engine")); !os.IsNotExist(err) {
		t.Fatalf("precheck created an engine run: %v", err)
	}
}

func TestWorkflowPrecheckRejectsInvalidPackageAdmission(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Use the requested installed package."))
	commitWorkflowInputs(t, root)
	var stdout bytes.Buffer
	code, err := runWorkflowStart([]string{"--root", root, "--precheck", "--requirement", "requirements.md", "--package-root", t.TempDir()}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout})
	if code == 0 || err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") || stdout.Len() != 0 {
		t.Fatalf("precheck = %d, %v, %s", code, err, stdout.String())
	}
	paths, err := filepath.Glob(filepath.Join(root, ".gates", "tmp", "intake", "*"))
	if err != nil || len(paths) != 0 {
		t.Fatalf("failed admission published an intake: %v, %v", paths, err)
	}
}

// commitWorkflowInputs records project inputs while runtime files remain untracked.
func commitWorkflowInputs(t *testing.T, root string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "fixture@example.invalid"}, {"config", "user.name", "Fixture"}} {
		cliGit(t, root, args...)
	}
	files := cliGit(t, root, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	args := []string{"add", "--all", "--"}
	for _, path := range strings.Split(files, "\x00") {
		if path != "" && !settings.RuntimePath(path) {
			args = append(args, path)
		}
	}
	if len(args) > 3 {
		cliGit(t, root, args...)
	}
	cliGit(t, root, "commit", "--allow-empty", "-qm", "Confirmed inputs")
}
