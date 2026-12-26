package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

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
		name, model, effort, initialModel, initialEffort, wantModel, wantEffort string
		catalogue                                                               bool
		profilePatch, noSavedEffort, deferredModel                              bool
	}{
		{name: "saved default", initialEffort: "high", wantEffort: "max"},
		{name: "saved default after current arrives", model: `["profile-provider","native-model"]`, initialEffort: "high", wantEffort: "max", deferredModel: true},
		{name: "different model after current arrives", model: `["profile-provider","other-model"]`, initialEffort: "high", wantModel: `["profile-provider","other-model"]`, wantEffort: "off", deferredModel: true},
		{name: "web saved default", initialEffort: "high", wantEffort: "max", profilePatch: true},
		{name: "provider default", initialEffort: "high", wantEffort: "high", noSavedEffort: true},
		{name: "explicit effort", effort: "low", initialEffort: "high", wantEffort: "low"},
		{name: "explicit off", effort: "off", initialEffort: "high", wantEffort: "off"},
		{name: "different model", model: `["profile-provider","other-model"]`, initialEffort: "high", wantModel: `["profile-provider","other-model"]`, wantEffort: "off"},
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
			if tc.deferredModel {
				created["configOptions"] = jsondoc.List(created["configOptions"])[1:]
			}
			method := "session/new"
			params := map[string]any{"cwd": workspace, "mcpServers": []any{}}
			defaultSelection := map[string]any{"provider": "profile-provider", "model": "native-model"}
			if !tc.noSavedEffort {
				defaultSelection["reasoningEffort"] = "max"
			}
			steps := []peerStep{
				{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
				{On: `"method":"` + method + `"`, Params: params, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
			}
			if tc.deferredModel {
				steps = append(steps, peerStep{On: `"method":"session/new"`, Send: `{"method":"session/update","params":{"sessionId":"native-session","update":{"sessionUpdate":"config_option_update","configOptions":` + mustCanonical(t, options(initialModel, tc.initialEffort)["configOptions"]) + `}}}`})
			}
			if tc.model != "" && tc.model != initialModel || tc.wantEffort != tc.initialEffort {
				if tc.model != "" && tc.model != initialModel {
					steps = append(steps, peerStep{On: `"method":"session/set_config_option"`, Params: map[string]any{"sessionId": "native-session", "configId": "model", "value": tc.model}, Send: `{"id":"@ID@","result":` + mustCanonical(t, options(tc.model, tc.wantEffort)) + `}`})
				} else {
					steps = append(steps, peerStep{On: `"method":"session/set_config_option"`, Params: map[string]any{"sessionId": "native-session", "configId": "reasoning_effort", "value": tc.wantEffort}, Send: `{"id":"@ID@","result":` + mustCanonical(t, options(defaultModel, tc.wantEffort)) + `}`})
				}
			}
			steps = append(steps, peerStep{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`})
			executable, echo := startPeer(t, peerScript{DSHDefault: defaultSelection, Workspace: workspace, Steps: steps})
			request := map[string]any{"package_root": nativeTestPackage(t), "provider": "dsh", "binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "probe": true, "model": tc.model, "reasoning_effort": tc.effort, "selection_options": tc.catalogue}
			if tc.profilePatch {
				request["binding"].(map[string]any)["profilePatch"] = filepath.Join(directory, "web-user.yml")
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			result, err := dshExecute(request, directory, true, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.catalogue {
				catalogue := result["selection_options"].(host.SelectionCatalogue)
				if catalogue.Current.Model != wantModel || catalogue.Default.Model != wantModel || catalogue.Current.Effort != tc.wantEffort || catalogue.Default.Effort != tc.wantEffort {
					t.Fatalf("native defaults: %+v", catalogue)
				}
			} else {
				if jsondoc.Get(result["selection"], "model") != wantModel || jsondoc.Get(result["selection"], "reasoning_effort") != tc.wantEffort {
					t.Fatalf("native selection: %v", result)
				}
				identity, err := readJSONFile(filepath.Join(directory, "identity.json"))
				if err != nil || jsondoc.Get(jsondoc.Get(identity, "selection"), "model") != wantModel || jsondoc.Get(jsondoc.Get(identity, "selection"), "reasoning_effort") != tc.wantEffort {
					t.Fatalf("persisted selection differs from native acknowledgement: %v %v", identity, err)
				}
				if !jsondoc.ValuesEqual(jsondoc.Get(identity, "acknowledgement"), created) {
					t.Fatalf("original native create acknowledgement was replaced: %v", identity)
				}
			}
			frames := readTestFile(t, echo)
			if result["model_calls"] != 0 || strings.Contains(frames, `"method":"session/prompt"`) || strings.Count(frames, `"method":"session/close"`) != 1 {
				t.Fatalf("probe must close its session once without a prompt:\n%s", frames)
			}
		})
	}
}

func TestDSHNativeDefaultFactsAreRequired(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
		{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"native-session","configOptions":[{"id":"model","currentValue":"native-model","options":[{"value":"native-model"}]},{"id":"reasoning_effort","currentValue":"high"}]}}`},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"package_root": nativeTestPackage(t), "binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "probe": true}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := dshExecute(request, directory, true, ExecutionServices{}); !os.IsNotExist(err) {
		t.Fatalf("missing native defaults were admitted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
		t.Fatalf("missing default facts recorded a started session: %v", err)
	}
	frames := readTestFile(t, echo)
	if strings.Contains(frames, `"method":"session/prompt"`) || strings.Count(frames, `"method":"session/close"`) != 1 {
		t.Fatalf("missing native facts must close the opened session once without a prompt:\n%s", frames)
	}
}

func TestDSHProfileDefaultRequiresAcknowledgedEffort(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	model := `["provider","native-model"]`
	created := map[string]any{"sessionId": "native-session", "configOptions": []any{map[string]any{"id": "model", "currentValue": model, "options": []any{map[string]any{"value": model}}}, map[string]any{"id": "reasoning_effort", "currentValue": "high", "options": []any{map[string]any{"value": "high"}, map[string]any{"value": "max"}}}}}
	executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"initialize"`, Files: []peerFile{{Path: filepath.Join(directory, "native-default-selection.json"), Body: `{"provider":"provider","model":"native-model","reasoningEffort":"max"}`}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
		{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
		{On: `"configId":"reasoning_effort"`, Params: map[string]any{"sessionId": "native-session", "configId": "reasoning_effort", "value": "max"}, Send: `{"id":"@ID@","result":` + mustCanonical(t, created) + `}`},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request := map[string]any{"package_root": nativeTestPackage(t), "provider": "dsh", "binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "probe": true}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := dshExecute(request, directory, true, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "native default effort was not applied") {
		t.Fatalf("unacknowledged native default accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
		t.Fatalf("refused default recorded a started session: %v", err)
	}
	frames := readTestFile(t, echo)
	if strings.Contains(frames, `"method":"session/prompt"`) || strings.Count(frames, `"method":"session/close"`) != 1 {
		t.Fatalf("refused default must close the opened session once without a prompt:\n%s", frames)
	}
}
