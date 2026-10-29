package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkBuddyPermissionSemanticPeer(t *testing.T) {
	if directory := os.Getenv("WORKBUDDY_PERMISSION_SEMANTIC_JOB"); directory != "" {
		peerSubmitSemantics(directory, map[string]any{"summary": "original operation settled"})
	}
}

func cleanupNativePermissionPeer(t *testing.T, directory string, done <-chan error, finished *bool) {
	t.Helper()
	t.Cleanup(func() {
		if *finished {
			return
		}
		if process, err := readJSONFile(filepath.Join(directory, "native-process.json")); err == nil {
			if child, err := os.FindProcess(intOf(getOf(process, "pid"))); err == nil {
				_ = child.Kill()
			}
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("original permission peer did not stop")
		}
	})
}

// The scripted native process checks the real print arguments, stream input,
// request identity and allowed boolean. Only an accepted response runs its
// guarded effect; semantic submission uses the existing managed MCP helper.
func TestWorkBuddyPermissionUsesOriginalHostResponse(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, decision := range []struct {
		name      string
		selection nativeSelection
		allowed   bool
	}{
		{"accepted", nativeSelection{Choice: 1}, true},
		{"rejected", nativeSelection{Choice: 2}, false},
		{"cancelled", nativeSelection{Cancel: true}, false},
	} {
		t.Run(decision.name, func(t *testing.T) {
			t.Parallel()
			root, job, workspace := t.TempDir(), t.TempDir(), t.TempDir()
			script, echo, effect := filepath.Join(root, "peer.cjs"), filepath.Join(root, "wire.jsonl"), filepath.Join(root, "effect")
			body := `const assert=require('node:assert/strict'),fs=require('node:fs'),cp=require('node:child_process');
const args=process.argv.slice(2),flag=n=>args[args.indexOf(n)+1];
assert.equal(flag('--permission-mode'),'default');assert.equal(flag('--input-format'),'stream-json');assert.ok(!args.includes('--allowedTools'));
const id=flag('--session-id'),server=JSON.parse(fs.readFileSync(flag('--mcp-config'),'utf8')).mcpServers['formal-gates'];
assert.deepEqual(server.args,['harness','native-tools',process.env.PEER_JOB]);
const out=x=>console.log(JSON.stringify(x));let waiting=false;
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 fs.appendFileSync(process.env.PEER_ECHO,line+'\n');const f=JSON.parse(line);
 if(!waiting){assert.equal(f.type,'user');assert.equal(f.session_id,id);assert.deepEqual(f.message,{role:'user',content:'original prompt'});waiting=true;
  out({type:'system',subtype:'init',session_id:id,cwd:process.cwd()});
  out({type:'control_request',request_id:'original-permission',request:{subtype:'can_use_tool',tool_name:'mcp__formal-gates__workspace',tool_use_id:'original-tool',input:{action:'create',name:'original-file',text:'original bytes'}}});return;}
 assert.equal(f.type,'control_response');assert.equal(f.response.subtype,'success');assert.equal(f.response.request_id,'original-permission');
 const r=f.response.response;assert.equal(typeof r.allowed,'boolean');if(r.interrupt){assert.equal(r.allowed,false);assert.equal(r.reason,'Permission request cancelled');}
 if(r.allowed)fs.writeFileSync(process.env.PEER_EFFECT,'original bytes');
 const submitted=cp.spawnSync(server.command,['-test.run=^TestWorkBuddyPermissionSemanticPeer$'],{env:{...process.env,WORKBUDDY_PERMISSION_SEMANTIC_JOB:process.env.PEER_JOB}});
 assert.equal(submitted.status,0,submitted.stderr?.toString());
 out({type:'result',subtype:'success',uuid:'original-result',session_id:id,is_error:false});
});`
			if err := os.WriteFile(script, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"provider": "workbuddy", "workspace": resolveNativePath(workspace), "read_only": false, "prompt": "original prompt", "schema": map[string]any{"type": "object"}, "binding": map[string]any{"launch": map[string]any{"executable": node, "script": script}, "environment": map[string]any{"CODEBUDDY_CONFIG_DIR": root, "PEER_JOB": job, "PEER_ECHO": echo, "PEER_EFFECT": effect}}}
			if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := workbuddyExecute(request, job, false); done <- err }()
			finished := false
			cleanupNativePermissionPeer(t, job, done, &finished)
			var pending map[string]any
			deadline := time.After(10 * time.Second)
			for pending == nil {
				select {
				case err := <-done:
					finished = true
					t.Fatalf("native turn ended before permission: %v; stderr=%s", err, readTestFile(t, filepath.Join(job, "host.stderr")))
				case <-deadline:
					t.Fatal("original request never became pending")
				case <-time.After(10 * time.Millisecond):
					records, _ := readNativePendings(job)
					for _, record := range records {
						if getOf(record, "request_id") == "original-permission" && getOf(record, "status") == "pending" {
							pending = objectOrEmpty(record)
						}
					}
				}
			}
			if getOf(pending, "method") != "can_use_tool" || getOf(pending, "tool_use_id") != "original-tool" || getOf(getOf(pending, "input"), "text") != "original bytes" {
				t.Fatal("permission lost original request", pending)
			}
			if _, err := os.Stat(effect); !os.IsNotExist(err) {
				t.Fatal("effect ran before original host response", err)
			}
			candidate, err := prepareNativeAnswer(nativeHeldQuestion{Directory: job, Record: pending}, decision.selection)
			if err != nil {
				t.Fatal(err)
			}
			if err := submitNativeAnswer(candidate, "original-host-test-response"); err != nil {
				t.Fatal(err)
			}
			if err := submitNativeAnswer(candidate, "repeated-host-test-response"); err == nil {
				t.Fatal("a repeated answer was accepted for the same original permission")
			}
			select {
			case err := <-done:
				finished = true
				if err != nil {
					t.Fatalf("native response: %v; stderr=%s", err, readTestFile(t, filepath.Join(job, "host.stderr")))
				}
			case <-time.After(10 * time.Second):
				t.Fatal("native turn did not consume original response")
			}
			wire := readTestFile(t, echo)
			if strings.Count(wire, `"type":"control_response"`) != 1 {
				t.Fatal("permission was not delivered once", wire)
			}
			_, effectErr := os.Stat(effect)
			if decision.allowed && effectErr != nil || !decision.allowed && !os.IsNotExist(effectErr) {
				t.Fatal("guarded effect differs from original decision", effectErr)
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
				recovered, err := workbuddyReconcile(job, map[string]any{"exit_code": 0, "error": ""})
				if err != nil {
					t.Fatal(err)
				}
				bytes, _ := json.Marshal(recovered)
				if string(bytes) != string(original) {
					t.Fatal("recovery changed original permission-bound result")
				}
			}
			if readTestFile(t, echo) != wire {
				t.Fatal("recovery reissued native permission")
			}
		})
	}
}

func TestWorkBuddyBusinessQuestionCannotBecomePermission(t *testing.T) {
	client := &nativeClient{}
	err := workbuddyHoldPermission(client, map[string]any{"type": "control_request", "request_id": "original-question", "request": map[string]any{"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "tool_use_id": "original-tool", "input": map[string]any{"questions": []any{}}}})
	if err == nil || !strings.Contains(err.Error(), "WORKBUDDY_INTERACTION_UNAVAILABLE") {
		t.Fatal("business question became ordinary permission", err)
	}
}
