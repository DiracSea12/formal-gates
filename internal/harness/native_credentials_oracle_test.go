package harness

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/jsondoc"
)

func TestNativeInitializeEvidenceExcludesAccountCredential(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "native-events.jsonl")
	events, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	client := &nativeClient{directory: directory, eventsFile: events, messages: newNativeQueue(), hooks: workbuddyStreamHooks(nil)}
	const credential = "oracle-secret-not-a-real-credential"
	frame := decodeTestJSON(t, `{"type":"control_response","response":{"subtype":"success","request_id":"models-1","response":{"currentModelId":"original-model","account":{"token":"`+credential+`","id":"original-account"}}}}`)
	client.messages.put(frame)
	message, err := client.receive(nil)
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(jsondoc.Get(jsondoc.Get(message, "response"), "response"), "currentModelId") != "original-model" {
		t.Fatal("initialization lost the original model selection")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte(credential)) {
		t.Fatal("initialization persisted an account credential in execution evidence")
	}
}
