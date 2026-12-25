package app

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFrozenDirectoryTargets(t *testing.T) {
	for _, command := range []string{"Remove-Item -LiteralPath '%s' -Recurse -Force", "Move-Item -LiteralPath '%s' -Destination elsewhere", "rm -rf '%s'", "mv '%s' elsewhere", `python -c "import shutil; shutil.rmtree('%s')"`} {
		t.Run(command, func(t *testing.T) {
			root := t.TempDir()
			state := hookFixtureState(t, "directory", true, false, "", "")
			state.IntakeConfirmationReceipt.Artifacts[0].Path = "docs/requirements.md"
			saveHookFixture(t, root, state, 0)
			dir := filepath.Join(root, "docs")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "requirements.md")
			if err := os.WriteFile(path, []byte("frozen"), 0600); err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": fmt.Sprintf(command, filepath.ToSlash(dir))}})
			got, err := Hook(testDependencies(), body)
			t.Logf("decision=%s reason=%s error=%v", got.Decision, got.Reason, err)
			if got.PermissionDecision == "allow" && strings.HasPrefix(command, "Remove-Item") {
				actual := exec.Command("powershell", "-NoProfile", "-Command", fmt.Sprintf(command, filepath.ToSlash(dir)))
				output, err := actual.CombinedOutput()
				_, statErr := os.Stat(path)
				t.Logf("directory execution=%v output=%s frozen file=%v", err, output, statErr)
			}
			if got.PermissionDecision != "deny" || !strings.Contains(got.Reason, "FROZEN_MATERIAL") {
				t.Fatal("directory operation permitted")
			}
			content, err := os.ReadFile(path)
			if err != nil || string(content) != "frozen" {
				t.Fatal("frozen bytes changed", err)
			}
		})
	}
}

// TestCopiesAndMovesWriteEntriesOfAnExistingDirectory checks that a command
// writing beside confirmed material names the entry it writes, not the directory.
func TestCopiesAndMovesWriteEntriesOfAnExistingDirectory(t *testing.T) {
	root := t.TempDir()
	state := hookFixtureState(t, "entries", true, false, "", "")
	state.IntakeConfirmationReceipt.Artifacts[0].Path = "docs/req.md"
	saveHookFixture(t, root, state, 0)
	for _, path := range []string{"docs/req.md", "a.txt", "other/req.md", "other/docs/req.md", "assets/logo.txt"} {
		path = filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		command string
		targets []string
		deny    bool
	}{
		{"mkdir -p docs", nil, false},
		{"cp a.txt docs/", []string{"docs/a.txt"}, false},
		{"mv a.txt docs/", []string{"a.txt", "docs/a.txt"}, false},
		{"cp /tmp/a .", []string{"a"}, false},
		{"cp a.txt assets/logo.txt docs", []string{"docs/a.txt", "docs/logo.txt"}, false},
		{"cp a.txt docs/b.txt", []string{"docs/b.txt"}, false},
		{"cd docs && cp ../a.txt .", []string{"docs/a.txt"}, false},
		{"cp -r assets docs/", []string{"docs/assets"}, false},
		{"cp -r assets/. docs/", nil, false},
		{"cp assets/*.txt docs/", nil, false},
		{"install a.txt docs/", []string{"docs/a.txt"}, false},
		{"install -d docs", nil, false},
		{"New-Item -ItemType Directory -Force -Path docs | Out-Null", nil, false},
		{"New-Item -Path docs -Name a.txt -ItemType File", []string{"docs/a.txt"}, false},
		{"Copy-Item a.txt docs", []string{"docs/a.txt"}, false},
		{"Move-Item -LiteralPath a.txt -Destination docs", []string{"a.txt", "docs/a.txt"}, false},
		{"$target = 'docs'; Copy-Item a.txt $target", []string{"docs/a.txt"}, false},
		{`pwsh -Command "Copy-Item a.txt docs"`, []string{"docs/a.txt"}, false},
		{`python -c "import os; os.makedirs('docs', exist_ok=True)"`, nil, false},
		{`python -c "from pathlib import Path; Path('docs').mkdir(exist_ok=True)"`, nil, false},
		{`python -c "import shutil; shutil.copy('a.txt', 'docs')"`, []string{"docs/a.txt"}, false},
		{`python -c "import shutil; shutil.move('a.txt', 'docs')"`, []string{"a.txt", "docs/a.txt"}, false},
		{`node -e "require('fs').mkdirSync('docs', {recursive: true})"`, nil, false},
		{`node -e "require('fs').cpSync('assets', 'docs', {recursive: true})"`, nil, false},
		{"rm -r docs", []string{"docs"}, true},
		{"mv docs x", []string{"docs", "x"}, true},
		{"cp a.txt docs/req.md", []string{"docs/req.md"}, true},
		{"cp other/req.md docs/", []string{"docs/req.md"}, true},
		{"mv other/req.md docs", []string{"other/req.md", "docs/req.md"}, true},
		{"cp /tmp/req.md docs/", []string{"docs/req.md"}, true},
		{"cd docs && cp ../other/req.md .", []string{"docs/req.md"}, true},
		{"cp -r other/docs .", []string{"docs"}, true},
		{"install other/req.md docs/", []string{"docs/req.md"}, true},
		{"New-Item -Path docs -Name req.md -ItemType File -Force", []string{"docs/req.md"}, true},
		{"Copy-Item 'other/req.md' -Destination 'docs'", []string{"docs/req.md"}, true},
		{"$source = 'other/req.md'; Copy-Item $source docs", []string{"docs/req.md"}, true},
		{`python -c "import shutil; shutil.copy('other/req.md', 'docs')"`, []string{"docs/req.md"}, true},
	} {
		t.Run(tc.command, func(t *testing.T) {
			payload := map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": tc.command}}
			var want []string
			for _, target := range tc.targets {
				want = append(want, filepath.Join(root, filepath.FromSlash(target)))
			}
			if write, _ := hookWriteTargets(payload); !slices.Equal(write.files, want) {
				t.Errorf("targets=%v; want %v", write.files, want)
			}
			body, _ := json.Marshal(payload)
			got, err := Hook(testDependencies(), body)
			if err != nil || (got.PermissionDecision == "deny") != tc.deny || tc.deny && !strings.Contains(got.Reason, "FROZEN_MATERIAL") {
				t.Errorf("deny=%t: %+v %v", tc.deny, got, err)
			}
		})
	}
}

func TestOutsideScriptFileTargets(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeActiveRunState(t, root)
	source := "from pathlib import Path\nPath('list.txt').write_text('test list')\n"
	if err := os.WriteFile(filepath.Join(outside, "lists.py"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	command := fmt.Sprintf("cd '%s' && python -I lists.py .", filepath.ToSlash(outside))
	body, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": command}})
	got, err := Hook(testDependencies(), body)
	actual := exec.Command("python", "-I", "lists.py", ".")
	actual.Dir = outside
	output, runErr := actual.CombinedOutput()
	content, readErr := os.ReadFile(filepath.Join(outside, "list.txt"))
	t.Logf("decision=%s reason=%s actual=%q execution=%v %s", got.Decision, got.Reason, content, runErr, output)
	if err != nil || runErr != nil || readErr != nil || string(content) != "test list" || got.PermissionDecision != "allow" {
		t.Fatal("outside script misclassified", err, readErr)
	}
}

func TestScriptFilesUseExecutionDirectoryAndActualTargets(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeActiveRunState(t, root)
	frozen := filepath.ToSlash(filepath.Join(root, "requirements.md"))
	for _, tc := range []struct{ name, source, invocation string }{
		{"update.py", "from pathlib import Path; Path('main.go').write_text('changed')", "python -I update.py"},
		{"update.js", "require('fs').writeFileSync('main.go','changed')", "node update.js"},
		{"update.ps1", "Set-Content -LiteralPath main.go -Value changed", "pwsh -File update.ps1"},
	} {
		for _, dir := range []string{root, outside} {
			if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.source), 0600); err != nil {
				t.Fatal(err)
			}
			command := fmt.Sprintf("cd '%s' && %s", filepath.ToSlash(dir), tc.invocation)
			body, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": command}})
			got, err := Hook(testDependencies(), body)
			if err != nil || (got.PermissionDecision == "deny") != (dir == root) {
				t.Errorf("%s dir=%s: %+v %v", tc.invocation, dir, got, err)
			}
		}
	}
	source := fmt.Sprintf("from pathlib import Path; Path('%s').write_text('changed')", frozen)
	if err := os.WriteFile(filepath.Join(outside, "frozen.py"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": fmt.Sprintf("cd '%s' && python -I frozen.py", filepath.ToSlash(outside))}})
	got, err := Hook(testDependencies(), body)
	if err != nil || got.PermissionDecision != "deny" || !strings.Contains(got.Reason, "FROZEN_MATERIAL") {
		t.Fatal("external source lost its internal target", got, err)
	}
	// Repository scopes used for VCS admission do not denote recursive file deletion.
	body, _ = json.Marshal(map[string]any{"cwd": root, "agent_type": "development-worker", "tool_name": "Bash", "tool_input": map[string]any{"command": "git add main.go"}})
	got, err = Hook(testDependencies(), body)
	if err != nil || got.PermissionDecision != "allow" {
		t.Fatal("developer VCS admission changed", got, err)
	}
}
