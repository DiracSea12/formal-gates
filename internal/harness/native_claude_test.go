package harness

// The editor extension bundle is another claude install form: the current
// layout's bundled native binary launches directly, the earlier cli.js
// layout runs under node as the launch's script operand.

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/commandline"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

// claudeExtensionFixture builds a fake home with an editor extensions root
// and returns both; tests create the versioned extension trees they probe.
func claudeExtensionFixture(t *testing.T) (home, extensions string) {
	t.Helper()
	home = resolveNativePath(t.TempDir())
	extensions = filepath.Join(home, ".vscode", "extensions")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	return home, extensions
}

func TestClaudeResolvePathsSkipsDesktopLaunchersOnPATH(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows desktop distribution")
	}
	home, _ := claudeExtensionFixture(t)
	t.Setenv("APPDATA", home)
	t.Setenv("ProgramFiles", home)
	t.Setenv("PATHEXT", ".EXE")
	app := filepath.Join(home, "WindowsApps", "Claude_3.6556.2.0_x64__pzs8sxrjxfjjc", "app", "Claude.exe")
	cache := filepath.Join(home, "Claude", "claude-code", "2.1.308", "c17a819afb40", "claude.exe")
	cli := filepath.Join(home, "bin", "claude.exe")
	for _, path := range []string{app, cache, cli} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, launcher := range []string{app, cache} {
		t.Setenv("PATH", filepath.Dir(launcher)+string(os.PathListSeparator)+filepath.Dir(cli))
		native := loadedNativeValues(t).Native
		if err := claudePaths.resolve(native, map[string]string{}); err != nil || native["claudeExecutable"] != cli {
			t.Errorf("standalone CLI behind %q = %q, %v", launcher, native["claudeExecutable"], err)
		}
		t.Setenv("PATH", filepath.Dir(launcher))
		err := claudePaths.resolve(loadedNativeValues(t).Native, map[string]string{})
		if !errors.Is(err, host.ErrNativeProgramRecognized) || !strings.HasPrefix(err.Error(), "CLAUDE_DESKTOP_EXECUTION_UNAVAILABLE:") {
			t.Errorf("desktop only %q = %v", launcher, err)
		}
	}
	t.Setenv("PATH", filepath.Dir(cli))
	native := loadedNativeValues(t).Native
	native["claudeExecutable"] = cache
	if err := claudePaths.resolve(native, map[string]string{}); err != nil || native["claudeExecutable"] != cache {
		t.Fatalf("explicit print executable = %q, %v", native["claudeExecutable"], err)
	}
}

// A bundled native binary under the extension's resources tree is a direct
// launch with no script operand, sourced "bundle"; the glob picks the
// greatest numeric version directory.
func TestClaudeResolvePathsBindsExtensionBinary(t *testing.T) {
	home, extensions := claudeExtensionFixture(t)
	binary := filepath.Join(extensions, "anthropic.claude-code-2.10.303-win32-x64", "resources", "native-binary")
	for _, version := range []string{"anthropic.claude-code-2.9.303-win32-x64", "anthropic.claude-code-2.10.303-win32-x64"} {
		dir := filepath.Join(extensions, version, "resources", "native-binary")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"claude", "claude.exe"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(version), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("PATH", t.TempDir())
	native, sources := loadedNativeValues(t).Native, map[string]string{}
	if err := claudePaths.resolve(native, sources); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(binary, "claude")
	if runtime.GOOS == "windows" {
		want += ".exe"
	}
	if native["claudeExecutable"] != want {
		t.Fatalf("claudeExecutable = %q, want the bundled %q", native["claudeExecutable"], want)
	}
	if native["claudeScript"] != "" {
		t.Fatalf("claudeScript = %q, want none for a direct binary", native["claudeScript"])
	}
	if sources["claudeExecutable"] != "bundle" {
		t.Fatalf("claudeExecutable source = %q, want bundle", sources["claudeExecutable"])
	}
	if native["claudeHome"] != home {
		t.Fatalf("claudeHome = %q, want %q", native["claudeHome"], home)
	}
	binding, err := claudePaths.binding(settings.Values{Native: native})
	if err != nil {
		t.Fatal(err)
	}
	launch := jsondoc.Object(jsondoc.Get(binding, "launch"))
	if jsondoc.Text(jsondoc.Get(launch, "executable")) != want {
		t.Fatalf("binding launch = %v, want the bundled binary", launch)
	}
	if _, present := launch["script"]; present {
		t.Fatalf("binding launch = %v, want no script operand", launch)
	}
}

// The earlier layout's claude-code/cli.js is a node script: the launch binds
// node as the executable and the script as its operand.
func TestClaudeResolvePathsDerivesScriptFromExtensionCliJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	node = resolveNativePath(node)
	home, extensions := claudeExtensionFixture(t)
	script := filepath.Join(extensions, "anthropic.claude-code-2.1.302-win32-x64", "resources", "claude-code", "cli.js")
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("// cli"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(node))
	native, sources := loadedNativeValues(t).Native, map[string]string{}
	if err := claudePaths.resolve(native, sources); err != nil {
		t.Fatal(err)
	}
	if native["claudeExecutable"] != node || native["claudeScript"] != script {
		t.Fatalf("resolved = %q + %q, want node + %q", native["claudeExecutable"], native["claudeScript"], script)
	}
	if sources["claudeExecutable"] != "PATH" || sources["claudeScript"] != "bundle" {
		t.Fatalf("sources = %v, want executable PATH and script bundle", sources)
	}
	binding, err := claudePaths.binding(settings.Values{Native: native})
	if err != nil {
		t.Fatal(err)
	}
	launch := jsondoc.Object(jsondoc.Get(binding, "launch"))
	if jsondoc.Text(jsondoc.Get(launch, "executable")) != node || jsondoc.Text(jsondoc.Get(launch, "script")) != script {
		t.Fatalf("binding launch = %v, want node + cli.js", launch)
	}
	settingsPath := filepath.Join(native["claudeConfigRoot"], "settings.json")
	denyRule := []byte(`{"permissions":{"deny":["mcp__gatetasks__workspace"]}}`)
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, denyRule, 0600); err != nil {
		t.Fatal(err)
	}
	argv, _, err := claudeArguments(map[string]any{"read_only": true}, t.TempDir(), launch, home, map[string]string{"CLAUDE_CONFIG_DIR": native["claudeConfigRoot"]}, "prompt")
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) < 3 || argv[0] != node || argv[1] != script || argv[2] != "-p" {
		t.Fatalf("spawn argv = %v, want [node cli.js -p ...]", argv)
	}
	options := map[string]string{}
	for i := 2; i+1 < len(argv); i++ {
		options[argv[i]] = argv[i+1]
	}
	if options["--tools"] != "AskUserQuestion" || options["--allowedTools"] != "" || options["--settings"] != "" || options["--permission-prompt-tool"] != "stdio" || options["--input-format"] != "stream-json" {
		t.Fatalf("managed tool selection or native settings changed: %v", argv)
	}
	if root, frozen := nativeBindingEnvironment(binding)["CLAUDE_CONFIG_DIR"]; !frozen || root != "" {
		t.Fatalf("default configuration path was named to the child: %v", binding)
	}
	mcp, err := readJSONFile(options["--mcp-config"])
	if err != nil || jsondoc.Get(jsondoc.Get(mcp, "mcpServers"), "gatetasks") == nil {
		t.Fatalf("native MCP configuration file: %v %v", mcp, err)
	}
	if body, err := os.ReadFile(settingsPath); err != nil || string(body) != string(denyRule) {
		t.Fatalf("native explicit deny changed: %s %v", body, err)
	}
}

// Without a CLI on PATH or any extension bundle the resolve stays the honest
// unavailable refusal.
func TestClaudeResolvePathsWithoutExtensionBundle(t *testing.T) {
	home := resolveNativePath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PATH", t.TempDir())
	err := claudePaths.resolve(loadedNativeValues(t).Native, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "CLAUDE_UNAVAILABLE") {
		t.Fatalf("resolve = %v, want CLAUDE_UNAVAILABLE", err)
	}
}

// Claude's own default configuration directory is not named to the child, and
// an ambient value cannot leak in; any other directory is passed explicitly.
func TestClaudeBindingNamesOnlyNonDefaultConfigRoot(t *testing.T) {
	home, _ := claudeExtensionFixture(t)
	executable := filepath.Join(home, "claude.exe")
	if err := os.WriteFile(executable, []byte("claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	controllerHome := resolveNativePath(t.TempDir())
	t.Setenv("HOME", controllerHome)
	t.Setenv("USERPROFILE", controllerHome)
	bound := func(configRoot string) map[string]string {
		t.Helper()
		native := map[string]string{"claudeExecutable": executable, "claudeHome": home, "claudeConfigRoot": configRoot}
		binding, err := NativeBinding("claude", settings.Values{Native: native})
		if err != nil {
			t.Fatal(err)
		}
		return nativeBindingEnvironment(binding)
	}
	defaultEnvironment := bound(resolveNativePath(filepath.Join(home, ".claude")))
	if root, frozen := defaultEnvironment["CLAUDE_CONFIG_DIR"]; !frozen || root != "" {
		t.Fatalf("default root binding = %q (frozen %v), want an empty frozen entry", root, frozen)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "ambient"))
	child := nativeChildEnvironment(defaultEnvironment)
	for _, entry := range child {
		if strings.HasPrefix(entry, "CLAUDE_CONFIG_DIR=") {
			t.Fatalf("child environment kept %q for the default root", entry)
		}
	}
	if !slices.Contains(child, "HOME="+home) {
		t.Fatal("child did not inherit the bound Claude home")
	}
	if runtime.GOOS == "windows" && !slices.Contains(child, "USERPROFILE="+home) {
		t.Fatal("child did not inherit the bound Claude user profile")
	}
	other := resolveNativePath(filepath.Join(controllerHome, ".claude"))
	if root := bound(other)["CLAUDE_CONFIG_DIR"]; root != other {
		t.Fatalf("explicit root binding = %q, want %q", root, other)
	}
}

func TestClaudeWriteCheckTravelsInASessionPlugin(t *testing.T) {
	directory, workspace := t.TempDir(), t.TempDir()
	material := filepath.Join(directory, "material.json")
	body, err := json.Marshal(worker.Material{Input: workflow.WorkerInput{Handler: definition.HandlerDevelopmentBatch}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(material, body, 0o600); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"read_only": false, "engine": map[string]any{"workerMaterial": map[string]any{"path": material}}}
	argv, _, err := claudeArguments(request, directory, map[string]any{"executable": "claude"}, workspace, map[string]string{"CLAUDE_CONFIG_DIR": ""}, "")
	if err != nil {
		t.Fatal(err)
	}
	plugin := argsFlag(argv, "--plugin-dir")
	if plugin == "" || slices.Contains(argv, "--settings") {
		t.Fatalf("launch arguments = %q", argv)
	}
	manifest, err := readJSONFile(filepath.Join(plugin, ".claude-plugin", "plugin.json"))
	if err != nil || nativeSelectionString(jsondoc.Get(manifest, "name")) == "" {
		t.Fatalf("session plugin manifest = %v %v", manifest, err)
	}
	hooks, err := readJSONFile(filepath.Join(plugin, "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": "*", "hooks": []any{map[string]any{
		"type": "command", "command": commandline.QuoteArg(executable) + " harness native-write " + commandline.QuoteArg(directory),
	}}}}}}
	if !reflect.DeepEqual(hooks, any(want)) {
		t.Fatalf("write check = %v, want %v", hooks, want)
	}
}
