package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

func TestWorkBuddySelectionCatalogueKeepsModelIdentities(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available")
	}
	node = resolveNativePath(node)
	script := filepath.Join(t.TempDir(), "codebuddy.js")
	if err := os.WriteFile(script, []byte(`
const args = process.argv.slice(2);
if (JSON.stringify(args) === JSON.stringify(["config", "get", "autoCompactWindow"])) {
  process.exit(0);
} else if (args.length === 1 && args[0] === "--help") {
  console.log("--resume --session-id stream-json --mcp-config --tools --permission-mode dontAsk");
} else {
  const expected = ["--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--mcp-config", '{"mcpServers":{}}', "--settings", '{"disableAllHooks":true}'];
  if (JSON.stringify(args) !== JSON.stringify(expected)) process.exit(92);
  const replies = [
    ["initialize", {currentModelId: "native-default", account: {token: "must-not-return"}}],
    ["get_available_models", {rawModels: [
      {id: "native-default", name: "Default", supportsReasoning: false},
      {id: "native-fast", name: "Fast", supportsReasoning: false},
      {id: "native-balanced", name: "Balanced", supportsReasoning: false},
      {id: "native-selected", name: "Same label", supportsReasoning: true, reasoning: {defaultEffort: "native-high", supportedEfforts: ["native-low", "native-high"]}},
      {id: "native-other", name: "Same label", supportsReasoning: false}
    ]}]
  ];
  let requests = 0;
  require("readline").createInterface({input: process.stdin}).on("line", line => {
    const frame = JSON.parse(line), next = replies.shift();
    if (!next || frame.type !== "control_request" || frame.request_id !== "models-" + (++requests) || JSON.stringify(frame.request) !== JSON.stringify({subtype: next[0]})) process.exit(93);
    console.log(JSON.stringify({type: "control_response", response: {subtype: "success", request_id: frame.request_id, response: next[1]}}));
  });
}
`), 0600); err != nil {
		t.Fatal(err)
	}
	home := resolveNativePath(t.TempDir())
	launch := map[string]any{"executable": node, "script": script}
	binding, err := buildCaptureBinding("workbuddy", launch)
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Text(jsondoc.Get(launch, "executable")) != node || jsondoc.Text(jsondoc.Get(launch, "script")) != script {
		t.Fatalf("binding launch = %v, want node + script", launch)
	}
	files := jsondoc.Object(jsondoc.Get(binding, "files"))
	if jsondoc.Get(files, node) == nil || jsondoc.Get(files, script) == nil {
		t.Fatalf("binding file proofs = %v, want node and script", files)
	}
	environment := nativeBindingEnvironment(binding)
	for _, target := range []string{"", "native-selected"} {
		catalogue, err := workbuddySelectionOptions(launch, home, t.TempDir(), environment)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, model := range catalogue.Models {
			ids = append(ids, model.Value)
		}
		if !reflect.DeepEqual(ids, []string{"native-default", "native-fast", "native-balanced", "native-selected", "native-other"}) || !reflect.DeepEqual(catalogue.Default, host.ModelSelection{Model: "native-default"}) || !reflect.DeepEqual(catalogue.Current, catalogue.Default) {
			t.Fatalf("native catalogue: %+v", catalogue)
		}
		if target == "native-selected" && (!reflect.DeepEqual(catalogue.Models[3].Efforts, []string{"native-low", "native-high"}) || catalogue.Models[3].DefaultEffort != "native-high") {
			t.Fatalf("selected native reasoning: %+v", catalogue.Models[3])
		}
		if target == "" && !reflect.DeepEqual(catalogue.Models[0].Efforts, []string{}) {
			t.Fatalf("nonreasoning native default: %+v", catalogue.Models[0])
		}
		encoded, _ := json.Marshal(catalogue)
		if strings.Contains(string(encoded), "must-not-return") {
			t.Fatal("native catalogue exposed account metadata")
		}
	}
	argv, _, err := workbuddyArguments(map[string]any{"read_only": true}, t.TempDir(), launch, home, map[string]string{"CODEBUDDY_CONFIG_DIR": filepath.Join(home, ".workbuddy")}, "prompt")
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) < 3 || argv[0] != node || argv[1] != script || argv[2] != "--print" {
		t.Fatalf("spawn argv = %v, want [node script --print ...]", argv)
	}
}

func TestWorkBuddyExecutableSelection(t *testing.T) {
	t.Setenv("PATHEXT", ".EXE")
	dir := resolveNativePath(t.TempDir())
	t.Setenv("PATH", dir)
	executable := func(path, name string) string {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		return filepath.Join(path, name)
	}
	put := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("discovery fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	desktop := executable(dir, "WorkBuddy")
	resources := filepath.Join(dir, "resources")
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(dir, "MacOS")
		desktop = executable(dir, "WorkBuddy")
		resources = filepath.Join(dir, "..", "Resources")
		t.Setenv("PATH", dir)
	}
	put(desktop)
	if workbuddyDesktopFromPath(dir) {
		t.Fatal("a standalone file name does not establish a PATH desktop install")
	}
	put(filepath.Join(resources, "app.asar"))
	installed := func() bool { return workbuddyDesktopFromPath(dir) }
	if !installed() {
		t.Fatal("the desktop executable and its installed archive must establish desktop presence")
	}
	checkDesktop := func(executable string) {
		t.Helper()
		path, source, err := workbuddyExecutablePath(executable, installed)
		if !errors.Is(err, host.ErrNativeProgramRecognized) || err.Error() != workbuddyDesktopUnavailable || path != "" || source != "" {
			t.Fatalf("desktop selection = %q %q %v", path, source, err)
		}
	}
	checkDesktop("codebuddy")

	primary, alias := executable(dir, "codebuddy"), executable(dir, "cbc")
	put(primary)
	put(alias)
	checkCLI := func(want string) {
		t.Helper()
		if path, source, err := workbuddyExecutablePath("codebuddy", installed); path != want || source != "PATH" || err != nil {
			t.Fatalf("standalone CLI selection = %q %q %v, want %q", path, source, err, want)
		}
	}
	checkCLI(primary)
	checkDesktop(desktop)
	bundledCLI := filepath.Join(resources, "app.asar.unpacked", "cli", "bin", "codebuddy")
	put(bundledCLI)
	checkDesktop(bundledCLI)
	put(executable(filepath.Dir(bundledCLI), "codebuddy"))
	t.Setenv("PATH", filepath.Dir(bundledCLI)+string(os.PathListSeparator)+dir)
	if err := os.Remove(filepath.Join(resources, "app.asar")); err != nil {
		t.Fatal(err)
	}
	checkCLI(primary)
	if path, source, err := workbuddyExecutablePath(primary, installed); path != primary || source != "configured" || err != nil {
		t.Fatalf("explicit standalone selection = %q %q %v", path, source, err)
	}

	noDesktop := func() bool { return false }
	if path, source, err := workbuddyExecutablePath("codebuddy", noDesktop); path != primary || source != "PATH" || err != nil {
		t.Fatalf("default CLI selection = %q %q %v", path, source, err)
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	checkCLI(alias)
	if path, source, err := workbuddyExecutablePath("codebuddy", noDesktop); path != alias || source != "PATH" || err != nil {
		t.Fatalf("alternate CLI selection = %q %q %v", path, source, err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	checkDesktop("codebuddy")
	t.Setenv("PATH", dir)
	if _, _, err := workbuddyExecutablePath("codebuddy", noDesktop); err == nil || !strings.Contains(err.Error(), "WORKBUDDY_UNAVAILABLE") || errors.Is(err, host.ErrNativeProgramRecognized) {
		t.Fatalf("missing executable = %v", err)
	}
}

func TestWorkBuddyProductConfigurationFollowsLaunchOwner(t *testing.T) {
	t.Setenv("ACC_PRODUCT_CONFIG_PATH", "")
	for _, test := range []struct {
		name    string
		product string
		wantErr string
	}{
		{name: "standalone without a product configuration"},
		{name: "standalone with missing override", product: "missing.json", wantErr: "WORKBUDDY_CONFIG: configured native product configuration unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := resolveNativePath(t.TempDir())
			nativeRoot := filepath.Join(home, ".workbuddy")
			executable := filepath.Join(home, "codebuddy.exe")
			if err := os.WriteFile(executable, nil, 0700); err != nil {
				t.Fatal(err)
			}
			values := loadedNativeValues(t)
			values.Native["workbuddyExecutable"] = executable
			values.Native["workbuddyHome"] = home
			values.Native["workbuddyCLIConfigRoot"] = nativeRoot
			if test.product != "" {
				values.Native["workbuddyProductConfig"] = filepath.Join(home, test.product)
			}
			if err := workbuddyPaths.resolve(values.Native, map[string]string{}); err != nil {
				t.Fatal(err)
			}
			binding, err := NativeBinding("workbuddy", values)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("binding error = %v, want %s", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := nativeBindingEnvironment(binding)["ACC_PRODUCT_CONFIG_PATH"]; got != "" {
				t.Fatalf("standalone product override = %q, want none", got)
			}
		})
	}
}

func TestWorkBuddyCLIAndDesktopKeepTheirOriginalConfiguration(t *testing.T) {
	for _, explicitCLI := range []bool{false, true} {
		name := "standalone default beside desktop config"
		if explicitCLI {
			name = "explicit native CLI configuration"
		}
		t.Run(name, func(t *testing.T) {
			home, desktop := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			cli, override, source := filepath.Join(home, ".codebuddy"), "", "workbuddyHome"
			if explicitCLI {
				cli = resolveNativePath(t.TempDir())
				override, source = cli, "CODEBUDDY_CONFIG_DIR"
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("WORKBUDDY_CONFIG_DIR", desktop)
			t.Setenv("CODEBUDDY_CONFIG_DIR", override)
			t.Setenv("ACC_PRODUCT_CONFIG_PATH", "")
			executable := filepath.Join(home, "codebuddy.exe")
			if err := os.WriteFile(executable, nil, 0700); err != nil {
				t.Fatal(err)
			}
			values := loadedNativeValues(t)
			values.Native["workbuddyExecutable"] = executable
			frozen, err := settings.Freeze("workbuddy", settings.Effective{Values: values})
			if err != nil {
				t.Fatal(err)
			}
			if frozen.Values.Native["workbuddyCLIConfigRoot"] != cli || frozen.Sources["workbuddyCLIConfigRoot"] != source || frozen.Values.Native["workbuddyConfigRoot"] != "" {
				t.Fatal("independent CLI resolved a different original configuration", frozen)
			}
			if root, err := NativeConfigRoot("workbuddy", settings.Values{}); err != nil || root != desktop {
				t.Fatal("desktop source used a different configuration", root, err)
			}
			t.Setenv("CODEBUDDY_CONFIG_DIR", t.TempDir())
			t.Setenv("WORKBUDDY_CONFIG_DIR", t.TempDir())
			binding, err := NativeBinding("workbuddy", frozen.Values)
			if err != nil || jsondoc.Get(jsondoc.Get(binding, "environment"), "CODEBUDDY_CONFIG_DIR") != cli {
				t.Fatal("issued CLI did not retain its original configuration", binding, err)
			}
		})
	}
}

func TestWorkBuddyRuntimeArgumentsPreserveCapturedLaunch(t *testing.T) {
	directory := t.TempDir()
	root := nativeTestPackageRequest(t, directory)
	launch := map[string]any{
		"executable": "desktop-runtime", "script": "original-cli",
		"bundle": "original-bundle", "archive": "original-archive",
	}
	before, err := jsondoc.CanonicalJSON(launch)
	if err != nil {
		t.Fatal(err)
	}
	configRoot := t.TempDir()
	binding := map[string]any{"launch": launch, "environment": map[string]any{"CODEBUDDY_CONFIG_DIR": configRoot}}
	sessions := map[string]bool{}
	for range 2 {
		request := map[string]any{"binding": binding, "workspace": t.TempDir(), "read_only": true, "model": "selected-model", "reasoning_effort": "high"}
		dispatch, err := newNativeDispatch(request, directory, func() (map[string]any, error) {
			t.Fatal("issued WorkBuddy requests must not enter current installation discovery")
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		argv, workspace, err := workbuddyArguments(request, directory, jsondoc.Object(dispatch.binding["launch"]), dispatch.workspace, dispatch.environment, "prompt")
		if err != nil {
			t.Fatal(err)
		}
		defer workbuddyCleanup(workspace)
		if len(argv) < 3 || argv[0] != "desktop-runtime" || argv[1] != filepath.Join(root, "internal", "harness", "native_workbuddy.mjs") || argv[2] != "--print" {
			t.Fatalf("runtime argv: %v", argv)
		}
		options := map[string]string{}
		for i := 2; i+1 < len(argv); i++ {
			options[argv[i]] = argv[i+1]
		}
		if options["--model"] != "selected-model" || options["--effort"] != "high" || options["--session-id"] == "" || slices.Contains(argv, "--resume") {
			t.Fatalf("new execution selection changed: %v", argv)
		}
		identity := options["--session-id"]
		if sessions[identity] || filepath.Base(workspace) != identity {
			t.Fatalf("physical execution must own a distinct session and workspace: %v, %s", argv, workspace)
		}
		sessions[identity] = true
	}
	after, err := jsondoc.CanonicalJSON(launch)
	if err != nil || string(after) != string(before) {
		t.Fatalf("runtime arguments changed captured host identity: before=%s after=%s err=%v", before, after, err)
	}
}

func TestWorkBuddyCompletedSourceRecoveryReleasesInvocationWorkspace(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprint(cached), func(t *testing.T) {
			directory := nativeSemanticToolFixture(t)
			request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			jsondoc.Object(request)["provider"] = "workbuddy"
			jsondoc.Object(request)["binding"] = map[string]any{
				"launch":      map[string]any{"executable": "original-runtime", "script": "original-cli", "archive": "original-archive"},
				"environment": map[string]any{"CODEBUDDY_CONFIG_DIR": t.TempDir()},
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			originalRequest := readTestFileBytes(t, filepath.Join(directory, "native-request.json"))
			base := filepath.Join(os.TempDir(), "formal-gates-workbuddy")
			if err := os.MkdirAll(base, 0700); err != nil {
				t.Fatal(err)
			}
			workspace, err := os.MkdirTemp(base, "recovered-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { workbuddyCleanup(workspace) })
			peerSubmitSemantics(directory, map[string]any{"done": true})
			process := map[string]any{"exit_code": 0, "error": ""}
			sourceRecord := map[string]any{"sessionId": "recovered-session", "workspace": jsondoc.Get(request, "workspace"), "nativeWorkspace": workspace, "selection": map[string]any{"model": nil, "reasoning_effort": nil}, "process": process}
			if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), sourceRecord); err != nil {
				t.Fatal(err)
			}
			nativeResourceOwner(t, directory, 0)()
			events := []any{map[string]any{"type": "system", "subtype": "init", "session_id": "recovered-session", "cwd": workspace}, map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "recovered-session", "uuid": "original-result"}}
			var log bytes.Buffer
			for _, event := range events {
				if err := json.NewEncoder(&log).Encode(event); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), log.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			observed, err := streamObserve(workbuddyStream, directory, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			if observed["transcript"] != nil || jsondoc.Get(jsondoc.Get(observed, "usage_evidence"), "unavailableReason") != "workbuddy native usage record unavailable" {
				t.Fatal("missing native usage changed its original availability", observed)
			}
			original, err := jsondoc.CanonicalBody(observed)
			if err != nil {
				t.Fatal(err)
			}
			if cached {
				if err := writeAtomicJSON(filepath.Join(directory, "source.json"), observed); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := 0; attempt < 2; attempt++ {
				source, err := NativeJobSource("workbuddy", directory, ExecutionServices{})
				if err != nil {
					t.Fatal(err)
				}
				if !jsondoc.ValuesEqual(source, observed) {
					t.Fatal("recovery changed original source", source)
				}
				if actual := readTestFileBytes(t, filepath.Join(directory, "source.json")); !bytes.Equal(actual, original) {
					t.Fatalf("recovery changed published source bytes: %s", actual)
				}
				if _, err := os.Stat(workspace); !os.IsNotExist(err) {
					t.Fatalf("accepted recovery retained invocation workspace: %v", err)
				}
				if _, err := workbuddyVerifySource(directory, source, ExecutionServices{}); err != nil {
					t.Fatal("cleanup invalidated original source", err)
				}
				answer, _, identity, err := NativeResultEvidence("workbuddy", directory, source, ExecutionServices{})
				if err != nil || string(answer) != `{"done":true}` || identity != "recovered-session" {
					t.Fatalf("recovery changed original semantic result: %s %s %v", answer, identity, err)
				}
				if actual := readTestFileBytes(t, filepath.Join(directory, "native-request.json")); !bytes.Equal(actual, originalRequest) {
					t.Fatal("recovery changed the original issued request")
				}
			}
		})
	}
}
