package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func TestDevinDeclaresOriginalFormCapability(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	executable, _ := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}, Send: `{"id":"@ID@","result":{"protocolVersion":1}}`},
		{On: `"method":"session/new"`, Send: `{"id":"@ID@","result":{"sessionId":"original-session","configOptions":[{"id":"model","currentValue":"original-model","options":[{"value":"original-model"}]}]}}`},
	}})
	request := map[string]any{"provider": "devin", "binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true}
	if _, err := devinExecute(request, directory, true, ExecutionServices{}); err != nil {
		t.Fatal(err, readTestFile(t, filepath.Join(directory, "host.stderr")))
	}
}

func awaitRunnerQuestion(t *testing.T, directory string, done <-chan error, finished *bool) map[string]any {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-done:
			*finished = true
			t.Fatalf("native turn ended before question: %v; stderr=%s", err, readTestFile(t, filepath.Join(directory, "host.stderr")))
		case <-deadline:
			t.Fatal("original question never became pending")
		case <-time.After(10 * time.Millisecond):
			records, _ := readNativePendings(directory)
			for _, record := range records {
				if jsondoc.Get(record, "status") == "pending" {
					return jsondoc.Object(record)
				}
			}
		}
	}
}

func TestDevinFormUsesOriginalFrameAndRecovery(t *testing.T) {
	for _, action := range []string{"accept", "decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			params := map[string]any{"sessionId": "original-session", "toolCallId": "original-tool", "requestId": 72, "mode": "form", "message": "Original question?\n  Original detail", "_meta": map[string]any{"original": "metadata"}, "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"original-field": map[string]any{"type": "string"}}, "required": []any{"original-field"}}}
			executable, echo := startPeer(t, peerScript{Workspace: workspace, MCPJob: directory, MCPCommand: testExecutable(t), Args: []string{"--config", filepath.Join(directory, "devin-config.json"), "acp"}, Steps: []peerStep{
				{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}, Send: `{"id":"@ID@","result":{"protocolVersion":1}}`},
				{On: `"method":"session/new"`, Send: `{"id":"@ID@","result":{"sessionId":"original-session","configOptions":[{"id":"model","currentValue":"original-model","options":[{"value":"original-model"}]}]}}`},
				{On: `"method":"session/prompt"`, Params: map[string]any{"sessionId": "original-session", "prompt": []any{map[string]any{"type": "text", "text": "original prompt"}}}, Send: `{"jsonrpc":"2.0","id":"wire-question","method":"elicitation/create","params":` + mustCanonical(t, params) + `}`},
				{On: `"id":"wire-question"`, Semantics: map[string]any{"summary": "original question settled"}, Send: `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`},
			}})
			request := map[string]any{"provider": "devin", "binding": map[string]any{"launch": map[string]any{"executable": executable}}, "workspace": workspace, "read_only": true, "prompt": "original prompt"}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := devinNative.run(request, directory, ExecutionServices{}); done <- err }()
			finished := false
			cleanupNativePermissionPeer(t, directory, done, &finished)
			pending := awaitRunnerQuestion(t, directory, done, &finished)
			for key, value := range params {
				if !jsondoc.ValuesEqual(pending[key], value) {
					t.Fatal("original form parameter changed", key, pending)
				}
			}
			selection, err := readNativeInteraction(pending, nativeTestProjection(t, directory, pending), func(value any) error {
				form := value.(*mcp.Form)
				if form.Message != params["message"] {
					t.Fatal("original message changed", form.Message)
				}
				return answerForm(t, form, json.RawMessage(`{"action":"`+action+`","content":{"original-field":"  original answer\n "}}`))
			})
			if action != "accept" {
				if err == nil {
					t.Fatal("missing native action")
				}
				selection, err = nativeFormActionSelection(pending, nativeTestProjection(t, directory, pending), action)
			}
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{directory, pending}, selection)
			if err != nil {
				t.Fatal(err)
			}
			if err := submitNativeAnswer(candidate, "fixture-host"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				finished = true
				if err != nil {
					t.Fatal(err, readTestFile(t, filepath.Join(directory, "host.stderr")))
				}
			case <-time.After(10 * time.Second):
				t.Fatal("original response was not consumed")
			}
			result := map[string]any{"action": action}
			if action == "accept" {
				result["content"] = map[string]any{"original-field": "  original answer\n "}
			}
			wire := readTestFile(t, echo)
			want := mustCanonical(t, map[string]any{"jsonrpc": "2.0", "id": "wire-question", "result": result})
			if strings.Count(wire, want) != 1 || submitNativeAnswer(candidate, "repeat") == nil {
				t.Fatal("original frame was not delivered exactly once", wire)
			}
			source, err := readJSONFile(filepath.Join(directory, "source.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(directory, "source.json")); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				recovered, err := devinNative.reconcile(directory, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
				if err != nil || !jsondoc.ValuesEqual(source, recovered) {
					t.Fatal("recovery changed original source", recovered, err)
				}
			}
			if readTestFile(t, echo) != wire {
				t.Fatal("recovery repeated a native call")
			}
		})
	}
}

func testExecutable(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkBuddyDeclaresQuestionsBeforeUnconfiguredPrompt(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	directory := t.TempDir()
	script := filepath.Join(directory, "peer.cjs")
	body := `const assert=require('node:assert/strict');let initialized=false;
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 const f=JSON.parse(line);
 if(!initialized){assert.equal(f.type,'control_request');assert.deepEqual(f.request,{subtype:'initialize',capabilities:{askUserQuestion:true,elicitation:{form:true}}});initialized=true;console.log(JSON.stringify({type:'control_response',response:{subtype:'success',request_id:f.request_id,response:{}}}));return;}
 assert.equal(f.type,'user');assert.equal(f.session_id,'original-session');assert.equal(f.message.content,'original prompt');
});`
	if err := os.WriteFile(script, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := newNativeClientWithEnv(workbuddyStreamHooks(nil), []string{node, script, "--session-id", "original-session"}, directory, directory, nil)
	if err != nil {
		t.Fatal(err)
	}
	inputErr := workbuddyPrepareInput(client, map[string]any{}, directory, "original prompt", nil)
	client.stdin.Close()
	if err := client.close(); err != nil || inputErr != nil {
		t.Fatal(inputErr, err, readTestFile(t, filepath.Join(directory, "host.stderr")))
	}
}

func TestWorkBuddyOriginalQuestionRelay(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	f.client.hooks = workbuddyStreamHooks(nil)
	request := map[string]any{"type": "control_request", "request_id": "perm_original", "request": map[string]any{"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "tool_use_id": "original-tool", "input": map[string]any{"questions": []any{map[string]any{"question": "  Original question?\nSecond line", "header": "Original header", "multiSelect": true, "options": []any{map[string]any{"label": "first", "description": "first description"}, map[string]any{"label": "second", "description": "second description"}}}}}}}
	if err := workbuddyHoldInteraction(f.client, request); err != nil {
		t.Fatal(err)
	}
	changed, err := RelayNativeInteractions(f.run, "fixture-host", func(any) error { t.Fatal("question became permission"); return nil }, func(value any) error {
		form := value.(*mcp.Form)
		form.Action = "accept"
		form.Content = json.RawMessage(`{"option_2":true,"text":"  exact free text\n  "}`)
		return nil
	}, nil)
	if err != nil || !changed || !f.client.deliverOneAnswer() {
		t.Fatal(changed, err)
	}
	var frame any
	if err := json.Unmarshal(f.sent.Bytes(), &frame); err != nil {
		t.Fatal(err)
	}
	response := jsondoc.Get(frame, "response")
	if jsondoc.Get(response, "request_id") != "perm_original" || jsondoc.Get(jsondoc.Get(response, "response"), "allowed") != true || jsondoc.Get(jsondoc.Get(jsondoc.Get(jsondoc.Get(response, "response"), "updatedInput"), "answers"), "  Original question?\nSecond line") != "second,   exact free text\n  " {
		t.Fatal("original answer changed", frame)
	}
}

func TestWorkBuddyQuestionsUseOriginalControlFrame(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, mode := range []string{"default", "bypassPermissions"} {
		for _, action := range []string{"accept", "decline", "cancel"} {
			t.Run(mode+"/"+action, func(t *testing.T) {
				root, job, workspace := t.TempDir(), t.TempDir(), t.TempDir()
				script, echo := filepath.Join(root, "peer.cjs"), filepath.Join(root, "wire.jsonl")
				body := `const assert=require('node:assert/strict'),fs=require('node:fs'),cp=require('node:child_process');
if(process.argv.includes('--help')){console.log('--session-id stream-json --mcp-config --tools --permission-mode');process.exit(0);}
const args=process.argv.slice(2),flag=n=>args[args.indexOf(n)+1],id=flag('--session-id'),server=JSON.parse(fs.readFileSync(flag('--mcp-config'),'utf8')).mcpServers['gatetasks'];
assert.equal(flag('--tools'),'AskUserQuestion,AskUserForStructuredInput');assert.equal(flag('--permission-mode'),process.env.PEER_MODE);assert.ok(!args.includes('--allowedTools'));
const out=x=>console.log(JSON.stringify(x));let stage=0;
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 fs.appendFileSync(process.env.PEER_ECHO,line+'\n');const f=JSON.parse(line);
 if(stage++===0){assert.equal(f.type,'control_request');assert.deepEqual(f.request,{subtype:'initialize',capabilities:{askUserQuestion:true,elicitation:{form:true}}});out({type:'control_response',response:{subtype:'success',request_id:f.request_id,response:{}}});return;}
 if(f.type==='user'){assert.equal(f.session_id,id);assert.equal(f.message.content,'original prompt');out({type:'system',subtype:'init',session_id:id,cwd:process.cwd(),permissionMode:process.env.PEER_MODE});
 out({type:'control_request',request_id:'perm_original',_meta:{original:'trace'},request:{subtype:'can_use_tool',tool_name:'AskUserQuestion',tool_use_id:'original-tool',agent_id:'original-agent',input:{metadata:{source:'original-source'},questions:[{question:'Original multi?\nDetails',header:'Multi',multiSelect:true,options:[{label:'one',description:'First'},{label:'two',description:'Second'}]},{question:'Original single?',header:'Single',multiSelect:false,options:[{label:'yes',description:'Yes detail'},{label:'no',description:'No detail'}]}]}}});return;}
 assert.equal(f.type,'control_response');assert.equal(f.response.subtype,'success');assert.equal(f.response.request_id,'perm_original');
 const expected=process.env.PEER_ACTION==='accept'?{allowed:true,updatedInput:{answers:{'Original multi?\nDetails':'one, two,   note  ','Original single?':'  another\nanswer  '}}}:{allowed:false,interrupt:process.env.PEER_ACTION==='cancel'};
 assert.deepEqual(f.response.response,expected);
 const submitted=cp.spawnSync(server.command,['-test.run=^TestWorkBuddyPermissionSemanticPeer$'],{env:{...process.env,WORKBUDDY_PERMISSION_SEMANTIC_JOB:process.env.PEER_JOB}});
 assert.equal(submitted.status,0,submitted.stderr?.toString());out({type:'result',subtype:'success',uuid:'original-result',session_id:id,is_error:false});
});`
				if err := os.WriteFile(script, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				request := map[string]any{"provider": "workbuddy", "workspace": resolveNativePath(workspace), "read_only": true, "prompt": "original prompt", "binding": map[string]any{"launch": map[string]any{"executable": node, "script": script}, "environment": map[string]any{"CODEBUDDY_CONFIG_DIR": root, "PEER_JOB": job, "PEER_ECHO": echo, "PEER_ACTION": action, "PEER_MODE": mode}}}
				if mode != "default" {
					request["options"] = map[string]any{"permission_mode": mode}
				}
				if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { _, err := workbuddyNative.run(request, job, ExecutionServices{}); done <- err }()
				finished := false
				cleanupNativePermissionPeer(t, job, done, &finished)
				pending := awaitRunnerQuestion(t, job, done, &finished)
				if jsondoc.Get(pending["_meta"], "original") != "trace" || jsondoc.Get(jsondoc.Get(pending["input"], "metadata"), "source") != "original-source" || pending["agent_id"] != "original-agent" || pending["tool_use_id"] != "original-tool" {
					t.Fatal("original context changed", pending)
				}
				projection := nativeTestProjection(t, job, pending)
				if projection.permission {
					t.Fatal("question became permission")
				}
				selection, err := readNativeInteraction(pending, projection, func(value any) error {
					form := value.(*mcp.Form)
					if form.Message != "第1题：Multi\n\nOriginal multi?\nDetails\n\n第2题：Single\n\nOriginal single?" {
						t.Fatal("question or header changed", form.Message)
					}
					content := `{"option_1_1":true,"option_1_2":true,"option_1_2-text_1":"  note  ","choice_2-text_2":"  another\nanswer  "}`
					return answerForm(t, form, json.RawMessage(`{"action":"`+action+`","content":`+content+`}`))
				})
				if action != "accept" {
					if err == nil {
						t.Fatal("missing native action")
					}
					selection, err = nativeFormActionSelection(pending, projection, action)
				}
				if err != nil {
					t.Fatal(err)
				}
				candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{job, pending}, selection)
				if err != nil {
					t.Fatal(err)
				}
				if err := submitNativeAnswer(candidate, "fixture-host"); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					finished = true
					if err != nil {
						t.Fatal(err, readTestFile(t, filepath.Join(job, "host.stderr")))
					}
				case <-time.After(10 * time.Second):
					t.Fatal("original answer was not consumed")
				}
				wire := readTestFile(t, echo)
				if strings.Count(wire, `"type":"control_response"`) != 1 || submitNativeAnswer(candidate, "repeat") == nil {
					t.Fatal("original answer was not delivered exactly once", wire)
				}
				source, err := readJSONFile(filepath.Join(job, "source.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(job, "source.json")); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					recovered, err := workbuddyNative.reconcile(job, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
					if err != nil || !jsondoc.ValuesEqual(source, recovered) {
						t.Fatal("recovery changed original source", recovered, err)
					}
				}
				if readTestFile(t, echo) != wire {
					t.Fatal("recovery repeated a native call")
				}
			})
		}
	}
}

func TestWorkBuddyWithdrawalKeepsOtherOriginalQuestion(t *testing.T) {
	f := newAnswerReceiptFixture(t, "workbuddy")
	f.client.hooks = workbuddyStreamHooks(nil)
	for _, id := range []string{"first", "second"} {
		frame := map[string]any{"type": "control_request", "request_id": "perm_" + id, "request": map[string]any{"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "tool_use_id": "tool_" + id, "input": map[string]any{"questions": []any{map[string]any{"question": id}}}}}
		if err := workbuddyHoldInteraction(f.client, frame); err != nil {
			t.Fatal(err)
		}
	}
	records, err := readNativePendings(f.job)
	if err != nil || len(records) != 2 {
		t.Fatal(records, err)
	}
	first, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, jsondoc.Object(records[0])}, nativeSelection{Responses: []nativeQuestionResponse{{Text: "first answer"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(first, "fixture-host"); err != nil {
		t.Fatal(err)
	}
	notification := func(tool string) error {
		return workbuddyHoldInteraction(f.client, map[string]any{"type": "control_notification", "channel": "permission", "data": map[string]any{"requestId": "perm_first", "toolCallId": tool, "decision": "allow", "resolvedBy": "a2a"}})
	}
	if err := notification("tool_second"); err != nil || f.client.holdings[0].status != "pending" {
		t.Fatal("unrelated tool withdrew question", err)
	}
	if err := notification("tool_first"); err != nil || f.client.holdings[0].status != "invalidated" {
		t.Fatal("original withdrawal was not applied", err)
	}
	if !f.client.deliverOneAnswer() || f.sent.Len() != 0 || submitNativeAnswer(first, "late") == nil {
		t.Fatal("withdrawal became approval or consumed a late answer", f.sent.String())
	}
	second, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, jsondoc.Object(records[1])}, nativeSelection{Responses: []nativeQuestionResponse{{Text: "  second answer  "}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(second, "fixture-host"); err != nil || !f.client.deliverOneAnswer() {
		t.Fatal("unrelated question was blocked", err)
	}
	want := map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": "perm_second", "response": map[string]any{"allowed": true, "updatedInput": map[string]any{"answers": map[string]any{"second": "  second answer  "}}}}}
	if strings.TrimSpace(f.sent.String()) != mustCanonical(t, want) || f.client.deliverOneAnswer() {
		t.Fatal("parallel question lost its original response", f.sent.String())
	}
}
