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
			if child, err := os.FindProcess(intOf(jsondoc.Get(process, "pid"))); err == nil {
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
		name, tool         string
		selection          nativeSelection
		allowed, withdrawn bool
	}{
		{name: "accepted", selection: nativeSelection{Choice: 1}, allowed: true},
		{name: "rejected", selection: nativeSelection{Choice: 2}},
		{name: "cancelled", selection: nativeSelection{Cancel: true}},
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
			if tool == "Bash" {
				input = map[string]any{"command": "pwd", "description": "Read working directory"}
			}
			originalInput, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			script, echo, effect := filepath.Join(root, "peer.cjs"), filepath.Join(root, "wire.jsonl"), filepath.Join(root, "effect")
			body := `const assert=require('node:assert/strict'),fs=require('node:fs'),cp=require('node:child_process');
if(process.argv.includes('--help')){console.log('--session-id stream-json --mcp-config --tools --permission-mode');process.exit(0);}
const args=process.argv.slice(2),flag=n=>args[args.indexOf(n)+1];
assert.equal(flag('--permission-mode'),'default');assert.equal(flag('--input-format'),'stream-json');assert.ok(!args.includes('--allowedTools'));
const id=flag('--session-id'),server=JSON.parse(fs.readFileSync(flag('--mcp-config'),'utf8')).mcpServers['gatetasks'];
assert.deepEqual(server.args,['harness','native-tools',process.env.PEER_JOB]);
const out=x=>console.log(JSON.stringify(x));let initialized=false,waiting=false;
const finish=()=>{const submitted=cp.spawnSync(server.command,['-test.run=^TestWorkBuddyPermissionSemanticPeer$'],{env:{...process.env,WORKBUDDY_PERMISSION_SEMANTIC_JOB:process.env.PEER_JOB}});assert.equal(submitted.status,0,submitted.stderr?.toString());out({type:'result',subtype:'success',uuid:'original-result',session_id:id,is_error:false});};
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 fs.appendFileSync(process.env.PEER_ECHO,line+'\n');const f=JSON.parse(line);
 if(!initialized){assert.deepEqual(f.request,{subtype:'initialize',capabilities:{askUserQuestion:true,elicitation:{form:true}}});initialized=true;out({type:'control_response',response:{subtype:'success',request_id:f.request_id,response:{}}});return;}
 if(!waiting){assert.equal(f.type,'user');assert.equal(f.session_id,id);assert.deepEqual(f.message,{role:'user',content:'original prompt'});waiting=true;
  out({type:'system',subtype:'init',session_id:id,cwd:process.cwd()});
  out({type:'control_request',request_id:'original-permission',request:{subtype:'can_use_tool',tool_name:process.env.PEER_TOOL,tool_use_id:'original-tool',input:JSON.parse(process.env.PEER_INPUT)}});
  if(process.env.PEER_WITHDRAWN==='true'){const timer=setInterval(()=>{if(!fs.existsSync(process.env.PEER_CANCEL))return;clearInterval(timer);out({type:'control_notification',channel:'permission',data:{requestId:'original-permission',toolCallId:'original-tool'}});const end=setInterval(()=>{if(fs.existsSync(process.env.PEER_FINISH)){clearInterval(end);finish();}},10);},10);}return;}
 assert.notEqual(process.env.PEER_WITHDRAWN,'true','withdrawn request received late response');
 assert.equal(f.type,'control_response');assert.equal(f.response.subtype,'success');assert.equal(f.response.request_id,'original-permission');
 const r=f.response.response;assert.equal(typeof r.allowed,'boolean');if(r.interrupt){assert.equal(r.allowed,false);assert.equal(r.reason,'Permission request cancelled');}
 if(r.allowed)fs.writeFileSync(process.env.PEER_EFFECT,'original bytes');
 finish();
});`
			if err := os.WriteFile(script, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			environment := map[string]any{"CODEBUDDY_CONFIG_DIR": root, "PEER_JOB": job, "PEER_ECHO": echo, "PEER_EFFECT": effect, "PEER_TOOL": tool, "PEER_INPUT": string(originalInput), "PEER_WITHDRAWN": strconv.FormatBool(decision.withdrawn), "PEER_CANCEL": filepath.Join(root, "cancel"), "PEER_FINISH": filepath.Join(root, "finish")}
			request := map[string]any{"provider": "workbuddy", "workspace": resolveNativePath(workspace), "read_only": false, "prompt": "original prompt", "binding": map[string]any{"launch": map[string]any{"executable": node, "script": script}, "environment": environment}}
			if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := workbuddyNative.run(request, job, ExecutionServices{}); done <- err }()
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
						if jsondoc.Get(record, "request_id") == "original-permission" && jsondoc.Get(record, "status") == "pending" {
							pending = jsondoc.Object(record)
						}
					}
				}
			}
			if jsondoc.Get(pending, "method") != "can_use_tool" || jsondoc.Get(pending, "tool_name") != tool || jsondoc.Get(pending, "tool_use_id") != "original-tool" || !reflect.DeepEqual(pending["input"], input) {
				t.Fatal("permission lost original request", pending)
			}
			if _, err := os.Stat(effect); !os.IsNotExist(err) {
				t.Fatal("effect ran before original host response", err)
			}
			var candidate NativeAnswerCandidate
			if decision.withdrawn {
				if err := os.WriteFile(environment["PEER_CANCEL"].(string), nil, 0600); err != nil {
					t.Fatal(err)
				}
				wait(func() bool {
					records, _ := readNativePendings(job)
					for _, record := range records {
						if jsondoc.Get(record, "request_id") == "original-permission" && jsondoc.Get(record, "status") == "invalidated" {
							return true
						}
					}
					return false
				})
				if err := writeAtomicJSON(filepath.Join(job, "interaction-answer.json"), map[string]any{"request_id": "original-permission", "option": "true"}); err != nil {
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
				candidate, err = prepareNativeAnswerTest(t, nativeHeldQuestion{Directory: job, Record: pending}, decision.selection)
				if err != nil {
					t.Fatal(err)
				}
				if err := submitNativeAnswer(candidate, "original-host-test-response"); err != nil {
					t.Fatal(err)
				}
				if err := submitNativeAnswer(candidate, "repeated-host-test-response"); err == nil {
					t.Fatal("a repeated answer was accepted for the same original permission")
				}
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
			if !decision.withdrawn {
				requireAnswerReceipt(t, candidate, "delivered")
			}
			wire := readTestFile(t, echo)
			count := 1
			if decision.withdrawn {
				count = 0
			}
			if strings.Count(wire, `"type":"control_response"`) != count {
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
				recovered, err := workbuddyNative.reconcile(job, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
				if err != nil {
					t.Fatal(err)
				}
				bytes, _ := json.Marshal(recovered)
				if string(bytes) != string(original) {
					t.Fatal("recovery changed original permission-bound result")
				}
				if !decision.withdrawn {
					requireAnswerReceipt(t, candidate, "delivered")
				}
			}
			if readTestFile(t, echo) != wire {
				t.Fatal("recovery reissued native permission")
			}
		})
	}
}

func TestWorkBuddyManagedToolPermissionRelay(t *testing.T) {
	for _, operation := range []struct {
		tool  string
		input map[string]any
	}{
		{"mcp__gatetasks__workspace", map[string]any{"action": "list", "path": "."}},
		{"mcp__gatetasks__submit_semantics", map[string]any{"summary": "The user answered Ready"}},
	} {
		t.Run(operation.tool, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "workbuddy")
			f.client.hooks = workbuddyStreamHooks(nil)
			metadata := map[string]any{"traceparent": "original-trace"}
			request := map[string]any{"type": "control_request", "request_id": "original-permission", "_meta": metadata, "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": operation.tool, "tool_use_id": "original-tool", "input": operation.input,
			}}
			if err := workbuddyHoldInteraction(f.client, request); err != nil {
				t.Fatal(err)
			}
			if f.client.deliverOneAnswer() || f.sent.Len() != 0 {
				t.Fatal("permission answered before the controlling host")
			}
			calls := 0
			changed, err := RelayNativeInteractions(f.run, "original-host-permission", func(value any) error {
				calls++
				candidate := value.(NativeAnswerCandidate)
				pending := candidate.Pending
				if pending["request_id"] != "original-permission" || pending["tool_name"] != operation.tool || pending["tool_use_id"] != "original-tool" ||
					!reflect.DeepEqual(pending["input"], operation.input) || !reflect.DeepEqual(pending["_meta"], metadata) || candidate.Selection.Choice != 1 {
					t.Fatal("permission changed the original operation", candidate)
				}
				return nil
			}, func(any) error {
				t.Fatal("ordinary permission became a business question")
				return nil
			}, nil)
			if err != nil || !changed || calls != 1 || !f.client.deliverOneAnswer() {
				t.Fatal(changed, calls, err)
			}
			var response any
			if err := json.Unmarshal(f.sent.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": "original-permission", "response": map[string]any{"allowed": true},
			}}
			if !reflect.DeepEqual(response, want) || f.client.deliverOneAnswer() {
				t.Fatal("permission response changed or was sent twice", response)
			}
		})
	}
}

func TestWorkBuddyPermissionRejectsUnmanagedToolNames(t *testing.T) {
	for _, tool := range []string{
		"mcp__formal-gates__workspace", "mcp__formal_gates__submit_semantics",
		"mcp__other__workspace", "mcp__other__submit_semantics",
		"mcp__gatetasks__unknown", "mcp__gatetasks__workspace_extra",
	} {
		t.Run(tool, func(t *testing.T) {
			f := newAnswerReceiptFixture(t, "workbuddy")
			err := workbuddyHoldInteraction(f.client, map[string]any{"type": "control_request", "request_id": "original-permission", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": tool, "tool_use_id": "original-tool", "input": map[string]any{},
			}})
			if err == nil || !strings.Contains(err.Error(), "WORKBUDDY_INTERACTION_UNAVAILABLE") {
				t.Fatal("unsupported tool admitted", tool, err)
			}
			records, err := readNativePendings(f.job)
			if err != nil || len(records) != 0 || f.sent.Len() != 0 {
				t.Fatal("unsupported tool published a permission or response", records, err)
			}
		})
	}
}

func TestWorkBuddyBusinessQuestionCannotBecomePermission(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	err := workbuddyHoldInteraction(f.client, map[string]any{"type": "control_request", "request_id": "original-question", "request": map[string]any{"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "tool_use_id": "original-tool", "input": map[string]any{"questions": []any{map[string]any{"question": "Original?"}}}}})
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
