package validate_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The fake control service is this test binary re-executed; init() catches
// the env marker before the testing framework parses the child's fixed
// "workflow serve" arguments.
func init() {
	if os.Getenv("FORMAL_GATES_FAKE_MCP") == "1" {
		fakeMCPService()
		os.Exit(0)
	}
}

// TestDSHPluginConfigureClientLifecycle runs the plugin's control-client path
// in Node against a fake MCP control service. The helper is installed at the
// plugin's stable launcher path inside an isolated home so the production
// resolution code is exercised exactly as installed. It proves
// request-scoped cancellation, cached-client reuse, and shutdown cleanup
// without touching a real service or any browser.
func TestDSHPluginConfigureClientLifecycle(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	var binary string
	if runtime.GOOS == "windows" {
		binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
	} else {
		binary = filepath.Join(home, ".local", "bin", "formal-gates")
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, content, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "fake-mcp.log")
	cmd := exec.Command(node, filepath.Join("testdata", "dsh_plugin_client.test.mjs"), logFile)
	cmd.Env = append(os.Environ(),
		"FORMAL_GATES_FAKE_MCP=1",
		"FORMAL_GATES_TEST_DSH_LAUNCHER="+binary,
		"FAKE_MCP_LOG="+logFile,
		"HOME="+home,
		"USERPROFILE="+home,
		"LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"),
	)
	out, err := cmd.CombinedOutput()
	t.Logf("plugin client test output:\n%s", out)
	log, _ := os.ReadFile(logFile)
	t.Logf("control protocol:\n%s", log)
	if err != nil {
		t.Fatalf("plugin client test failed: %v", err)
	}
	// The service knows it serves DSH, which selects DSH's installation when
	// several hosts are installed.
	spawned := 0
	for _, line := range strings.Split(string(log), "\n") {
		caller, found := strings.CutPrefix(line, "HOST ")
		if !found {
			continue
		}
		spawned++
		if caller != host.DeepSeek {
			t.Fatalf("control service calling host = %q, want %s", caller, host.DeepSeek)
		}
	}
	if spawned == 0 {
		t.Fatalf("control service was never started:\n%s", log)
	}
}

// fakeMCPService checks bidirectional JSON-RPC identities, liveness during
// configuration and held control calls, and request-scoped cancellation.
func fakeMCPService() {
	displayPending := false
	log := func(line string) {
		path := os.Getenv("FAKE_MCP_LOG")
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		fmt.Fprintln(f, line)
		f.Close()
	}
	log(fmt.Sprintf("SPAWN %d", os.Getpid()))
	caller, _ := host.FromEnvironment()
	log("HOST " + caller)
	send := func(value any) {
		body, _ := json.Marshal(value)
		fmt.Println(string(body))
	}
	fail := func(id json.RawMessage, message string) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": message}})
	}
	pingReplies := map[string]func(){}
	ping := func(id string, next func()) {
		pingReplies[id] = next
		send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "ping"})
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	pending := map[float64]bool{}
	type routedControl struct{ original, parallel json.RawMessage }
	controls := map[string]*routedControl{}
	finish := func(id json.RawMessage, value string) {
		send(map[string]any{"id": id, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": value}}}})
	}
	displays := map[string]json.RawMessage{}
	display := func(id json.RawMessage, session, receipt string) {
		key := "display:" + string(id)
		displays[key] = id
		send(map[string]any{"id": key, "method": mcp.NativeConfirmationDisplay, "params": map[string]any{
			"session": session, "receipt": receipt, "body": "完整正文。\n\n下一段。",
		}})
	}
	nativeControl := func(mode string, id json.RawMessage) {
		send(map[string]any{"id": "reverse:" + mode, "method": "formal-gates/nativeControl", "params": map[string]any{
			"root": "/same-project", "run": 1, "candidate": 7, "summary": mode, "_meta": map[string]any{
				"formal-gates/related-request-id": map[string]any{"request": id, "control": "reverse:" + mode},
			},
		}})
	}
	for scanner.Scan() {
		log("RPC " + scanner.Text())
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
		case "":
			var id string
			_ = json.Unmarshal(frame.ID, &id)
			if original, ok := displays[id]; ok {
				delete(displays, id)
				if len(frame.Error) != 0 {
					send(map[string]any{"id": original, "error": frame.Error})
				} else if string(frame.Result) != `{"ok":true}` {
					fail(original, "session did not accept its own display")
				} else {
					finish(original, "waiting for display")
				}
			} else if next, ok := pingReplies[id]; ok {
				delete(pingReplies, id)
				if string(frame.Result) != "{}" || len(frame.Error) != 0 {
					log(fmt.Sprintf("PING_REJECTED %s %s", id, scanner.Bytes()))
					continue
				}
				log("PING_OK " + id)
				next()
			} else if id == "unknown-method" {
				var response struct {
					Code int `json:"code"`
				}
				_ = json.Unmarshal(frame.Error, &response)
				log(fmt.Sprintf("UNKNOWN_REPLY %d", response.Code))
			} else if mode, found := strings.CutPrefix(id, "reverse:"); found {
				control := controls[mode]
				log("REVERSE " + mode + " " + string(scanner.Bytes()))
				if mode != "completed" && mode != "cancelled" {
					finish(control.original, "original complete")
				}
				if mode != "parallel-finished" {
					finish(control.parallel, "parallel complete")
				}
			}
		case "initialize":
			log(fmt.Sprintf("INIT %s", frame.ID))
			var init struct {
				Capabilities struct {
					Experimental map[string]struct {
						Provider string
						Version  int
					}
				}
			}
			_ = json.Unmarshal(frame.Params, &init)
			if capability := init.Capabilities.Experimental[mcp.NativeConfirmationDisplay]; capability.Provider == host.DeepSeek && capability.Version == 2 {
				log("NATIVE_DISPLAY advertised")
			}
			ping("ping-initialize", func() {
				send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(frame.ID), "result": map[string]any{
					"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "fake", "version": "1"},
				}})
			})
		case "tools/list":
			log(fmt.Sprintf("LIST %s", frame.ID))
			ping("ping-discovery", func() {
				schema := func(properties map[string]any) any {
					return map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
				}
				root := map[string]any{"type": "string"}
				send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(frame.ID), "result": map[string]any{"tools": []any{
					map[string]any{"name": "configure", "description": "fake configure", "inputSchema": schema(map[string]any{"root": root, "force": map[string]any{"type": "boolean"}, "hold": map[string]any{"type": "boolean"}})},
					map[string]any{"name": "confirm_control", "description": "fake confirm", "inputSchema": schema(map[string]any{"root": root, "candidate": map[string]any{"type": "integer"}})},
					map[string]any{"name": "program_source", "description": "fake source", "inputSchema": schema(map[string]any{})},
					map[string]any{"name": "confirm_native", "description": "fake native answer", "inputSchema": schema(map[string]any{"root": root, "material": map[string]any{"type": "string"}})},
					map[string]any{"name": "worker", "description": "fake worker", "inputSchema": schema(map[string]any{"root": root, "operation": map[string]any{"type": "string"}, "arguments": map[string]any{"type": "object"}})},
				}}})
			})
		case "tools/call":
			var id float64
			_ = json.Unmarshal(frame.ID, &id)
			var params struct {
				Name      string `json:"name"`
				Arguments struct {
					Force     bool   `json:"force"`
					Hold      bool   `json:"hold"`
					Root      string `json:"root"`
					Parent    string `json:"parent"`
					Material  string `json:"material"`
					Receipt   string `json:"receipt"`
					Candidate int    `json:"candidate"`
					Operation string `json:"operation"`
					Details   struct {
						Mode    string
						Subject string
					} `json:"arguments"`
				} `json:"arguments"`
				Metadata struct {
					Owner struct {
						Session    string `json:"session"`
						Transcript string `json:"transcript"`
						Provider   string `json:"provider"`
					} `json:"formal-gates/owner"`
					RelatedID float64 `json:"formal-gates/related-request-id"`
					CallID    string  `json:"formal-gates/call-id"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(frame.Params, &params)
			log(fmt.Sprintf("CALL %v name=%s root=%s", id, params.Name, params.Arguments.Root))
			if params.Name == "worker" && params.Arguments.Operation == "operations" {
				if params.Arguments.Root != "/project" || params.Arguments.Parent != "session-1" ||
					params.Metadata.Owner.Session != params.Arguments.Parent || params.Metadata.CallID != "" {
					fail(frame.ID, "automatic display lost its original parent")
					continue
				}
				display(frame.ID, params.Arguments.Parent, "automatic-receipt")
				continue
			}
			if params.Name == "worker" && params.Arguments.Operation == "control-routing" {
				mode := params.Arguments.Details.Mode
				if params.Arguments.Root != "/same-project" || params.Metadata.CallID != "same-provider-call" || params.Metadata.RelatedID != id {
					fail(frame.ID, "control request identity changed")
					continue
				}
				switch params.Arguments.Details.Subject {
				case "original":
					controls[mode] = &routedControl{original: frame.ID}
					if mode == "completed" {
						finish(frame.ID, "original complete")
					}
					log("ORIGINAL " + mode)
				case "parallel":
					control := controls[mode]
					control.parallel = frame.ID
					if mode == "parallel-finished" {
						finish(frame.ID, "parallel complete")
					}
					if mode != "cancelled" {
						nativeControl(mode, control.original)
					}
					log("PARALLEL " + mode)
				default:
					fail(frame.ID, "unknown routing subject")
				}
				continue
			}
			if params.Name == "worker" {
				send(map[string]any{"id": frame.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": string(frame.Params)}}}})
				continue
			}
			if params.Name == "program_source" {
				var original struct {
					Arguments json.RawMessage `json:"arguments"`
				}
				_ = json.Unmarshal(frame.Params, &original)
				if err := jsondoc.StrictDecode(original.Arguments, &struct{}{}); err != nil {
					fail(frame.ID, err.Error())
					continue
				}
				send(map[string]any{"id": frame.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "original program source"}}}})
				continue
			}
			if params.Name == "confirm_native" {
				if params.Arguments.Material == "" || params.Metadata.Owner.Session != "session-1" {
					fail(frame.ID, "original native material or caller is missing")
					continue
				}
				var original struct {
					Arguments json.RawMessage `json:"arguments"`
				}
				_ = json.Unmarshal(frame.Params, &original)
				send(map[string]any{"id": frame.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": string(original.Arguments)}}}})
				continue
			}
			if params.Name == "confirm_control" {
				if params.Arguments.Root == "/project" {
					switch params.Arguments.Candidate {
					case 8:
						display(frame.ID, "session-1", "disconnected-receipt")
						continue
					case 9:
						displayPending = true
						display(frame.ID, "session-1", "original-receipt")
						continue
					case 10:
						display(frame.ID, "foreign", "foreign-receipt")
						continue
					}
				}
				if params.Arguments.Root != "/project" || params.Arguments.Candidate != 3 || params.Metadata.Owner.Session != "session-1" || params.Metadata.Owner.Transcript != "" || params.Metadata.Owner.Provider != "" {
					fail(frame.ID, "original control identity changed")
					continue
				}
				pending[id] = true
				log(fmt.Sprintf("HELD_CONTROL %v candidate=%d session=%s", id, params.Arguments.Candidate, params.Metadata.Owner.Session))
				ping("ping-held-control", func() {
					send(map[string]any{"jsonrpc": "2.0", "id": "unknown-method", "method": "unsupported/method"})
				})
				continue
			}
			if params.Name == "record_confirmation_display" {
				if params.Metadata.Owner.Session != "session-1" ||
					params.Metadata.Owner.Provider != "deepseek-harness" || params.Metadata.CallID != "" {
					fail(frame.ID, "display receipt identity changed")
					continue
				}
				if params.Arguments.Receipt != "original-receipt" || !displayPending {
					send(map[string]any{"id": frame.ID, "result": map[string]any{
						"content": []any{map[string]any{"type": "text", "text": "null"}}, "isError": false,
						"_meta": map[string]any{"formal-gates/confirmation": map[string]string{"status": "inactive"}},
					}})
					continue
				}
				displayPending = false
				display(frame.ID, "session-1", "next-receipt")
				continue
			}
			if params.Name != "configure" || !params.Arguments.Force {
				fail(frame.ID, "unexpected tool or arguments")
				continue
			}
			if params.Arguments.Hold {
				pending[id] = true
				ping("ping-held-configure", func() {})
				continue
			}
			ping(fmt.Sprintf("ping-configure-%v", id), func() {
				text, _ := json.Marshal(map[string]any{
					"status": "selected", "name": params.Name,
					"root": params.Arguments.Root, "requestId": id,
				})
				send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(frame.ID), "result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": string(text)}}, "isError": false,
				}})
			})
		case "notifications/cancelled":
			var params struct {
				RequestID float64 `json:"requestId"`
			}
			_ = json.Unmarshal(frame.Params, &params)
			if control := controls["cancelled"]; control != nil && string(control.original) == fmt.Sprint(params.RequestID) {
				nativeControl("cancelled", control.original)
				continue
			}
			if pending[params.RequestID] {
				delete(pending, params.RequestID)
				log(fmt.Sprintf("CANCELLED %v", params.RequestID))
				log(fmt.Sprintf("LATE_REPLY %v", params.RequestID))
				send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(fmt.Sprint(params.RequestID)), "result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": `{"status":"selected","late":true}`}}, "isError": false,
				}})
			}
		}
	}
	log("EXIT")
	os.Exit(0)
}
