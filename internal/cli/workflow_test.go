package cli

import (
	"bytes"

	"os"
	"os/exec"
	"path/filepath"

	"strings"
	"testing"

	"formal-gates/internal/prompts"
)

func TestCLIWorkflowCandidateRejectsSubmitAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "candidate.json")
	var stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "candidate", "submit", "--path", path}, IO{Application: testDependencies(), Services: testExecutionServices(), Stderr: &stderr}); code == 0 {
		t.Fatalf("workflow candidate submit unexpectedly succeeded: stderr=%q", stderr.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected submit alias created candidate state: %v", err)
	}
}

func TestCLISubcommandHelpPrintsUsage(t *testing.T) {
	// 二层 --help 粒度统一：每个组的 --help 打印该组自己的 usage，而非顶层清单。
	for _, group := range []string{"workflow", "lifecycle", "canary", "hook"} {
		for _, flag := range []string{"-h", "--help", "help"} {
			var stdout, stderr bytes.Buffer
			code := Run("formal-gates", []string{group, flag}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr})
			if code != 0 {
				t.Fatalf("%s %s code=%d err=%s", group, flag, code, stderr.String())
			}
			want := map[string]string{
				"workflow":  "Usage: formal-gates workflow <subcommand>",
				"lifecycle": "Usage: formal-gates lifecycle <subcommand>",
				"canary":    "Usage: formal-gates canary <subcommand>",
				"hook":      "Usage: formal-gates hook decide",
			}[group]
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("%s %s omitted group usage (%s): %s", group, flag, want, stdout.String())
			}
		}
	}
}

func runCLI(t *testing.T, args ...string) string {
	t.Helper()
	clearHostEnv(t)
	var stdout, stderr bytes.Buffer
	if code := runWithHostConfirmation(t, args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("%s failed: %s", strings.Join(args, " "), stderr.String())
	}
	return stdout.String()
}

func cliWorkflowFixture(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	cliGit(t, root, "init")
	cliGit(t, root, "config", "user.email", "tests@example.invalid")
	cliGit(t, root, "config", "user.name", "Formal Gates CLI Tests")
	cliGit(t, root, "commit", "--allow-empty", "-m", "base")
	pkg := t.TempDir()
	mustWriteCLI(t, filepath.Join(pkg, "prompts", "reviewer-base.md"), "shared contract\n")
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range catalog.Actions {
		mustWriteCLI(t, filepath.Join(pkg, "prompts", "actions", action.ID+".md"), action.Content)
	}
	mustWriteCLI(t, filepath.Join(pkg, "gates", "quality.md"), "quality checks\n")
	return root, pkg
}

func cliStructuredRequirement(requirement string) string {
	return "## 需求点\n\n### REQ-001：Test requirement\n\n#### 要求\n\n" + requirement + "\n\n#### 验收条件\n\n- AC-001：The test requirement is satisfied.\n\n#### 来源\n\nTest fixture.\n"
}

func environmentWithOverrides(environment []string, overrides map[string]string) []string {
	result := make([]string, 0, len(environment)+len(overrides))
	for _, item := range environment {
		key := strings.SplitN(item, "=", 2)[0]
		if _, overridden := overrides[key]; !overridden {
			result = append(result, item)
		}
	}
	for key, value := range overrides {
		if strings.TrimSpace(value) != "" {
			result = append(result, key+"="+value)
		}
	}
	return result
}

func cliGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}
