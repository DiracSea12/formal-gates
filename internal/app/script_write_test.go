package app

import (
	"encoding/json"
	"formal-gates/internal/engine/definition"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPowerShellEnvironmentWriteAdmission(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeActiveRunState(t, root)
	t.Setenv("REVIEW_OUTPUT", outside)
	command := `Set-Content -LiteralPath "$env:REVIEW_OUTPUT/probe.txt" -Value hello`
	body, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": command}})
	got, err := Hook(testDependencies(), body)
	t.Logf("environment: Decision:%s reason=%s error=%v", got.Decision, got.Reason, err)
	absolute := `Set-Content -LiteralPath "` + filepath.ToSlash(outside) + `/probe.txt" -Value hello`
	body, _ = json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": absolute}})
	want, absoluteErr := Hook(testDependencies(), body)
	t.Logf("absolute: Decision:%s reason=%s error=%v", want.Decision, want.Reason, absoluteErr)
	if shell, lookupErr := exec.LookPath("powershell"); lookupErr == nil {
		actual := exec.Command(shell, "-NoProfile", "-Command", command)
		actual.Dir = root
		output, runErr := actual.CombinedOutput()
		content, readErr := os.ReadFile(filepath.Join(outside, "probe.txt"))
		t.Logf("actual: execution=%v output=%s content=%q", runErr, output, content)
		if runErr != nil || readErr != nil || strings.TrimSpace(string(content)) != "hello" {
			t.Fatalf("PowerShell write failed: %v %v", runErr, readErr)
		}
	}
	if err != nil || absoluteErr != nil || got.PermissionDecision != "allow" || got.PermissionDecision != want.PermissionDecision {
		t.Fatal("environment path differs from equivalent absolute path")
	}
}

func TestPowerShellEnvironmentTargets(t *testing.T) {
	root, outside := t.TempDir(), filepath.Join(t.TempDir(), "output space")
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	writeActiveRunState(t, root)
	t.Setenv("REVIEW_OUTPUT", outside)
	t.Setenv("REVIEW_ROOT", root)
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte("frozen"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEW_RELATIVE", "relative output")
	t.Setenv("REVIEW_LITERAL", "expanded")
	for _, tc := range []struct {
		name, command string
		paths         []string
		deny          bool
	}{
		{"unquoted", `Set-Content -LiteralPath $env:REVIEW_OUTPUT/probe.txt -Value hello`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"braced", `Set-Content -LiteralPath "${env:REVIEW_OUTPUT}/probe.txt" -Value hello`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"case insensitive provider", `Set-Content -LiteralPath "$ENV:REVIEW_OUTPUT/probe.txt" -Value hello`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"binding", `$target = "$env:REVIEW_OUTPUT/probe.txt"; Add-Content -LiteralPath $target -Value hello`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"dotnet", `[System.IO.File]::WriteAllText("$env:REVIEW_OUTPUT/probe.txt", "hello")`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"dotnet unquoted", `[IO.File]::Delete($env:REVIEW_OUTPUT)`, []string{outside}, false},
		{"dotnet braced", `[IO.File]::Delete(${env:REVIEW_OUTPUT})`, []string{outside}, false},
		{"copy destination", `Copy-Item -LiteralPath requirements.md -Destination "$env:REVIEW_OUTPUT/probe.txt"`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"move source and destination", `Move-Item -LiteralPath "$env:REVIEW_OUTPUT/probe.txt" -Destination "$env:REVIEW_OUTPUT/moved.txt"`, []string{filepath.Join(outside, "probe.txt"), filepath.Join(outside, "moved.txt")}, false},
		{"redirection", `echo hello > "$env:REVIEW_OUTPUT/probe.txt"`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"directory", `cd "$env:REVIEW_OUTPUT"; Set-Content -LiteralPath probe.txt -Value hello`, []string{filepath.Join(outside, "probe.txt")}, false},
		{"relative environment", `cd "` + filepath.ToSlash(outside) + `"; Set-Content -LiteralPath "$env:REVIEW_RELATIVE/probe.txt" -Value hello`, []string{filepath.Join(outside, "relative output", "probe.txt")}, false},
		{"single quoted literal", `Set-Content -LiteralPath '` + filepath.ToSlash(outside) + `/$REVIEW_LITERAL.txt' -Value hello`, []string{filepath.Join(outside, "$REVIEW_LITERAL.txt")}, false},
		{"single quoted binding", `$target = '` + filepath.ToSlash(outside) + `/$REVIEW_LITERAL.txt'; Set-Content -LiteralPath $target -Value hello`, []string{filepath.Join(outside, "$REVIEW_LITERAL.txt")}, false},
		{"single quoted redirect", `echo hello > '` + filepath.ToSlash(outside) + `/$REVIEW_LITERAL.txt'`, []string{filepath.Join(outside, "$REVIEW_LITERAL.txt")}, false},
		{"frozen", `Set-Content -LiteralPath "$env:REVIEW_ROOT/requirements.md" -Value hello`, []string{filepath.Join(root, "requirements.md")}, true},
		{"unknown local", `Set-Content -LiteralPath $unknown -Value hello`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, invocation := range []string{"direct", "command", "file"} {
				t.Run(invocation, func(t *testing.T) {
					command := tc.command
					switch invocation {
					case "command":
						quote := "'"
						if strings.Contains(tc.command, "'") {
							quote = `"`
						}
						command = "pwsh -Command " + quote + command + quote
					case "file":
						if err := os.WriteFile(filepath.Join(root, "output.ps1"), []byte(command), 0600); err != nil {
							t.Fatal(err)
						}
						command = "pwsh -File output.ps1"
					}
					payload := map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": command}}
					write, detected := hookWriteTargets(payload)
					if detected != (len(tc.paths) != 0) || !reflect.DeepEqual(write.files, tc.paths) {
						t.Fatalf("targets=%v detected=%t; want %v", write.files, detected, tc.paths)
					}
					body, _ := json.Marshal(payload)
					for range 2 {
						got, err := Hook(testDependencies(), body)
						if err != nil || (got.PermissionDecision == "deny") != tc.deny || tc.deny && !strings.Contains(got.Reason, "FROZEN_MATERIAL") {
							t.Fatalf("deny=%t: %+v %v", tc.deny, got, err)
						}
					}
					if tc.deny {
						request := issuedWorkerRequest(root)
						if err := testDependencies().RecordWorkerToolWrite(root, request, payload); err == nil {
							t.Fatal("native observer accepted a protected target")
						}
					}
				})
			}
		})
	}
	content, err := os.ReadFile(filepath.Join(root, "requirements.md"))
	if err != nil || string(content) != "frozen" {
		t.Fatalf("frozen content changed: %q %v", content, err)
	}
}

func TestScriptWriteTargetsAreThePathsTheScriptStates(t *testing.T) {
	for _, tc := range []struct {
		source string
		paths  []string
	}{
		{`Path('notes.md').write_text('changed')`, []string{"notes.md"}},
		{`target = Path('notes.md'); target.replace('renamed.md')`, []string{"notes.md", "renamed.md"}},
		{`os.mkdir('notes')`, nil},
		{`os.unlink('notes.md')`, []string{"notes.md"}},
		{`os.rename('notes.md', 'renamed.md')`, []string{"notes.md", "renamed.md"}},
		{`shutil.copyfile(get_source(), 'notes.md')`, []string{"notes.md"}},
		{`print((Path.cwd() / 'requirements.md').read_text())`, nil},
		{`print((Path.cwd() / 'requirements.md').open().read())`, nil},
		{`print(get_target().open(mode='r').read())`, nil},
		{`print(open(Path.cwd() / 'requirements.md', mode='r').read())`, nil},
		{`source = Path('requirements.md').read_text(); print(source.replace('old', 'new'))`, nil},
		{`print('old'.replace('old', 'new'))`, nil},
		{`(Path.cwd() / 'requirements.md').write_text('changed')`, nil},
		{`os.rename(get_source(), 'renamed.md')`, []string{"renamed.md"}},
		{`open(get_target(), 'w').write('changed'); open('notes.md', 'w')`, []string{"notes.md"}},
	} {
		t.Run(tc.source, func(t *testing.T) {
			root := t.TempDir()
			var paths, want []string
			for _, write := range scriptWriteTargets("", []string{"python", "-c", tc.source}, "") {
				paths = append(paths, write.resolve(root, nil)...)
			}
			for _, path := range tc.paths {
				want = append(want, filepath.Join(root, path))
			}
			if !reflect.DeepEqual(paths, want) {
				t.Fatalf("paths=%v; want %v", paths, want)
			}
		})
	}
}

// Programs and tests run with every duty at every stage: a command is refused
// for the frozen file it states, never for what it leaves unsaid.
func TestCommandsRunUnlessTheyStateFrozenMaterial(t *testing.T) {
	outside := filepath.ToSlash(t.TempDir())
	for _, tc := range []struct {
		command string
		deny    bool
	}{
		{"node --test", false},
		{"node --check labels.mjs && node --test labels.test.mjs label.test.mjs 2>&1 | tail -8", false},
		{`cd "` + outside + `" && node labels.mjs in.txt --unique; echo "exit=$?"`, false},
		{`node -e 'const r=JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).result;console.log(r.runId)' payload.json`, false},
		{`for f in a*.json; do python -I -c "import json,sys; print(json.load(open(sys.argv[1],encoding='utf-8')))" "$f"; done`, false},
		{"cat > /tmp/show.py <<'E'\nimport json,sys\nprint(json.load(open(sys.argv[1])))\nE\npython /tmp/show.py payload.json", false},
		{"python -m unittest", false},
		{"pwsh -File check.ps1", false},
		{`cd "$PROJECT" && npm test`, false},
		{`python -c "import os; os.unlink('requirements' + '.md')"`, false},
		{"node --test; echo note >> requirements.md", true},
		{"node build.mjs > requirements.md", true},
		{`cd "$PROJECT"; node --test; sed -i 's/a/b/' "` + "ROOT" + `/requirements.md"`, true},
		{"python - <<'PY'\nfrom pathlib import Path\nPath(get_target()).write_text('x')\nPath('requirements.md').write_text('x')\nPY", true},
	} {
		for _, development := range []bool{false, true} {
			root := t.TempDir()
			writeCurrentHookFixture(t, root, "stated-targets", true, development, "", "owner-session")
			command := strings.ReplaceAll(tc.command, "ROOT", filepath.ToSlash(root))
			for _, role := range []string{"", "development-worker", "product-review"} {
				payload := map[string]any{"cwd": root, "session_id": "owner-session", "agent_type": role, "tool_name": "Bash", "tool_input": map[string]any{"command": command}}
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				got, err := Hook(testDependencies(), body)
				if err != nil || (got.PermissionDecision == "deny") != tc.deny || tc.deny && !strings.Contains(got.Reason, "FROZEN_MATERIAL: requirements.md") {
					t.Errorf("development=%t role=%q %s: want deny=%t, got %+v %v", development, role, command, tc.deny, got, err)
				}
				if err := testDependencies().RecordWorkerToolWrite(root, issuedWorkerRequest(root), payload); tc.deny && (err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL: requirements.md")) {
					t.Errorf("independent worker %s: %v", command, err)
				}
			}
		}
	}
}

func TestIssuedHostDeveloperRunsItsOwnPrograms(t *testing.T) {
	f := newHostHookFixture(t, definition.HandlerDevelopmentBatch)
	f.cwd = f.root
	for command, deny := range map[string]bool{
		"node --test":              false,
		"python -m unittest":       false,
		"p4 edit main.go":          false,
		"touch requirements.md":    true,
		"node x > requirements.md": true,
	} {
		got, err := Hook(testDependencies(), f.payload("functions.exec_command", command, nil), "codex")
		if err != nil || (got.PermissionDecision == "deny") != deny {
			t.Errorf("%s: want deny=%t, got %+v %v", command, deny, got, err)
		}
	}
}

// issuedWorkerRequest is a native worker request bound to its issued material.
func issuedWorkerRequest(root string) map[string]any {
	return map[string]any{"workspace": root, "engine": map[string]any{"root": root, "workerMaterial": map[string]any{"actionId": "issued-action"}}}
}
