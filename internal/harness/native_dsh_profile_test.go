package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestDSHDesktopProfilePrecedesAmbientCLI(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("DSH Desktop has no Linux installation")
	}
	base := resolveNativePath(t.TempDir())
	t.Setenv("HOME", base)
	t.Setenv("USERPROFILE", base)
	t.Setenv("APPDATA", filepath.Join(base, "configuration"))
	t.Setenv("DSH_HOME", "")
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(config, "dsh-desktop", "harness")
	patch := filepath.Join(home, "profiles", "web", "cordis.patch.yml")
	desktop := filepath.Join(base, "desktop", "DSH Desktop.exe")
	archive := filepath.Join(filepath.Dir(desktop), "resources", "app.asar")
	for _, file := range []string{patch, filepath.Join(filepath.Dir(patch), "package.json"), desktop, archive} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("native profile fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	original := dshDesktopInstall
	dshDesktopInstall = func() (string, string) { return desktop, filepath.Dir(archive) }
	t.Cleanup(func() { dshDesktopInstall = original })
	cliDirectory := t.TempDir()
	cli := writeDSHLookupTarget(t, cliDirectory)
	t.Setenv("PATH", cliDirectory)
	for _, tc := range []struct {
		name, executable, explicitHome, wantExecutable, wantHome, wantPatch string
		unavailableDesktop                                                  bool
	}{
		{"desktop", "", "", desktop, home, patch, false},
		{"explicit executable", cli, "", cli, filepath.Join(base, ".dsh"), "", false},
		{"explicit home", "", filepath.Join(base, "separate"), cli, filepath.Join(base, "separate"), "", false},
		{"unavailable desktop", "", "", cli, filepath.Join(base, ".dsh"), "", true},
		{"explicit retained desktop home", "", home, cli, home, patch, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unavailableDesktop {
				dshDesktopInstall = func() (string, string) { return "", "" }
				t.Cleanup(func() { dshDesktopInstall = func() (string, string) { return desktop, filepath.Dir(archive) } })
			}
			values := map[string]string{}
			if tc.executable != "" {
				values["dshExecutable"] = tc.executable
			}
			if tc.explicitHome != "" {
				values["dshConfigRoot"] = tc.explicitHome
			}
			sources := map[string]string{}
			if err := dshResolvePaths(values, sources); err != nil {
				t.Fatal(err)
			}
			if values["dshExecutable"] != resolveNativePath(tc.wantExecutable) || values["dshConfigRoot"] != resolveNativePath(tc.wantHome) || values["dshProfilePatch"] != tc.wantPatch {
				t.Fatalf("selection crossed native profile: %#v", values)
			}
			binding, err := dshConfiguredBinding(settings.Values{Native: values})
			if err != nil {
				t.Fatal(err)
			}
			if nativeSelectionString(binding["profilePatch"]) != tc.wantPatch || getOf(binding["environment"], "DSH_HOME") != resolveNativePath(tc.wantHome) {
				t.Fatalf("profile origin was not carried: %#v", binding)
			}
			if tc.wantPatch != "" {
				argv := dshArgv(objectOrEmpty(binding["launch"]), "issued-profile.json", tc.wantPatch)
				if !slices.Equal(argv[len(argv)-4:], []string{"--patch", patch, "--patch", "issued-profile.json"}) {
					t.Fatalf("native user patch order: %v", argv)
				}
				if tc.explicitHome == "" && sources["dshConfigRoot"] != "desktop profile" {
					t.Fatalf("native profile source: %v", sources)
				}
			}
		})
	}
	if got := readTestFile(t, patch); got != "native profile fixture" {
		t.Fatal("native user profile was rewritten")
	}
}

func TestDSHPluginReadsNativeDefaultBeforeReady(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	_, source, _, _ := runtime.Caller(0)
	plugin := filepath.Join(filepath.Dir(source), "native_dsh.mjs")
	directory := t.TempDir()
	script := `
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';
import { join } from 'node:path';
const [plugin, directory] = process.argv.slice(1);
const { apply } = await import(pathToFileURL(plugin));
let reads = 0, ready = false;
const expected = {provider: 'profile-provider', model: 'native-model-id', reasoningEffort: 'max'};
const ctx = {
  agentDefaultModel: {currentSelection() {reads++; return expected}},
  on() {},
  provide(name, value) {
    assert.equal(name, 'harnessNativeReady'); assert.equal(value, true);
    assert.deepEqual(JSON.parse(readFileSync(join(directory, 'native-default-selection.json'))), expected);
    ready = true;
  }
};
apply(ctx, {directory, read_only: false});
assert.equal(ready, true); assert.equal(reads, 1);
`
	cmd := exec.Command(node, "--input-type=module", "-e", script, plugin, directory)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("native default service bridge: %v\n%s", err, out)
	}
}

func TestDSHProfileSelectionUsesNativeConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort, identity, initialModel, initialEffort, wantModel, wantEffort string
		catalogue                                                                         bool
		profilePatch, noSavedEffort                                                       bool
	}{
		{name: "saved default", initialEffort: "high", wantEffort: "max"},
		{name: "web saved default", initialEffort: "high", wantEffort: "max", profilePatch: true},
		{name: "provider default", initialEffort: "high", wantEffort: "high", noSavedEffort: true},
		{name: "explicit effort", effort: "low", initialEffort: "high", wantEffort: "low"},
		{name: "different model", model: `["profile-provider","other-model"]`, initialEffort: "high", wantModel: `["profile-provider","other-model"]`, wantEffort: "off"},
		{name: "resume", identity: "native-session", initialModel: `["profile-provider","other-model"]`, initialEffort: "low", wantModel: `["profile-provider","other-model"]`, wantEffort: "low"},
		{name: "catalogue", initialEffort: "high", wantEffort: "max", catalogue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			defaultModel := `["profile-provider","native-model"]`
			initialModel := tc.initialModel
			if initialModel == "" {
				initialModel = defaultModel
			}
			wantModel := tc.wantModel
			if wantModel == "" {
				wantModel = defaultModel
			}
			options := func(model, effort string) map[string]any {
				return map[string]any{"configOptions": []any{
					map[string]any{"id": "model", "currentValue": model, "options": []any{map[string]any{"value": defaultModel, "name": "Native model"}, map[string]any{"value": `["profile-provider","other-model"]`, "name": "Other"}}},
					map[string]any{"id": "reasoning_effort", "currentValue": effort, "options": []any{map[string]any{"value": "off"}, map[string]any{"value": "low"}, map[string]any{"value": "high"}, map[string]any{"value": "max"}}},
				}}
			}
			created := options(initialModel, tc.initialEffort)
			created["sessionId"] = "native-session"
			method := "session/new"
			params := map[string]any{"cwd": workspace, "mcpServers": []any{}}
			if tc.identity != "" {
				method = "session/resume"
				params["sessionId"] = tc.identity
			}
			defaultSelection := map[string]any{"provider": "profile-provider", "model": "native-model"}
			if !tc.noSavedEffort {
				defaultSelection["reasoningEffort"] = "max"
			}
			steps := []peerStep{
				{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
				{On: `"method":"` + method + `"`, Params: params, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
			}
			if tc.identity == "" && (tc.model != "" || tc.wantEffort != tc.initialEffort) {
				if tc.model != "" {
					steps = append(steps, peerStep{On: `"method":"session/set_config_option"`, Params: map[string]any{"sessionId": "native-session", "configId": "model", "value": tc.model}, Send: `{"id":"@ID@","result":` + mustCanonical(t, options(tc.model, tc.wantEffort)) + `}`})
				} else {
					steps = append(steps, peerStep{On: `"method":"session/set_config_option"`, Params: map[string]any{"sessionId": "native-session", "configId": "reasoning_effort", "value": tc.wantEffort}, Send: `{"id":"@ID@","result":` + mustCanonical(t, options(defaultModel, tc.wantEffort)) + `}`})
				}
			}
			steps = append(steps, peerStep{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`})
			executable, echo := startPeer(t, peerScript{DSHDefault: defaultSelection, Workspace: workspace, Steps: steps})
			request := map[string]any{"provider": "dsh", "binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable}}, "workspace": workspace, "identity": tc.identity, "read_only": true, "probe": true, "model": tc.model, "reasoning_effort": tc.effort, "selection_options": tc.catalogue}
			if tc.profilePatch {
				request["binding"].(map[string]any)["profilePatch"] = filepath.Join(directory, "web-user.yml")
			}
			result, err := dshExecute(request, directory, true)
			if err != nil {
				t.Fatal(err)
			}
			if tc.catalogue {
				catalogue := result["selection_options"].(host.SelectionCatalogue)
				if catalogue.Current.Model != wantModel || catalogue.Default.Model != wantModel || catalogue.Current.Effort != tc.wantEffort || catalogue.Default.Effort != tc.wantEffort {
					t.Fatalf("native defaults: %+v", catalogue)
				}
			} else {
				if getOf(result["selection"], "model") != wantModel || getOf(result["selection"], "reasoning_effort") != tc.wantEffort {
					t.Fatalf("native selection: %v", result)
				}
				identity, err := readJSONFile(filepath.Join(directory, "identity.json"))
				if err != nil || getOf(getOf(identity, "selection"), "model") != wantModel || getOf(getOf(identity, "selection"), "reasoning_effort") != tc.wantEffort {
					t.Fatalf("persisted selection differs from native acknowledgement: %v %v", identity, err)
				}
				if !valuesEqual(getOf(identity, "acknowledgement"), created) {
					t.Fatalf("original native create/resume acknowledgement was replaced: %v", identity)
				}
			}
			if result["model_calls"] != 0 || strings.Contains(readTestFile(t, echo), `"method":"session/prompt"`) {
				t.Fatal("model-free probe admitted a prompt")
			}
		})
	}
}

func TestDSHNativeDefaultFactsAreRequired(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
		{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"native-session","configOptions":[{"id":"model","currentValue":"native-model"},{"id":"reasoning_effort","currentValue":"high"}]}}`},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "probe": true}
	if _, err := dshExecute(request, directory, true); !os.IsNotExist(err) {
		t.Fatalf("missing native defaults were admitted: %v", err)
	}
	persisted, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil || getOf(persisted, "identity") != "native-session" || getOf(getOf(persisted, "selection"), "reasoning_effort") != "high" {
		t.Fatalf("missing default facts lost opened native identity: %v %v", persisted, err)
	}
	if strings.Contains(readTestFile(t, echo), `"method":"session/prompt"`) {
		t.Fatal("missing native facts invoked a model")
	}
}

func TestDSHProfileDefaultRequiresAcknowledgedEffort(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	model := `["provider","native-model"]`
	created := map[string]any{"sessionId": "native-session", "configOptions": []any{map[string]any{"id": "model", "currentValue": model}, map[string]any{"id": "reasoning_effort", "currentValue": "high"}}}
	executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"initialize"`, Files: []peerFile{{Path: filepath.Join(directory, "native-default-selection.json"), Body: `{"provider":"provider","model":"native-model","reasoningEffort":"max"}`}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
		{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
		{On: `"configId":"reasoning_effort"`, Params: map[string]any{"sessionId": "native-session", "configId": "reasoning_effort", "value": "max"}, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"provider": "dsh", "binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "probe": true}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := dshExecute(request, directory, true); err == nil || !strings.Contains(err.Error(), "native default effort was not applied") {
		t.Fatalf("unacknowledged native default accepted: %v", err)
	}
	persisted, err := readJSONFile(filepath.Join(directory, "identity.json"))
	if err != nil || !valuesEqual(getOf(persisted, "acknowledgement"), created) || getOf(getOf(persisted, "selection"), "model") != model || getOf(getOf(persisted, "selection"), "reasoning_effort") != "high" {
		t.Fatalf("refused default changed original native identity facts: %v %v", persisted, err)
	}
	if identity, err := NativeStartEvidence("dsh", directory); err != nil || identity != "native-session" {
		t.Fatalf("opened native identity cannot be recovered: %q %v", identity, err)
	}
	if strings.Contains(readTestFile(t, echo), `"method":"session/prompt"`) {
		t.Fatal("rejected default selection invoked a model")
	}
}
