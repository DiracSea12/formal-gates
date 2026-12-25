package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"formal-gates/internal/atomicfile"
)

func writeInstallSource(t *testing.T, skillText string) string {
	t.Helper()
	payload, err := installPackageOwnerBinary()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	source := t.TempDir()
	mustWriteCLI(t, filepath.Join(source, "SKILL.md"), skillText+"\n"+testManagedRuleBlock(testManagedRuleLatest))
	mustWriteCLI(t, filepath.Join(source, "README.md"), "readme\n")
	mustWriteCLI(t, filepath.Join(source, "README_EN.md"), "readme en\n")
	// install 会拒绝 manifest 未登记为
	// host-target 的安装目标（unknown target 在写 target/state 前非零拒绝）。
	mustWriteCLI(t, filepath.Join(source, "formal-gates.manifest.json"), `{"name":"formal-gates","package_parts":["SKILL.md","README.md","README_EN.md","formal-gates.manifest.json","go.mod",".github/workflows/portable-validation.yml","bin/","cmd/","internal/","agents/","prompts/","gates/","references/","internal/harness/native_dsh.mjs","internal/harness/zcode_credential.mjs","internal/harness/native_workbuddy.mjs","internal/validate/claude_worker.js","internal/validate/codex_worker.js","internal/validate/dsh_plugin.mjs","internal/validate/dsh_plugin.json","internal/validate/dsh_client.js"],"hosts":[`+
		`{"name":"Claude Code","support":"host-target"},`+
		`{"name":"Codex","support":"host-target"},`+
		`{"name":"Cursor","support":"host-target"},`+
		`{"name":"DeepSeek Harness","support":"host-target"},`+
		`{"name":"ZCode","support":"host-target"},`+
		`{"name":"WorkBuddy","support":"host-target"},`+
		`{"name":"Devin","support":"host-target"}]}`+"\n")
	mustWriteCLI(t, filepath.Join(source, "go.mod"), "module formal-gates\n")
	mustWriteCLI(t, filepath.Join(source, ".github", "workflows", "portable-validation.yml"), "portable validation\n")
	mustWriteCLI(t, filepath.Join(source, "bin", installTestBinaryName()), string(payload))
	if err := os.Chmod(filepath.Join(source, "bin", installTestBinaryName()), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"cmd", "internal", "agents", "prompts", "prompts/actions", "gates", "examples", "references"} {
		if err := os.MkdirAll(filepath.Join(source, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, filepath.Join(source, dir, ".keep"), "keep\n")
	}
	mustWriteCLI(t, filepath.Join(source, "prompts", "reviewer-base.md"), "reviewer base\n")
	mustWriteCLI(t, filepath.Join(source, "prompts", "actions", "sample-action.md"), "sample action\n")
	mustWriteCLI(t, filepath.Join(source, "gates", "sample-gate.md"), "sample gate\n")
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate CLI test source")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "..", ".."))
	// Action prompts name shared blocks, so both directories travel together.
	for _, dir := range []string{"actions", "shared"} {
		files, err := os.ReadDir(filepath.Join(repoRoot, "prompts", dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			rel := filepath.Join("prompts", dir, file.Name())
			mustWriteCLI(t, filepath.Join(source, rel), readFile(t, filepath.Join(repoRoot, rel)))
		}
	}
	for _, name := range []string{"native_dsh.mjs", "zcode_credential.mjs", "native_workbuddy.mjs"} {
		rel := filepath.Join("internal", "harness", name)
		mustWriteCLI(t, filepath.Join(source, rel), readFile(t, filepath.Join(repoRoot, rel)))
	}
	for _, name := range []string{"claude_worker.js", "codex_worker.js", "dsh_plugin.mjs", "dsh_plugin.json", "dsh_client.js"} {
		rel := filepath.Join("internal", "validate", name)
		mustWriteCLI(t, filepath.Join(source, rel), readFile(t, filepath.Join(repoRoot, rel)))
	}
	return source
}

const (
	testManagedRuleOld          = "OLD_FORMAL_GATES_RULE"
	testManagedRuleLatest       = "LATEST_FORMAL_GATES_RULE"
	testManagedRulesStartMarker = "<formal-gates:host-instructions:start>"
	testManagedRulesEndMarker   = "<formal-gates:host-instructions:end>"
)

func testManagedRuleBlock(rule string) string {
	return testManagedRulesStartMarker + "\n" + rule + "\n" + testManagedRulesEndMarker + "\n"
}

var installPackageOwnerBinary = sync.OnceValues(func() ([]byte, error) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		return nil, fmt.Errorf("cannot locate CLI test source")
	}
	dir, err := os.MkdirTemp("", "formal-gates-package-owner-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, installTestBinaryName())
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "..", ".."))
	build := exec.Command("go", "build", "-o", path, filepath.Join(repoRoot, "internal", "validate", "testdata", "package_owner.go"))
	if output, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build package owner: %w: %s", err, output)
	}
	return os.ReadFile(path)
})

func installTestBinaryName() string {
	if runtime.GOOS == "windows" {
		return "formal-gates.exe"
	}
	return "formal-gates"
}

func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, string(data)+"\n")
}

// readFile reads as the workflow's own readers do, so a concurrent
// publication by another process cannot refuse the read.
func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := atomicfile.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mustWriteCLI(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
