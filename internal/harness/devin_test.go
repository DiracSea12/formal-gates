package harness

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

func TestDevinNativeExecutionResolves(t *testing.T) {
	impl, err := nativeImplementationFor("devin")
	if err != nil {
		t.Fatalf("devin must resolve as a native execution platform: %v", err)
	}
	if impl.program == nil || impl.verifySource == nil || impl.verifyStart == nil || impl.observe == nil || impl.execute == nil {
		t.Fatal("devin native implementation is incomplete")
	}
}

func devinInstallFixture(t *testing.T) (bin, bundled string) {
	t.Helper()
	installRoot := resolveNativePath(t.TempDir())
	bin = filepath.Join(installRoot, "bin")
	desktop, bundledBase, agent := filepath.Join(installRoot, "devin-desktop"), installRoot, "devin"
	switch runtime.GOOS {
	case "windows":
		desktop, agent = filepath.Join(installRoot, "Devin.exe"), "devin.exe"
	case "darwin":
		contents := filepath.Join(installRoot, "Devin.app", "Contents")
		bin = filepath.Join(contents, "Resources", "app", "bin")
		desktop, bundledBase = filepath.Join(contents, "Info.plist"), contents
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"devin-desktop", "devin-desktop.cmd"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("echo desktop\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bundled = filepath.Join(bundledBase, "resources", "app", "extensions", "windsurf", "devin", "bin", agent)
	if err := os.MkdirAll(filepath.Dir(bundled), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundled, []byte("agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(desktop, []byte("desktop application"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, bundled
}

func TestDevinDesktopDiscoveryPreservesExecutableOwnership(t *testing.T) {
	bin, bundled := devinInstallFixture(t)
	standalone := filepath.Join(resolveNativePath(t.TempDir()), filepath.Base(bundled))
	if err := os.WriteFile(standalone, []byte("standalone"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if !devinDesktopFromPath() {
		t.Fatal("desktop launcher did not identify its original install")
	}
	initial := loadedNativeValues(t)
	adapter, err := host.LookupAdapter("devin")
	if err != nil {
		t.Fatal(err)
	}
	resolver := adapter.(host.NativePathResolver)
	for _, directories := range [][]string{
		{bin, filepath.Dir(standalone)},
		{filepath.Dir(bundled), filepath.Dir(standalone)},
		{filepath.Dir(standalone), filepath.Dir(bundled)},
	} {
		t.Setenv("PATH", strings.Join(directories, string(os.PathListSeparator)))
		frozen, err := settings.Freeze("devin", settings.Effective{Values: initial})
		if err != nil || frozen.Values.Native["devinExecutable"] != standalone || frozen.Sources["devinExecutable"] != "PATH" {
			t.Fatalf("independent CLI on %v: %v, %v, %v", directories, frozen.Values.Native["devinExecutable"], frozen.Sources["devinExecutable"], err)
		}
		t.Setenv("PATH", bin)
		binding, err := NativeBinding("devin", frozen.Values)
		if err != nil || jsondoc.Get(jsondoc.Get(binding, "launch"), "executable") != standalone {
			t.Fatalf("frozen independent CLI: %v, %v", binding, err)
		}
	}
	for _, choice := range []struct{ name, executable string }{
		{"desktop only", "devin"}, {"bundled CLI", bundled}, {"desktop launcher", "devin-desktop"},
	} {
		t.Run(choice.name, func(t *testing.T) {
			native, sources := maps.Clone(initial.Native), map[string]string{}
			native["devinExecutable"] = choice.executable
			before := maps.Clone(native)
			if err := resolver.ResolveNativePaths(native, sources); blockedText(t, err) != devinDesktopUnavailable || !errors.Is(err, host.ErrNativeProgramRecognized) {
				t.Fatalf("wrong desktop limitation: %v", err)
			}
			if !maps.Equal(native, before) || len(sources) != 0 {
				t.Fatalf("refused discovery changed native paths: %v, %v", native, sources)
			}
		})
	}
	initial.Native["devinExecutable"] = standalone
	effective, err := settings.Freeze("devin", settings.Effective{Values: initial})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := NativeBinding("devin", effective.Values)
	if err != nil || jsondoc.Get(jsondoc.Get(binding, "launch"), "executable") != standalone || effective.Sources["devinExecutable"] != "configured" {
		t.Fatalf("explicit independent CLI was not frozen: %v, %v, %v", binding, effective.Sources, err)
	}
	if runtime.GOOS == "windows" {
		shell := filepath.Join(bin, "..", "Devin.exe")
		if err := os.Remove(bundled); err != nil {
			t.Fatal(err)
		}
		if _, _, err := devinExecutablePath(shell, devinDesktopInstalled); blockedText(t, err) != devinDesktopUnavailable {
			t.Fatalf("desktop shell admitted as standalone: %v", err)
		}
	}
}

func TestDevinDiscoverySkipsRelativeDirectoriesAndUnusableLaunchers(t *testing.T) {
	_, bundled := devinInstallFixture(t)
	root := resolveNativePath(t.TempDir())
	t.Chdir(root)
	t.Setenv("PATHEXT", ".CMD;.EXE")
	t.Setenv("NoDefaultCurrentDirectoryInExePath", "1")
	cli := filepath.Base(bundled)
	if runtime.GOOS == "windows" {
		cli = "devin.cmd"
	}
	standalone := filepath.Join(root, "cli", cli)
	directory := filepath.Join(root, "directory")
	if err := os.MkdirAll(filepath.Join(directory, cli), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join("relative", cli), standalone} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(file), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", strings.Join([]string{filepath.Dir(bundled), "relative", directory, filepath.Dir(standalone)}, string(os.PathListSeparator)))
	path, source, err := devinExecutablePath("devin", devinDesktopInstalled)
	if err != nil || path != standalone || source != "PATH" {
		t.Fatalf("standalone executable = %q, %q, %v, want %q", path, source, err, standalone)
	}
}

func TestDevinDiscoveryUsesStandaloneCLIWithoutDesktop(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	noDesktop := func() bool { return false }
	if _, _, err := devinExecutablePath("devin", noDesktop); blockedText(t, err) != "DEVIN_UNAVAILABLE: devin is not on PATH" || errors.Is(err, host.ErrNativeProgramRecognized) {
		t.Fatalf("err = %v", err)
	}
	name := "devin"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	anchor := "devin-desktop"
	if runtime.GOOS == "windows" {
		anchor += ".cmd"
	}
	if err := os.WriteFile(filepath.Join(bin, anchor), []byte("stale launcher"), 0o755); err != nil {
		t.Fatal(err)
	}
	if devinDesktopFromPath() {
		t.Fatal("a launcher without its installation was reported as desktop")
	}
	standalone := filepath.Join(bin, name)
	if err := os.WriteFile(standalone, []byte("standalone"), 0o755); err != nil {
		t.Fatal(err)
	}
	if path, source, err := devinExecutablePath("devin", noDesktop); err != nil || path != resolveNativePath(standalone) || source != "PATH" {
		t.Fatalf("standalone discovery failed: %q, %q, %v", path, source, err)
	}
}

// A configured executable path that does not exist fails at spawn with the
// real error - ACP was never spoken, so no identity or source may land.
func TestDevinExecuteMissingExecutableFailsAtSpawn(t *testing.T) {
	temporary := t.TempDir()
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(key, temporary)
	}
	directory, workspace := t.TempDir(), t.TempDir()
	missing := filepath.Join(t.TempDir(), "devin.exe")
	request := map[string]any{
		"provider":         "devin",
		"binding":          map[string]any{"provider": "devin", "launch": map[string]any{"executable": missing}, "files": map[string]any{}},
		"workspace":        workspace,
		"read_only":        true,
		"identity":         "",
		"model":            "",
		"reasoning_effort": "",
		"prompt":           "Review the requirement.",
	}
	_, err := devinNative.run(request, directory, ExecutionServices{})
	if err == nil || !strings.Contains(err.Error(), "cannot start") {
		t.Fatalf("missing executable must fail at spawn, got %v", err)
	}
	for _, name := range []string{"identity.json", "source.json", "answer.json"} {
		if _, statErr := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(statErr) {
			t.Fatalf("a failed spawn must not land %s", name)
		}
	}
	entries, err := os.ReadDir(temporary)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed native spawn retained temporary configuration: %v, %v", entries, err)
	}
}

// ACP replies preserve the selected original option, including rejection;
// only an explicit cancellation produces the cancelled outcome.
func TestDevinPermissionReplyShape(t *testing.T) {
	params := map[string]any{
		"sessionId": "d-1", "toolCall": map[string]any{"toolCallId": "call-9"},
		"options": []any{
			map[string]any{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
			map[string]any{"optionId": "allow-1", "name": "Allow once", "kind": "allow_once"},
		},
	}
	for _, id := range []string{"allow-1", "reject-1"} {
		reply, err := acpPermissionInteraction.reply(params, nativeAnswerChoice{OptionID: id})
		if err != nil || !jsondoc.ValuesEqual(reply, map[string]any{"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": id}}}) {
			t.Fatalf("original option %s: %v %v", id, reply, err)
		}
	}
	reply, err := acpPermissionInteraction.reply(params, nativeAnswerChoice{Cancel: true})
	if err != nil || !jsondoc.ValuesEqual(reply, map[string]any{"result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}}) {
		t.Fatalf("explicit cancellation: %v %v", reply, err)
	}
	if _, err := acpPermissionInteraction.reply(params, nativeAnswerChoice{OptionID: "unoffered"}); err == nil {
		t.Fatal("unoffered option was accepted")
	}
}

// Only the host's own session_not_found answer (or a load method it does not
// implement) classifies the carried identity as destroyed.
func TestDevinConfiguredBinding(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "devin.exe")
	if err := os.WriteFile(executable, []byte("agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := settings.Values{Native: map[string]string{"devinExecutable": executable, "devinHome": filepath.Dir(executable)}}
	binding, err := devinPaths.binding(config)
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Text(jsondoc.Get(jsondoc.Get(binding, "launch"), "executable")) != executable {
		t.Fatalf("launch = %v", jsondoc.Get(binding, "launch"))
	}
	environment := jsondoc.Object(jsondoc.Get(binding, "environment"))
	if environment["HOME"] != filepath.Dir(executable) {
		t.Fatalf("environment = %v", environment)
	}
	if _, err := devinPaths.binding(settings.Values{Native: map[string]string{}}); blockedText(t, err) != "DEVIN_CONFIG: frozen native paths required" {
		t.Fatalf("frozen-paths refusal = %v", err)
	}
}

func TestAdapterLessHostStaysUnsupported(t *testing.T) {
	_, err := nativeImplementationFor("default")
	if err == nil || !strings.HasPrefix(err.Error(), "UNSUPPORTED_NATIVE_HOST: default; execution adapters: ") {
		t.Fatalf("adapter-less host must not resolve as an execution platform: %v", err)
	}
}
