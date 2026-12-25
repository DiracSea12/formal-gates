package harness

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	proofcodec "formal-gates/internal/harness/proof"
)

// Control metadata stays available to its caller; persisted evidence needs no
// account payload in either execution or model-discovery connections.
func TestNativeControlEvidencePreservesOriginalBusinessResponse(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	for _, entry := range []string{"workbuddy", "claude", "selection"} {
		t.Run(entry, func(t *testing.T) {
			directory := t.TempDir()
			script := filepath.Join(directory, "peer.cjs")
			body := `const assert=require('node:assert/strict');
require('node:readline').createInterface({input:process.stdin}).on('line',line=>{
 const f=JSON.parse(line);assert.equal(f.type,'control_request');assert.equal(f.request_id,'models-1');assert.deepEqual(f.request,{subtype:'initialize'});
 console.log(JSON.stringify({type:'control_response',response:{subtype:'success',request_id:f.request_id,response:{currentModelId:'original-model',settings:{effort:'original-effort'},account:{token:'synthetic-account-token',id:'original-account'}}}}));
});`
			if err := os.WriteFile(script, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			var client *nativeClient
			if entry == "selection" {
				client, err = nativeSelectionControl(map[string]any{"executable": node, "script": script}, directory, directory, nil)
			} else {
				hooks := workbuddyStreamHooks(nil)
				if entry == "claude" {
					hooks = claudeStreamHooks(nil)
				}
				client, err = newNativeClientWithEnv(hooks, []string{node, script}, directory, directory, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer client.close()
			result, err := nativeControlRequest(client, "initialize")
			if err != nil {
				t.Fatal(err)
			}
			want := decodeTestJSON(t, `{"currentModelId":"original-model","settings":{"effort":"original-effort"},"account":{"token":"synthetic-account-token","id":"original-account"}}`)
			if !proofcodec.ValuesEqual(result, want) {
				t.Fatal("live control response changed", result)
			}
			for _, name := range []string{"native-events.jsonl", "protocol.jsonl"} {
				body, err := os.ReadFile(filepath.Join(directory, name))
				if err != nil || bytes.Contains(body, []byte("synthetic-account-token")) {
					t.Fatal("execution evidence contains account credential", name, err)
				}
			}
			event, err := readJSONFile(filepath.Join(directory, "native-events.jsonl"))
			wantEvent := decodeTestJSON(t, `{"type":"control_response","response":{"subtype":"success","request_id":"models-1","response":{"currentModelId":"original-model","settings":{"effort":"original-effort"}}}}`)
			if err != nil || !proofcodec.ValuesEqual(event, wantEvent) {
				t.Fatal("control evidence changed original business fields", event, err)
			}
		})
	}
}
