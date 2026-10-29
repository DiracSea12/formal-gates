package validate

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func init() {
	if os.Getenv("FORMAL_GATES_DSH_REPLY_PEER") == "1" {
		dshReplyPeer()
		os.Exit(0)
	}
	if os.Getenv("FORMAL_GATES_DSH_FORM_PEER") == "1" {
		dshFormPeer()
		os.Exit(0)
	}
}

func TestDSHSDKReplyOutputAndObservation(t *testing.T) {
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("installed DSH SDK root not supplied")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	binary := filepath.Join(home, ".local", "bin", "formal-gates")
	if runtime.GOOS == "windows" {
		binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, content, 0700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(node, filepath.Join("testdata", "dsh_reply_sdk.test.mjs"), sdk)
	command.Env = append(os.Environ(), "FORMAL_GATES_DSH_REPLY_PEER=1", "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("DSH native reply protocol failed: %v\n%s", err, output)
	}
	t.Log(string(output))
}

func dshReplyPeer() {
	send := func(value any) { body, _ := json.Marshal(value); fmt.Println(string(body)) }
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			continue
		}
		switch frame.Method {
		case "initialize":
			send(map[string]any{"id": frame.ID, "result": map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "reply-peer", "version": "1"}, "capabilities": map[string]any{}}})
		case "tools/list":
			send(map[string]any{"id": frame.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "drive", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			var params struct {
				Arguments struct{ Mode string }
				Meta      struct {
					CallID      string `json:"formal-gates/call-id"`
					Observation *struct {
						Session string            `json:"session"`
						CallID  string            `json:"callId"`
						Results []json.RawMessage `json:"results"`
					} `json:"formal-gates/reply-observation"`
				} `json:"_meta"`
			}
			if json.Unmarshal(frame.Params, &params) != nil {
				continue
			}
			boundary := "USER_REPLY"
			view := map[string]any{"boundary": boundary, "userReply": map[string]any{"runId": "original-run", "requestId": "original-request", "revision": 4, "callId": "first-call", "choice": "CANCEL", "reason": "  原话\n保留空白  ", "content": `{"choice":"CANCEL","reason":"  原话\n保留空白  "}`, "accepted": false}}
			if params.Arguments.Mode == "continued" {
				if params.Meta.Observation == nil || params.Meta.Observation.Session != "original-reply-session" || params.Meta.Observation.CallID != params.Meta.CallID || len(params.Meta.Observation.Results) != 1 {
					send(map[string]any{"id": frame.ID, "error": map[string]any{"message": "missing original SDK tool result: " + string(frame.Params)}})
					continue
				}
				var blocks []struct{ Type, Text string }
				if json.Unmarshal(params.Meta.Observation.Results[0], &blocks) != nil || len(blocks) < 2 {
					send(map[string]any{"id": frame.ID, "error": map[string]any{"message": "original SDK result content changed"}})
					continue
				}
				var original struct {
					StructuredContent struct {
						UserReply struct{ CallID, Choice, Reason, Content string }
					} `json:"structuredContent"`
				}
				if json.Unmarshal([]byte(blocks[len(blocks)-1].Text), &original) != nil || original.StructuredContent.UserReply.CallID != "first-call" || original.StructuredContent.UserReply.Choice != "CANCEL" || original.StructuredContent.UserReply.Reason != "  原话\n保留空白  " || original.StructuredContent.UserReply.Content != `{"choice":"CANCEL","reason":"  原话\n保留空白  "}` {
					send(map[string]any{"id": frame.ID, "error": map[string]any{"message": "original native reply changed"}})
					continue
				}
				view = map[string]any{"boundary": "ASK", "originalCall": original.StructuredContent.UserReply.CallID}
			} else if params.Arguments.Mode == "indirect" {
				if params.Meta.Observation != nil {
					send(map[string]any{"id": frame.ID, "error": map[string]any{"message": "indirect call was falsely observed"}})
					continue
				}
				view = map[string]any{"boundary": "USER_INPUT_UNAVAILABLE"}
			}
			send(map[string]any{"id": frame.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "原待办保留。"}}, "structuredContent": view}})
		}
	}
}

// The actual plugin and stdio transport use an isolated protocol peer and a
// native-service test double; this does not claim a live DSH UI interaction.
func TestDSHPluginNativeFormsRetainScopeValuesAndCancellation(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	binary := filepath.Join(home, ".local", "bin", "formal-gates")
	if runtime.GOOS == "windows" {
		binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, content, 0700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(node, filepath.Join("testdata", "dsh_form.test.mjs"))
	command.Env = append(os.Environ(), "FORMAL_GATES_DSH_FORM_PEER=1", "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("native Form protocol failed: %v\n%s", err, output)
	}
	t.Log(string(output))
}

func dshFormPeer() {
	send := func(value any) { body, _ := json.Marshal(value); fmt.Println(string(body)) }
	request := func(id string, schema map[string]any) {
		send(map[string]any{"id": id, "method": "elicitation/create", "params": map[string]any{"mode": "form", "message": "Original native form", "requestedSchema": schema}})
	}
	schema := func(properties map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required}
	}
	var call json.RawMessage
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			continue
		}
		switch frame.Method {
		case "initialize":
			send(map[string]any{"id": frame.ID, "result": map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "isolated-form-peer", "version": "1"}, "capabilities": map[string]any{}}})
		case "tools/list":
			send(map[string]any{"id": frame.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "drive", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			call = append(json.RawMessage(nil), frame.ID...)
			var params struct {
				Meta struct {
					CallID string `json:"formal-gates/call-id"`
					Owner  struct {
						Session string `json:"session"`
					} `json:"formal-gates/owner"`
				} `json:"_meta"`
			}
			if json.Unmarshal(frame.Params, &params) != nil || params.Meta.CallID != "original-drive" || params.Meta.Owner.Session != "original-root" {
				send(map[string]any{"id": call, "error": map[string]any{"message": "original host call identity was not forwarded"}})
				continue
			}
			request("original-form", schema(map[string]any{"choice": map[string]any{"type": "string", "enum": []string{"original-one", "original-two"}, "enumNames": []string{"Same label", "Same label"}}, "text": map[string]any{"type": "string"}, "count": map[string]any{"type": "integer"}}, "choice", "count"))
		case "":
			var id string
			_ = json.Unmarshal(frame.ID, &id)
			switch id {
			case "original-form":
				var result struct {
					Action  string
					Content struct {
						Choice, Text string
						Count        int
					}
				}
				if json.Unmarshal(frame.Result, &result) != nil || result.Action != "accept" || result.Content.Choice != "original-two" || result.Content.Text != "  original text\n😀  " || result.Content.Count != 17 {
					send(map[string]any{"id": call, "error": map[string]any{"message": "original native values changed"}})
					continue
				}
				request("cancelled-form", schema(map[string]any{"value": map[string]any{"type": "boolean"}}, "value"))
				send(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": "cancelled-form"}})
				request("after-cancel", schema(map[string]any{"value": map[string]any{"type": "boolean"}}, "value"))
			case "cancelled-form":
				send(map[string]any{"id": call, "error": map[string]any{"message": "cancelled native Form sent a late answer"}})
			case "after-cancel":
				var result struct {
					Action  string
					Content struct{ Value bool }
				}
				if json.Unmarshal(frame.Result, &result) != nil || result.Action != "accept" || !result.Content.Value {
					send(map[string]any{"id": call, "error": map[string]any{"message": "cancelled request affected its sibling"}})
					continue
				}
				request("unsupported-form", schema(map[string]any{"nested": map[string]any{"type": "object"}}, "nested"))
			case "unsupported-form":
				if len(frame.Error) == 0 {
					send(map[string]any{"id": call, "error": map[string]any{"message": "unsupported form was partly answered"}})
					continue
				}
				send(map[string]any{"id": call, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "native forms complete"}}}})
			}
		}
	}
}
