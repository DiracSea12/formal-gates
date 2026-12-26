package harness

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/jsondoc"
)

func TestNativeNotificationFailureReachesWaitingCaller(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name, response := "terminal", `{"method":"error","params":{"error":{"message":"Account unavailable: subscription expired","codexErrorInfo":"unauthorized"},"willRetry":false}}`
		if retry {
			name, response = "native retry", `{"method":"error","params":{"error":{"message":"Account unavailable: subscription expired","codexErrorInfo":"unauthorized"},"willRetry":true}}`
		}
		t.Run(name, func(t *testing.T) {
			workspace, directory := resolveNativePath(t.TempDir()), t.TempDir()
			params := map[string]any{"clientInfo": map[string]any{"name": "formal-gates", "title": "Formal Gates", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}}
			executable, _ := startPeer(t, peerScript{Args: []string{"app-server", "--stdio"}, Workspace: workspace, Steps: []peerStep{
				{On: `"method":"initialize"`, Params: params, Send: response + "\n" + `{"id":"@ID@","result":{}}`},
			}})
			client, err := newNativeClientWithEnv(nativeHooks{requestPrefix: "CODEX_RPC", transportPrefix: "CODEX_NATIVE"}, []string{executable, "app-server", "--stdio"}, workspace, directory, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.close()
			_, err = client.request("initialize", params, time.Second)
			if retry {
				if err != nil {
					t.Fatalf("native retry interrupted: %v", err)
				}
				return
			}
			var blocked *blockedError
			if !errors.As(err, &blocked) || !blocked.host || !strings.Contains(err.Error(), "Account unavailable: subscription expired") {
				t.Fatalf("platform failure was swallowed: %T %v", err, err)
			}
			writeNativeError(directory, &nativeInvocationError{err}, &bytes.Buffer{})
			failure, readErr := readJSONFile(filepath.Join(directory, "native-error.json"))
			if readErr != nil || jsondoc.Get(failure, "failure_class") != "USER_ACTION_REQUIRED" || !strings.Contains(jsondoc.Text(jsondoc.Get(failure, "error")), "Account unavailable: subscription expired") {
				t.Fatalf("persisted failure=%v, error=%v", failure, readErr)
			}
			if !strings.Contains(readTestFile(t, filepath.Join(directory, "native-events.jsonl")), "Account unavailable: subscription expired") {
				t.Fatal("notification was not retained in native evidence")
			}
		})
	}
}

func TestNativeNotificationFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name, method, code, message string
		retry, success, specific    bool
	}{
		{name: "malformed output", method: "error", code: "MALFORMED_RESPONSE", message: "invalid tool arguments"},
		{name: "classifier first", method: "error", code: "MALFORMED_RESPONSE", message: "invalid tool arguments", specific: true},
		{name: "retry malformed", method: "error", code: "MALFORMED_RESPONSE", message: "invalid tool arguments", retry: true, success: true},
		{name: "tool payload", method: "item/completed", code: "MALFORMED_RESPONSE", message: "tool input is invalid JSON", success: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &nativeClient{messages: newNativeQueue()}
			specific := &blockedError{message: "specific native failure", host: true}
			if tc.specific {
				client.hooks.classify = func(method string, value any, params map[string]any) error {
					if method != "error" || jsondoc.Get(value, "code") != tc.code || jsondoc.Get(params, "error") == nil {
						t.Fatal("classifier lost notification context")
					}
					return specific
				}
			}
			client.messages.put(map[string]any{"method": tc.method, "params": map[string]any{"error": map[string]any{"code": tc.code, "message": tc.message}, "willRetry": tc.retry}})
			_, err := client.receive(nil)
			if tc.success {
				if err != nil {
					t.Fatalf("nonterminal event failed: %v", err)
				}
			} else if tc.specific {
				if err != specific {
					t.Fatalf("classification changed: %v", err)
				}
			} else {
				var model *modelOutputError
				if !errors.As(err, &model) || (&nativeInvocationError{err}).failureClass() != "AGENT_RECOVERABLE_SEMANTIC_ERROR" {
					t.Fatalf("model failure lost: %T %v", err, err)
				}
			}
		})
	}
}
