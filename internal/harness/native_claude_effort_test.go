package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	proofcodec "formal-gates/internal/harness/proof"
)

// The print-mode peer omits effort from init and reports the current setting
// through the original control connection. It does not call a model.
func TestClaudeExecutionUsesAppliedEffort(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, test := range []struct {
		name, requested, applied, failure string
	}{
		{name: "lowest", requested: "low", applied: "low"},
		{name: "higher", requested: "high", applied: "high"},
		{name: "different", requested: "low", applied: "high", failure: "effort selection was not applied"},
		{name: "missing", requested: "low", failure: "effort selection was not applied"},
		{name: "different request", requested: "low", applied: "low", failure: "Native output closed"},
		{name: "default"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, workspace, config := t.TempDir(), resolveNativePath(t.TempDir()), t.TempDir()
			peer, frames := filepath.Join(dir, "peer.cjs"), filepath.Join(dir, "frames.jsonl")
			body := `const assert=require('node:assert/strict'),fs=require('node:fs'),cp=require('node:child_process');
const args=process.argv.slice(2),flags=name=>args[args.indexOf(name)+1],env=process.env;
const server=JSON.parse(fs.readFileSync(flags('--mcp-config'),'utf8')).mcpServers['gatetasks'];
assert.deepEqual(server.args,['harness','native-tools',env.PEER_JOB]);
assert.equal(server.alwaysLoad,true);
assert.equal(flags('--tools'),'AskUserQuestion');
assert.equal(args.includes('--effort'),Boolean(env.PEER_REQUESTED));
if(env.PEER_REQUESTED)assert.equal(flags('--effort'),env.PEER_REQUESTED);
const send=value=>console.log(JSON.stringify(value)),session='original-session';
const read=require('node:readline').createInterface({input:process.stdin});
const reply=(id,response)=>send({type:'control_response',response:{subtype:'success',request_id:id,response}});
let initialized=false,settings=false;
read.on('line',line=>{
 fs.appendFileSync(env.PEER_FRAMES,line+'\n');
 const f=JSON.parse(line);
 if(!initialized){
  assert.deepEqual(f,{type:'control_request',request_id:'models-1',request:{subtype:'initialize'}});
  initialized=true;reply(f.request_id,{});return;
 }
 if(f.type==='control_request'){
  assert.ok(env.PEER_REQUESTED);assert(!settings);
  assert.deepEqual(f,{type:'control_request',request_id:'get_settings',request:{subtype:'get_settings'}});
  settings=true;
  if(env.PEER_SCENARIO==='different request'){
   reply('unrelated-request',{applied:{effort:env.PEER_APPLIED}});
   process.exit(0);
  }
  reply(f.request_id,{applied:{model:'native-model',effort:env.PEER_APPLIED||undefined},effective:{env:{TOKEN:'synthetic-effective-secret'}},sources:[{token:'synthetic-source-secret'}]});
  return;
 }
 assert.deepEqual(f,{type:'user',session_id:'',message:{role:'user',content:'original role material'},parent_tool_use_id:null});
 send({type:'system',subtype:'init',session_id:session,cwd:process.cwd(),model:'native-model',per_turn_effort_active:true});
 const call=cp.spawnSync(server.command,['-test.run=^TestClaudePermissionSemanticPeer$'],{env:{...env,CLAUDE_PERMISSION_SEMANTIC_JOB:env.PEER_JOB}});
 assert.equal(call.status,0,call.stderr?.toString());
 send({type:'result',subtype:'success',is_error:false,session_id:session});
});`
			if err := os.WriteFile(peer, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			env := map[string]any{
				"CLAUDE_CONFIG_DIR": config, "PEER_JOB": dir, "PEER_FRAMES": frames,
				"PEER_SCENARIO": test.name, "PEER_REQUESTED": test.requested, "PEER_APPLIED": test.applied,
			}
			request := map[string]any{
				"provider": "claude", "workspace": workspace, "read_only": true, "prompt": "original role material",
				"model": "native-model", "reasoning_effort": test.requested,
				"binding": map[string]any{"launch": map[string]any{"executable": node, "script": peer}, "environment": env},
			}
			if err := writeAtomicJSON(filepath.Join(dir, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			source, err := claudeNative.run(request, dir, ExecutionServices{})
			wire := readTestFile(t, frames)
			if test.failure != "" {
				if err == nil || !strings.Contains(err.Error(), test.failure) || strings.Contains(wire, `"type":"user"`) {
					t.Fatalf("native setting was not refused before user input: %v, %s", err, wire)
				}
				return
			}
			if err != nil || nativeSelectionString(getOf(getOf(source, "selection"), "reasoning_effort")) != test.applied {
				t.Fatalf("applied effort was not admitted: %v, %v", source, err)
			}
			if strings.Count(wire, `"type":"user"`) != 1 || strings.Contains(wire, `"subtype":"get_settings"`) != (test.requested != "") {
				t.Fatalf("unexpected native requests: %s", wire)
			}
			events := readTestFile(t, filepath.Join(dir, "native-events.jsonl"))
			if strings.Contains(events, "synthetic-effective-secret") || strings.Contains(events, "synthetic-source-secret") {
				t.Fatal("native evidence contains settings payloads beyond the applied selection")
			}
			if test.requested != "" && !strings.Contains(events, `"request_id":"get_settings"`) {
				t.Fatal("native evidence lacks the original settings response identity")
			}
			if err := os.Remove(filepath.Join(dir, "source.json")); err != nil {
				t.Fatal(err)
			}
			recovered, err := claudeNative.reconcile(dir, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
			if err != nil || !proofcodec.ValuesEqual(source, recovered) || readTestFile(t, frames) != wire {
				t.Fatalf("recovery changed or repeated the native selection: %v, %v", recovered, err)
			}
		})
	}
}
