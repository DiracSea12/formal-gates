package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestWorkBuddyContextCatalogueKeepsEachNativeBudget(t *testing.T) {
	raw := decodeTestJSON(t, `{"rawModels":[{"id":"current","maxInputTokens":700000,"maxOutputTokens":22000,"contextWindow":{"defaultLength":321000,"supportedLengths":[654000,321000,321000,900000,-1]}},{"id":"selected","maxInputTokens":800000,"contextWindow":{"defaultLength":765000,"supportedLengths":[456000,765000]}}]}`)
	catalogue := host.SelectionCatalogue{Models: []host.ModelOption{{Value: "current"}, {Value: "selected"}}, Current: host.ModelSelection{Model: "current"}}
	workbuddyContextOptions(&catalogue, raw)
	if catalogue.Models[0].ContextTokens != 700000 || catalogue.Models[0].OutputTokens != 22000 || len(catalogue.Models[0].Options) != 1 || catalogue.Models[0].Options[0].Current != "321000" || catalogue.Current.Options["context_window"] != "321000" {
		t.Fatalf("native current model budget missing: %+v", catalogue)
	}
	option := catalogue.Models[1].Options[0]
	if option.ID != "context_window" || option.Kind != "select" || option.Current != "765000" || !reflect.DeepEqual(option.Choices, []host.SelectionOptionValue{{Value: "456000", Label: "456000"}, {Value: "765000", Label: "765000"}}) {
		t.Fatalf("native budgets: %+v", option)
	}
	if !reflect.DeepEqual(workbuddyContextLengths(jsondoc.List(jsondoc.Get(raw, "rawModels"))[0]), []string{"321000", "654000"}) {
		t.Fatal("native integer filtering, max constraint or ordering changed")
	}
	if len(catalogue.Options) != 1 || catalogue.Options[0].ID != "autoCompactWindow" || catalogue.Options[0].Kind != "integer" {
		t.Fatalf("compression is a separate integer option: %+v", catalogue.Options)
	}
}

func TestWorkBuddyTokenOptionsUseTheCLINames(t *testing.T) {
	config := workbuddyOptionConfig(map[string]any{"options": map[string]any{"context_window": "654000", "autoCompactWindow": "432123"}})
	if !jsondoc.ValuesEqual(config, map[string]any{"contextWindow": 654000, "autoCompactWindow": 432123}) {
		t.Fatalf("native config: %v", config)
	}
}

// A real child process asserts the control protocol and original values before
// accepting the first user message; no account service or model is contacted.
func TestWorkBuddyPrintOptionsConfigureBeforePrompt(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, mode := range []string{"start", "repeat", "rejected", "wrong-value", "wrong-session", "missing-budget"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			script := filepath.Join(root, "peer.cjs")
			echo := filepath.Join(root, "input.jsonl")
			body := `const assert=require('node:assert/strict'),fs=require('node:fs');
const mode=process.env.PEER_MODE,echo=process.env.PEER_ECHO,args=process.argv.slice(2);
assert.deepEqual(args,['--session-id','native-session']);
const steps=['initialize','get_available_models','set_config'];
let index=0;
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 fs.appendFileSync(echo,line+'\n'); const f=JSON.parse(line);
 if(f.type==='user') {assert.equal(index,3);assert.equal(f.session_id,'native-session');assert.deepEqual(f.message,{role:'user',content:'original prompt'});return;}
 assert.equal(f.type,'control_request'); assert.equal(f.request.subtype,steps[index++]);
 let response={};
 if(f.request.subtype==='initialize') {assert.deepEqual(f.request,{subtype:'initialize',capabilities:{askUserQuestion:true,elicitation:{form:true}}});response={currentModelId:'other'};}
 if(f.request.subtype==='get_available_models') response={rawModels:[{id:'other',maxInputTokens:9999999,contextWindow:{supportedLengths:[222000,888000]}},{id:'target',maxInputTokens:700000,contextWindow:{supportedLengths:mode==='missing-budget'?[333000,444000]:[222000,654000]}}]};
 if(f.request.subtype==='set_config') {
  assert.deepEqual(f.request,{subtype:'set_config',session_id:'native-session',config:{autoCompactWindow:432123,contextWindow:654000}});
  response={session_id:mode==='wrong-session'?'another':'native-session',updated:{autoCompactWindow:432123,contextWindow:mode==='wrong-value'?333000:654000}};
  if(mode==='rejected') response.errors={contextWindow:'original native rejection'};
 }
 console.log(JSON.stringify({type:'control_response',response:{subtype:'success',request_id:f.request_id,response}}));
});`
			if err := os.WriteFile(script, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(root, "job")
			if err := os.Mkdir(directory, 0700); err != nil {
				t.Fatal(err)
			}
			identityFlag := "--session-id"
			client, err := newNativeClientWithEnv(nativeHooks{transportPrefix: "WORKBUDDY_TEST"}, []string{node, script, identityFlag, "native-session"}, root, directory, map[string]string{"PEER_MODE": mode, "PEER_ECHO": echo})
			if err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"model": "target", "options": map[string]any{"context_window": "654000", "autoCompactWindow": "432123", "permission_mode": "bypassPermissions"}}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			err = workbuddyPrepareInput(client, request, directory, "original prompt", nil)
			client.stdin.Close()
			closeErr := client.close()
			input := readTestFile(t, echo)
			rejected := mode == "rejected" || mode == "wrong-value" || mode == "wrong-session" || mode == "missing-budget"
			if rejected {
				if err == nil || strings.Contains(input, `"type":"user"`) {
					t.Fatalf("rejected configuration admitted prompt: %v %s", err, input)
				}
				return
			}
			if err != nil || closeErr != nil {
				t.Fatalf("configure/prompt: %v %v", err, closeErr)
			}
			if !strings.Contains(input, `"type":"user"`) {
				t.Fatal("prompt was not sent")
			}
			if err := workbuddyVerifyOptionEvidence(directory); err != nil {
				t.Fatal(err)
			}
			original := readTestFile(t, filepath.Join(directory, "native-events.jsonl"))
			var ack map[string]any
			if err := forEachNativeEvent(directory, func(value any) error {
				if jsondoc.Get(value, "type") == "control_response" {
					ack = jsondoc.Object(value)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if jsondoc.Get(jsondoc.Get(jsondoc.Get(ack, "response"), "response"), "session_id") != "native-session" || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(jsondoc.Get(ack, "response"), "response"), "updated"), map[string]any{"contextWindow": 654000, "autoCompactWindow": 432123}) {
				t.Fatalf("original acknowledgement evidence missing: %s", original)
			}
			// Recovery consumes the same original acknowledgement and never reissues input.
			if err := workbuddyVerifyOptionEvidence(directory); err != nil {
				t.Fatal(err)
			}
			if readTestFile(t, echo) != input {
				t.Fatal("recovery replayed native input")
			}
			var changed bytes.Buffer
			mutations := 0
			if err := forEachNativeEvent(directory, func(value any) error {
				if jsondoc.Get(value, "type") == "control_response" && jsondoc.Get(jsondoc.Get(value, "response"), "request_id") == "workbuddy-options" {
					jsondoc.Object(jsondoc.Get(jsondoc.Get(jsondoc.Get(value, "response"), "response"), "updated"))["contextWindow"] = 333000
					mutations++
				}
				return json.NewEncoder(&changed).Encode(value)
			}); err != nil {
				t.Fatal(err)
			}
			if mutations != 1 {
				t.Fatalf("changed %d original configuration acknowledgements", mutations)
			}
			if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), changed.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			if err := workbuddyVerifyOptionEvidence(directory); err == nil {
				t.Fatal("wrong acknowledged value accepted on recovery")
			}
		})
	}
}

// The config subcommand has its own argv contract and reports unset as a
// successful empty value. Print-only flags are not accepted by this command.
func TestWorkBuddyCompressionCurrentPreservesNativeConfigResult(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, test := range []struct {
		name, stdout, stderr string
		code                 int
		want                 string
		failure              bool
	}{
		{name: "unset", stdout: "\n"},
		{name: "configured", stdout: "345678\n345678\n", want: "345678"},
		{name: "inconsistent", stdout: "345678\n456789\n", failure: true},
		{name: "invalid", stdout: "false\n", failure: true},
		{name: "authentication rejected", stderr: "original native authentication unavailable", code: 78, failure: true},
		{name: "bounded diagnostics", stderr: strings.Repeat("x", 16*1024), code: 79, failure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			script := filepath.Join(root, "config.cjs")
			body := `const assert=require('node:assert/strict');assert.deepEqual(process.argv.slice(2),['config','get','autoCompactWindow']);process.stdout.write(process.env.PEER_STDOUT);process.stderr.write(process.env.PEER_STDERR);process.exit(Number(process.env.PEER_CODE));`
			if err := os.WriteFile(script, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			current, err := workbuddyCompressionCurrent(map[string]any{"executable": node, "script": script}, root, map[string]string{"PEER_STDOUT": test.stdout, "PEER_STDERR": test.stderr, "PEER_CODE": fmt.Sprint(test.code)})
			if (err != nil) != test.failure || current != test.want {
				t.Fatalf("native current %q, err %v", current, err)
			}
			if test.code != 0 && (err == nil || !strings.Contains(err.Error(), test.stderr[:min(len(test.stderr), 8*1024)])) {
				t.Fatalf("original failure lost: %v", err)
			}
			if test.name == "bounded diagnostics" && len(err.Error()) > 9*1024 {
				t.Fatalf("unbounded error: %d", len(err.Error()))
			}
		})
	}
}

func TestWorkBuddyContextDefaultMatchesNativeBudgetResolution(t *testing.T) {
	for _, defaultValue := range []any{nil, 123000, 654000} {
		raw := map[string]any{"rawModels": []any{map[string]any{"id": "native-model", "maxInputTokens": 700000, "contextWindow": map[string]any{"defaultLength": defaultValue, "supportedLengths": []any{654000, 321000}}}}}
		catalogue := host.SelectionCatalogue{Models: []host.ModelOption{{Value: "native-model"}}, Current: host.ModelSelection{Model: "native-model"}}
		workbuddyContextOptions(&catalogue, raw)
		want := "321000"
		if defaultValue == 654000 {
			want = "654000"
		}
		if catalogue.Models[0].Options[0].Current != want || catalogue.Current.Options["context_window"] != want {
			t.Fatalf("native default resolution: %+v", catalogue)
		}
	}
}
