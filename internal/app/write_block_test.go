package app

import (
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/workflow"

	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestWriteBlockDecisionMatrix covers the write-block decision matrix via
// the real Hook entry: after an active formal run enters development, the main thread and
// reviewer-class agents are blocked from direct code/run-state writes;
// development-worker and qa-design are allowed; the main agent editing a frozen
// registered requirement/design document is blocked; and with no active run the
// same write is allowed.
func TestWriteBlockDecisionMatrix(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	codePath := filepath.ToSlash(filepath.Join(root, "internal", "code.go"))
	docPath := filepath.ToSlash(filepath.Join(root, "requirements.md"))

	for _, tc := range []struct {
		name     string
		payload  string
		wantDeny bool
	}{
		{name: "main thread code write blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, codePath), wantDeny: true},
		{name: "reviewer product-review blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"agent_type":"product-review"}`, root, codePath), wantDeny: true},
		{name: "reviewer qa-review blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"agent_type":"qa-review"}`, root, codePath), wantDeny: true},
		{name: "reviewer start-readiness blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"agent_type":"start-readiness"}`, root, codePath), wantDeny: true},
		{name: "development-worker allowed", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"agent_type":"development-worker"}`, root, codePath), wantDeny: false},
		{name: "qa-design allowed", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"agent_type":"qa-design"}`, root, codePath), wantDeny: false},
		{name: "main thread frozen doc blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, docPath), wantDeny: true},
	} {
		decision, err := Hook(testDependencies(), []byte(tc.payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.wantDeny && decision.PermissionDecision != "deny" {
			t.Fatalf("%s: expected deny, got %#v", tc.name, decision)
		}
		if !tc.wantDeny && decision.PermissionDecision != "allow" {
			t.Fatalf("%s: expected allow, got %#v", tc.name, decision)
		}
	}
}

// TestWriteBlockNoActiveRunAllows covers scope boundary: without an
// active formal run the same main-thread code write is allowed (the hook must
// not interfere with ordinary projects).
func TestWriteBlockNoActiveRunAllows(t *testing.T) {
	root := t.TempDir()
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, filepath.ToSlash(filepath.Join(root, "main.go")))
	decision, err := Hook(testDependencies(), []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if decision.PermissionDecision != "allow" {
		t.Fatalf("write without an active run was blocked: %#v", decision)
	}
}

func TestWriteBlockScriptTargets(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	outside := filepath.ToSlash(t.TempDir())
	for _, tc := range []struct {
		name, command, agent string
		deny                 bool
	}{
		{"inline source", `python -c "from pathlib import Path; Path('main.go').write_text('changed')"`, "", true},
		{"python file", `python tools/update_requirements.py`, "", false},
		{"python file with options", `python3 -B "tools/update requirements.py"`, "", false},
		{"python launcher file", `py -3 tools/update_requirements.py`, "", false},
		{"node file", `node tools/update_requirements.js`, "", false},
		{"powershell file", `powershell -NoProfile -File tools/update_requirements.ps1`, "", false},
		{"pwsh file", `pwsh -File tools/update_requirements.ps1`, "", false},
		{"python version", `python --version`, "", false},
		{"node version", `node --version`, "", false},
		{"powershell help", `pwsh -Help`, "", false},
		{"inline frozen material", `python -c "from pathlib import Path; Path('requirements.md').write_text('changed')"`, "", true},
		{"node frozen material", `node -e "require('fs').writeFileSync('requirements.md', 'new instance')"`, "", true},
		{"powershell frozen material", `powershell -NoProfile -Command "Set-Content -LiteralPath requirements.md -Value 'new instance'"`, "", true},
		{"node append", `node --eval "require('node:fs').appendFileSync('requirements.md', 'instance')"`, "", true},
		{"node promises", `node -e "require('fs/promises').writeFile('main.go', 'changed')"`, "", true},
		{"node variable", `node -e "const target = 'requirements.md'; require('fs').writeFileSync(target, 'changed')"`, "", true},
		{"node unknown target", `node -e "require('fs').writeFileSync(getTarget(), 'changed')"`, "", false},
		{"node compound target", `node -e "require('fs').writeFileSync('requirements' + '.md', 'changed')"`, "", false},
		{"node read", `node -e "console.log(require('fs').readFileSync('requirements.md', 'utf8'))"`, "", false},
		{"node open read", `node -e "require('fs').openSync('requirements.md', 'r')"`, "", false},
		{"node open write", `node -e "require('fs').openSync('requirements.md', 'a')"`, "", true},
		{"node record", `node -e "require('fs').writeFileSync('owner-notes.md', 'decision')"`, "", false},
		{"node copy source to record", `node -e "require('fs').copyFileSync('main.go', 'owner-notes.md')"`, "", false},
		{"node copy record to source", `node -e "require('fs').copyFileSync('owner-notes.md', 'main.go')"`, "", true},
		{"node destructured write", `node -e "const {writeFileSync} = require('fs'); writeFileSync('requirements.md', 'changed')"`, "", true},
		{"node developer", `node -e "require('fs').writeFileSync('main.go', 'changed')"`, "development-worker", false},
		{"node reviewer", `node -e "require('fs').writeFileSync('owner-notes.md', 'changed')"`, "product-review", true},
		{"node outside target", fmt.Sprintf(`node -e "require('fs').writeFileSync('%s/main.go', 'changed')"`, outside), "", false},
		{"node stdin", "node <<'JS'\nrequire('fs').writeFileSync('requirements.md', 'changed')\nJS", "", true},
		{"powershell append", `pwsh -Command "Add-Content -Path requirements.md -Value 'instance'"`, "", true},
		{"powershell variable", `pwsh -Command "$target = 'requirements.md'; Set-Content -LiteralPath $target -Value 'instance'"`, "", true},
		{"powershell unknown target", `pwsh -Command "Set-Content -LiteralPath $target -Value 'instance'"`, "", false},
		{"powershell output file", `pwsh -Command "'instance' | Out-File -FilePath requirements.md -Append"`, "", true},
		{"powershell dotnet", `powershell -Command "[System.IO.File]::WriteAllText('requirements.md', 'instance')"`, "", true},
		{"powershell read", `powershell -Command "Get-Content -LiteralPath requirements.md"`, "", false},
		{"powershell record", `pwsh -Command "Set-Content -LiteralPath owner-notes.md -Value 'decision'"`, "", false},
		{"powershell copy source to record", `pwsh -Command "Copy-Item -LiteralPath main.go -Destination owner-notes.md"`, "", false},
		{"powershell copy record to source", `pwsh -Command "Copy-Item -LiteralPath owner-notes.md -Destination main.go"`, "", true},
		{"powershell developer", `pwsh -Command "Set-Content main.go 'changed'"`, "development-worker", false},
		{"powershell reviewer", `pwsh -Command "Set-Content owner-notes.md 'changed'"`, "product-review", true},
		{"powershell outside target", fmt.Sprintf(`pwsh -Command "Set-Content -LiteralPath '%s/main.go' -Value 'changed'"`, outside), "", false},
		{"powershell direct command", `Set-Content -LiteralPath requirements.md -Value 'instance'`, "", true},
		{"stdin source", "python - <<'PY'\nfrom pathlib import Path\nPath('main.go').write_text('changed')\nPY", "", true},
		{"open source", `python3 -c "with open('main.go', 'w') as output: output.write('changed')"`, "", true},
		{"assigned path", `python -c "from pathlib import Path; target = Path('main.go'); target.write_bytes(b'changed')"`, "", true},
		{"assigned path open", `python -c "from pathlib import Path; target = Path('requirements.md'); target.open('w').write('changed')"`, "", true},
		{"read source", `python -c "from pathlib import Path; print(Path('main.go').read_text())"`, "", false},
		{"read frozen material", `python -c "print(open('requirements.md', 'r').read())"`, "", false},
		{"owner record", `python -c "from pathlib import Path; Path('owner-notes.md').write_text('decision')"`, "", false},
		{"developer source", `python -c "from pathlib import Path; Path('main.go').write_text('changed')"`, "development-worker", false},
		{"reviewer source", `python -c "from pathlib import Path; Path('main.go').write_text('changed')"`, "product-review", true},
		{"read transform", `python -c "from pathlib import Path; source = Path('main.go').read_text(); print(source.replace('old', 'new'))"`, "product-review", false},
		{"copy source to record", `python -c "import shutil; shutil.copyfile('main.go', 'owner-notes.md')"`, "", false},
		{"copy record to source", `python -c "import shutil; shutil.copyfile('owner-notes.md', 'main.go')"`, "", true},
		{"rename to source", `python -c "from pathlib import Path; Path('owner-notes.md').rename('main.go')"`, "", true},
		{"open path source", `python -c "from pathlib import Path; Path('main.go').open('w').write('changed')"`, "", true},
		{"update source", `python -c "open('main.go', 'r+').write('changed')"`, "", true},
		{"stdin frozen material", "python - <<'PY'\nfrom pathlib import Path\nPath('requirements.md').write_text('changed')\nPY", "", true},
		{"stdin read", "python - <<'PY'\nfrom pathlib import Path\nprint(Path('main.go').read_text())\nPY", "product-review", false},
		{"stdin read comparison", "python - <<'PY'\nif len(open('main.go').read()) > 0:\n print('present')\nPY", "product-review", false},
		{"stdin output to source", "python - <<'PY' > main.go\nprint('package main')\nPY", "", true},
		{"stdin then source write", "python - <<'PY'\nprint('read')\nPY\ntouch main.go", "", true},
		{"qualified path and alternate quotes", `python3.13 -c 'import pathlib; pathlib.Path("main.go").write_text("changed")'`, "", true},
		{"launcher and path variable", `py.exe -3 -c "from pathlib import Path; name = 'main.go'; Path(name).write_text('changed')"`, "", true},
		{"outside target", fmt.Sprintf(`python -c "from pathlib import Path; Path('%s/main.go').write_text('changed')"`, outside), "", false},
		{"outside working directory", fmt.Sprintf(`cd '%s' && python -c "from pathlib import Path; Path('main.go').write_text('changed')"`, outside), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "agent_type": tc.agent, "tool_input": map[string]any{"command": tc.command}})
			if err != nil {
				t.Fatal(err)
			}
			decision, err := Hook(testDependencies(), body)
			if err != nil || (decision.PermissionDecision == "deny") != tc.deny {
				t.Fatalf("deny=%t decision=%+v err=%v", tc.deny, decision, err)
			}
		})
	}
}

func TestWriteBlockJudgesScriptFilesByTheirStatedOutput(t *testing.T) {
	root := t.TempDir()
	state := hookFixtureState(t, "script-run", true, true, "", "owner-session")
	state.PendingAsks["requirement-change"] = workflow.PendingAsk{RequestID: "requirement-change", Control: workflow.ControlRequestRequirementChange}
	saveHookFixture(t, root, state, 0)
	for _, command := range []string{"python tools/update.py", "node tools/update.js", "pwsh -File tools/update.ps1"} {
		for _, output := range []string{"", " > notes.md", " > main.go"} {
			for _, role := range []string{"", "product-review", "development-worker"} {
				body, err := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "agent_type": role, "tool_name": "Bash", "tool_input": map[string]any{"command": command + output}})
				if err != nil {
					t.Fatal(err)
				}
				decision, err := Hook(testDependencies(), body)
				wantDeny := role == "product-review" && output != "" || role == "" && output == " > main.go"
				if err != nil || (decision.PermissionDecision == "deny") != wantDeny {
					t.Fatalf("command=%q role=%q wantDeny=%t: %+v %v", command+output, role, wantDeny, decision, err)
				}
			}
		}
	}
}

// TestWriteBlockPreDevelopmentAllows verifies the phase boundary: merely creating
// an ACTIVE run must not enable the role write wall. Product Review / Start
// Readiness and their document revisions happen while development-worker is still
// PENDING, so writes by the main thread and reviewer-class agents are not
// adjudicated by this guard until development is prepared.
func TestWriteBlockPreDevelopmentAllows(t *testing.T) {
	root := t.TempDir()
	writePreDevelopmentRunState(t, root)
	codePath := filepath.ToSlash(filepath.Join(root, "internal", "code.go"))
	for _, tc := range []struct {
		name  string
		agent string
	}{
		{name: "main thread"},
		{name: "product review", agent: "product-review"},
		{name: "start readiness", agent: "start-readiness"},
	} {
		payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q},"agent_type":%q}`, root, codePath, tc.agent)
		decision, err := Hook(testDependencies(), []byte(payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if decision.PermissionDecision != "allow" {
			t.Fatalf("%s write was blocked before development: %#v", tc.name, decision)
		}
	}
}

// TestWriteBlockTerminalRunAllows verifies the other side of the interval:
// once a run is SEALED or ABORTED, a leftover terminal state file must not keep
// the repository write-blocked while terminal cleanup is pending or retrying.
func TestWriteBlockTerminalRunAllows(t *testing.T) {
	for _, status := range []string{"SEALED", "ABORTED"} {
		t.Run(status, func(t *testing.T) {
			root := t.TempDir()
			writeRunStateForWriteBlock(t, root, status, "VERIFIED")
			payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, filepath.ToSlash(filepath.Join(root, "internal", "code.go")))
			decision, err := Hook(testDependencies(), []byte(payload))
			if err != nil {
				t.Fatal(err)
			}
			if decision.PermissionDecision != "allow" {
				t.Fatalf("terminal %s run kept the repository write-blocked: %#v", status, decision)
			}
		})
	}
}

// TestWriteBlockOutsideRepoAllowed verifies that an active development run is a
// repository-local write wall, not a global lock for another file/window. Both
// file tools and common simple Bash writes to explicit outside paths are allowed;
// an absolute path inside the active root remains blocked.
func TestWriteBlockOutsideRepoAllowed(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	outside := t.TempDir()
	outsideCode := filepath.ToSlash(filepath.Join(outside, "other.go"))
	relativeOutside, err := filepath.Rel(root, outsideCode)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{name: "main thread file tool absolute outside", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, outsideCode)},
		{name: "reviewer file tool relative outside", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q},"agent_type":"qa-review"}`, root, filepath.ToSlash(relativeOutside))},
		{name: "main thread redirect outside", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q}}`, root, "echo x > "+outsideCode)},
		{name: "reviewer touch outside", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q},"agent_type":"product-review"}`, root, "touch "+outsideCode)},
		{name: "main thread copy to outside", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q}}`, root, "cp internal/code.go "+outsideCode)},
	} {
		decision, err := Hook(testDependencies(), []byte(tc.payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if decision.PermissionDecision != "allow" {
			t.Fatalf("%s was blocked by an unrelated active root: %#v", tc.name, decision)
		}
	}

	insideCode := filepath.ToSlash(filepath.Join(root, "internal", "code.go"))
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, insideCode)
	decision, err := Hook(testDependencies(), []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if decision.PermissionDecision != "deny" {
		t.Fatalf("absolute path inside active root escaped the write wall: %#v", decision)
	}
}

// TestWriteBlockGitCommitCoversBashWrites verifies the write detection
// covers Bash git commits by a main-thread agent while an active run exists.
func TestWriteBlockGitCommitCoversBashWrites(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":"git commit -m 'delivery'"}}`, root)
	decision, err := Hook(testDependencies(), []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if decision.PermissionDecision != "deny" {
		t.Fatalf("main-thread git commit was not blocked: %#v", decision)
	}
	// formal-gates CLI 命令放行（run 状态唯一合法写入者）。
	cliPayload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":"formal-gates workflow snapshot --root . --run-id x --dispatch d"}}`, root)
	decision, err = Hook(testDependencies(), []byte(cliPayload))
	if err != nil {
		t.Fatal(err)
	}
	if decision.PermissionDecision != "allow" {
		t.Fatalf("formal-gates CLI snapshot command was blocked: %#v", decision)
	}
}

// TestWriteBlockReadOnlyAllowed verifies read-only tools are never adjudicated
// by the write-block guard (they fall through to the ordinary allow path).
func TestWriteBlockReadOnlyAllowed(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Read","tool_input":{"file_path":%q}}`, root, filepath.ToSlash(filepath.Join(root, "main.go")))
	decision, err := Hook(testDependencies(), []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if decision.PermissionDecision != "allow" {
		t.Fatalf("read-only tool was blocked: %#v", decision)
	}
}

// commandStatesWrite reports whether a shell command names anything it writes.
func commandStatesWrite(command string) bool {
	targets, vcsTargets := bashWriteTargets(command, filepath.Join(os.TempDir(), "project"))
	return len(targets)+len(vcsTargets) != 0
}

// TestShellCommandStatesItsWrites distinguishes read-only redirections
// (2>&1 stderr merge and > /dev/null output discard) from file redirections,
// file-mutation utilities, and VCS writes.
func TestShellCommandStatesItsWrites(t *testing.T) {
	readOnly := []string{
		"go test ./... 2>&1 | head",
		"go test ./... > /dev/null",
		"go test ./... 2>/dev/null",
		"echo hi > /dev/null 2>&1",
		"cat requirements.md | grep -i req > /dev/null",
	}
	for _, cmd := range readOnly {
		if commandStatesWrite(cmd) {
			t.Fatalf("read-only command misjudged as a write: %q", cmd)
		}
	}
	writing := []string{
		"go test ./... 2>&1 | tee out.log",
		"echo x > main.go",
		"echo x > notes.md",
		"cmd 2> err.log",
		"cat file >> log.txt",
		"git commit -m delivery",
		"touch marker.go",
		"cp a.go b.go",
	}
	for _, cmd := range writing {
		if !commandStatesWrite(cmd) {
			t.Fatalf("file-writing command not detected: %q", cmd)
		}
	}
}

// TestWriteBlockReadOnlyBashAllowed covers read-only Bash allow path with
// an active run: read-only idioms such as stderr merge (2>&1) and output
// discard (> /dev/null) must not be misjudged as writes, so the main thread and
// reviewer-class agents (e.g. qa-execution running tests, per its documented role)
// may run them.
func TestWriteBlockReadOnlyBashAllowed(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	for _, tc := range []struct {
		name    string
		command string
		agent   string
	}{
		{name: "main thread go test with stderr merge", command: "go test ./... 2>&1 | head"},
		{name: "qa-execution go test with stderr merge", command: "go test ./... 2>&1 | head", agent: "qa-execution"},
		{name: "product-review go test output discarded", command: "go test ./... > /dev/null 2>&1", agent: "product-review"},
	} {
		agentPart := ""
		if tc.agent != "" {
			agentPart = fmt.Sprintf(`,"agent_type":%q`, tc.agent)
		}
		payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q}%s}`, root, tc.command, agentPart)
		decision, err := Hook(testDependencies(), []byte(payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if decision.PermissionDecision != "allow" {
			t.Fatalf("%s: read-only Bash was blocked: %#v", tc.name, decision)
		}
	}
}

// TestWriteBlockMainThreadNonCodeAllowed covers the P2-2 scope narrowing:
// the main thread may write non-code, non-run-state files (P2-BACKLOG.md etc.),
// while code and run-state writes stay blocked.
func TestWriteBlockMainThreadNonCodeAllowed(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	// 非代码、非状态文档：Edit 与 Bash 重定向均放行。
	for _, payload := range []string{
		fmt.Sprintf(`{"cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q}}`, root, filepath.ToSlash(filepath.Join(root, "P2-BACKLOG.md"))),
		fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, filepath.ToSlash(filepath.Join(root, "notes.md"))),
		fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q}}`, root, "echo note >> P2-BACKLOG.md"),
	} {
		decision, err := Hook(testDependencies(), []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		if decision.PermissionDecision != "allow" {
			t.Fatalf("main-thread non-code write was blocked: %#v", decision)
		}
	}
	// 代码与 run 状态：仍阻断。
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{name: "code file edit blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Edit","tool_input":{"file_path":%q}}`, root, filepath.ToSlash(filepath.Join(root, "internal", "code.go")))},
		{name: "bash redirect to code file blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q}}`, root, "echo x > internal/code.go")},
		{name: "run-state file edit blocked", payload: fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, filepath.ToSlash(filepath.Join(root, ".gates", "tmp", "wb-test", "state.json")))},
	} {
		decision, err := Hook(testDependencies(), []byte(tc.payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if decision.PermissionDecision != "deny" {
			t.Fatalf("%s: expected deny, got %#v", tc.name, decision)
		}
	}
}

// TestWriteBlockGatesReadOnlyMentionAllowed：提到 .gates 的只读查询
// 在审查类代理与主线程的活动 run 下均放行。
func TestWriteBlockGatesReadOnlyMentionAllowed(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	for _, tc := range []struct {
		name    string
		command string
		agent   string
	}{
		{name: "reviewer grep mentions gates", command: "grep -rn gates .gates/results/", agent: "qa-review"},
		{name: "reviewer cat gates file", command: "cat .gates/cases/blackbox.md", agent: "product-review"},
		{name: "reviewer ls gates dir", command: "ls -la .gates/", agent: "start-readiness"},
		{name: "reviewer git log over gates path", command: "git log --oneline -- .gates/results/", agent: "qa-review"},
		{name: "main thread python3 read gates", command: `python3 -c "from pathlib import Path; print(Path('.gates/cases/blackbox.md').read_text())"`},
		{name: "main thread find in gates", command: "find .gates -name '*.md'"},
		{name: "main thread read-only git status", command: "git status --short .gates/"},
	} {
		agentPart := ""
		if tc.agent != "" {
			agentPart = fmt.Sprintf(`,"agent_type":%q`, tc.agent)
		}
		payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q}%s}`, root, tc.command, agentPart)
		decision, err := Hook(testDependencies(), []byte(payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if decision.PermissionDecision != "allow" {
			t.Fatalf("%s: read-only command mentioning .gates was blocked: %#v", tc.name, decision)
		}
	}
}

// TestWriteBlockGatesRealWritesStillDenied：拒绝真实写入，包括 git add/commit、
// 输出重定向到 .gates、tee 指向 .gates 等真实写入在活动 run 下仍被拦（审查类与主线程
// 都是）。
func TestWriteBlockGatesRealWritesStillDenied(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	for _, tc := range []struct {
		name    string
		command string
		agent   string
	}{
		{name: "main thread git add gates", command: "git add .gates/results/x.json"},
		{name: "main thread redirect to gates", command: "echo x > .gates/cases/blackbox.md"},
		{name: "main thread append to gates", command: "echo x >> .gates/tmp/state.json"},
		{name: "main thread tee to gates", command: "tee .gates/results/x.md"},
		{name: "main thread git commit", command: "git commit -m 'delivery'"},
		{name: "reviewer redirect to gates", command: "echo x > .gates/results/x.md", agent: "qa-review"},
		{name: "reviewer tee to code file", command: "tee internal/code.go", agent: "product-review"},
	} {
		agentPart := ""
		if tc.agent != "" {
			agentPart = fmt.Sprintf(`,"agent_type":%q`, tc.agent)
		}
		payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Bash","tool_input":{"command":%q}%s}`, root, tc.command, agentPart)
		decision, err := Hook(testDependencies(), []byte(payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if decision.PermissionDecision != "deny" {
			t.Fatalf("%s: real write to .gates/code was allowed: %#v", tc.name, decision)
		}
	}
}

// TestGatesMentionNotTreatedAsWrite：提到 .gates 的只读查询不算写，
// 真实写目标（git/tee/重定向到 .gates）算写。
func TestGatesMentionNotTreatedAsWrite(t *testing.T) {
	readOnly := []string{
		"grep -rn gates .gates/",
		"ls -la .gates/",
		"cat .gates/cases/blackbox.md",
		"git log --oneline -- .gates/results/",
		"find .gates -name '*.md'",
		`python3 -c "from pathlib import Path; print(Path('.gates/cases/blackbox.md').read_text())"`,
	}
	for _, cmd := range readOnly {
		if commandStatesWrite(cmd) {
			t.Fatalf("read-only command mentioning .gates misjudged as a write: %q", cmd)
		}
		if mainAgentCommandBlocked(t, cmd) {
			t.Fatalf("read-only command mentioning .gates misjudged as a code/state write: %q", cmd)
		}
	}
	writing := []string{
		"git add .gates/results/x.json",
		"git commit -m x",
		"echo x > .gates/cases/blackbox.md",
		"tee .gates/results/x.md",
		"echo x > internal/code.go",
	}
	for _, cmd := range writing {
		if !commandStatesWrite(cmd) {
			t.Fatalf("real write to .gates/code not detected: %q", cmd)
		}
		if !mainAgentCommandBlocked(t, cmd) {
			t.Fatalf("real write to .gates/code not detected by main-thread judge: %q", cmd)
		}
	}
}

// writeActiveRunState writes a minimal active run state carrying a registered
// requirement artifact set (requirements.md, design.md) at root, matching the
// shape the hook probes.
func writeActiveRunState(t *testing.T, root string) {
	writeRunStateForWriteBlock(t, root, "ACTIVE", "PREPARED")
}

func writePreDevelopmentRunState(t *testing.T, root string) {
	writeRunStateForWriteBlock(t, root, "ACTIVE", "PENDING")
}

func writeRunStateForWriteBlock(t *testing.T, root, runStatus, developmentStatus string) {
	writeCurrentHookFixture(t, root, "wb-test", runStatus == "ACTIVE", developmentStatus != "PENDING", "", "")
}

func writeCurrentHookFixture(t *testing.T, root, runID string, active, started bool, transcript, session string) {
	t.Helper()
	saveHookFixture(t, root, hookFixtureState(t, runID, active, started, transcript, session), 0)
}

func hookFixtureState(t *testing.T, runID string, active, started bool, transcript, session string) *workflow.State {
	t.Helper()
	phase := workflow.PhaseDevelopmentParallel
	if !active {
		phase = workflow.PhaseTerminal
	}
	view, err := workflow.NewPlanningState(definition.DefinitionVersion(definition.WorkflowDefinitionVersion), phase)
	if err != nil {
		t.Fatal(err)
	}
	state := workflow.NewState(*view)
	state.RunID = runID
	state.OwnerTranscript = transcript
	state.OwnerSession = session
	state.RequirementRevisions = []workflow.ConfirmedRevision{{Revision: "r1"}}
	state.IntakeConfirmationReceipt = &workflow.IntakeConfirmationReceipt{RequirementRevision: "r1", Artifacts: []workflow.IntakeArtifact{{Path: "requirements.md", Revision: "r1"}, {Path: "design.md", Revision: "r1"}}}
	if started {
		state.DispatchBindings["development"] = workflow.WorkBinding{RequirementRevision: "r1", PlanRequest: "confirmed-plan", BatchID: "owned-work"}
	}
	return state
}

func saveHookFixture(t *testing.T, root string, state *workflow.State, revision uint64) uint64 {
	t.Helper()
	store, err := persistence.NewStore(filepath.Join(root, ".gates", "engine", state.RunID), persistence.Config{PackageDigest: "sha256:hook-fixture", DefinitionSource: "definitions/workflow.json", InstalledTargetIdentity: "hook-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.Save(persistence.Transaction{ExpectedRevision: revision, ExpectedFingerprint: "fixture", CollectFingerprint: func() (string, error) { return "fixture", nil }, Content: state})
	if err != nil {
		t.Fatal(err)
	}
	return saved.Revision
}

func TestWriteBlockRetainsCompletedDevelopmentScope(t *testing.T) {
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "completed-work", true, true, "", "")
	scope := activeRunScope(root, map[string]runScope{})
	if !scope.development || scope.root != root || len(scope.artifacts) != 2 {
		t.Fatalf("completed development scope: %+v", scope)
	}

}

// TestExplicitBashWriteTargetsSkipsRedirectTargets checks that 重定向目标
// 不能被当成 cp/install/mv/tee/touch/rm 的实参。cp internal/code.go
// internal/out.go > /dev/null 的真目标必须是 internal/out.go，而不是重定向目标
// /dev/null（read-only 重定向已由 redirectWriteTargets 排除，token 循环不得再捡回）。
func TestExplicitBashWriteTargetsSkipsRedirectTargets(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"cp internal/code.go internal/out.go > /dev/null", []string{"internal/out.go"}},
		{"cp a.go b.go 2> /dev/null", []string{"b.go"}},
		{"cp a.go b.go 2>/dev/null", []string{"b.go"}},
		{"install src.c internal/out.c > /dev/null", []string{"internal/out.c"}},
		{"tee .gates/x > /dev/null", []string{".gates/x"}},
		{"touch a > NUL", []string{"a"}},
	} {
		got, _ := bashWriteTargets(tc.command, root)
		if len(got) != len(tc.want) {
			t.Fatalf("%q: targets=%v, want %v", tc.command, got, tc.want)
		}
		for i := range got {
			if got[i] != filepath.Join(root, tc.want[i]) {
				t.Fatalf("%q: targets=%v, want %v", tc.command, got, tc.want)
			}
		}
	}
}

// TestVCSWriteMarkersCoverGitSvnP4 verifies the write-wall treats all three VCS
// backends (git / svn / p4) as VCS state writes, not just git.
func TestVCSWriteMarkersCoverGitSvnP4(t *testing.T) {
	writeCommands := []string{
		"git commit -m x",
		"svn commit -m x",
		"svn ci -m x",
		"p4 submit -d x",
		"svn add foo.txt",
		"p4 add foo.txt",
		"p4 edit foo.txt",
		"svn delete foo.txt",
		"p4 delete foo.txt",
		"svn move a.txt b.txt",
		"p4 move a.txt b.txt",
		"svn copy a.txt b.txt",
		"p4 copy a.txt b.txt",
		"svn merge x",
		"p4 integrate x",
		"svn revert foo.txt",
		"p4 revert foo.txt",
		"p4 shelve -c 123",
		"svn import foo.txt",
		"svn propset svn:keywords foo.txt",
	}
	for _, cmd := range writeCommands {
		if !isVCSWriteCommand(cmd) {
			t.Errorf("VCS write not detected: %q", cmd)
		}
		if !commandStatesWrite(cmd) {
			t.Errorf("commandStatesWrite missed VCS write: %q", cmd)
		}
		if !mainAgentCommandBlocked(t, cmd) {
			t.Errorf("main agent wall missed VCS write: %q", cmd)
		}
	}
	readOnly := []string{
		"git status --short",
		"git log --oneline -3",
		"svn status",
		"svn log -l 3",
		"p4 changes -m 3",
		"p4 files //depot/...",
		"git diff HEAD",
	}
	for _, cmd := range readOnly {
		if isVCSWriteCommand(cmd) {
			t.Errorf("read-only VCS query misjudged as write: %q", cmd)
		}
	}
}

func TestWriteBlockUsesActualCommandDestinations(t *testing.T) {
	root := filepath.Join(t.TempDir(), "active repo")
	outside := filepath.Join(t.TempDir(), "outside code.go")
	writeCurrentHookFixture(t, root, "actual-targets", true, true, "", "owner-session")
	code := filepath.Join(root, "code file.go")
	doc := filepath.Join(root, "notes.md")
	for path, body := range map[string]string{code: "package source\n", doc: "Document source\n", filepath.Join(root, "README.md"): "git commit and cp documentation\n"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	directory := filepath.Join(root, "internal")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, command, role string
		deny                bool
	}{
		{"quoted code target", fmt.Sprintf("printf 'package main\\n' > %q", code), "", true},
		{"quoted outside target", fmt.Sprintf("printf 'package main\\n' > %q", outside), "", false},
		{"copy code to document", fmt.Sprintf("cp %q %q", code, doc), "", false},
		{"copy document to code", fmt.Sprintf("cp %q %q", doc, code), "", true},
		{"install code to document", fmt.Sprintf("install %q %q", code, doc), "", false},
		{"copy code into directory", fmt.Sprintf("cp %q %q", code, directory), "", true},
		{"copy document into directory", fmt.Sprintf("cp %q %q", doc, directory), "", false},
		{"move removes code source", fmt.Sprintf("mv %q %q", code, outside), "", true},
		{"read-only VCS mention", "rg 'git commit' README.md", "product-review", false},
		{"read-only file tool mention", "rg 'cp code.go' README.md", "product-review", false},
		{"unquoted literal VCS words", "printf git commit", "product-review", false},
		{"git commit", "git commit -m 'current change'", "", true},
		{"svn commit", "svn commit", "", true},
		{"p4 submit", "p4 submit", "", true},
		{"sudo prefix", "sudo git add code.go", "", true},
		{"sudo user prefix", "sudo -u owner git commit -m change", "", true},
		{"environment prefix", "env NAME=value git add code.go", "", true},
		{"command prefix", "command /usr/bin/git add code.go", "", true},
		{"compound VCS write", "git status && git add code.go", "", true},
		{"adjacent compound VCS write", "git status;git add code.go", "", true},
		{"compound file write", "printf note && touch code.go", "", true},
		{"in-place source edit", "sed -i 's/a/b/' code.go", "", true},
		{"read-only source transform", "sed 's/a/b/' code.go", "product-review", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": tc.command}}
			if tc.role != "" {
				payload["agent_type"] = tc.role
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			decision, err := Hook(testDependencies(), body)
			if err != nil {
				t.Fatal(err)
			}
			if (decision.PermissionDecision == "deny") != tc.deny {
				t.Fatalf("actual command destination %q: deny=%t decision=%+v", tc.command, tc.deny, decision)
			}
		})
	}
}

func TestWriteBlockKeepsCLIArgumentsAndShellWritesSeparate(t *testing.T) {
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "cli-arguments", true, true, "", "owner-session")
	for _, tc := range []struct{ name, command, role, want string }{
		{"main code with CLI name", "printf 'package main\\n// %s\\n' formal-gates > main.go", "", "deny"},
		{"reviewer output with CLI name", "echo formal-gates > README.md", "product-review", "deny"},
		{"actual CLI main", "formal-gates workflow snapshot --root . --run-id x --dispatch d", "", "allow"},
		{"actual CLI reviewer", "formal-gates workflow snapshot --root . --run-id x --dispatch d", "product-review", "allow"},
		{"CLI then code output", "formal-gates workflow snapshot --root . --run-id x; printf 'package main' > main.go", "", "deny"},
		{"CLI then VCS write", "formal-gates workflow snapshot --root . --run-id x && git commit -m change", "", "deny"},
		{"CLI output writes code", "formal-gates workflow snapshot --root . --run-id x > main.go", "", "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "agent_type": tc.role, "tool_name": "Bash", "tool_input": map[string]any{"command": tc.command}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := Hook(testDependencies(), raw, "codex")
			if err != nil {
				t.Fatal(err)
			}
			if got.PermissionDecision != tc.want {
				t.Fatalf("command=%q: got %s (%s), want %s", tc.command, got.PermissionDecision, got.Reason, tc.want)
			}
		})
	}
}

// TestWriteBlockFreezesConfirmedMaterialFromRunStart covers confirmed material
// across every write form that states it and every caller: before development it is rejected before
// the write with its file, run and frozen revision, and it is writable once the
// run's requirement change is open.
func TestWriteBlockFreezesConfirmedMaterialFromRunStart(t *testing.T) {
	root := t.TempDir()
	state := hookFixtureState(t, "frozen-run", true, false, "", "owner-session")
	revision := saveHookFixture(t, root, state, 0)
	patch := "*** Begin Patch\n*** Update File: requirements.md\n@@\n-a\n+b\n*** End Patch\n"
	for _, tc := range []struct {
		name  string
		input map[string]any
		deny  bool
	}{
		{"file tool", map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(root, "requirements.md")}}, true},
		{"relative file tool", map[string]any{"tool_name": "Edit", "tool_input": map[string]any{"file_path": "design.md"}}, true},
		{"reviewer", map[string]any{"tool_name": "Write", "agent_type": "product-review", "tool_input": map[string]any{"file_path": "design.md"}}, true},
		{"other conversation", map[string]any{"tool_name": "Write", "session_id": "other-session", "tool_input": map[string]any{"file_path": "design.md"}}, true},
		{"shell append", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "echo instance >> design.md"}}, true},
		{"shell after cd", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "cd notes && echo instance >> ../requirements.md"}}, true},
		{"script", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": `python -c "from pathlib import Path; Path('requirements.md').write_text('changed')"`}}, true},
		{"stdin script", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "python - <<'PY'\nfrom pathlib import Path\nPath('design.md').write_text('changed')\nPY"}}, true},
		{"node script", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": `node -e "require('fs').writeFileSync('requirements.md', 'changed')"`}}, true},
		{"node unknown target", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": `node -e "require('fs').writeFileSync(getTarget(), 'changed')"`}}, false},
		{"powershell script", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": `powershell -Command "Set-Content -LiteralPath requirements.md -Value 'changed'"`}}, true},
		{"powershell unknown target", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": `pwsh -Command "Set-Content -LiteralPath $target -Value 'changed'"`}}, false},
		{"read script", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": `python -c "from pathlib import Path; print(Path('requirements.md').read_text())"`}}, false},
		{"native patch", map[string]any{"tool_name": "apply_patch", "tool_input": patch}, true},
		{"unfrozen document", map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": "notes.md"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.input["cwd"] = root
			if tc.input["session_id"] == nil {
				tc.input["session_id"] = "owner-session"
			}
			body, err := json.Marshal(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			decision, err := Hook(testDependencies(), body)
			if err != nil {
				t.Fatal(err)
			}
			if (decision.PermissionDecision == "deny") != tc.deny {
				t.Fatalf("deny=%t decision=%+v", tc.deny, decision)
			}
			if tc.deny && (!strings.Contains(decision.Reason, "frozen-run") || !strings.Contains(decision.Reason, "r1") || !strings.Contains(decision.Reason, "REQUEST_REQUIREMENT_CHANGE")) {
				t.Fatalf("rejection does not name the run, frozen revision and requirement change: %s", decision.Reason)
			}
		})
	}
	if err := FrozenMaterialWrite(root, filepath.Join(root, "requirements.md")); err == nil || !strings.Contains(err.Error(), "requirements.md") {
		t.Fatalf("program write to frozen material was not rejected: %v", err)
	}

	state.PendingAsks["requirement-change"] = workflow.PendingAsk{RequestID: "requirement-change", Control: workflow.ControlRequestRequirementChange}
	saveHookFixture(t, root, state, revision)
	body, err := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Write", "tool_input": map[string]any{"file_path": "requirements.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if decision, err := Hook(testDependencies(), body); err != nil || decision.PermissionDecision != "allow" {
		t.Fatalf("open requirement change did not allow its formal file: %+v %v", decision, err)
	}
	if err := FrozenMaterialWrite(root, filepath.Join(root, "requirements.md")); err != nil {
		t.Fatalf("open requirement change did not allow the program write: %v", err)
	}
	for _, command := range []string{
		`python -c "from pathlib import Path; Path('requirements.md').write_text('revision')"`,
		`node -e "require('fs').writeFileSync('requirements.md', 'revision')"`,
		`pwsh -Command "Set-Content -LiteralPath requirements.md -Value 'revision'"`,
	} {
		body, err = json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": command}})
		if err != nil {
			t.Fatal(err)
		}
		if decision, err := Hook(testDependencies(), body); err != nil || decision.PermissionDecision != "allow" {
			t.Fatalf("open requirement change did not allow %s: %+v %v", command, decision, err)
		}
	}
}

// TestWriteBlockFollowsCdOutsideActiveRoot covers writes after cd: a line that
// works only outside the active root is allowed, and any write stated inside it
// keeps the wall.
func TestWriteBlockFollowsCdOutsideActiveRoot(t *testing.T) {
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "cd-run", true, true, "", "owner-session")
	outside := filepath.ToSlash(t.TempDir())
	inside := filepath.ToSlash(filepath.Join(root, "internal"))
	for _, tc := range []struct {
		name, command string
		deny          bool
	}{
		{"write after cd outside", fmt.Sprintf("cd '%s' && mkdir -p project && printf 'package main' > project/main.go", outside), false},
		{"commit after cd outside", fmt.Sprintf("cd '%s' && git init && git add . && git commit -m base", outside), false},
		{"return inside", fmt.Sprintf("cd '%s' && touch main.go; cd '%s' && touch code.go", outside, inside), true},
		{"cd inside", fmt.Sprintf("cd '%s' && printf 'package main' > code.go", inside), true},
		{"unknown directory", "cd \"$PROJECT\" && printf 'package main' > main.go", false},
		{"absolute path after an unknown directory", fmt.Sprintf("cd \"$PROJECT\" && printf 'package main' > '%s/code.go'", inside), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": tc.command}})
			if err != nil {
				t.Fatal(err)
			}
			decision, err := Hook(testDependencies(), body)
			if err != nil {
				t.Fatal(err)
			}
			if (decision.PermissionDecision == "deny") != tc.deny {
				t.Fatalf("command=%q deny=%t decision=%+v", tc.command, tc.deny, decision)
			}
		})
	}
}

func TestWriteBlockCommonShellDestinations(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	outside := filepath.ToSlash(t.TempDir())
	t.Setenv("TEMP", outside)
	for _, command := range []string{
		"cat >> notes.md <<'EOF'\nrequirements.md is mentioned as evidence > unchanged\nEOF",
		"tee -a notes.md <<'EOF'\nrequirements.md is evidence\nEOF",
		`sed -i 's/old/new/g' "` + outside + `/notes.md"`,
		`echo probe > "$TEMP/guard-probe.txt"`,
		`codex exec -o "$TEMP/result.md" - < request.md > "$TEMP/output.log" 2>&1`,
		`codex exec -o "$TEMP/result.md" - < request.md`,
	} {
		body, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": command}})
		decision, err := Hook(testDependencies(), body)
		if err != nil || decision.PermissionDecision != "allow" {
			t.Errorf("%s: %+v %v", command, decision, err)
		}
	}
}

func TestWriteBlockCommonShellWritesStayOwned(t *testing.T) {
	root := t.TempDir()
	writeActiveRunState(t, root)
	outside := filepath.ToSlash(t.TempDir())
	for _, command := range []string{
		`sed -i 's/old/new/g' main.go`,
		`codex exec -o main.go - < request.md > "` + outside + `/output.log" 2>&1`,
		"tee requirements.md <<'EOF'\nordinary text\nEOF",
	} {
		body, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "tool_input": map[string]any{"command": command}})
		decision, err := Hook(testDependencies(), body)
		if err != nil || decision.PermissionDecision != "deny" {
			t.Errorf("%s: %+v %v", command, decision, err)
		}
	}
}

func TestWriteBlockMixedRootTargets(t *testing.T) {
	root, outside := t.TempDir(), filepath.ToSlash(t.TempDir())
	writeCurrentHookFixture(t, root, "mixed-root", true, true, "", "owner-session")
	for _, tc := range []struct {
		command string
		deny    bool
	}{
		{`echo record >> notes.md`, false},
		{fmt.Sprintf(`echo source > "%s/other.go"`, outside), false},
		{fmt.Sprintf(`echo record >> notes.md; echo source > "%s/other.go"`, outside), false},
		{fmt.Sprintf(`echo source > "%s/other.go"; touch main.go`, outside), true},
		{fmt.Sprintf(`echo record >> notes.md; cd '%s'; git add .`, outside), false},
		{`echo record >> notes.md; git add .`, true},
		{`touch "$UNKNOWN_TARGET"`, false},
		{`touch "$UNKNOWN_TARGET" main.go`, true},
	} {
		body, _ := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": tc.command}})
		got, err := Hook(testDependencies(), body)
		t.Logf("%s => %s (%s)", tc.command, got.PermissionDecision, got.Reason)
		if err != nil || (got.PermissionDecision == "deny") != tc.deny {
			t.Errorf("want deny=%t: %+v %v", tc.deny, got, err)
		}
	}
}

func TestWriteBlockPythonOpenArguments(t *testing.T) {
	root := t.TempDir()
	state := hookFixtureState(t, "python-open", true, false, "", "owner-session")
	revision := saveHookFixture(t, root, state, 0)
	for _, tc := range []struct {
		source string
		writes bool
	}{
		{`with open('requirements.md', encoding='utf-8', mode='a') as output: output.write(' appended')`, true},
		{`open('requirements.md', 'w', encoding='utf-8').write('changed')`, true},
		{`open(file='requirements.md', encoding='utf-8', mode='a').write('changed')`, true},
		{`open(mode='a', file='requirements.md', encoding='utf-8').write('changed')`, true},
		{`import io; io.open('requirements.md', encoding='utf-8', mode='r+').write('changed')`, true},
		{`from pathlib import Path; Path('requirements.md').open(encoding='utf-8', mode='a').write('changed')`, true},
		{`from pathlib import Path; target = Path('requirements.md'); target.open(encoding='utf-8', mode='a').write('changed')`, true},
		{`from pathlib import Path; print(Path('requirements.md').open().read())`, false},
		{`open('requirements.md', buffering=1, errors='strict', mode='a', encoding='utf-8').write('changed')`, true},
		{`print(open('requirements.md', encoding='utf-8').read())`, false},
		{`print(open('requirements.md', encoding='utf-8', mode='r').read())`, false},
	} {
		command := `python -c "` + tc.source + `"`
		payload := map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": command}}
		body, _ := json.Marshal(payload)
		got, err := Hook(testDependencies(), body)
		t.Logf("%s => %s", command, got.PermissionDecision)
		if err != nil || (got.PermissionDecision == "deny") != tc.writes {
			t.Errorf("want write=%t: %+v %v", tc.writes, got, err)
		}
		write, detected := hookWriteTargets(payload)
		if tc.writes != detected || tc.writes && (len(write.files) != 1 || write.files[0] != filepath.Join(root, "requirements.md")) {
			t.Errorf("observer detected=%t targets=%v; want write=%t", detected, write.files, tc.writes)
		}
	}
	state.PendingAsks["requirement-change"] = workflow.PendingAsk{RequestID: "requirement-change", Control: workflow.ControlRequestRequirementChange}
	saveHookFixture(t, root, state, revision)
	body, _ := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": `python -c "with open('requirements.md', encoding='utf-8', mode='a') as output: output.write(' appended')"`}})
	if got, err := Hook(testDependencies(), body); err != nil || got.PermissionDecision != "allow" {
		t.Fatalf("requirement change: %+v %v", got, err)
	}
}

func mainAgentCommandBlocked(t *testing.T, command string) bool {
	t.Helper()
	root := t.TempDir()
	targets, vcsTargets := writeTargets(writeBlockPayload{cwd: root}, command)
	return (runScope{root: root}).mainAgentWriteBlocked(hookWrite{files: targets, worktrees: vcsTargets})
}

func TestWriteBlockPythonAppendExecution(t *testing.T) {
	python, err := exec.LookPath("python")
	if err != nil {
		t.Skip("Python is required for script execution")
	}
	root := t.TempDir()
	writeCurrentHookFixture(t, root, "frozen-append", true, false, "", "owner-session")
	path := filepath.Join(root, "requirements.md")
	if err := os.WriteFile(path, []byte("frozen"), 0600); err != nil {
		t.Fatal(err)
	}
	source := "with open('requirements.md', encoding='utf-8', mode='a') as output: output.write(' appended')"
	body, _ := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": "python -c \"" + source + "\""}})
	got, err := Hook(testDependencies(), body)
	if err != nil {
		t.Fatal(err)
	}
	if got.PermissionDecision == "allow" {
		command := exec.Command(python, "-c", source)
		command.Dir = root
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("execution=%s err=%v", output, err)
		}
	}
	content, err := os.ReadFile(path)
	t.Logf("hook=%s content=%s err=%v", got.PermissionDecision, content, err)
	if got.PermissionDecision != "deny" || err != nil || string(content) != "frozen" {
		t.Fatal("frozen material append allowed")
	}
}
