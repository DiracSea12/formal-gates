package harness

import (
	"bytes"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	proofcodec "formal-gates/internal/harness/proof"
)

func TestDSHScopedQuestionUsesOriginalHeldReply(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	f := newAnswerReceiptFixture(t, "dsh")
	for _, file := range []string{"identity.json", "native-source.json"} {
		err := writeAtomicJSON(filepath.Join(f.job, file), map[string]any{"identity": "dsh-session", "sessionId": "dsh-session", "inputId": "dsh-input", "turn": 7})
		if err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	f.client.answerStop = make(chan struct{})
	t.Cleanup(func() { close(f.client.answerStop) })
	serveNativeInteractions(listener, f.client, &dshQuestionInteraction, func(input map[string]any) error {
		return dshQuestionOwner(f.job, "dsh-session", input)
	})
	_, source, _, _ := runtime.Caller(0)
	plugin := filepath.Join(filepath.Dir(source), "native_dsh.mjs")
	const script = `
import assert from 'node:assert/strict'
import {pathToFileURL} from 'node:url'
const [plugin, executable, directory, endpoint, scenario] = process.argv.slice(1)
const {apply} = await import(pathToFileURL(plugin))
const hooks = new Map()
apply({
  agentDefaultModel: {currentSelection: () => ({provider:'fixture', model:'local', reasoningEffort:'low'})},
  on(name, handler) { hooks.set(name, handler) },
  provide() {}, get() {},
}, {directory, executable, read_only:false, question_endpoint:endpoint})
const owner = {session: {header: {id:'dsh-session'}}}
hooks.get('agent/inbox/claimed')({agent:owner, message:{source:{kind:'user'}, id:'dsh-input', content:[]}, turn:7})
const ask = hooks.get('user-questions/request')
const questions = [
  {id:'direction', question:'Original direction?', header:'Direction', options:[{label:'North, dock', description:'near water'}, {label:'Up'}]},
  {id:'tags', question:'Original tags?', multiSelect:true, options:[{label:'One'}, {label:'Two'}]},
]
const otherwise = () => 'delegated'
assert.equal(await ask({agent:{session:owner.session}, questions}, otherwise), 'delegated')
assert.equal(await ask({agent:owner,questions:[{id:'permission', intent:{kind:'approval'}}]}, otherwise), 'delegated')
const abort = new AbortController()
if (scenario === 'withdraw') process.stdin.once('data', () => abort.abort())
const answer = hooks.get('tools/execute')({agent:owner, callId:scenario}, () => ask({agent:owner, questions, signal:abort.signal}, otherwise))
switch (scenario) {
  case 'withdraw': await assert.rejects(answer, {name:'AbortError'}); break
  case 'explicit-cancel': await assert.rejects(answer, {name:'UserQuestionError', code:'ASK_CANCELLED'}); break
  default: console.log(JSON.stringify(await answer)); break
}
`
	for _, scenario := range []string{"accept", "withdraw", "explicit-cancel"} {
		t.Run(scenario, func(t *testing.T) {
			cmd := exec.Command(node, "--input-type=module", "-e", script, plugin, supervisorBinary(t), f.job, listener.Addr().String(), scenario)
			var out, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &stderr
			input, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill() })
			var original nativeHeldQuestion
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				questions, searchErr := nativeRunQuestions(f.run)
				if searchErr != nil {
					t.Fatal(searchErr)
				}
				if len(questions) == 1 {
					original = questions[0]
					break
				}
			}
			record := original.Record
			if record["toolCallId"] != scenario || record["sessionId"] != "dsh-session" || record["inputId"] != "dsh-input" || !proofcodec.ValuesEqual(record["turn"], 7) || record["method"] != "user-question/ask" || record["request_id"] != record["requestId"] {
				t.Fatal("original DSH request identity was not held", record)
			}
			if scenario == "withdraw" {
				if _, err := input.Write([]byte("withdraw\n")); err != nil {
					t.Fatal(err)
				}
			} else {
				if scenario == "explicit-cancel" {
					projection := dshQuestionInteraction.project(record)
					candidate, err := prepareNativeAnswer(original, projection, nativeSelection{Cancel: true})
					if err != nil {
						t.Fatal(err)
					}
					if err := submitNativeAnswer(candidate, "fixture"); err != nil {
						t.Fatal(err)
					}
				} else {
					calls := 0
					changed, err := RelayNativeInteractions(f.run, "fixture", nil, func(value any) error {
						form := value.(*Form)
						if form.Message != "第1题：Direction\n\nOriginal direction?\n\n第2题\n\nOriginal tags?" {
							t.Fatalf("display changed original DSH question: %v", form)
						}
						calls++
						schema, err := form.questionsSchema()
						if err != nil {
							t.Fatal(err)
						}
						choice := func(field string, index int) any {
							options := getOf(getOf(getOf(schema["properties"], field), "items"), "x-openai-suggestions").([]map[string]any)
							return options[index]["const"]
						}
						content := map[string]any{"choice_1": []any{choice("choice_1", 0), "  原注  "}, "choice_2": []any{choice("choice_2", 0), choice("choice_2", 1)}}
						answer := json.RawMessage(mustCanonical(t, map[string]any{"action": "accept", "content": content}))
						return (&mcpServer{extendedFormSupported: true}).confirmAnswer(mcpFrame{Result: answer}, form)
					}, nil)
					if err != nil || !changed || calls != 1 {
						t.Fatal("original DSH answer was not accepted", changed, err, calls)
					}
				}
				if !f.client.deliverOneAnswer() {
					t.Fatal("DSH answer never reached the original channel")
				}
			}
			input.Close()
			if err := cmd.Wait(); err != nil {
				t.Fatalf("question callback exited: %v\n%s", err, stderr.String())
			}
			if scenario == "accept" {
				want := decodeTestJSON(t, `{"answers":[{"id":"direction","selected":["North, dock"],"custom":"  原注  "},{"id":"tags","selected":["One","Two"]}]}`)
				if got := decodeTestJSON(t, out.String()); !proofcodec.ValuesEqual(got, want) {
					t.Fatal("DSH tool caller got different answers", got, want)
				}
			}
			status := "delivered"
			if scenario == "withdraw" {
				status = "invalidated"
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				records, err := readNativePendings(f.job)
				if err != nil {
					t.Fatal(err)
				}
				if current := objectOrEmpty(records[len(records)-1]); current["request_id"] == record["request_id"] && current["status"] == status {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("request never became %s: %v", status, records)
				}
			}
		})
	}
}
