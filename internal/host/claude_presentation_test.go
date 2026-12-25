package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestClaudePresentationConsumesOriginalNativeReceipt(t *testing.T) {
	const session = "parent"
	const marker = "confirmation:current"
	call := Call{Provider: Claude, Session: session, CallID: "toolu_confirmation"}
	for _, plan := range []struct{ name, file, marker, proofSession, request, want string }{
		{name: "original host placement", file: "toolu_confirmation.confirmation-current", marker: marker, proofSession: session, request: "native-placement", want: "native-placement"},
		{name: "no receipt"},
		{name: "different candidate", file: "toolu_confirmation.confirmation-previous", marker: "confirmation:previous", proofSession: session, request: "native-placement"},
		{name: "different recorded candidate", file: "toolu_confirmation.confirmation-current", marker: "confirmation:previous", proofSession: session, request: "native-placement"},
		{name: "different call", file: "toolu_other.confirmation-current", marker: marker, proofSession: session, request: "native-placement"},
		{name: "different display session", file: "toolu_confirmation.confirmation-current", marker: marker, proofSession: "other", request: "native-placement"},
		{name: "missing request identity", file: "toolu_confirmation.confirmation-current", marker: marker, proofSession: session},
	} {
		t.Run(plan.name, func(t *testing.T) {
			home, temporary := t.TempDir(), t.TempDir()
			for _, name := range []string{"TMPDIR", "TEMP", "TMP"} {
				t.Setenv(name, temporary)
			}
			root, err := NativeResponseRoot()
			if err != nil {
				t.Fatal(err)
			}
			write := func(path string, content any) {
				t.Helper()
				body, err := json.Marshal(content)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The host appends the tool_use row only after the replayed call starts.
			write(filepath.Join(home, "projects", "project", session+".jsonl"),
				map[string]any{"type": "user", "sessionId": session, "cwd": t.TempDir(), "message": map[string]any{"content": "original request"}})
			write(filepath.Join(root, NativeResponseConnection+"other", "payload.json"), map[string]string{})
			if plan.file != "" {
				write(filepath.Join(root, NativeResponseConnection+"current", plan.file+".json"),
					map[string]string{"session": plan.proofSession, "marker": plan.marker, "requestId": plan.request})
			}
			got, err := readClaudeDisplayedMessage(call, home, marker, nil)
			if err != nil || got != plan.want {
				t.Fatalf("displayed = %q, %v; want %q", got, err, plan.want)
			}
			got, err = readClaudeDisplayedMessage(call, home, marker, nil)
			if err != nil || got != "" {
				t.Fatalf("displayed receipt was reusable: %q, %v", got, err)
			}
		})
	}
}
