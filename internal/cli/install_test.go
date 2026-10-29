package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/testkit"
)

// A plain candidate may not select its own explicit transaction path as a
// stable launcher in a fresh namespace. The subprocess supplies its actual
// invocation; positive CLI fixtures supply the normal registered launcher.
func TestRunInstallRejectsUnregisteredCandidateLauncher(t *testing.T) {
	t.Parallel()
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate CLI test source")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "..", ".."))
	candidate := filepath.Join(t.TempDir(), "candidate", installTestBinaryName())
	if err := os.MkdirAll(filepath.Dir(candidate), 0o700); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", candidate, "./cmd/formal-gates")
	build.Dir = repoRoot
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("candidate build failed: %v\n%s", err, output)
	}
	home := t.TempDir()
	project := t.TempDir()
	command := exec.Command(candidate, "install", "--source", t.TempDir(), "--host", "claude", "--scope", "project", "--project", project, "--binary-target", candidate, "--skip-hooks", "--force")
	command.Env = environmentWithOverrides(hostFilteredEnv(nil), map[string]string{
		"HOME": home, "USERPROFILE": home, "GOCACHE": t.TempDir(),
	})
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "UNREGISTERED_INSTALL") || !strings.Contains(string(output), "is not registered") {
		t.Fatalf("unregistered candidate launcher was not fenced: err=%v output=%s", err, output)
	}
	if _, statErr := os.Stat(filepath.Join(project, ".claude", "skills", "formal-gates")); !os.IsNotExist(statErr) {
		t.Fatalf("candidate rejection left an install target: %v", statErr)
	}
}

func TestRunInstallProjectCopiesInstallablePackage(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source v1")
	for _, ext := range []string{".ps1", ".psm1", ".psd1", ".py", ".pyc", ".pyo", ".sh", ".bash", ".bat", ".cmd", ".js", ".mjs", ".cjs"} {
		mustWriteCLI(t, filepath.Join(source, "references", "helper"+ext), "script "+ext+"\n")
	}
	// The candidate driver differs from the program's own source, so the
	// installed hook module can only come from the candidate package.
	candidateDriver := "// candidate Claude worker driver\n" + readFile(t, filepath.Join(source, "internal", "validate", "claude_worker.js"))
	mustWriteCLI(t, filepath.Join(source, "internal", "validate", "claude_worker.js"), candidateDriver)
	project := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install",
		"--source", source,
		"--host", "claude",
		"--scope", "project",
		"--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})

	if code != 0 {
		t.Fatalf("expected install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	target := filepath.Join(project, ".claude", "skills", "formal-gates")
	assertFileContains(t, filepath.Join(target, "SKILL.md"), "source v1")
	if _, err := os.Stat(filepath.Join(target, "bin", installTestBinaryName())); err != nil {
		t.Fatalf("expected native binary copied: %v", err)
	}
	assertFileContains(t, filepath.Join(target, "prompts", "reviewer-base.md"), "reviewer base")
	assertFileContains(t, filepath.Join(target, "prompts", "actions", "sample-action.md"), "sample action")
	assertFileContains(t, filepath.Join(target, "prompts", "actions", "qa-design-blackbox.md"), "黑盒在从基线")
	assertInstalledActionPayloads(t, source, target)
	assertFileContains(t, filepath.Join(target, "gates", "sample-gate.md"), "sample gate")
	for _, installedPackageEntry := range []string{"go.mod", "cmd", "internal", ".github"} {
		if _, err := os.Stat(filepath.Join(target, installedPackageEntry)); err != nil {
			t.Fatalf("installed package entry %q was not copied: %v", installedPackageEntry, err)
		}
	}
	// The Claude target is also a plugin directory whose hook module is the
	// candidate package's Claude worker driver.
	assertInstalledScriptInventory(t, source, target, map[string]string{
		filepath.FromSlash("hooks/native_worker.js"): candidateDriver,
	})
}

func TestRunInstallCopiesPromptCatalogForEveryHost(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, tc := range []struct {
		host      string
		targetRel string
	}{
		{host: "claude", targetRel: ".claude/skills/formal-gates"},
		{host: "codex", targetRel: ".codex/skills/formal-gates"},
		{host: "cursor", targetRel: ".cursor/formal-gates"},
		{host: "dsh", targetRel: ".dsh/skills/formal-gates"},
		{host: "zcode", targetRel: ".zcode/skills/formal-gates"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			source := writeInstallSource(t, "source")
			project := t.TempDir()
			var stdout, stderr bytes.Buffer
			code := runInstalledFixture(t, []string{
				"install", "--source", source, "--host", tc.host, "--scope", "project",
				"--project", project, "--skip-hooks",
			}, IO{Stdout: &stdout, Stderr: &stderr})
			if code != 0 {
				t.Fatalf("expected install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			target := filepath.Join(project, filepath.FromSlash(tc.targetRel))
			assertFileContains(t, filepath.Join(target, "prompts", "reviewer-base.md"), "reviewer base")
			assertFileContains(t, filepath.Join(target, "prompts", "actions", "sample-action.md"), "sample action")
			assertFileContains(t, filepath.Join(target, "prompts", "actions", "qa-design-blackbox.md"), "黑盒在从基线")
			assertInstalledActionPayloads(t, source, target)
			assertFileContains(t, filepath.Join(target, "gates", "sample-gate.md"), "sample gate")
			assertInstalledScriptInventory(t, source, target, nil)
		})
	}
}

func TestRunInstallConfiguresHooksByDefaultForEveryHostAndScope(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, tc := range []struct {
		name      string
		host      string
		configRel string
		preEvent  string
		hookArgs  string
		start     string
		stop      string
	}{
		{name: "claude", host: "claude", configRel: ".claude/settings.json", preEvent: "PreToolUse", hookArgs: "hook decide", start: "SubagentStart", stop: "SubagentStop"},
		{name: "codex", host: "codex", configRel: ".codex/hooks.json", preEvent: "PreToolUse", hookArgs: "hook decide --provider codex", start: "SubagentStart", stop: "SubagentStop"},
		{name: "cursor", host: "cursor", configRel: ".cursor/hooks.json", preEvent: "preToolUse", hookArgs: "hook decide", start: "subagentStart", stop: "subagentStop"},
	} {
		for _, scope := range []string{"global", "project"} {
			t.Run(tc.name+"/"+scope, func(t *testing.T) {
				source := writeInstallSource(t, "source")
				installRoot := t.TempDir()
				args := []string{
					"install",
					"--source", source,
					"--host", tc.host,
					"--scope", scope,
				}
				if scope == "global" {
					t.Setenv("HOME", installRoot)
					t.Setenv("USERPROFILE", installRoot)
				} else {
					args = append(args, "--project", installRoot)
				}
				configPath := filepath.Join(installRoot, filepath.FromSlash(tc.configRel))
				writeOldHookConfig(t, configPath, tc.host)
				var stdout, stderr bytes.Buffer

				code := runInstalledFixture(t, args, IO{Stdout: &stdout, Stderr: &stderr})

				if code != 0 {
					t.Fatalf("expected install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
				if !strings.Contains(stdout.String(), "formal-gates hooks configured for "+tc.host) {
					t.Fatalf("expected hook success output, got %q", stdout.String())
				}
				raw := readFile(t, configPath)
				if strings.Contains(raw, ".ps1") {
					t.Fatalf("hook config still contains PowerShell command: %s", raw)
				}
				for _, expected := range []string{
					"keep-non-formal-hook",
					"bin",
					installTestBinaryName(),
				} {
					if !strings.Contains(raw, expected) {
						t.Fatalf("hook config missing %q: %s", expected, raw)
					}
				}
				if !strings.Contains(raw, tc.hookArgs) {
					t.Fatalf("hook config missing %q: %s", tc.hookArgs, raw)
				}
				if strings.Contains(raw, "receipt capture") || strings.Contains(raw, "lifecycle capture") {
					t.Fatalf("hook config still contains removed receipt lifecycle command: %s", raw)
				}
				hooks := readHooksMap(t, configPath)
				if _, ok := hooks[tc.preEvent]; !ok {
					t.Fatalf("expected hook event %s in %s", tc.preEvent, raw)
				}
				for _, event := range []string{tc.start, tc.stop} {
					if entries, ok := hooks[event].([]any); ok && len(entries) != 0 {
						t.Fatalf("retired lifecycle hook event %s in %s", event, raw)
					}
				}
				for _, command := range hookCommands(hooks) {
					if strings.Contains(command, `\`) {
						t.Fatalf("hook command should use slash paths for shell compatibility: %s", command)
					}

				}
			})
		}
	}
}

func TestRunInstallConfiguresZCodeGlobalHookAndProjectGuidance(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	configPath := filepath.Join(home, ".zcode", "cli", "config.json")
	writeJSONFile(t, configPath, map[string]any{
		"hooks": map[string]any{
			"enabled": false,
			"events": map[string]any{
				"PostToolUse": []any{map[string]any{
					"matcher": "*",
					"hooks":   []any{map[string]any{"type": "process", "command": "echo keep-zcode-hook"}},
				}},
			},
		},
	})
	var stdout, stderr bytes.Buffer
	if code := runInstalledFixture(t, []string{"install", "--source", source, "--host", "zcode", "--scope", "global", "--force"}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("ZCode global install failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	assertFileContains(t, filepath.Join(home, ".zcode", "skills", "formal-gates", "SKILL.md"), "source")
	assertManagedRuleState(t, filepath.Join(home, ".zcode", "AGENTS.md"), false)
	raw := readFile(t, configPath)
	for _, expected := range []string{"keep-zcode-hook", "PreToolUse", "--provider", "zcode"} {
		if !strings.Contains(raw, expected) {
			t.Fatalf("ZCode config missing %q: %s", expected, raw)
		}
	}
	if strings.Contains(raw, ".ps1") || strings.Contains(raw, `"lifecycle"`) || strings.Contains(raw, "PostToolUseFailure") || strings.Contains(raw, "Agent|Task") {
		t.Fatalf("ZCode config contains retired interception: %s", raw)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{"uninstall", "--host", "zcode", "--scope", "global"}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("ZCode global uninstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".zcode", "skills", "formal-gates")); !os.IsNotExist(err) {
		t.Fatalf("ZCode runtime remains after uninstall: %v", err)
	}
	raw = readFile(t, configPath)
	if !strings.Contains(raw, "keep-zcode-hook") || strings.Contains(raw, "lifecycle capture") || strings.Contains(raw, "formal-gates/bin") || !strings.Contains(raw, `"enabled": false`) {
		t.Fatalf("ZCode uninstall did not preserve unrelated hook and remove owned hooks: %s", raw)
	}
	if _, err := os.Stat(configPath + ".formal-gates-state.json"); !os.IsNotExist(err) {
		t.Fatalf("ZCode hook state backup remains after uninstall: %v", err)
	}

	project := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{"install", "--source", source, "--host", "zcode", "--scope", "project", "--project", project, "--force"}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("ZCode project install failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	assertFileContains(t, filepath.Join(project, ".zcode", "skills", "formal-gates", "SKILL.md"), "source")
	assertManagedRuleState(t, filepath.Join(project, "AGENTS.md"), false)
	if _, err := os.Stat(filepath.Join(project, ".zcode", "cli", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("ZCode project install created ignored project hook config: %v", err)
	}
	// Codex and ZCode intentionally share project AGENTS.md. Removing one
	// host must retain the managed block while the other host remains active.
	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{"install", "--source", source, "--host", "codex", "--scope", "project", "--project", project, "--force"}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("Codex project install for shared AGENTS.md failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{"uninstall", "--host", "zcode", "--scope", "project", "--project", project}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("ZCode project uninstall with active Codex failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	assertFileContains(t, filepath.Join(project, "AGENTS.md"), testManagedRuleLatest)
	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{"uninstall", "--host", "codex", "--scope", "project", "--project", project}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("Codex project uninstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(project, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("shared project AGENTS.md remains after both hosts uninstall: %v", err)
	}
}

func TestRunInstallDshProjectInstallsSkillAndRuleWithoutHookPatch(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source")
	project := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runInstalledFixture(t, []string{
		"install", "--source", source, "--host", "dsh", "--scope", "project", "--project", project, "--force",
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("expected dsh project install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	target := filepath.Join(project, ".dsh", "skills", "formal-gates")
	assertFileContains(t, filepath.Join(target, "SKILL.md"), "source")
	assertFileContains(t, filepath.Join(project, "AGENTS.md"), testManagedRuleLatest)
	if strings.Contains(stdout.String(), "hooks configured") {
		t.Fatalf("dsh project install must not claim hook configuration: %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(project, ".dsh", "cordis.patch.yml")); !os.IsNotExist(err) {
		t.Fatalf("dsh project install must not create an inactive patch file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "plugin", "formal-gates.mjs")); !os.IsNotExist(err) {
		t.Fatalf("dsh project install must not install the inactive hook plugin: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{
		"uninstall", "--host", "dsh", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("expected dsh project uninstall to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("dsh project runtime remains after uninstall: %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("dsh project AGENTS.md remains after uninstall: %v", err)
	}
}

func TestRunInstallDshGlobalWritesCordisPatchAndUninstallPreservesOtherRows(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DSH_HOME", "")
	t.Setenv("DSH_PROJECT_DIR", "")
	patchPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	mustWriteCLI(t, patchPath, `# user-owned rows survive
- insert:
    - id: user-plugin
      name: ./other.mjs
      disabled: !!js process.platform === 'win32'
`)
	var stdout, stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install", "--source", source, "--host", "dsh", "--scope", "global", "--force",
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("expected dsh global install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	target := filepath.Join(home, ".dsh", "skills", "formal-gates")
	plugin := filepath.Join(target, "plugin", "formal-gates.mjs")
	if readFile(t, plugin) != readFile(t, filepath.Join(source, "internal", "validate", "dsh_plugin.mjs")) {
		t.Fatal("installed DSH plugin differs from the candidate package driver")
	}
	assertFileContains(t, plugin, "export const name = 'formal-gates-dsh'")
	assertFileContains(t, plugin, "tools/pre-execute")
	patchText := readFile(t, patchPath)
	for _, expected := range []string{
		"insert:",
		"id: formal-gates-dsh",
		"name: ./skills/formal-gates/plugin/formal-gates.mjs",
		"dshHome: !!js dshHomePath()",
		"provider: deepseek-harness",
		"user-plugin",
	} {
		if !strings.Contains(patchText, expected) {
			t.Fatalf("dsh patch missing %q: %s", expected, patchText)
		}
	}
	if strings.Contains(patchText, "skillRoot") {
		t.Fatalf("dsh patch contains unused skillRoot configuration: %s", patchText)
	}
	assertFileContains(t, filepath.Join(home, ".dsh", "AGENTS.md"), testManagedRuleLatest)

	// 重复安装收敛为一条，不再叠加。
	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{
		"install", "--source", source, "--host", "dsh", "--scope", "global", "--force",
	}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("expected reinstall to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if got := strings.Count(readFile(t, patchPath), "formal-gates-dsh"); got != 1 {
		t.Fatalf("dsh patch entry count=%d, want 1: %s", got, readFile(t, patchPath))
	}

	stdout.Reset()
	stderr.Reset()
	if code := runInstalledFixture(t, []string{
		"uninstall", "--host", "dsh", "--scope", "global",
	}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("expected dsh uninstall to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("dsh runtime remains after uninstall: %v", err)
	}
	patchText = readFile(t, patchPath)
	if strings.Contains(patchText, "formal-gates-dsh") || strings.Contains(patchText, "formal-gates.mjs") {
		t.Fatalf("dsh patch row remains after uninstall: %s", patchText)
	}
	if !strings.Contains(patchText, "user-plugin") || !strings.Contains(patchText, "!!js process.platform") {
		t.Fatalf("uninstall changed user-owned patch row: %s", patchText)
	}
	if _, err := os.Stat(filepath.Join(home, ".dsh", "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("dsh global AGENTS.md remains after uninstall: %v", err)
	}
}

func TestRunInstallRejectsRemovedMultiHostAlias(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source")
	project := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install", "--source", source, "--host", "both", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})

	if code == 0 || !strings.Contains(stderr.String(), `unsupported --host "both"`) {
		t.Fatalf("removed multi-host alias was accepted: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRunInstallAndUninstallPreserveUserOwnedFormalGatesCommand(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, host := range []string{"claude", "codex", "cursor"} {
		t.Run(host, func(t *testing.T) {
			source := writeInstallSource(t, "source")
			project := t.TempDir()
			config := testHookConfigPath(project, host, "project")
			writeUserOwnedHookConfig(t, config, host)
			installArgs := []string{"install", "--source", source, "--host", host, "--scope", "project", "--project", project}
			uninstallArgs := []string{"uninstall", "--host", host, "--scope", "project", "--project", project}

			var stdout, stderr bytes.Buffer
			if code := runInstalledFixture(t, installArgs, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
				t.Fatalf("install failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if !containsHookCommand(t, config, "echo formal-gates status") {
				t.Fatalf("install removed the user-owned command: %s", readFile(t, config))
			}

			stdout.Reset()
			stderr.Reset()
			if code := runInstalledFixture(t, uninstallArgs, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
				t.Fatalf("uninstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if !containsHookCommand(t, config, "echo formal-gates status") {
				t.Fatalf("uninstall removed the user-owned command: %s", readFile(t, config))
			}
		})
	}
}

func TestRunCodexForceUpgradeReplacesLegacyGateAndUninstallRemovesBothVariants(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source")
	project := t.TempDir()
	target := testInstallTargetPath(project, "codex")
	config := testHookConfigPath(project, "codex", "project")
	legacyCommand := testNativeHookCommand(target, "hook", "decide")
	oldCurrentCommand := testNativeHookCommand(target, "hook", "decide", "--provider", "codex")
	canonicalHome, err := filepath.EvalSymlinks(os.Getenv("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	stableLauncher := filepath.Join(canonicalHome, ".local", "bin", installTestBinaryName())
	currentCommand := strings.Join([]string{filepath.ToSlash(stableLauncher), "hook", "decide", "--provider", "codex"}, " ")

	mustWriteCLI(t, filepath.Join(target, "SKILL.md"), "legacy runtime without catalog\n")
	writeCodexHookConfig(t, config, legacyCommand, oldCurrentCommand, "echo formal-gates status")

	var stdout, stderr bytes.Buffer
	code := runInstalledFixture(t, []string{
		"install", "--source", source, "--host", "codex", "--scope", "project", "--project", project, "--force",
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("upgrade failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if got := readFile(t, filepath.Join(target, "gates", "sample-gate.md")); got != "sample gate\n" {
		t.Fatalf("upgrade did not install the published gate: %q", got)
	}
	if got := countHookCommand(t, config, legacyCommand); got != 0 {
		t.Fatalf("legacy Codex gate remains after upgrade (%d): %s", got, readFile(t, config))
	}
	if got := countHookCommand(t, config, oldCurrentCommand); got != 0 {
		t.Fatalf("old target-bound Codex gate remains after upgrade (%d): %s", got, readFile(t, config))
	}
	if got := countHookCommand(t, config, currentCommand); got != 1 {
		t.Fatalf("current Codex gate count=%d after upgrade, want 1: %s", got, readFile(t, config))
	}
	if !containsHookCommand(t, config, "echo formal-gates status") {
		t.Fatalf("upgrade removed the user-owned similar command: %s", readFile(t, config))
	}

	writeCodexHookConfig(t, config, legacyCommand, currentCommand, "echo formal-gates status")
	stdout.Reset()
	stderr.Reset()
	code = runInstalledFixture(t, []string{
		"uninstall", "--host", "codex", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("uninstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if got := countHookCommand(t, config, legacyCommand); got != 0 {
		t.Fatalf("legacy Codex gate remains after uninstall (%d): %s", got, readFile(t, config))
	}
	if got := countHookCommand(t, config, currentCommand); got != 0 {
		t.Fatalf("current Codex gate remains after uninstall (%d): %s", got, readFile(t, config))
	}
	if !containsHookCommand(t, config, "echo formal-gates status") {
		t.Fatalf("uninstall removed the user-owned similar command: %s", readFile(t, config))
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("legacy runtime remains after uninstall, err=%v", err)
	}
}

func TestRunUninstallRemovesLegacyRuntimeWithoutManagedCatalog(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "registered legacy target")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := t.TempDir()
	target := testInstallTargetPath(project, "codex")
	config := testHookConfigPath(project, "codex", "project")
	var setupOut, setupErr bytes.Buffer
	if code := runInstalledFixture(t, []string{"install", "--source", source, "--host", "codex", "--scope", "project", "--project", project, "--skip-hooks"}, IO{Stdout: &setupOut, Stderr: &setupErr}); code != 0 {
		t.Fatal(setupErr.String())
	}
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "SKILL.md"), "legacy runtime\n")
	writeUserOwnedHookConfig(t, config, "codex")

	var stdout, stderr bytes.Buffer
	code := runInstalledFixture(t, []string{
		"uninstall", "--host", "codex", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("legacy runtime uninstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("legacy runtime remains after uninstall, err=%v", err)
	}
	if !containsHookCommand(t, config, "echo formal-gates status") {
		t.Fatalf("uninstall removed unrelated hook: %s", readFile(t, config))
	}
}

func TestRunInstallSkipHooksLeavesExistingConfigUntouched(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source")
	project := t.TempDir()
	configPath := filepath.Join(project, ".codex", "hooks.json")
	managedPath := filepath.Join(project, "AGENTS.md")
	original := "{\n  \"custom\": \"unchanged\"\n}\n"
	originalRule := "external rule\n"
	mustWriteCLI(t, configPath, original)
	mustWriteCLI(t, managedPath, originalRule)
	var stdout, stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install", "--source", source, "--host", "codex", "--scope", "project", "--project", project, "--skip-hooks",
	}, IO{Stdout: &stdout, Stderr: &stderr})

	if code != 0 {
		t.Fatalf("expected install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	assertFileContains(t, filepath.Join(project, ".codex", "skills", "formal-gates", "SKILL.md"), "source")
	if got := readFile(t, configPath); got != original {
		t.Fatalf("--skip-hooks changed hook config: got %q want %q", got, original)
	}
	if got := readFile(t, managedPath); got != originalRule {
		t.Fatalf("--skip-hooks changed managed rule: got %q want %q", got, originalRule)
	}
	if strings.Contains(stdout.String(), "hooks configured") {
		t.Fatalf("--skip-hooks reported hook configuration success: %q", stdout.String())
	}
}

func TestRunInstallRejectsRemovedConfigureHooksFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runInstalledFixture(t, []string{"install", "--configure-hooks"}, IO{Stdout: &stdout, Stderr: &stderr})

	if code == 0 {
		t.Fatal("expected removed --configure-hooks flag to be rejected")
	}
	if !strings.Contains(stderr.String(), "flag provided but not defined: -configure-hooks") {
		t.Fatalf("expected unknown flag error, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunInstallRejectsCandidateBinaryWriterFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runInstalledFixture(t, []string{"install", "--candidate-binary", "/tmp/candidate/formal-gates"}, IO{Stdout: &stdout, Stderr: &stderr})

	if code == 0 {
		t.Fatal("expected candidate writer flag to be rejected")
	}
	if !strings.Contains(stderr.String(), "flag provided but not defined: -candidate-binary") {
		t.Fatalf("expected candidate writer flag error, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunInstallHookFailureDoesNotClaimInstallSuccess(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "source")
	project := t.TempDir()
	configPath := filepath.Join(project, ".claude", "settings.json")
	mustWriteCLI(t, configPath, "not json\n")
	var stdout, stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install", "--source", source, "--host", "claude", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})

	if code == 0 {
		t.Fatal("expected invalid hook config to fail install")
	}
	if stdout.Len() != 0 {
		t.Fatalf("failed install emitted success output: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "existing hook config is not valid JSON") {
		t.Fatalf("expected hook configuration error, got %q", stderr.String())
	}
}

func TestRunInstallRefusesExistingTargetWithoutForceAndReplacesWithForce(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	first := writeInstallSource(t, "source v1")
	second := writeInstallSource(t, "source v2")
	project := t.TempDir()
	target := filepath.Join(project, ".codex", "skills", "formal-gates")
	var stdout, stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install", "--source", first, "--host", "codex", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("expected first install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	mustWriteCLI(t, filepath.Join(target, "old.txt"), "old\n")

	stdout.Reset()
	stderr.Reset()
	code = runInstalledFixture(t, []string{
		"install", "--source", second, "--host", "codex", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code == 0 {
		t.Fatalf("expected existing target without --force to fail")
	}
	if _, err := os.Stat(filepath.Join(target, "old.txt")); err != nil {
		t.Fatalf("non-force install changed existing target: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code = runInstalledFixture(t, []string{
		"install", "--source", second, "--host", "codex", "--scope", "project", "--project", project, "--force",
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("expected force install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(target, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected force install to replace target, err=%v", err)
	}
	assertFileContains(t, filepath.Join(target, "SKILL.md"), "source v2")
}

func TestRunInstallGlobalUsesTemporaryHome(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "global source")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	var stdout, stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install",
		"--source", source,
		"--host", "codex",
		"--scope", "global",
	}, IO{Stdout: &stdout, Stderr: &stderr})

	if code != 0 {
		t.Fatalf("expected global install to pass, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	assertFileContains(t, filepath.Join(home, ".codex", "skills", "formal-gates", "SKILL.md"), "global source")
}

func TestRunInstallRequiresBuiltNativeBinary(t *testing.T) {
	source := writeInstallSource(t, "source")
	if err := os.Remove(filepath.Join(source, "bin", installTestBinaryName())); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	var stderr bytes.Buffer

	code := runInstalledFixture(t, []string{
		"install",
		"--source", source,
		"--host", "claude",
		"--scope", "project",
		"--project", project,
	}, IO{Stderr: &stderr})

	if code == 0 {
		t.Fatal("expected install without native binary to fail")
	}
	if !strings.Contains(stderr.String(), "build it first") {
		t.Fatalf("expected build-first error, got %q", stderr.String())
	}
}

func TestRunInstallConvergesManagedMarkerBlocksAcrossHostsAndScopes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, host := range []string{"claude", "codex", "cursor", "dsh"} {
		for _, scope := range []string{"global", "project"} {
			t.Run(host+"/"+scope, func(t *testing.T) {
				source := writeInstallSource(t, "source")
				root := t.TempDir()
				args := []string{"install", "--source", source, "--host", host, "--scope", scope, "--force"}
				if scope == "global" {
					t.Setenv("HOME", root)
					t.Setenv("USERPROFILE", root)
					t.Setenv("DSH_HOME", "")
					t.Setenv("DSH_PROJECT_DIR", "")
				} else {
					args = append(args, "--project", root)
				}

				managed := testManagedRulePath(root, host, scope)
				if managed != "" {
					mustWriteCLI(t, managed, "unrelated\n"+testManagedRuleBlock(testManagedRuleOld)+testManagedRuleBlock("STALE_FORMAL_GATES_RULE"))
				}
				var stdout, stderr bytes.Buffer
				if code := runInstalledFixture(t, args, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
					t.Fatalf("install failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
				if managed == "" {
					if _, err := os.Stat(filepath.Join(root, ".cursor", "rules", "formal-gates.mdc")); !os.IsNotExist(err) {
						t.Fatalf("Cursor global install created a managed rule location, err=%v", err)
					}
					return
				}
				assertManagedRuleState(t, managed, true)

				stdout.Reset()
				stderr.Reset()
				if code := runInstalledFixture(t, args, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
					t.Fatalf("reinstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
				assertManagedRuleState(t, managed, true)
			})
		}
	}
}

func TestRunUninstallRemovesRuntimeHooksAndManagedRulesAcrossHostsAndScopes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, host := range []string{"claude", "codex", "cursor"} {
		for _, scope := range []string{"global", "project"} {
			t.Run(host+"/"+scope, func(t *testing.T) {
				source := writeInstallSource(t, "source")
				root := t.TempDir()
				args := []string{"install", "--source", source, "--host", host, "--scope", scope, "--force"}
				uninstallArgs := []string{"uninstall", "--host", host, "--scope", scope}
				if scope == "global" {
					t.Setenv("HOME", root)
					t.Setenv("USERPROFILE", root)
				} else {
					args = append(args, "--project", root)
					uninstallArgs = append(uninstallArgs, "--project", root)
				}

				managed := testManagedRulePath(root, host, scope)
				if managed != "" {
					mustWriteCLI(t, managed, "unrelated\n"+testManagedRuleBlock(testManagedRuleOld))
				}
				config := testHookConfigPath(root, host, scope)
				writeOldHookConfig(t, config, host)

				var stdout, stderr bytes.Buffer
				if code := runInstalledFixture(t, args, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
					t.Fatalf("install failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
				stdout.Reset()
				stderr.Reset()
				if code := runInstalledFixture(t, uninstallArgs, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
					t.Fatalf("uninstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}

				target := testInstallTargetPath(root, host)
				if _, err := os.Stat(target); !os.IsNotExist(err) {
					t.Fatalf("formal-gates runtime remains at %s, err=%v", target, err)
				}
				hookText := readFile(t, config)
				if !strings.Contains(hookText, "keep-non-formal-hook") {
					t.Fatalf("uninstall removed unrelated hook: %s", hookText)
				}
				if strings.Contains(strings.ToLower(hookText), "formal-gates") || strings.Contains(hookText, ".ps1") {
					t.Fatalf("uninstall left installer-owned hook: %s", hookText)
				}
				if managed != "" {
					text := readFile(t, managed)
					if text != "unrelated\n" {
						t.Fatalf("uninstall changed unrelated managed-file content: %q", text)
					}
				}
			})
		}
	}
}

func TestRunUninstallRemovesManagedMarkerWithoutRuntimeOrSource(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := writeInstallSource(t, "registered marker owner")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := t.TempDir()
	var setupOut, setupErr bytes.Buffer
	if code := runInstalledFixture(t, []string{"install", "--source", source, "--host", "codex", "--scope", "project", "--project", project, "--skip-hooks"}, IO{Stdout: &setupOut, Stderr: &setupErr}); code != 0 {
		t.Fatal(setupErr.String())
	}
	if err := os.RemoveAll(testInstallTargetPath(project, "codex")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(project, "AGENTS.md")
	mustWriteCLI(t, managed, "unrelated\n"+testManagedRuleBlock(testManagedRuleLatest))

	var stdout, stderr bytes.Buffer
	code := runInstalledFixture(t, []string{
		"uninstall", "--host", "codex", "--scope", "project", "--project", project,
	}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 0 {
		t.Fatalf("marker-only uninstall failed, code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if got := readFile(t, managed); got != "unrelated\n" {
		t.Fatalf("uninstall changed unrelated content: %q", got)
	}
}

func testInstallTargetPath(root, host string) string {
	if host == "dsh" {
		return filepath.Join(root, ".dsh", "skills", "formal-gates")
	}
	switch host {
	case "claude":
		return filepath.Join(root, ".claude", "skills", "formal-gates")
	case "codex":
		return filepath.Join(root, ".codex", "skills", "formal-gates")
	case "zcode":
		return filepath.Join(root, ".zcode", "skills", "formal-gates")
	default:
		return filepath.Join(root, ".cursor", "formal-gates")
	}
}

func testManagedRulePath(root, host, scope string) string {
	if host == "claude" {
		if scope == "global" {
			return filepath.Join(root, ".claude", "CLAUDE.md")
		}
		return filepath.Join(root, "CLAUDE.md")
	}
	if host == "codex" {
		if scope == "global" {
			return filepath.Join(root, ".codex", "AGENTS.md")
		}
		return filepath.Join(root, "AGENTS.md")
	}
	if host == "dsh" {
		if scope == "global" {
			return filepath.Join(root, ".dsh", "AGENTS.md")
		}
		return filepath.Join(root, "AGENTS.md")
	}
	if host == "zcode" {
		if scope == "global" {
			return filepath.Join(root, ".zcode", "AGENTS.md")
		}
		return filepath.Join(root, "AGENTS.md")
	}
	if scope == "project" {
		return filepath.Join(root, ".cursor", "rules", "formal-gates.mdc")
	}
	return ""
}

func testHookConfigPath(root, host, scope string) string {
	if host == "dsh" {
		if scope == "global" {
			return filepath.Join(root, ".dsh", "cordis.patch.yml")
		}
		return ""
	}
	if host == "zcode" {
		if scope == "global" {
			return filepath.Join(root, ".zcode", "cli", "config.json")
		}
		return ""
	}
	switch host {
	case "claude":
		return filepath.Join(root, ".claude", "settings.json")
	case "codex":
		return filepath.Join(root, ".codex", "hooks.json")
	default:
		return filepath.Join(root, ".cursor", "hooks.json")
	}
}

func assertManagedRuleState(t *testing.T, path string, preserveUnrelated bool) {
	t.Helper()
	text := readFile(t, path)
	if strings.Count(text, testManagedRuleLatest) != 1 {
		t.Fatalf("latest managed rule count=%d in %q", strings.Count(text, testManagedRuleLatest), text)
	}
	if strings.Contains(text, testManagedRuleOld) {
		t.Fatalf("old managed rule remains in %q", text)
	}
	if strings.Count(text, testManagedRulesStartMarker) != 1 || strings.Count(text, testManagedRulesEndMarker) != 1 {
		t.Fatalf("managed rule markers did not converge in %q", text)
	}
	if preserveUnrelated && !strings.Contains(text, "unrelated") {
		t.Fatalf("unrelated content was not preserved in %q", text)
	}
}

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
	mustWriteCLI(t, filepath.Join(source, "formal-gates.manifest.json"), `{"name":"formal-gates","package_parts":["SKILL.md","README.md","README_EN.md","formal-gates.manifest.json","go.mod",".github/workflows/portable-validation.yml","bin/","cmd/","internal/","agents/","prompts/","gates/","references/","internal/harness/native_dsh.mjs","internal/harness/zcode_credential.mjs","internal/harness/native_workbuddy.mjs","internal/validate/claude_worker.js","internal/validate/codex_worker.js","internal/validate/dsh_plugin.mjs"],"hosts":[`+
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
	for _, name := range []string{"claude_worker.js", "codex_worker.js", "dsh_plugin.mjs"} {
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

func writeOldHookConfig(t *testing.T, path, host string) {
	t.Helper()
	if host == "cursor" {
		writeJSONFile(t, path, map[string]any{
			"version": 1,
			"hooks": map[string]any{
				"preToolUse": []any{
					map[string]any{"command": "keep-non-formal-hook"},
					map[string]any{"command": "pwsh -File hooks/enforce-gate-sequence.ps1"},
				},
			},
		})
		return
	}
	writeJSONFile(t, path, map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{
					"matcher": "keep",
					"hooks": []any{
						map[string]any{"type": "command", "command": "keep-non-formal-hook"},
					},
				},
				map[string]any{
					"matcher": "*",
					"hooks": []any{
						map[string]any{"type": "command", "command": "pwsh -File hooks/enforce-gate-sequence.ps1"},
					},
				},
			},
		},
	})
}

func writeUserOwnedHookConfig(t *testing.T, path, host string) {
	t.Helper()
	if host == "cursor" {
		writeJSONFile(t, path, map[string]any{
			"version": 1,
			"hooks": map[string]any{
				"preToolUse": []any{map[string]any{"command": "echo formal-gates status"}},
			},
		})
		return
	}
	writeJSONFile(t, path, map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{
					"matcher": "*",
					"hooks":   []any{map[string]any{"type": "command", "command": "echo formal-gates status"}},
				},
			},
		},
	})
}

func writeCodexHookConfig(t *testing.T, path string, commands ...string) {
	t.Helper()
	nested := make([]any, 0, len(commands))
	for index, command := range commands {
		hook := map[string]any{"type": "command", "command": command}
		if index == 1 {
			hook["timeout"] = float64(30)
		}
		nested = append(nested, hook)
	}
	writeJSONFile(t, path, map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "*", "hooks": nested},
			},
		},
	})
}

func testNativeHookCommand(target string, args ...string) string {
	parts := []string{filepath.ToSlash(filepath.Join(target, "bin", installTestBinaryName()))}
	return strings.Join(append(parts, args...), " ")
}

func containsHookCommand(t *testing.T, path, want string) bool {
	t.Helper()
	for _, command := range hookCommands(readHooksMap(t, path)) {
		if command == want {
			return true
		}
	}
	return false
}

func countHookCommand(t *testing.T, path, want string) int {
	t.Helper()
	count := 0
	for _, command := range hookCommands(readHooksMap(t, path)) {
		if command == want {
			count++
		}
	}
	return count
}

func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, string(data)+"\n")
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func readHooksMap(t *testing.T, path string) map[string]any {
	t.Helper()
	var config map[string]any
	if err := json.Unmarshal([]byte(readFile(t, path)), &config); err != nil {
		t.Fatal(err)
	}
	hooks, ok := config["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("expected hooks object in %s", readFile(t, path))
	}
	return hooks
}

func hookCommands(value any) []string {
	var commands []string
	switch typed := value.(type) {
	case map[string]any:
		if command, ok := typed["command"].(string); ok {
			commands = append(commands, command)
		}
		for _, nested := range typed {
			commands = append(commands, hookCommands(nested)...)
		}
	case []any:
		for _, item := range typed {
			commands = append(commands, hookCommands(item)...)
		}
	}
	return commands
}

func assertFileContains(t *testing.T, path, expected string) {
	t.Helper()
	if text := readFile(t, path); !strings.Contains(text, expected) {
		t.Fatalf("expected %s to contain %q, got %q", path, expected, text)
	}
}

func assertInstalledActionPayloads(t *testing.T, source, target string) {
	t.Helper()
	actions, err := os.ReadDir(filepath.Join(source, "prompts", "actions"))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range actions {
		rel := filepath.Join("prompts", "actions", action.Name())
		if got, want := readFile(t, filepath.Join(target, rel)), readFile(t, filepath.Join(source, rel)); got != want {
			t.Fatalf("installed action %s differs from its package source", action.Name())
		}
	}
}

// assertInstalledScriptInventory requires every installed script to be either a
// declared package asset with its admitted source bytes or a host hook module
// written by the selected host target with the expected bytes.
func assertInstalledScriptInventory(t *testing.T, source, root string, hostModules map[string]string) {
	t.Helper()
	nativeScripts := map[string]bool{
		filepath.FromSlash("internal/harness/native_dsh.mjs"):       true,
		filepath.FromSlash("internal/harness/zcode_credential.mjs"): true,
		filepath.FromSlash("internal/harness/native_workbuddy.mjs"): true,
		filepath.FromSlash("internal/validate/claude_worker.js"):    true,
		filepath.FromSlash("internal/validate/codex_worker.js"):     true,
		filepath.FromSlash("internal/validate/dsh_plugin.mjs"):      true,
	}
	for rel := range nativeScripts {
		if readFile(t, filepath.Join(root, rel)) != readFile(t, filepath.Join(source, rel)) {
			t.Fatalf("installed native script differs from source: %s", rel)
		}
	}
	for rel, want := range hostModules {
		if readFile(t, filepath.Join(root, rel)) != want {
			t.Fatalf("installed host hook module differs from the program module: %s", rel)
		}
		nativeScripts[rel] = true
	}
	var unexpected []string
	scriptExts := map[string]bool{
		".ps1":  true,
		".psm1": true,
		".psd1": true,
		".py":   true,
		".pyc":  true,
		".pyo":  true,
		".sh":   true,
		".bash": true,
		".bat":  true,
		".cmd":  true,
		".js":   true,
		".mjs":  true,
		".cjs":  true,
	}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if scriptExts[strings.ToLower(filepath.Ext(entry.Name()))] {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if !nativeScripts[rel] {
				unexpected = append(unexpected, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(unexpected) > 0 {
		t.Fatalf("native install copied undeclared script files: %v", unexpected)
	}
}

func installTestRepoRoot(t *testing.T) string {
	t.Helper()
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate CLI test source")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "..", ".."))
}
