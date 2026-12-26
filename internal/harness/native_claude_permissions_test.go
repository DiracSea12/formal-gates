package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/jsondoc"
)

func TestClaudePermissionSemanticPeer(t *testing.T) {
	if directory := os.Getenv("CLAUDE_PERMISSION_SEMANTIC_JOB"); directory != "" {
		peerSubmitSemantics(directory, map[string]any{"summary": "original operation settled"})
	}
}

// The native peer checks actual control envelopes and the exact original input.
// Its effect runs only after the requested permission response is delivered.
func TestClaudePermissionUsesOriginalHostResponse(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, decision := range []struct {
		name, tool                   string
		selection                    nativeSelection
		allowed, readOnly, withdrawn bool
	}{
		{name: "accepted", selection: nativeSelection{Choice: 1}, allowed: true},
		{name: "rejected", selection: nativeSelection{Choice: 2}},
		{name: "cancelled", selection: nativeSelection{Cancel: true}},
		{name: "readonly", selection: nativeSelection{Choice: 1}, allowed: true, readOnly: true},
		{name: "withdrawn", withdrawn: true},
		{name: "command-accepted", tool: "Bash", selection: nativeSelection{Choice: 1}, allowed: true},
		{name: "command-rejected", tool: "Bash", selection: nativeSelection{Choice: 2}},
		{name: "command-cancelled", tool: "Bash", selection: nativeSelection{Cancel: true}},
		{name: "command-withdrawn", tool: "Bash", withdrawn: true},
	} {
		t.Run(decision.name, func(t *testing.T) {
			t.Parallel()
			root, job, workspace := t.TempDir(), t.TempDir(), t.TempDir()
			tool := decision.tool
			input := map[string]any{"action": "create", "name": "original-file", "text": "original bytes"}
			if tool == "" {
				tool = "mcp__gatetasks__workspace"
			}
			if decision.readOnly {
				input["action"] = "read"
			}
			if tool == "Bash" {
				input = map[string]any{"command": "pwd", "description": "Read working directory"}
			}
			originalInput, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			script, echo, effect := filepath.Join(root, "peer.cjs"), filepath.Join(root, "wire.jsonl"), filepath.Join(root, "effect")
			body := `const assert=require('node:assert/strict'),fs=require('node:fs'),cp=require('node:child_process');
const args=process.argv.slice(2),flag=n=>args[args.indexOf(n)+1];
assert.equal(flag('--input-format'),'stream-json');assert.equal(flag('--permission-prompt-tool'),'stdio');
assert.ok(!args.includes('--allowedTools'));assert.ok(!args.includes('--permission-mode'));assert.ok(!args.includes('--settings'));
if(process.env.PEER_READONLY==='true')assert.equal(flag('--tools'),'AskUserQuestion');else assert.ok(!args.includes('--tools'));
const id='original-session',server=JSON.parse(fs.readFileSync(flag('--mcp-config'),'utf8')).mcpServers['gatetasks'];
assert.deepEqual(server.args,['harness','native-tools',process.env.PEER_JOB]);
assert.ok(!args.includes('--resume'));
const out=x=>console.log(JSON.stringify(x));let stage=0;
const original=JSON.parse(process.env.PEER_INPUT);
const finish=()=>{const s=cp.spawnSync(server.command,['-test.run=^TestClaudePermissionSemanticPeer$'],{env:{...process.env,CLAUDE_PERMISSION_SEMANTIC_JOB:process.env.PEER_JOB}});assert.equal(s.status,0,s.stderr?.toString());out({type:'result',subtype:'success',session_id:id,is_error:false});};
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 fs.appendFileSync(process.env.PEER_ECHO,line+'\n');const f=JSON.parse(line);
 if(stage===0){assert.equal(f.type,'control_request');assert.equal(f.request.subtype,'initialize');out({type:'control_response',response:{subtype:'success',request_id:f.request_id,response:{}}});stage++;return;}
 if(stage===1){assert.deepEqual(f,{type:'user',session_id:'',message:{role:'user',content:'original prompt'},parent_tool_use_id:null});stage++;
  out({type:'system',subtype:'init',session_id:id,cwd:process.cwd(),model:'native-model'});
  out({type:'control_request',request_id:'original-permission',request:{subtype:'can_use_tool',tool_name:process.env.PEER_TOOL,tool_use_id:'original-tool',input:original}});
  if(process.env.PEER_WITHDRAWN==='true'){const timer=setInterval(()=>{if(!fs.existsSync(process.env.PEER_CANCEL))return;clearInterval(timer);out({type:'control_cancel_request',request_id:'original-permission'});const end=setInterval(()=>{if(fs.existsSync(process.env.PEER_FINISH)){clearInterval(end);finish();}},10);},10);}return;}
 assert.notEqual(process.env.PEER_WITHDRAWN,'true','withdrawn request received late response');
 assert.equal(f.type,'control_response');assert.equal(f.response.subtype,'success');assert.equal(f.response.request_id,'original-permission');
 const r=f.response.response;assert.ok(!('allowed' in r));
 if(r.behavior==='allow'){assert.deepEqual(r,{behavior:'allow',updatedInput:original});fs.writeFileSync(process.env.PEER_EFFECT,'original bytes');}
 else {assert.equal(r.behavior,'deny');assert.equal(typeof r.message,'string');if(r.interrupt)assert.deepEqual(r,{behavior:'deny',message:'Permission request cancelled',interrupt:true});}
 finish();
});`
			if err := os.WriteFile(script, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			environment := map[string]any{"CLAUDE_CONFIG_DIR": root, "PEER_JOB": job, "PEER_ECHO": echo, "PEER_EFFECT": effect, "PEER_CANCEL": filepath.Join(root, "cancel"), "PEER_FINISH": filepath.Join(root, "finish"), "PEER_READONLY": strconv.FormatBool(decision.readOnly), "PEER_WITHDRAWN": strconv.FormatBool(decision.withdrawn)}
			environment["PEER_TOOL"], environment["PEER_INPUT"] = tool, string(originalInput)
			request := map[string]any{"provider": "claude", "workspace": resolveNativePath(workspace), "read_only": decision.readOnly, "prompt": "original prompt", "model": "native-model", "binding": map[string]any{"launch": map[string]any{"executable": node, "script": script}, "environment": environment}}
			if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := claudeNative.run(request, job, ExecutionServices{}); done <- err }()
			finished := false
			cleanupNativePermissionPeer(t, job, done, &finished)
			wait := func(check func() bool) {
				t.Helper()
				deadline := time.After(10 * time.Second)
				for !check() {
					select {
					case err := <-done:
						finished = true
						t.Fatalf("native turn ended: %v; stderr=%s", err, readTestFile(t, filepath.Join(job, "host.stderr")))
					case <-deadline:
						t.Fatal("original native condition did not settle")
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			var pending map[string]any
			wait(func() bool {
				records, _ := readNativePendings(job)
				for _, r := range records {
					if jsondoc.Get(r, "request_id") == "original-permission" && jsondoc.Get(r, "status") == "pending" {
						pending = jsondoc.Object(r)
						return true
					}
				}
				return false
			})
			if pending["session_id"] != "original-session" || pending["tool_name"] != tool || pending["tool_use_id"] != "original-tool" || !reflect.DeepEqual(pending["input"], input) {
				t.Fatal("permission identity/input changed", pending)
			}
			if _, err := os.Stat(effect); !os.IsNotExist(err) {
				t.Fatal("effect preceded host response", err)
			}
			if decision.withdrawn {
				if err := os.WriteFile(environment["PEER_CANCEL"].(string), nil, 0600); err != nil {
					t.Fatal(err)
				}
				wait(func() bool {
					records, _ := readNativePendings(job)
					for _, r := range records {
						if jsondoc.Get(r, "request_id") == "original-permission" && jsondoc.Get(r, "status") == "invalidated" {
							return true
						}
					}
					return false
				})
				if err := writeAtomicJSON(filepath.Join(job, "interaction-answer.json"), map[string]any{"request_id": "original-permission", "option": "allow"}); err != nil {
					t.Fatal(err)
				}
				wait(func() bool {
					raw, _ := os.ReadFile(filepath.Join(job, "interaction-status.json"))
					return strings.Contains(string(raw), "answer-refused-no-pending-request")
				})
				if err := os.WriteFile(environment["PEER_FINISH"].(string), nil, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{Directory: job, Record: pending}, decision.selection)
				if err != nil {
					t.Fatal(err)
				}
				if err := submitNativeAnswer(candidate, "original-host-test-response"); err != nil {
					t.Fatal(err)
				}
				if err := submitNativeAnswer(candidate, "repeated-host-test-response"); err == nil {
					t.Fatal("repeated original permission was accepted")
				}
			}
			select {
			case err := <-done:
				finished = true
				if err != nil {
					t.Fatalf("original native response: %v; stderr=%s", err, readTestFile(t, filepath.Join(job, "host.stderr")))
				}
			case <-time.After(10 * time.Second):
				t.Fatal("original turn did not finish")
			}
			wire := readTestFile(t, echo)
			count := 1
			if decision.withdrawn {
				count = 0
			}
			if strings.Count(wire, `"type":"control_response"`) != count {
				t.Fatal("wrong original permission reply count", wire)
			}
			_, effectErr := os.Stat(effect)
			if decision.allowed && effectErr != nil || !decision.allowed && !os.IsNotExist(effectErr) {
				t.Fatal("effect differs from original decision", effectErr)
			}
			source, err := readJSONFile(filepath.Join(job, "source.json"))
			if err != nil {
				t.Fatal(err)
			}
			original, _ := json.Marshal(source)
			if err := os.Remove(filepath.Join(job, "source.json")); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				recovered, err := claudeNative.reconcile(job, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
				if err != nil {
					t.Fatal(err)
				}
				bytes, _ := json.Marshal(recovered)
				if string(bytes) != string(original) {
					t.Fatal("recovery changed original source")
				}
			}
			if readTestFile(t, echo) != wire {
				t.Fatal("recovery replayed original permission")
			}
		})
	}
}

func TestClaudeBusinessQuestionCannotBecomePermission(t *testing.T) {
	f := newAnswerReceiptFixture(t, "claude")
	if err := writeAtomicJSON(filepath.Join(f.job, "identity.json"), map[string]any{"identity": "original-session"}); err != nil {
		t.Fatal(err)
	}
	err := claudeHoldPermission(f.client, map[string]any{"type": "control_request", "request_id": "original-question", "request": map[string]any{"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "tool_use_id": "original-tool", "input": map[string]any{"questions": []any{}}}})
	if err != nil {
		t.Fatal(err)
	}
	records, err := readNativePendings(f.job)
	if err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
	if nativeTestProjection(t, f.job, jsondoc.Object(records[0])).permission {
		t.Fatal("business question became ordinary permission")
	}
}

func TestClaudeWithdrawalPreservesAnotherOriginalPermission(t *testing.T) {
	client := &nativeClient{directory: t.TempDir(), holdings: []*nativePendingHold{
		{requestID: "withdrawn-request", method: "can_use_tool", status: "pending", options: []any{}, body: map[string]any{"tool_use_id": "withdrawn-tool"}},
		{requestID: "other-request", method: "can_use_tool", status: "pending", options: []any{}, body: map[string]any{"tool_use_id": "other-tool"}},
	}}
	if err := claudeHoldPermission(client, map[string]any{"type": "control_cancel_request", "request_id": "withdrawn-request"}); err != nil {
		t.Fatal(err)
	}
	records, err := readNativePendings(client.directory)
	if err != nil || len(records) != 2 || jsondoc.Get(records[0], "status") != "invalidated" || jsondoc.Get(records[1], "status") != "pending" || jsondoc.Get(records[1], "tool_use_id") != "other-tool" {
		t.Fatal("withdrawal changed another original pending request", records, err)
	}
}
