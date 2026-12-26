package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

// The local CLI peer has no network client. Each selected value changes the
// arguments it accepts and the native identity/model evidence it publishes.
func TestCursorSelectedNativeFlagsReachPrintAndPreserveRole(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, readOnly := range []bool{true, false} {
		for _, selected := range []struct {
			name    string
			options map[string]string
			flags   []string
		}{
			{"native-default", nil, nil},
			{"trust", map[string]string{"trust": "true"}, []string{"--trust"}},
			{"force", map[string]string{"trust": "false", "force": "true"}, []string{"--force"}},
			{"trust-and-force", map[string]string{"trust": "true", "force": "true"}, []string{"--trust", "--force"}},
		} {
			t.Run(selected.name+"/readOnly="+strconv.FormatBool(readOnly), func(t *testing.T) {
				root := resolveNativePath(t.TempDir())
				workspace, directory, config := filepath.Join(root, "workspace"), filepath.Join(root, "job"), filepath.Join(root, "config")
				for _, path := range []string{workspace, directory, config} {
					if err := os.MkdirAll(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				script, calls := filepath.Join(root, "cursor-peer.cjs"), filepath.Join(root, "calls.jsonl")
				identity, err := host.NewSessionID()
				if err != nil {
					t.Fatal(err)
				}
				model := "model-" + selected.name
				expected := []string{"-p", "--output-format", "stream-json", "--workspace", workspace, "--resume", identity, "--plugin-dir", ""}
				expected = append(expected, selected.flags...)
				if readOnly {
					expected = append(expected, "--mode", "ask")
				}
				expected = append(expected, "--model", model+"[effort=high]", "original "+model)
				settings, _ := json.Marshal(map[string]any{"expected": expected, "workspace": workspace, "directory": directory, "config": config, "model": model, "identity": identity, "calls": calls})
				body := `const fs=require('node:fs'),path=require('node:path'),os=require('node:os'),assert=require('node:assert/strict'),crypto=require('node:crypto');
const settings=` + string(settings) + `;
const args=process.argv.slice(2);
assert.equal(process.cwd(),settings.workspace);assert.equal(process.env.CURSOR_CONFIG_DIR,settings.config);
fs.appendFileSync(settings.calls,JSON.stringify(args)+'\n');
if(args.length===1&&args[0]==='create-chat'){console.log(settings.identity);process.exit(0);}
if(args.length===1&&args[0]==='models'){console.log(settings.model+' - Native model (current, default)');process.exit(0);}
const root=JSON.parse(fs.readFileSync(path.join(settings.directory,'native-source.json'))).pluginRoot;
assert.equal(fs.realpathSync(path.dirname(root)),fs.realpathSync(os.tmpdir()));assert.match(path.basename(root),/^formal-gates-cursor-.+/);
assert.notEqual(root,settings.directory);settings.expected[settings.expected.indexOf('--plugin-dir')+1]=root;
assert.deepEqual(args,settings.expected);
const plugin=args[args.indexOf('--plugin-dir')+1],mcp=JSON.parse(fs.readFileSync(path.join(plugin,'.mcp.json')));
assert.deepEqual(Object.keys(mcp.mcpServers),['gatetasks']);
assert.deepEqual(mcp.mcpServers['gatetasks'].args,['harness','native-tools',settings.directory]);
const hooks=JSON.parse(fs.readFileSync(path.join(plugin,'hooks/hooks.json')));
for(const name of ['preToolUse','beforeMCPExecution']){const hook=hooks.hooks[name][0];assert.equal(hook.failClosed,true);assert.equal(hook.matcher,'*');assert.ok(hook.command.includes(' harness cursor-tool-permission '));assert.ok(hook.command.replaceAll('\\','/').includes(settings.directory.replaceAll('\\','/')));}
const store=path.join(settings.config,'chats',crypto.createHash('md5').update(settings.workspace).digest('hex'),settings.identity,'store.db');
fs.mkdirSync(path.dirname(store),{recursive:true});fs.writeFileSync(store,settings.identity+':completed');
fs.writeFileSync(path.join(settings.config,'cli-config.json'),JSON.stringify({model:{modelId:settings.model,displayName:settings.model},selectedModel:{modelId:settings.model,parameters:[{id:'effort',value:'high'}]}}));
console.log(JSON.stringify({type:'system',subtype:'init',session_id:settings.identity,cwd:settings.workspace,model:settings.model}));
console.log(JSON.stringify({type:'result',subtype:'success',is_error:false,session_id:settings.identity,request_id:'native-'+settings.model,result:'Submitted'}));
`
				if err := os.WriteFile(script, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				binding, err := buildCaptureBinding("cursor", map[string]any{"executable": node, "script": script})
				if err != nil {
					t.Fatal(err)
				}
				binding["environment"] = map[string]any{"CURSOR_CONFIG_DIR": config}
				raw, _ := json.Marshal(map[string]any{"provider": "cursor", "binding": binding, "workspace": workspace, "read_only": readOnly, "model": model, "reasoning_effort": "high", "options": selected.options, "prompt": "original " + model})
				request := decodeTestJSON(t, string(raw))
				if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				peerSubmitSemantics(directory, map[string]any{"finding": model})
				result, err := runNativeJob(directory, ExecutionServices{})
				if err != nil || jsondoc.Get(result, "identity") != identity || jsondoc.Get(jsondoc.Get(result, "selection"), "model") != model {
					t.Fatalf("native result=%v error=%v", result, err)
				}
				nativeSource, err := readJSONFile(filepath.Join(directory, "native-source.json"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(jsondoc.Text(jsondoc.Get(nativeSource, "pluginRoot"))); !os.IsNotExist(err) {
					t.Fatalf("completed invocation retained its plugin assets: %v", err)
				}
				originalCalls := readTestFile(t, calls)
				for range 2 {
					recovered, err := cursorNative.reconcile(directory, map[string]any{"exit_code": 0}, ExecutionServices{})
					if err != nil || !jsondoc.ValuesEqual(result, recovered) {
						t.Fatalf("original execution changed during recovery: %v %v", recovered, err)
					}
				}
				if readTestFile(t, calls) != originalCalls {
					t.Fatal("recovery restarted the native CLI")
				}
				catalogue, err := cursorSelectionOptions(func(args ...string) *exec.Cmd {
					cmd := exec.Command(node, append([]string{script}, args...)...)
					cmd.Dir = workspace
					cmd.Env = append(os.Environ(), "CURSOR_CONFIG_DIR="+config)
					return cmd
				})
				if err != nil || len(catalogue.Options) != 2 || catalogue.Current.Options != nil {
					t.Fatalf("native options catalogue=%+v error=%v", catalogue, err)
				}
				for i, id := range []string{"trust", "force"} {
					option := catalogue.Options[i]
					if option.ID != id || option.Kind != "select" || !reflect.DeepEqual(option.Choices, []host.SelectionOptionValue{{Value: "false", Label: "原生默认（不传参数）"}, {Value: "true", Label: "启用原生参数"}}) {
						t.Fatalf("native flag choice changed: %+v", option)
					}
				}
			})
		}
	}
}
