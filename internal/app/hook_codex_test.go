package app

import (
	"encoding/json"
	"formal-gates/internal/commandline"
	"formal-gates/internal/host"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestHookResponseCodexFormat(t *testing.T) {
	// Codex 的 allow 是 no-op：输出空（nil），不能输出 permissionDecision:"allow"。
	if resp := host.HookResponse("codex", allowHook("ok")); resp != nil {
		t.Fatalf("codex allow should be nil (no output), got %#v", resp)
	}

	deny, _ := json.Marshal(host.HookResponse("codex", denyWrite("blocked")))
	if !strings.Contains(string(deny), `"decision":"block"`) ||
		!strings.Contains(string(deny), `"reason":"blocked"`) {
		t.Fatalf("codex deny should carry top-level decision:block + reason, got %s", deny)
	}
	if strings.Contains(string(deny), `"hookSpecificOutput"`) || strings.Contains(string(deny), `"permissionDecision"`) {
		t.Fatalf("codex deny should not use the nested permission protocol, got %s", deny)
	}
}

func TestHookResponseZCodeFormat(t *testing.T) {
	if resp := host.HookResponse("zcode", allowHook("ok")); resp != nil {
		t.Fatalf("zcode allow should be nil (no output), got %#v", resp)
	}
	deny, _ := json.Marshal(host.HookResponse("z-code", denyWrite("blocked")))
	for _, expected := range []string{`"hookSpecificOutput"`, `"hookEventName":"PreToolUse"`, `"permissionDecision":"deny"`, `"permissionDecisionReason":"blocked"`} {
		if !strings.Contains(string(deny), expected) {
			t.Fatalf("zcode deny missing %s: %s", expected, deny)
		}
	}
	decision := denyWrite("blocked")
	if got := host.HookExitCode("zcode", decision); got != 2 {
		t.Fatalf("zcode deny should use documented exit-2 shortcut, got %d", got)
	}
	if got := host.HookExitCode("zcode", allowHook("ok")); got != 0 {
		t.Fatalf("zcode allow should exit 0, got %d", got)
	}
}

func TestHookReadsTargetsWhereEachNativeToolStatesThem(t *testing.T) {
	root := t.TempDir()
	stated := filepath.Join(root, "notes.md")
	for _, tc := range []struct {
		name, tool string
		input      any
		want       hookWrite
	}{
		{"Codex shell writing a file", "exec", map[string]any{"command": "echo x > notes.md"}, hookWrite{files: []string{stated}}},
		{"Codex shell writing the working copy", "exec", map[string]any{"command": "git add -A"}, hookWrite{worktrees: []string{root}}},
		{"Codex shell reading", "exec", map[string]any{"command": "ls -la"}, hookWrite{}},
		{"unknown shell tool", "unknown-tool", map[string]any{"command": "git add -A"}, hookWrite{worktrees: []string{root}}},
		{"patch", "apply_patch", "*** Begin Patch\n*** Add File: notes.md\n+x\n*** End Patch\n", hookWrite{files: []string{stated}}},
		{"file tool", "Edit", map[string]any{"file_path": "notes.md"}, hookWrite{files: []string{stated}}},
		{"file viewer with a command word", "view_file", map[string]any{"command": "view", "path": "notes.md"}, hookWrite{}},
	} {
		tc.want.cwd = root
		write, detected := hookWriteTargets(map[string]any{"cwd": root, "tool_name": tc.tool, "tool_input": tc.input})
		if detected != (len(tc.want.files)+len(tc.want.worktrees) != 0) || !reflect.DeepEqual(write, tc.want) {
			t.Errorf("%s: %+v detected=%t, want %+v", tc.name, write, detected, tc.want)
		}
	}
}

func TestFileChangeTargetsCodeOrRunStatePrefixed(t *testing.T) {
	// 带前缀/全路径的文件变更命令也要被识别，不能只认裸首 token。
	if !mainAgentCommandBlocked(t, "sudo cp template.txt internal/code.go") {
		t.Fatalf("sudo cp code.go should be detected")
	}
	if !mainAgentCommandBlocked(t, "/usr/bin/cp template.txt internal/code.go") {
		t.Fatalf("/usr/bin/cp code.go should be detected")
	}
	if mainAgentCommandBlocked(t, "npm install -g pkg") {
		t.Fatalf("npm install should not be detected as file change")
	}
}

func TestQuoteCommandArg(t *testing.T) {
	if got := commandline.QuoteArg("C:/no/space.exe"); got != "C:/no/space.exe" {
		t.Fatalf("no-space path should be unquoted, got %q", got)
	}
	want := `'C:/with space/formal-gates.exe'`
	if runtime.GOOS == "windows" {
		want = `"C:/with space/formal-gates.exe"`
	}
	if got := commandline.QuoteArg("C:/with space/formal-gates.exe"); got != want {
		t.Fatalf("space path should be quoted, got %q", got)
	}
}
