package app

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestCodexWorkerPermissionWaitsForOriginalNativeSelection(t *testing.T) {
	f := newHostHookFixture(t)
	body, err := os.ReadFile(f.transcript)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(body), []byte("\n"))
	var context map[string]any
	if err := json.Unmarshal(lines[len(lines)-1], &context); err != nil {
		t.Fatal(err)
	}
	context["payload"].(map[string]any)["approval_policy"] = map[string]any{"granular": map[string]bool{"rules": true, "sandbox_approval": false}}
	granular, err := json.Marshal(context)
	if err != nil {
		t.Fatal(err)
	}
	for _, complete := range []bool{false, true} {
		current := bytes.Join(lines[:len(lines)-1], []byte("\n"))
		if complete {
			current = append(append(current, '\n'), granular...)
		}
		f.write(f.transcript, append(current, '\n'))
		var payload any
		if err := json.Unmarshal(f.payload("functions.exec_command", "Set-Content file.py x", nil), &payload); err != nil {
			t.Fatal(err)
		}
		material, _, root, _ := boundHostWorkerMaterial(payload, map[string]runScope{}, "codex")
		if (material != nil) != complete {
			t.Fatal("permission qualification ignored original native selection", complete, material)
		}
		if complete && root != f.root {
			t.Fatal("permission qualification lost the issued worker's project", root)
		}
	}
}
