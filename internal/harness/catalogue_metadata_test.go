package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexCatalogueRetainsEveryNativeModelMetadata(t *testing.T) {
	root := resolveNativePath(t.TempDir())
	executable, echo := startPeer(t, peerScript{Workspace: root, Steps: []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{}}`},
		{On: `"method":"config/read"`, Params: map[string]any{"cwd": root, "includeLayers": false}, Send: `{"id":"@ID@","result":{"config":{"model":"original","model_reasoning_effort":"high","service_tier":"default","model_context_window":123456}}}`},
		{On: `"method":"model/list"`, Params: map[string]any{"includeHidden": true}, Send: `{"id":"@ID@","result":{"data":[{"model":"original","supportedReasoningEfforts":[{"reasoningEffort":"high"}],"defaultReasoningEffort":"high"}],"nextCursor":"page"}}`},
		{On: `"cursor":"page"`, Params: map[string]any{"includeHidden": true, "cursor": "page"}, Send: `{"id":"@ID@","result":{"data":[{"model":"other","supportedReasoningEfforts":[{"reasoningEffort":"low"}],"defaultReasoningEffort":"low","serviceTiers":[{"id":"priority","name":"Fast"}]},{"model":"unreported"},{"model":"unsupported","supportedReasoningEfforts":[]}],"nextCursor":null}}`},
	}})
	client, err := newNativeClientWithEnv(nativeHooks{}, []string{executable}, root, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()
	if _, err := client.request("initialize", map[string]any{}, nativeUnbounded); err != nil {
		t.Fatal(err)
	}
	cat, err := codexSelectionOptions(client, root)
	if err != nil || len(cat.Models) != 4 || !reflect.DeepEqual(cat.Models[0].Efforts, []string{"high"}) || !reflect.DeepEqual(cat.Models[1].Efforts, []string{"low"}) || cat.Models[1].DefaultEffort != "low" || cat.Models[1].Options[0].Choices[0].Value != "priority" || cat.Models[2].Efforts != nil || cat.Models[3].Efforts == nil || len(cat.Models[3].Efforts) != 0 || cat.Default.Model != "original" || cat.Default.Effort != "high" || cat.Current.Options["service_tier"] != "default" || cat.Options[0].Current != "123456" {
		t.Fatalf("full native catalogue: %+v %v", cat, err)
	}
	if lines := strings.Split(strings.TrimSpace(readTestFile(t, echo)), "\n"); len(lines) != 4 {
		t.Fatalf("metadata issued extra native calls: %v", lines)
	}
}

func TestClaudeCatalogueRetainsAllNativeEffortsAndDefaults(t *testing.T) {
	root := resolveNativePath(t.TempDir())
	executable, _ := startPeer(t, peerScript{Workspace: root, Steps: []peerStep{
		{On: `"subtype":"initialize"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"models-1","response":{"models":[{"value":"original","supportedEffortLevels":["high"]},{"value":"other","supportedEffortLevels":["low"],"supportsFastMode":true},{"value":"unsupported","supportsEffort":false},{"value":"unreported"}]}}}`},
		{On: `"subtype":"get_settings"`, Send: `{"type":"control_response","response":{"subtype":"success","request_id":"get_settings","response":{"effective":{"autoCompactWindow":123456},"applied":{"model":"original","effort":"high"}}}}`},
	}})
	cat, err := claudeSelectionOptions(map[string]any{"executable": executable}, root, t.TempDir(), nil)
	if err != nil || len(cat.Models) != 4 || !reflect.DeepEqual(cat.Models[0].Efforts, []string{"high"}) || !reflect.DeepEqual(cat.Models[1].Efforts, []string{"low"}) || cat.Models[1].Options[0].ID != "fast_mode" || cat.Models[2].Efforts == nil || cat.Models[3].Efforts != nil || cat.Default.Effort != "high" || cat.Default.Options["autoCompactWindow"] != "123456" {
		t.Fatalf("full native catalogue: %+v %v", cat, err)
	}
}

func TestZCodeCatalogueRetainsEveryOpaqueModelReasoning(t *testing.T) {
	snapshot := decodeTestJSON(t, `{"settings":{"model":{"current":{"providerId":"account","modelId":"original"},"available":[{"ref":{"providerId":"account","modelId":"original"},"reasoning":{"levels":[{"value":"high"}],"defaultLevel":"high"}},{"ref":{"providerId":"other-account","modelId":"other"},"reasoning":{"levels":[{"value":"low"}],"defaultLevel":"low"}}]},"thoughtLevel":{"current":"high"}}}`)
	cat := zcodeSelectionOptions(snapshot)
	if len(cat.Models) != 2 || !reflect.DeepEqual(cat.Models[0].Efforts, []string{"high"}) || !reflect.DeepEqual(cat.Models[1].Efforts, []string{"low"}) || cat.Models[1].Value != `{"modelId":"other","providerId":"other-account"}` || cat.Models[1].DefaultEffort != "low" || cat.Default.Effort != "high" {
		t.Fatalf("full native catalogue: %+v", cat)
	}
}

func TestWorkBuddyCatalogueRetainsAllModelOptionsAndOneCLIFallback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	root, echo := t.TempDir(), filepath.Join(t.TempDir(), "calls.jsonl")
	script := filepath.Join(root, "native.cjs")
	body := `const fs = require('fs')
const args = process.argv.slice(2)
fs.appendFileSync(process.env.CATALOGUE_CALLS, JSON.stringify(args) + '\n')
if (args[0] === 'config') {
  if (JSON.stringify(args) !== JSON.stringify(['config', 'get', 'autoCompactWindow'])) {
    process.exit(91)
  }
  process.stdout.write('345678\n')
} else if (args[0] === '--help') {
  if (args.length !== 1) {
    process.exit(92)
  }
  process.stdout.write('--session-id stream-json --mcp-config --tools --permission-mode\n--effort <level> Reasoning effort level (low, high)\n')
} else {
  require('readline').createInterface({input: process.stdin}).on('line', line => {
    const request = JSON.parse(line)
    let response
    if (request.request.subtype === 'initialize') {
      response = {currentModelId: 'original'}
    } else if (request.request.subtype === 'get_available_models') {
      response = {rawModels: [
        {id: 'original', supportsReasoning: true, contextWindow: {defaultLength: 100, supportedLengths: [100, 200]}},
        {id: 'other', supportsReasoning: true, reasoning: {defaultEffort: 'high'}, contextWindow: {defaultLength: 300, supportedLengths: [300, 400]}},
      ]}
    } else {
      process.exit(93)
    }
    process.stdout.write(JSON.stringify({type: 'control_response', response: {subtype: 'success', request_id: request.request_id, response}}) + '\n')
  })
}`
	if err := os.WriteFile(script, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cat, err := workbuddySelectionOptions(map[string]any{"executable": node, "script": script}, root, t.TempDir(), map[string]string{"CATALOGUE_CALLS": echo})
	if err != nil || len(cat.Models) != 2 || !reflect.DeepEqual(cat.Models[0].Efforts, []string{"low", "high"}) || !reflect.DeepEqual(cat.Models[1].Efforts, []string{"low", "high"}) || cat.Models[0].Options[0].Current != "100" || cat.Models[1].Options[0].Current != "300" || cat.Models[1].DefaultEffort != "high" || cat.Options[0].Current != "345678" || cat.Current.Options["context_window"] != "100" {
		t.Fatalf("full native catalogue: %+v %v", cat, err)
	}
	var modes []string
	for _, option := range cat.Options {
		if option.ID == "permission_mode" && option.Kind == "select" {
			for _, choice := range option.Choices {
				modes = append(modes, choice.Value)
			}
		}
	}
	if !reflect.DeepEqual(modes, []string{"default", "acceptEdits", "bypassPermissions", "plan", "dontAsk", "auto"}) || cat.Current.Options["permission_mode"] != "" {
		t.Fatal("native CLI permission choices or unselected default changed", cat)
	}
	if calls := readTestFile(t, echo); strings.Count(calls, `"--help"`) != 1 || strings.Count(calls, `"config"`) != 1 {
		t.Fatalf("metadata probe duplicated native subcommands: %s", calls)
	}
}
