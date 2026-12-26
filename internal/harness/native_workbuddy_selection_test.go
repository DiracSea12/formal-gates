package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

func TestWorkBuddyNativeModeUsesStrictMCPAndOriginalReadback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, readOnly := range []bool{true, false} {
		for _, choice := range []struct {
			requested, reported string
			rejected            bool
		}{
			{"", "default", false},
			{"default", "default", false},
			{"bypassPermissions", "bypassPermissions", false},
			{"dontAsk", "dontAsk", false},
			{"bypassPermissions", "default", true},
		} {
			t.Run(choice.requested+"/"+choice.reported+"/readOnly="+strconv.FormatBool(readOnly), func(t *testing.T) {
				root, workspace, directory := t.TempDir(), resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
				t.Setenv("TMP", root)
				t.Setenv("TEMP", root)
				t.Setenv("TMPDIR", root)
				script, trace := filepath.Join(root, "workbuddy-peer.cjs"), filepath.Join(root, "input.jsonl")
				mode := choice.requested
				if mode == "" {
					mode = "default"
				}
				body := `const fs=require('node:fs'),assert=require('node:assert/strict');
if(process.argv.includes('--help')){console.log('--session-id stream-json --mcp-config --tools --permission-mode');process.exit(0);}
const args=process.argv.slice(2),value=flag=>args[args.indexOf(flag)+1];
assert.equal(value('--permission-mode'),` + strconv.Quote(mode) + `);
assert.equal(args.includes('--strict-mcp-config'),true);assert.equal(value('--setting-sources'),'');
assert.equal(args.includes('--tools'),` + strconv.FormatBool(readOnly) + `);
if(args.includes('--tools'))assert.equal(value('--tools'),'AskUserQuestion,AskUserForStructuredInput');
assert.equal(value('--model'),'native-model');assert.equal(value('--effort'),'low');
const mcp=JSON.parse(fs.readFileSync(value('--mcp-config')));assert.deepEqual(Object.keys(mcp.mcpServers),['gatetasks']);
assert.deepEqual(mcp.mcpServers['gatetasks'].args,['harness','native-tools',` + strconv.Quote(directory) + `]);
assert.equal(args.includes('--dangerously-skip-permissions'),false);
const identity=value('--session-id');let initialized=false;
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
fs.appendFileSync(` + strconv.Quote(trace) + `,line+'\n');const frame=JSON.parse(line);
if(frame.type==='control_request'){
 assert.equal(frame.request.subtype,'initialize');assert.equal(initialized,false);initialized=true;
 console.log(JSON.stringify({type:'control_response',response:{subtype:'success',request_id:frame.request_id,response:{currentModelId:'native-model'}}}));return;
}
assert.equal(initialized,true);assert.equal(frame.type,'user');assert.equal(frame.session_id,identity);
assert.deepEqual(frame.message,{role:'user',content:'original prompt'});
console.log(JSON.stringify({type:'system',subtype:'init',session_id:identity,cwd:process.cwd(),model:'native-model',effort:'low',permissionMode:` + strconv.Quote(choice.reported) + `}));
console.log(JSON.stringify({type:'result',subtype:'success',is_error:false,session_id:identity,uuid:'native-result',result:'Submitted'}));
});`
				if err := os.WriteFile(script, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				request := map[string]any{"provider": "workbuddy", "binding": map[string]any{"launch": map[string]any{"executable": node, "script": script}}, "workspace": workspace, "read_only": readOnly, "model": "native-model", "reasoning_effort": "low", "prompt": "original prompt"}
				if choice.requested != "" {
					request["options"] = map[string]any{"permission_mode": choice.requested}
				}
				if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				peerSubmitSemantics(directory, map[string]any{"finding": mode})
				result, err := workbuddyNative.run(request, directory, ExecutionServices{})
				nativeSource, sourceErr := readJSONFile(filepath.Join(directory, "native-source.json"))
				if sourceErr != nil {
					t.Fatal(sourceErr)
				}
				if cwd := jsondoc.Text(jsondoc.Get(nativeSource, "nativeWorkspace")); cwd == "" || filepath.Dir(cwd) != filepath.Join(root, "formal-gates-workbuddy") {
					t.Fatalf("native source lost its workspace: %v", nativeSource)
				} else if _, statErr := os.Stat(cwd); !os.IsNotExist(statErr) {
					t.Fatalf("execution retained its native workspace: %v", statErr)
				}
				if choice.rejected {
					if err == nil || !strings.Contains(err.Error(), "native permission mode differs") {
						t.Fatalf("mismatched native mode was accepted: %v %v", result, err)
					}
					if _, err := os.Stat(filepath.Join(directory, "answer.json")); !os.IsNotExist(err) {
						t.Fatal("rejected mode published an answer", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if choice.requested != "" && jsondoc.Get(jsondoc.Get(result, "selection"), "permission_mode") != choice.requested {
					t.Fatal("native mode readback lost", result)
				}
				original := readTestFile(t, trace)
				for range 2 {
					recovered, err := workbuddyNative.reconcile(directory, map[string]any{"exit_code": 0}, ExecutionServices{})
					if err != nil || !jsondoc.ValuesEqual(result, recovered) {
						t.Fatalf("native recovery changed selection: %v %v", recovered, err)
					}
				}
				if readTestFile(t, trace) != original {
					t.Fatal("native recovery sent a new user turn")
				}
			})
		}
	}
}
