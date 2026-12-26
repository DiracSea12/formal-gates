package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

// The peer reports a native mode and checks the original question's wire reply.
// Its scripted answer is not a real user's decision or a stock host run.
func TestClaudeQuestionsUseOriginalControlFrame(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, mode := range []string{"default", "bypassPermissions"} {
		for _, scenario := range []struct {
			name, action string
			reopen       bool
		}{
			{name: "accept", action: "accept"},
			{name: "decline", action: "decline"},
			{name: "cancel", action: "cancel"},
			{name: "dismiss and reopen", action: "accept", reopen: true},
		} {
			t.Run(mode+"/"+scenario.name, func(t *testing.T) {
				action := scenario.action
				root, run, workspace := t.TempDir(), t.TempDir(), t.TempDir()
				job := filepath.Join(run, "jobs", "original")
				if err := os.MkdirAll(job, 0700); err != nil {
					t.Fatal(err)
				}
				script, echo := filepath.Join(root, "peer.cjs"), filepath.Join(root, "wire.jsonl")
				body := `const assert=require('node:assert/strict'),fs=require('node:fs'),cp=require('node:child_process');
const args=process.argv.slice(2),flag=n=>args[args.indexOf(n)+1],id='original-session',server=JSON.parse(fs.readFileSync(flag('--mcp-config'),'utf8')).mcpServers['gatetasks'];
assert.equal(process.env.FORMAL_GATES_CLAUDE_RUNNER,'1');
assert.equal(flag('--tools'),'AskUserQuestion');assert.equal(flag('--permission-prompt-tool'),'stdio');assert.ok(!args.includes('--allowedTools'));assert.ok(!args.includes('--permission-mode'));
assert.deepEqual(server.args,['harness','native-tools',process.env.PEER_JOB]);
const out=x=>console.log(JSON.stringify(x)),original={metadata:{source:'original-source'},annotations:{original:true},questions:[{question:'Original multi?\nDetails',header:'Multi',multiSelect:true,options:[{label:'one',description:'First'},{label:'two',description:'Second'}]},{question:'Original single?',header:'Single',multiSelect:false,options:[{label:'yes',description:'Yes detail'},{label:'no',description:'No detail'}]}]};let stage=0;
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 fs.appendFileSync(process.env.PEER_ECHO,line+'\n');const f=JSON.parse(line);
 if(stage++===0){assert.equal(f.type,'control_request');assert.deepEqual(f.request,{subtype:'initialize'});out({type:'control_response',response:{subtype:'success',request_id:f.request_id,response:{}}});return;}
 if(f.type==='user'){assert.deepEqual(f,{type:'user',session_id:'',message:{role:'user',content:'original prompt'},parent_tool_use_id:null});out({type:'system',subtype:'init',session_id:id,cwd:process.cwd(),model:'native-model',permissionMode:process.env.PEER_MODE});
 out({type:'control_request',request_id:'original-question',_meta:{original:'trace'},request:{subtype:'can_use_tool',tool_name:'AskUserQuestion',tool_use_id:'original-tool',agent_id:'original-agent',requires_user_interaction:true,input:original}});return;}
 assert.equal(f.type,'control_response');assert.equal(f.response.subtype,'success');assert.equal(f.response.request_id,'original-question');
 const expected=process.env.PEER_ACTION==='accept'?{behavior:'allow',updatedInput:{...original,answers:{'Original multi?\nDetails':'one, two,   note  ','Original single?':'  another\nanswer  '}}}:{behavior:'deny',message:'Question declined',interrupt:process.env.PEER_ACTION==='cancel'};
 assert.deepEqual(f.response.response,expected);
 const submitted=cp.spawnSync(server.command,['-test.run=^TestClaudePermissionSemanticPeer$'],{env:{...process.env,CLAUDE_PERMISSION_SEMANTIC_JOB:process.env.PEER_JOB}});
 assert.equal(submitted.status,0,submitted.stderr?.toString());out({type:'result',subtype:'success',session_id:id,is_error:false});
});`
				if err := os.WriteFile(script, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				request := map[string]any{"provider": "claude", "workspace": resolveNativePath(workspace), "read_only": true, "prompt": "original prompt", "model": "native-model", "binding": map[string]any{"launch": map[string]any{"executable": node, "script": script}, "environment": map[string]any{"CLAUDE_CONFIG_DIR": root, "PEER_JOB": job, "PEER_ECHO": echo, "PEER_ACTION": action, "PEER_MODE": mode}}}
				if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				started, ok := proofcodec.ProcessCreationTime(os.Getpid())
				if !ok {
					t.Fatal("cannot observe fixture supervisor")
				}
				if err := writeAtomicJSON(filepath.Join(job, "process.json"), map[string]any{"pid": os.Getpid(), "started_at": started.Unix()}); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { _, err := claudeNative.run(request, job, ExecutionServices{}); done <- err }()
				finished := false
				cleanupNativePermissionPeer(t, job, done, &finished)
				pending := awaitRunnerQuestion(t, job, done, &finished)
				if jsondoc.Get(pending["_meta"], "original") != "trace" || pending["session_id"] != "original-session" || pending["agent_id"] != "original-agent" || pending["tool_use_id"] != "original-tool" || pending["requires_user_interaction"] != true {
					t.Fatal("original question context changed", pending)
				}
				input := pending["input"]
				if nativeTestProjection(t, job, pending).permission {
					t.Fatal("question became ordinary permission")
				}
				if strings.Contains(readTestFile(t, echo), `"type":"control_response"`) {
					t.Fatal("reported native mode answered before its form")
				}
				originalPending := readTestFile(t, nativePendingPath(job))
				forms := 0
				rejectPermission := func(any) error {
					t.Fatal("question became ordinary permission")
					return nil
				}
				replyToForm := func(formAction string) func(any) error {
					return func(value any) error {
						forms++
						form := value.(*mcp.Form)
						wantGroups := []mcp.FormChoiceText{
							{Choice: "choice_1", Text: "text_1", OptionFields: []string{"option_1_1", "option_1_2"}},
							{Choice: "choice_2", Text: "text_2"},
						}
						if form.Message != "第1题：Multi\n\nOriginal multi?\nDetails\n\n第2题：Single\n\nOriginal single?" || !reflect.DeepEqual(form.Questions, wantGroups) {
							t.Fatal("original questions or headings changed", form)
						}
						const content = `{"option_1_1":true,"option_1_2":true,"option_1_2-text_1":"  note  ","choice_2-text_2":"  another\nanswer  "}`
						return answerForm(t, form, json.RawMessage(`{"action":"`+formAction+`","content":`+content+`}`))
					}
				}
				// The runner holds the answer lock while it publishes a question and
				// while it looks for an answer; a relay then shows nothing and the
				// drive asks again.
				relay := func(formAction string) (changed bool, err error) {
					shown := forms
					for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
						changed, err = RelayNativeInteractions(run, "fixture-original-host", rejectPermission, replyToForm(formAction), nil)
						if err != nil || changed || forms != shown {
							break
						}
					}
					return changed, err
				}
				formAction := action
				if scenario.reopen {
					formAction = "cancel"
				}
				changed, err := relay(formAction)
				if formAction == "cancel" {
					if changed || !errors.Is(err, ErrNativeFormDismissed) || forms != 1 || readTestFile(t, nativePendingPath(job)) != originalPending {
						t.Fatal("closing the host form changed the original pending question", changed, forms, err)
					}
					if _, err := os.Stat(nativeAnswerPath(job)); !os.IsNotExist(err) || strings.Contains(readTestFile(t, echo), `"type":"control_response"`) {
						t.Fatal("closing the host form answered the original question", err)
					}
					if scenario.reopen {
						material, err := NativeRequestPayloadDirectory(run, 1)
						if err != nil {
							t.Fatal(err)
						}
						if err := ReopenNativeForm(material, host.Call{}); err != nil {
							t.Fatal(err)
						}
						changed, err = relay(action)
						if err != nil || !changed || forms != 2 {
							t.Fatal("the original form did not reopen and settle", changed, forms, err)
						}
					} else {
						var diagnostics bytes.Buffer
						if code := submitHeldQuestion(t, job, nativeSelection{Cancel: true}, &diagnostics); code != 0 {
							t.Fatal("the original question did not accept explicit cancellation", diagnostics.String())
						}
					}
				} else if err != nil || !changed || forms != 1 {
					t.Fatal("original host form did not settle", changed, forms, err)
				}
				select {
				case err := <-done:
					finished = true
					if err != nil {
						t.Fatal(err, readTestFile(t, filepath.Join(job, "host.stderr")))
					}
				case <-time.After(10 * time.Second):
					t.Fatal("original question response was not consumed")
				}
				records, err := readNativePendings(job)
				if err != nil || len(records) != 1 || !reflect.DeepEqual(jsondoc.Get(records[0], "input"), input) || jsondoc.Get(records[0], "status") != "delivered" || jsondoc.Get(records[0], "actualAnswerDigest") == nil {
					t.Fatal("original input/actual answer receipt changed", records, err)
				}
				wire := readTestFile(t, echo)
				if strings.Count(wire, `"type":"control_response"`) != 1 {
					t.Fatal("original question was not delivered once", wire)
				}
				if changed, err := RelayNativeInteractions(run, "fixture-original-host", nil, func(any) error {
					t.Fatal("answered question was shown again")
					return nil
				}, nil); err != nil || changed {
					t.Fatal("answered question was replayed", changed, err)
				}
				source, err := readJSONFile(filepath.Join(job, "source.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(job, "source.json")); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					recovered, err := claudeNative.reconcile(job, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
					if err != nil || !jsondoc.ValuesEqual(source, recovered) {
						t.Fatal("recovery changed original question source", recovered, err)
					}
				}
				if readTestFile(t, echo) != wire {
					t.Fatal("recovery repeated an original question")
				}
			})
		}
	}
}
