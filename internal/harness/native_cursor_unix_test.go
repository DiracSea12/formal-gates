//go:build !windows

package harness

// A native Cursor CLI peer checks its actual argv, environment, cwd and saved
// context. Every session/model input owns different native evidence; no model
// or installed host is invoked.
import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

func TestCursorManagedToolsUseOriginalWorkspaceAndPolicy(t *testing.T) {
	t.Parallel()
	binary := supervisorBinary(t)
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnly=%t", readOnly), func(t *testing.T) {
			scenario := newCursorScenario(t, "88888888-8888-4888-8888-888888888888", "model-a", "high", readOnly)
			workspace, directory := scenario.workspace, scenario.directory
			path := filepath.Join(workspace, "input.txt")
			if err := os.WriteFile(path, []byte("original\nkeep\n"), 0600); err != nil {
				t.Fatal(err)
			}
			native := exec.Command(binary, "harness", "native", directory)
			if output, err := native.CombinedOutput(); err != nil {
				t.Fatalf("original native plugin registration: %v\n%s", err, output)
			}
			plugin := t.TempDir()
			if err := cursorToolPlugin(directory, plugin); err != nil {
				t.Fatal(err)
			}
			hooks, err := readJSONFile(filepath.Join(plugin, "hooks/hooks.json"))
			if err != nil {
				t.Fatal(err)
			}
			mcp, err := readJSONFile(filepath.Join(plugin, ".mcp.json"))
			if err != nil {
				t.Fatal(err)
			}
			server := jsondoc.Get(jsondoc.Get(mcp, "mcpServers"), "gatetasks")
			nativeSource, err := readJSONFile(filepath.Join(directory, "native-source.json"))
			if err != nil {
				t.Fatal(err)
			}
			registeredServer := "plugin-" + filepath.Base(jsondoc.Text(jsondoc.Get(nativeSource, "pluginRoot"))) + "-gatetasks"
			invoke := func(entry string, input any) map[string]any {
				t.Helper()
				body, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				var command *exec.Cmd
				if entry == "native-tools" {
					args := []string{}
					for _, arg := range jsondoc.List(jsondoc.Get(server, "args")) {
						args = append(args, jsondoc.Text(arg))
					}
					command = exec.Command(jsondoc.Text(jsondoc.Get(server, "command")), args...)
				} else {
					event := jsondoc.Text(jsondoc.Get(input, "hook_event_name"))
					rows := jsondoc.List(jsondoc.Get(jsondoc.Get(hooks, "hooks"), event))
					if len(rows) != 1 {
						t.Fatalf("wrong registered hook: %#v", hooks)
					}
					command = exec.Command("sh", "-c", jsondoc.Text(jsondoc.Get(rows[0], "command")))
				}
				command.Stdin = bytes.NewReader(body)
				var stderr bytes.Buffer
				command.Stderr = &stderr
				output, err := command.Output()
				if err != nil {
					t.Fatalf("%s: %v\n%s", entry, err, stderr.String())
				}
				var result map[string]any
				if err := json.Unmarshal(output, &result); err != nil {
					t.Fatalf("%s returned invalid JSON: %v\n%s", entry, err, output)
				}
				return result
			}
			permission := func(event, tool, server, cwd string) bool {
				t.Helper()
				input := map[string]any{"hook_event_name": event, "tool_name": tool, "tool_input": map[string]any{}, "tool_use_id": "original-call"}
				if server != "" {
					input["mcp_server_name"] = server
				}
				if cwd != "" {
					input["cwd"] = cwd
				}
				if event == "beforeMCPExecution" {
					input["tool_input"] = "{}"
				}
				result := invoke("cursor-tool-permission", input)
				if len(result) != 1 || (result["permission"] != "allow" && result["permission"] != "deny") {
					t.Fatalf("invalid native permission response: %#v", result)
				}
				return result["permission"] == "allow"
			}
			// Only a job that may write runs Cursor's own tools.
			for _, tool := range []string{"Read", "Write", "Shell", "Grep", "Glob", "LS", "SemanticSearch"} {
				if allowed := permission("preToolUse", tool, "", workspace); allowed == readOnly {
					t.Fatalf("builtin %s permission = %t", tool, allowed)
				}
			}
			if permission("beforeMCPExecution", "workspace", registeredServer, t.TempDir()) {
				t.Fatal("another workspace was allowed")
			}
			call := func(server string, arguments any) map[string]any {
				t.Helper()
				if !permission("preToolUse", "MCP:workspace", "", "") {
					t.Fatal("native MCP candidate was rejected before server check")
				}
				if !permission("beforeMCPExecution", "workspace", server, "") {
					return nil
				}
				response := invoke("native-tools", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "workspace", "arguments": arguments}})
				if response["jsonrpc"] != "2.0" || response["id"] != float64(1) || response["error"] != nil {
					t.Fatalf("wrong MCP response identity: %#v", response)
				}
				return jsondoc.Object(response["result"])
			}
			beforeDenied := readBytes(t, filepath.Join(directory, worker.ToolCallsFile))
			if call("other-server", map[string]any{"action": "list"}) != nil {
				t.Fatal("same-name MCP tool from another server executed")
			}
			if !bytes.Equal(beforeDenied, readBytes(t, filepath.Join(directory, worker.ToolCallsFile))) {
				t.Fatal("denied server changed original tool call evidence")
			}
			decode := func(result map[string]any) map[string]any {
				t.Helper()
				if result["isError"] != false {
					t.Fatalf("managed tool failed: %#v", result)
				}
				content := jsondoc.List(result["content"])
				if len(content) != 1 || jsondoc.Get(content[0], "type") != "text" {
					t.Fatalf("invalid MCP content: %#v", result)
				}
				var value map[string]any
				if err := json.Unmarshal([]byte(jsondoc.Text(jsondoc.Get(content[0], "text"))), &value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			listing := decode(call(registeredServer, map[string]any{"action": "list"}))
			entries := jsondoc.List(listing["entries"])
			if len(entries) != 1 || jsondoc.Get(entries[0], "name") != "input.txt" {
				t.Fatalf("wrong original listing: %#v", listing)
			}
			read := decode(call(registeredServer, map[string]any{"action": "read", "listing": listing["listing"], "entry": jsondoc.Get(entries[0], "entry")}))
			if !jsondoc.ValuesEqual(read["lines"], []any{"original\n", "keep\n"}) {
				t.Fatalf("wrong original read: %#v", read)
			}
			result := call(registeredServer, map[string]any{"action": "replace", "read": read["read"], "from": 1, "to": 1, "content": "changed\n"})
			want := "changed\nkeep\n"
			if readOnly {
				want = "original\nkeep\n"
				if result["isError"] != true || !strings.Contains(jsondoc.Text(jsondoc.Get(jsondoc.List(result["content"])[0], "text")), "action 从 list、read、search 中选一个") {
					t.Fatalf("read-only policy did not reject the write: %#v", result)
				}
			} else {
				decode(result)
			}
			body, err := os.ReadFile(path)
			if err != nil || string(body) != want {
				t.Fatalf("actual workspace effects: %q, %v; want %q", body, err, want)
			}
			facts, err := nativeToolFacts(directory, readNativeRequest)
			if err != nil {
				t.Fatal(err)
			}
			if err := verifyEditCheckFacts(facts); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type cursorPeer struct {
	UUID            string            `json:"uuid"`
	Entry           string            `json:"entry"`
	Args            []string          `json:"args"`
	Environment     map[string]string `json:"environment"`
	Workspace       string            `json:"workspace"`
	Directory       string            `json:"directory"`
	Calls           string            `json:"calls"`
	Store           string            `json:"store"`
	ExpectedContext string            `json:"expected_context"`
	Events          []any             `json:"events"`
	Semantics       any               `json:"semantics"`
	Config          map[string]any    `json:"config"`
	Exit            int               `json:"exit"`
	Stderr          string            `json:"stderr"`
	Wait            bool              `json:"wait"`
	CreateExit      int               `json:"create_exit"`
	SkipStore       bool              `json:"skip_store"`
	ConfigPublished string            `json:"config_published"`
	BeforeInit      string            `json:"before_init"`
	BeforeTerminal  string            `json:"before_terminal"`
}

func TestCursorCLI(t *testing.T) {
	script := os.Getenv("CURSOR_PEER_SCRIPT")
	if script == "" {
		return
	}
	body, err := os.ReadFile(script)
	if err != nil {
		os.Exit(91)
	}
	var peer cursorPeer
	if json.Unmarshal(body, &peer) != nil {
		os.Exit(91)
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) > 0 {
		args = args[1:]
	}
	if peer.Entry != "" {
		if len(args) == 0 || args[0] != peer.Entry {
			fmt.Fprintln(os.Stderr, "wrong native entry")
			os.Exit(91)
		}
		args = args[1:]
	}
	cwd, _ := os.Getwd()
	if cwd != peer.Workspace {
		fmt.Fprintln(os.Stderr, "wrong cwd")
		os.Exit(91)
	}
	for key, value := range peer.Environment {
		if os.Getenv(key) != value {
			fmt.Fprintln(os.Stderr, "wrong env", key)
			os.Exit(91)
		}
	}
	if reflect.DeepEqual(args, []string{"--version"}) {
		fmt.Println("2026.08.04-fixture")
		os.Exit(0)
	}
	if reflect.DeepEqual(args, []string{"--help"}) {
		fmt.Println("--mode ask --model bracket overrides --resume stream-json create-chat --plugin-dir")
		os.Exit(0)
	}
	call, err := os.OpenFile(peer.Calls, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		os.Exit(91)
	}
	line, _ := json.Marshal(map[string]any{"argv": args, "entry": peer.Entry, "cwd": cwd, "uuid": peer.UUID})
	call.Write(append(line, '\n'))
	call.Close()
	if reflect.DeepEqual(args, []string{"create-chat"}) {
		if peer.CreateExit != 0 {
			fmt.Fprintln(os.Stderr, "Failed to create chat")
			os.Exit(peer.CreateExit)
		}
		fmt.Println(peer.UUID)
		os.Exit(0)
	}
	source, err := readJSONFile(filepath.Join(peer.Directory, "native-source.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(91)
	}
	plugin := jsondoc.Text(jsondoc.Get(source, "pluginRoot"))
	if resolveNativePath(filepath.Dir(plugin)) != resolveNativePath(os.TempDir()) || !strings.HasPrefix(filepath.Base(plugin), "formal-gates-cursor-") {
		fmt.Fprintln(os.Stderr, "wrong native plugin resource owner")
		os.Exit(91)
	}
	for index, arg := range peer.Args {
		if arg == "--plugin-dir" {
			peer.Args[index+1] = plugin
		}
	}
	if !reflect.DeepEqual(args, peer.Args) {
		fmt.Fprintf(os.Stderr, "wrong argv: %q != %q\n", args, peer.Args)
		os.Exit(91)
	}
	readPlugin := func(name string) map[string]any {
		body, err := os.ReadFile(filepath.Join(plugin, name))
		var value map[string]any
		if err != nil || json.Unmarshal(body, &value) != nil {
			fmt.Fprintln(os.Stderr, "native plugin file is missing or invalid", name)
			os.Exit(91)
		}
		return value
	}
	manifest := readPlugin(".cursor-plugin/plugin.json")
	if manifest["hooks"] != "hooks/hooks.json" {
		fmt.Fprintln(os.Stderr, "wrong native hook reference")
		os.Exit(91)
	}
	hooks := readPlugin("hooks/hooks.json")
	for _, name := range []string{"preToolUse", "beforeMCPExecution"} {
		rows := jsondoc.List(jsondoc.Get(jsondoc.Get(hooks, "hooks"), name))
		if len(rows) != 1 || jsondoc.Get(rows[0], "matcher") != "*" || jsondoc.Get(rows[0], "failClosed") != true || jsondoc.Get(rows[0], "timeout") != nil || !strings.Contains(jsondoc.Text(jsondoc.Get(rows[0], "command")), "harness cursor-tool-permission") {
			fmt.Fprintln(os.Stderr, "wrong native permission hook", name)
			os.Exit(91)
		}
	}
	server := jsondoc.Get(jsondoc.Get(readPlugin(".mcp.json"), "mcpServers"), "gatetasks")
	if !jsondoc.ValuesEqual(jsondoc.Get(server, "args"), []any{"harness", "native-tools", peer.Directory}) {
		fmt.Fprintln(os.Stderr, "wrong native MCP owner")
		os.Exit(91)
	}
	prior, err := os.ReadFile(peer.Store)
	if peer.ExpectedContext == "" {
		if !os.IsNotExist(err) {
			fmt.Fprintln(os.Stderr, "new native store already exists")
			os.Exit(91)
		}
		if !peer.SkipStore {
			if err := os.MkdirAll(filepath.Dir(peer.Store), 0o755); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(91)
			}
			if err := os.WriteFile(peer.Store, []byte(peer.UUID+":initialized"), 0o644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(91)
			}
		}
	} else if err != nil || string(prior) != peer.ExpectedContext {
		fmt.Fprintln(os.Stderr, "native context differs")
		os.Exit(91)
	}
	config, _ := json.Marshal(peer.Config)
	if err := os.WriteFile(filepath.Join(os.Getenv("CURSOR_CONFIG_DIR"), "cli-config.json"), config, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(91)
	}
	if peer.ConfigPublished != "" {
		if err := os.WriteFile(peer.ConfigPublished, []byte(peer.UUID), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(91)
		}
	}
	waitMarker := func(path string) {
		if path == "" {
			return
		}
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			// TempDir cleanup ends peers waiting for their parent's coordination.
			if _, err := os.Stat(script); os.IsNotExist(err) {
				os.Exit(91)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitMarker(peer.BeforeInit)
	fmt.Fprint(os.Stderr, peer.Stderr)
	if peer.Semantics != nil {
		input, err := json.Marshal(peer.Semantics)
		if err != nil {
			panic(err)
		}
		for _, hook := range []map[string]any{
			{"hook_event_name": "preToolUse", "tool_name": "MCP:submit_semantics", "tool_input": peer.Semantics},
			{"hook_event_name": "beforeMCPExecution", "tool_name": "submit_semantics", "mcp_server_name": "plugin-" + filepath.Base(plugin) + "-gatetasks", "tool_input": string(input)},
		} {
			payload, err := json.Marshal(hook)
			if err != nil {
				panic(err)
			}
			var out, errout bytes.Buffer
			code := cursorToolPermission([]string{peer.Directory}, bytes.NewReader(payload), &out, &errout, cursorInvocationServices(peer.Directory))
			if code != 0 || strings.TrimSpace(out.String()) != `{"permission":"allow"}` || errout.Len() != 0 {
				fmt.Fprintf(os.Stderr, "native MCP hook: code=%d stdout=%s stderr=%s\n", code, &out, &errout)
				os.Exit(91)
			}
		}
		peerSubmitSemantics(jsondoc.Text(jsondoc.List(jsondoc.Get(server, "args"))[2]), peer.Semantics)
	}
	for _, event := range peer.Events {
		if jsondoc.Get(event, "type") == "result" {
			waitMarker(peer.BeforeTerminal)
		}
		line, _ := json.Marshal(event)
		os.Stdout.Write(append(line, '\n'))
	}
	if peer.Wait {
		time.Sleep(60 * time.Second)
	}
	if peer.Exit == 0 && !peer.SkipStore {
		if err := os.WriteFile(peer.Store, []byte(peer.UUID+":completed"), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(91)
		}
	}
	os.Exit(peer.Exit)
}

type cursorScenario struct {
	request                      map[string]any
	peer                         cursorPeer
	directory, workspace, script string
}

func newCursorScenario(t *testing.T, uuid, model, effort string, readOnly bool) *cursorScenario {
	t.Helper()
	root := resolveNativePath(t.TempDir())
	workspace := filepath.Join(root, "ws")
	directory := filepath.Join(root, "job")
	home := filepath.Join(root, "home")
	config := filepath.Join(root, "config")
	data := filepath.Join(root, "data")
	cache := filepath.Join(root, "cache")
	for _, path := range []string{workspace, directory, home, config, data, cache} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(root, "cursor-agent")
	wrapper := "#!/bin/sh\nexec '" + strings.ReplaceAll(binary, "'", "'\\''") + "' -test.run='^TestCursorCLI$' -- \"$@\"\n"
	if err := os.WriteFile(executable, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	binding, err := buildCaptureBinding("cursor", map[string]any{"executable": executable})
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "peer.json")
	environment := map[string]string{"HOME": home, "CURSOR_CONFIG_DIR": config, "CURSOR_DATA_DIR": data, "NODE_COMPILE_CACHE": cache, "CURSOR_PEER_SCRIPT": script}
	bound := map[string]any{}
	for k, v := range environment {
		bound[k] = v
	}
	binding["environment"] = bound
	request := map[string]any{"provider": "cursor", "binding": binding, "workspace": workspace, "identity": "", "model": model, "reasoning_effort": effort, "read_only": readOnly, "prompt": "Review " + uuid}
	parameters := []any{}
	if effort != "" {
		parameters = append(parameters, map[string]any{"id": "effort", "value": effort})
	}
	display := model
	if effort != "" {
		display += " " + effort
	}
	nativeConfig := map[string]any{"model": map[string]any{"modelId": model, "displayModelId": model, "displayName": display, "aliases": []any{"model-alias"}}, "selectedModel": map[string]any{"modelId": model, "parameters": parameters}, "apiKey": "secret-not-evidence"}
	init := map[string]any{"type": "system", "subtype": "init", "session_id": uuid, "cwd": workspace, "model": display, "permissionMode": "default"}
	answer := map[string]any{"findings": []any{peerFinding("native " + uuid + " " + model)}}
	terminal := map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": uuid, "request_id": "request-" + uuid, "result": "Semantic result submitted.", "usage": map[string]any{"inputTokens": len(uuid), "outputTokens": len(model)}}
	sum := md5.Sum([]byte(workspace))
	store := filepath.Join(config, "chats", hex.EncodeToString(sum[:]), uuid, "store.db")
	s := &cursorScenario{request: request, directory: directory, workspace: workspace, script: script, peer: cursorPeer{UUID: uuid, Workspace: workspace, Environment: environment, Calls: filepath.Join(root, "calls.jsonl"), Store: store, Config: nativeConfig, Events: []any{init, terminal}, Semantics: answer}}
	s.save(t)
	return s
}
func (s *cursorScenario) save(t *testing.T) {
	t.Helper()
	model, _ := s.request["model"].(string)
	effort, _ := s.request["reasoning_effort"].(string)
	if effort != "" && !strings.Contains(model, "effort=") {
		if strings.Contains(model, "[") {
			model = model[:len(model)-1] + ",effort=" + effort + "]"
		} else {
			model += "[effort=" + effort + "]"
		}
	}
	s.peer.Directory = s.directory
	s.peer.Args = []string{"-p", "--output-format", "stream-json", "--workspace", s.workspace, "--resume", s.peer.UUID, "--plugin-dir", ""}
	if s.request["read_only"] == true {
		s.peer.Args = append(s.peer.Args, "--mode", "ask")
	}
	if model != "" {
		s.peer.Args = append(s.peer.Args, "--model", model)
	}
	s.peer.Args = append(s.peer.Args, jsondoc.Text(s.request["prompt"]))
	body, _ := json.Marshal(s.peer)
	if err := os.WriteFile(s.script, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(s.directory, "native-request.json"), s.request); err != nil {
		t.Fatal(err)
	}
}
func cursorCalls(t *testing.T, s *cursorScenario) int {
	t.Helper()
	body, err := os.ReadFile(s.peer.Calls)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(body, []byte("\n"))
}

// continueFrom issues the request that carries on from a completed execution.
func (s *cursorScenario) continueFrom(t *testing.T, continuation any) {
	t.Helper()
	s.request["engine"] = issuedEngine(t, "continued", s.request["read_only"] == true)
	s.request["sourceResult"] = "original-result"
	s.request["continuation"] = continuation
}

// execute runs the scenario's request in this process, which stands in for the
// supervisor that owns a job once its run admitted it.
func (s *cursorScenario) execute() (map[string]any, error) {
	if err := writeAtomicJSON(filepath.Join(s.directory, "process.json"), map[string]any{"pid": os.Getpid()}); err != nil {
		return nil, err
	}
	return cursorNative.run(s.request, s.directory, ExecutionServices{WorkspacePaths: func(map[string]any) ([]string, error) { return []string{}, nil }})
}

// resume prepares the scenario to continue its own completed execution.
func (s *cursorScenario) resume(t *testing.T) {
	t.Helper()
	continuation, err := cursorContinuationEvidence(s.directory, s.peer.UUID)
	if err != nil {
		t.Fatal(err)
	}
	s.continueFrom(t, codexPlain(t, continuation))
	if s.request["read_only"] != true {
		s.peer.Semantics = map[string]any{"interruptionReason": "The task needs a user decision"}
	}
	s.peer.ExpectedContext = s.peer.UUID + ":completed"
	jsondoc.Object(s.peer.Events[len(s.peer.Events)-1])["request_id"] = "continued-" + s.peer.UUID
	s.directory = filepath.Join(filepath.Dir(s.directory), "continued")
	os.MkdirAll(s.directory, 0o755)
	s.save(t)
}

func TestCursorCaptureProbeAndClosure(t *testing.T) {
	s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
	executable := jsondoc.Text(jsondoc.Get(jsondoc.Get(s.request["binding"], "launch"), "executable"))
	t.Setenv("PATH", filepath.Dir(executable)+":"+os.Getenv("PATH"))
	for k, v := range s.peer.Environment {
		t.Setenv(k, v)
	}
	binding, err := cursorPaths.capture()
	if err != nil {
		t.Fatal(err)
	}
	if !jsondoc.ValuesEqual(binding["files"], jsondoc.Get(s.request["binding"], "files")) {
		t.Fatal("wrong executable capture")
	}
	s.request["probe"] = true
	s.save(t)
	report, err := runNativeJob(s.directory, ExecutionServices{})
	if err != nil || !jsondoc.ValuesEqual(report["selection"], map[string]any{}) || !jsondoc.ValuesEqual(report["model_calls"], 0) {
		t.Fatalf("probe %v %v", report, err)
	}
	if cursorCalls(t, s) != 0 {
		t.Fatal("probe created or prompted a session")
	}
	for _, name := range []string{"node", "index.js"} {
		os.WriteFile(filepath.Join(filepath.Dir(executable), name), []byte("native-"+name), 0o755)
	}
	bound, err := cursorPaths.capture()
	if err != nil || len(jsondoc.Object(bound["files"])) != 3 {
		t.Fatalf("wrapper closure %v %v", bound, err)
	}
	os.WriteFile(filepath.Join(filepath.Dir(executable), "index.js"), []byte("changed"), 0o755)
	if err := registeredNativeImplementation(t, "cursor").validateBinding(bound); err == nil || !strings.Contains(err.Error(), "HOST_CHANGED") {
		t.Fatal("changed native entry was accepted")
	}
}
func TestCursorNewResumeAndOriginalObservation(t *testing.T) {
	t.Parallel()
	for i, uuid := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
		t.Run(uuid, func(t *testing.T) {
			model := fmt.Sprintf("model-%d", i)
			s := newCursorScenario(t, uuid, model, "high", i == 0)
			if _, err := os.Stat(s.peer.Store); !os.IsNotExist(err) {
				t.Fatal("new identity has a store before its native prompt")
			}
			source, err := runNativeJob(s.directory, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			if source["identity"] != uuid || source["native_store"] != s.peer.Store || source["native_request"] != "request-"+uuid {
				t.Fatalf("native binding %v", source)
			}
			if string(readBytes(t, s.peer.Store)) != uuid+":completed" {
				t.Fatal("native prompt did not persist the session context")
			}
			identity, err := readJSONFile(filepath.Join(s.directory, "identity.json"))
			if err != nil || !jsondoc.ValuesEqual(identity, map[string]any{"provider": "cursor", "identity": uuid, "native_store": s.peer.Store, "workspace": s.workspace, "selection": source["selection"], "acknowledgement": s.peer.Events[0]}) {
				t.Fatalf("persisted identity %v %v", identity, err)
			}
			if _, err := cursorVerifySource(s.directory, source, ExecutionServices{}); err != nil {
				t.Fatal(err)
			}
			before := proofsOf(t, s.directory, nativeSourceFiles)
			observed, err := cursorObserve(s.directory, ExecutionServices{})
			if err != nil || !jsondoc.ValuesEqual(source, observed) || !jsondoc.ValuesEqual(before, proofsOf(t, s.directory, nativeSourceFiles)) {
				t.Fatalf("observe %v %v", observed, err)
			}
			native := readBytes(t, filepath.Join(s.directory, "native-source.json"))
			if bytes.Contains(native, []byte("secret-not-evidence")) {
				t.Fatal("authentication leaked into native evidence")
			}
			for _, flag := range []string{"--force", "--yolo", "--approve-mcps", "--auto-review", "--tools", "--json-schema", "--new-session-id"} {
				if strings.Contains(strings.Join(s.peer.Args, "\n"), flag) {
					t.Fatal("invented or expanded native argv", flag)
				}
			}
			s.resume(t)
			continued, err := s.execute()
			if err != nil || continued["identity"] != uuid {
				t.Fatalf("resume %v %v", continued, err)
			}
			if cursorCalls(t, s) != 3 {
				t.Fatal("resume created another chat or observer prompted")
			}
			for key, value := range map[string]any{"identity": "33333333-3333-4333-8333-333333333333", "native_store": "wrong", "native_request": "wrong", "selection": map[string]any{}} {
				copy := map[string]any{}
				for k, v := range continued {
					copy[k] = v
				}
				copy[key] = value
				if _, err := cursorVerifySource(s.directory, copy, ExecutionServices{}); err == nil {
					t.Fatal("forged receipt accepted", key)
				}
			}
		})
	}
}

func TestCursorDefaultSelectionAndFreshIdentity(t *testing.T) {
	t.Parallel()
	first := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "native-default", "", true)
	first.request["model"] = ""
	first.save(t)
	source, err := runNativeJob(first.directory, ExecutionServices{})
	if err != nil || jsondoc.Get(source["selection"], "model") != "native-default" || jsondoc.Get(source["selection"], "reasoning_effort") != "" {
		t.Fatalf("default selection %v %v", source, err)
	}
	if strings.Contains(strings.Join(first.peer.Args, "\n"), "--model") {
		t.Fatal("default request invented a native model override")
	}
	first.resume(t)
	if _, err := first.execute(); err != nil {
		t.Fatal(err)
	}
	second := newCursorScenario(t, "22222222-2222-4222-8222-222222222222", "model-b", "low", false)
	second.workspace = first.workspace
	second.request["workspace"] = first.workspace
	second.peer.Workspace = first.workspace
	jsondoc.Object(second.peer.Events[0])["cwd"] = first.workspace
	config := first.peer.Environment["CURSOR_CONFIG_DIR"]
	second.peer.Environment["CURSOR_CONFIG_DIR"] = config
	jsondoc.Get(second.request["binding"], "environment").(map[string]any)["CURSOR_CONFIG_DIR"] = config
	second.peer.Store = cursorStore(config, first.workspace, second.peer.UUID)
	second.save(t)
	fresh, err := runNativeJob(second.directory, ExecutionServices{})
	if err != nil || fresh["identity"] != second.peer.UUID || fresh["native_store"] != second.peer.Store {
		t.Fatalf("fresh native identity %v %v", fresh, err)
	}
	for _, s := range []*cursorScenario{first, second} {
		if string(readBytes(t, s.peer.Store)) != s.peer.UUID+":completed" {
			t.Fatal("fresh native identity replaced another session's context")
		}
	}
	if cursorCalls(t, first) != 3 || cursorCalls(t, second) != 2 {
		t.Fatal("native identity allocation or continuation replayed")
	}
}

func TestCursorDirectEntryCarriesEveryCommand(t *testing.T) {
	t.Parallel()
	s := newCursorScenario(t, "33333333-3333-4333-8333-333333333333", "model-direct", "low", false)
	entry := filepath.Join(filepath.Dir(s.script), "index.js")
	if err := os.WriteFile(entry, []byte("native entry"), 0o644); err != nil {
		t.Fatal(err)
	}
	binding := jsondoc.Object(s.request["binding"])
	executable := jsondoc.Get(jsondoc.Get(binding, "launch"), "executable")
	direct, err := buildCaptureBinding("cursor", map[string]any{"executable": executable, "script": entry})
	if err != nil {
		t.Fatal(err)
	}
	direct["environment"] = binding["environment"]
	s.request["binding"] = direct
	s.peer.Entry = entry
	s.request["probe"] = true
	s.save(t)
	if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	delete(s.request, "probe")
	s.save(t)
	if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	s.resume(t)
	if _, err := s.execute(); err != nil {
		t.Fatal(err)
	}
	if cursorCalls(t, s) != 3 {
		t.Fatal("direct entry changed native invocation count")
	}
}
func TestCursorInitRequiresItsPersistedStore(t *testing.T) {
	t.Parallel()
	s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
	s.peer.SkipStore = true
	s.peer.Events = s.peer.Events[:1]
	s.peer.Semantics = nil
	s.save(t)

	var stderr bytes.Buffer
	expected := "CURSOR_BINDING: native init has no persisted store: " + s.peer.Store
	if code := RunNative(s.directory, &stderr, ExecutionServices{}); code != 1 || !strings.Contains(stderr.String(), expected) {
		t.Fatalf("missing original store: code=%d stderr=%q", code, &stderr)
	}
	failure, err := readJSONFile(filepath.Join(s.directory, "native-error.json"))
	if err != nil || !strings.Contains(jsondoc.Text(jsondoc.Get(failure, "error")), expected) {
		t.Fatalf("missing store error was not retained: %v %v", failure, err)
	}
	native, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
	if err != nil || jsondoc.Get(native, "sessionId") != s.peer.UUID || jsondoc.Get(native, "native_store") != s.peer.Store {
		t.Fatalf("missing store lost its allocated native identity: %v %v", native, err)
	}
	if _, err := NativeStartEvidence("cursor", s.directory, ExecutionServices{}); err == nil {
		t.Fatal("an init without a persisted store acknowledged the execution")
	}
	for _, path := range []string{s.peer.Store, filepath.Join(s.directory, "identity.json"), filepath.Join(s.directory, "source.json")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("missing store published %s: %v", path, err)
		}
	}
	if calls := cursorCalls(t, s); calls != 2 {
		t.Fatalf("expected create-chat and one original --resume: calls=%d", calls)
	}
}

func TestCursorNativeRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, want string
		change     func(*cursorScenario)
	}{
		{"create-fails", "CURSOR_CREATE", func(s *cursorScenario) { s.peer.CreateExit = 7 }},
		{"create-not-uuid", "native UUID", func(s *cursorScenario) { s.peer.UUID = "not-a-uuid" }},
		{"init-store-absent", "native init has no persisted store", func(s *cursorScenario) { s.peer.SkipStore = true }},
		{"init-other-session", "native init", func(s *cursorScenario) {
			jsondoc.Object(s.peer.Events[0])["session_id"] = "22222222-2222-4222-8222-222222222222"
		}},
		{"init-other-workspace", "native init", func(s *cursorScenario) { jsondoc.Object(s.peer.Events[0])["cwd"] = "/another/workspace" }},
		{"repeated-init", "native init", func(s *cursorScenario) {
			s.peer.Events = []any{s.peer.Events[0], s.peer.Events[0], s.peer.Events[1]}
		}},
		{"no-init", "lacks its original session/request identity", func(s *cursorScenario) { s.peer.Events = s.peer.Events[1:] }},
		{"no-terminal", "terminal result is missing", func(s *cursorScenario) { s.peer.Events = s.peer.Events[:1] }},
		{"hook-only", "terminal result is missing", func(s *cursorScenario) {
			s.peer.Events = []any{map[string]any{"hook_event_name": "subagentStop", "conversation_id": s.peer.UUID, "subagent_id": "child", "summary": "PASS"}}
		}},
		{"foreign-terminal", "mixed native session", func(s *cursorScenario) {
			jsondoc.Object(s.peer.Events[1])["session_id"] = "22222222-2222-4222-8222-222222222222"
		}},
		{"error-result", "native result failed", func(s *cursorScenario) { jsondoc.Object(s.peer.Events[1])["is_error"] = true }},
		{"failure-subtype", "native result failed", func(s *cursorScenario) { jsondoc.Object(s.peer.Events[1])["subtype"] = "error" }},
		{"request-missing", "request identity", func(s *cursorScenario) { delete(jsondoc.Object(s.peer.Events[1]), "request_id") }},
		{"request-not-text", "request identity", func(s *cursorScenario) { jsondoc.Object(s.peer.Events[1])["request_id"] = true }},
		{"nonzero-after-success", "CURSOR_PROCESS", func(s *cursorScenario) { s.peer.Exit = 7 }},
		{"native-error", "CURSOR_PROCESS", func(s *cursorScenario) {
			s.peer.Exit = 1
			s.peer.Events = nil
			s.peer.Stderr = "Operation cancelled\n"
		}},
		{"after-terminal", "after terminal", func(s *cursorScenario) { s.peer.Events = append(s.peer.Events, s.peer.Events[0]) }},
		{"wrong-model", "model selection was not applied", func(s *cursorScenario) {
			jsondoc.Get(s.peer.Config, "model").(map[string]any)["modelId"] = "other"
			jsondoc.Get(s.peer.Config, "model").(map[string]any)["displayModelId"] = "other"
			jsondoc.Get(s.peer.Config, "model").(map[string]any)["displayName"] = "other high"
			jsondoc.Get(s.peer.Config, "selectedModel").(map[string]any)["modelId"] = "other"
			jsondoc.Object(s.peer.Events[0])["model"] = "other high"
		}},
		{"stale-config-display", "does not match init", func(s *cursorScenario) { jsondoc.Get(s.peer.Config, "model").(map[string]any)["displayName"] = "other" }},
		{"wrong-effort", "parameter was not applied", func(s *cursorScenario) {
			jsondoc.Get(s.peer.Config, "selectedModel").(map[string]any)["parameters"] = []any{map[string]any{"id": "effort", "value": "low"}}
		}},
		{"unsupported-effort", "parameter was not applied", func(s *cursorScenario) {
			jsondoc.Get(s.peer.Config, "selectedModel").(map[string]any)["parameters"] = []any{}
		}},
		{"stale-parameter-model", "model and parameters differ", func(s *cursorScenario) {
			jsondoc.Get(s.peer.Config, "selectedModel").(map[string]any)["modelId"] = "other"
		}},
		{"conflicting-effort", "conflicting effort", func(s *cursorScenario) { s.request["model"] = "model-a[effort=low]" }},
		{"effort-without-model", "requires an explicit model", func(s *cursorScenario) { s.request["model"] = "" }},
		{"wrong-resume-store", "original session store differs", func(s *cursorScenario) {
			s.continueFrom(t, map[string]any{"provider": "cursor", "payload": map[string]any{"sessionId": s.peer.UUID, "requestId": "request-" + s.peer.UUID, "store": "/another/store.db"}})
		}},
		{"missing-submission", "NATIVE_RESULT", func(s *cursorScenario) { s.peer.Semantics = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
			tc.change(s)
			s.save(t)
			_, err := s.execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v want %s", err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(s.directory, "source.json")); !os.IsNotExist(err) {
				t.Fatal("refusal became success")
			}
			if tc.name == "init-store-absent" {
				if cursorCalls(t, s) != 2 {
					t.Fatal("new native identity never reached its first prompt")
				}
				if _, err := os.Stat(filepath.Join(s.directory, "identity.json")); !os.IsNotExist(err) {
					t.Fatal("unpersisted native identity was published")
				}
				if _, ok := err.(*bindingError); !ok {
					t.Fatalf("native initialization failure %T %v", err, err)
				}
				writeNativeError(s.directory, err, &bytes.Buffer{})
				failure, err := readJSONFile(filepath.Join(s.directory, "native-error.json"))
				if err != nil || jsondoc.Get(failure, "error_kind") == "SESSION_UNAVAILABLE" {
					t.Fatal("native initialization failure became a lost saved session")
				}
			}
			if tc.name == "wrong-resume-store" || tc.name == "conflicting-effort" || tc.name == "effort-without-model" {
				if cursorCalls(t, s) != 0 {
					t.Fatal("invalid inputs prompted")
				}
			}
		})
	}
}
func TestCursorBracketParametersAndAlias(t *testing.T) {
	t.Parallel()
	s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", false)
	s.request["model"] = "model-a[context=1m]"
	selected := jsondoc.Get(s.peer.Config, "selectedModel").(map[string]any)
	selected["parameters"] = append(jsondoc.List(selected["parameters"]), map[string]any{"id": "context", "value": "1m"})
	s.save(t)
	if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(s.peer.Args, "\n"), "model-a[context=1m,effort=high]") {
		t.Fatal("native bracket syntax absent")
	}
	s.resume(t)
	s.request["model"] = "model-alias"
	s.save(t)
	if _, err := s.execute(); err != nil {
		t.Fatal(err)
	}
}
func TestCursorReconcileDoesNotReplayPrompt(t *testing.T) {
	t.Parallel()
	s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
	original, err := runNativeJob(s.directory, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	names := append(append([]string{}, nativeSourceFiles...), worker.ToolCallsFile, nativeToolContextFile)
	originalProofs := proofsOf(t, s.directory, names)
	if err := os.Remove(filepath.Join(s.directory, "source.json")); err != nil {
		t.Fatal(err)
	}
	source, err := cursorNative.reconcile(s.directory, map[string]any{"exit_code": 0, "error": ""}, ExecutionServices{})
	if err != nil || !jsondoc.ValuesEqual(source, original) {
		t.Fatalf("reconcile %v %v", source, err)
	}
	if !jsondoc.ValuesEqual(originalProofs, proofsOf(t, s.directory, names)) || cursorCalls(t, s) != 2 {
		t.Fatal("reconciliation changed original facts or replayed")
	}
	for _, process := range []map[string]any{{"exit_code": 1, "error": ""}, {"exit_code": 0, "error": "interrupted"}} {
		if err := os.Remove(filepath.Join(s.directory, "source.json")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if _, err := cursorNative.reconcile(s.directory, process, ExecutionServices{}); err == nil || err.Error() != "CURSOR_RECONCILE: original native process did not complete successfully" {
			t.Fatal("failed original process laundered", err)
		}
		if _, err := os.Stat(filepath.Join(s.directory, "source.json")); !os.IsNotExist(err) {
			t.Fatal("failed original process became a recovered success")
		}
	}
}

func TestCursorParallelSourcesRemainIndependent(t *testing.T) {
	t.Parallel()
	first := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", false)
	second := newCursorScenario(t, "22222222-2222-4222-8222-222222222222", "model-b", "low", true)
	done := make(chan error, 2)
	for _, s := range []*cursorScenario{first, second} {
		go func(s *cursorScenario) {
			_, err := runNativeJob(s.directory, ExecutionServices{})
			done <- err
		}(s)
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []*cursorScenario{first, second} {
		source, err := cursorObserve(s.directory, ExecutionServices{})
		if err != nil || source["identity"] != s.peer.UUID || source["native_store"] != s.peer.Store || jsondoc.Get(source["selection"], "model") != jsondoc.Get(s.peer.Config["model"], "modelId") {
			t.Fatalf("crossed source %v %v", source, err)
		}
	}
}

// Both peers use the same bound config. The first native selection is held
// before init; its terminal waits for the second selection to prove overlap.
func TestCursorSharedConfigSelectionAndConcurrentTurns(t *testing.T) {
	t.Parallel()
	for _, secondModel := range []string{"model-a", "model-b"} {
		t.Run(secondModel, func(t *testing.T) {
			first := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", false)
			second := newCursorScenario(t, "22222222-2222-4222-8222-222222222222", secondModel, "low", true)
			shared := first.peer.Environment["CURSOR_CONFIG_DIR"]
			second.peer.Environment["CURSOR_CONFIG_DIR"] = shared
			jsondoc.Get(second.request["binding"], "environment").(map[string]any)["CURSOR_CONFIG_DIR"] = shared
			second.peer.Store = cursorStore(shared, second.workspace, second.peer.UUID)
			first.peer.ConfigPublished = filepath.Join(shared, "first-selected")
			first.peer.BeforeInit = filepath.Join(shared, "allow-init")
			second.peer.ConfigPublished = filepath.Join(shared, "second-selected")
			first.peer.BeforeTerminal = second.peer.ConfigPublished
			first.save(t)
			second.save(t)
			t.Cleanup(func() {
				if !t.Failed() {
					return
				}
				for _, s := range []*cursorScenario{first, second} {
					for _, name := range []string{"native-source.json", "host.stderr"} {
						body, err := os.ReadFile(filepath.Join(s.directory, name))
						t.Logf("peer=%s file=%s read_error=%v bytes=%s", s.peer.UUID, name, err, body)
					}
				}
			})
			done := make(chan error, 2)
			go func() {
				_, err := runNativeJob(first.directory, ExecutionServices{})
				done <- err
			}()
			waitForFile(t, first.peer.ConfigPublished)
			go func() {
				_, err := runNativeJob(second.directory, ExecutionServices{})
				done <- err
			}()
			select {
			case err := <-done:
				t.Fatalf("native call ended before either init: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := os.Stat(second.peer.ConfigPublished); !os.IsNotExist(err) {
				t.Fatal("another initialization replaced the first selection")
			}
			if err := os.WriteFile(first.peer.BeforeInit, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			for _, s := range []*cursorScenario{first, second} {
				source, err := cursorObserve(s.directory, ExecutionServices{})
				if err != nil || source["identity"] != s.peer.UUID || source["native_store"] != s.peer.Store || jsondoc.Get(source["selection"], "model") != jsondoc.Get(s.peer.Config["model"], "modelId") || jsondoc.Get(source["selection"], "reasoning_effort") != s.request["reasoning_effort"] {
					t.Fatalf("call selection or identity crossed: %v %v", source, err)
				}
				if _, err := cursorVerifySource(s.directory, source, ExecutionServices{}); err != nil {
					t.Fatal(err)
				}
				if cursorCalls(t, s) != 2 {
					t.Fatal("parallel turn replayed or created another chat")
				}
			}
		})
	}
}
func TestCursorOriginalSupervisorReceiptAndCancellation(t *testing.T) {
	t.Parallel()
	bin := supervisorBinary(t)
	for _, cancel := range []string{"completed", "initializing", "initialized"} {
		t.Run(cancel, func(t *testing.T) {
			s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
			if cancel != "completed" {
				s.peer.Events = s.peer.Events[:1]
				s.peer.Wait = true
				if cancel == "initializing" {
					s.peer.ConfigPublished = filepath.Join(filepath.Dir(s.script), "selected")
					s.peer.BeforeInit = filepath.Join(filepath.Dir(s.script), "allow-init")
				}
			}
			s.save(t)
			writeRequest(t, s.directory, map[string]any{"kind": "native", "argv": []string{bin, "harness", "native", s.directory}, "cwd": s.workspace, "stdin": ""})
			command := exec.Command(bin, "harness", "supervise", s.directory)
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			if cancel != "completed" {
				if cancel == "initializing" {
					waitForFile(t, s.peer.ConfigPublished)
				} else {
					waitForFile(t, filepath.Join(s.directory, "identity.json"))
				}
				if err := syscall.Kill(-command.Process.Pid, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			if err := command.Wait(); err != nil {
				t.Fatal(err)
			}
			receipt := readReceipt(t, s.directory)
			if cancel != "completed" {
				if !jsondoc.ValuesEqual(receipt["exit_code"], 130) || receipt["error"] != "owned job was cancelled" {
					t.Fatalf("cancel %v", receipt)
				}
				if _, err := settleNativeReceipt(s.directory, receipt); err == nil {
					t.Fatal("cancel admitted")
				}
				if _, err := os.Stat(s.peer.Store); err != nil {
					t.Fatal("cancel deleted store")
				}
				if string(readBytes(t, s.peer.Store)) != s.peer.UUID+":initialized" {
					t.Fatal("cancelled native initialization changed its context")
				}
				_, identityErr := os.Stat(filepath.Join(s.directory, "identity.json"))
				if cancel == "initializing" && !os.IsNotExist(identityErr) || cancel == "initialized" && identityErr != nil {
					t.Fatal("cancel crossed the native identity publication boundary")
				}
				if cancel == "initialized" {
					identity, err := readJSONFile(filepath.Join(s.directory, "identity.json"))
					if err != nil || jsondoc.Get(identity, "identity") != s.peer.UUID || jsondoc.Get(identity, "native_store") != s.peer.Store {
						t.Fatal("cancel recovery lost the initialized native identity")
					}
				}
				if source, err := readJSONFile(filepath.Join(s.directory, "source.json")); err == nil && jsondoc.Text(jsondoc.Get(source, "identity")) != "" {
					t.Fatal("cancel recovery treated an unaccepted native identity as a completed turn")
				}
				if _, err := cursorNative.reconcile(s.directory, receipt, ExecutionServices{}); err == nil {
					t.Fatal("cancelled native trajectory reconciled as completed")
				}
				if _, err := os.Stat(filepath.Join(s.directory, "source.json")); !os.IsNotExist(err) {
					t.Fatal("cancelled native trajectory published an accepted source")
				}
				s.peer.ExpectedContext = s.peer.UUID + ":initialized"
				s.peer.Wait = false
				s.peer.BeforeInit = ""
				s.peer.Events = append(s.peer.Events, map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": s.peer.UUID, "request_id": "reopened", "result": `{"findings":[{"severity":"P3","message":"reopened"}]}`})
				s.directory = filepath.Join(filepath.Dir(s.directory), "reopened")
				os.MkdirAll(s.directory, 0o755)
				s.save(t)
				if _, err := runNativeJob(s.directory, ExecutionServices{}); err != nil {
					t.Fatal(err)
				}
			} else {
				first, err := settleNativeReceipt(s.directory, receipt)
				if err != nil {
					t.Fatal(err)
				}
				second, err := settleNativeReceipt(s.directory, readReceipt(t, s.directory))
				if err != nil || !jsondoc.ValuesEqual(first, second) || cursorCalls(t, s) != 2 {
					t.Fatal("original receipt replayed prompt")
				}
			}
		})
	}
}

// Absent overrides retain the CLI's native selection and saved context.
func TestCursorAbsentModelOptionsUseNativeSelection(t *testing.T) {
	t.Parallel()
	s := newCursorScenario(t, "33333333-3333-4333-8333-333333333333", "native-default", "", true)
	delete(s.request, "model")
	delete(s.request, "reasoning_effort")
	s.save(t)
	source, err := runNativeJob(s.directory, ExecutionServices{})
	if err != nil || jsondoc.Get(source["selection"], "model") != "native-default" || jsondoc.Get(source["selection"], "reasoning_effort") != "" || strings.Contains(strings.Join(s.peer.Args, "\n"), "--model") {
		t.Fatalf("absent native overrides: %v %v argv=%q", source, err, s.peer.Args)
	}
	s.resume(t)
	continued, err := s.execute()
	if err != nil || continued["identity"] != source["identity"] || continued["native_store"] != source["native_store"] || jsondoc.Get(continued["selection"], "model") != "native-default" || cursorCalls(t, s) != 3 {
		t.Fatalf("absent native continuation: %v %v", continued, err)
	}
	if _, err := cursorVerifySource(s.directory, continued, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
}

func TestCursorOriginalInvocationRetainsObservedStore(t *testing.T) {
	t.Parallel()
	for _, completed := range []bool{true, false} {
		t.Run(fmt.Sprintf("completed=%t", completed), func(t *testing.T) {
			s := newCursorScenario(t, "33333333-3333-4333-8333-333333333333", "native-default", "", true)
			delete(s.request, "model")
			delete(s.request, "reasoning_effort")
			const refusal = "original native process refused completion"
			if !completed {
				s.peer.Exit = 7
				s.peer.Stderr = refusal
				s.peer.Events = s.peer.Events[:1]
				s.peer.Semantics = nil
			}
			s.save(t)
			request := readBytes(t, filepath.Join(s.directory, "native-request.json"))
			binary := supervisorBinary(t)
			writeRequest(t, s.directory, map[string]any{
				"kind": "native", "argv": []string{binary, "harness", "native", s.directory},
				"cwd": s.workspace, "stdin": "",
			})
			supervisor := exec.Command(binary, "harness", "supervise", s.directory)
			DetachSupervisor(supervisor)
			if output, err := supervisor.CombinedOutput(); err != nil {
				t.Fatalf("original supervisor: %v %s", err, output)
			}

			identity, err := NativeStartEvidence("cursor", s.directory, ExecutionServices{})
			if err != nil || identity != s.peer.UUID {
				t.Fatalf("original acknowledgement: identity=%q error=%v", identity, err)
			}
			raw, err := readJSONFile(filepath.Join(s.directory, "native-source.json"))
			if err != nil || jsondoc.Get(raw, "sessionId") != identity || jsondoc.Get(raw, "native_store") != s.peer.Store ||
				jsondoc.Get(raw, "workspace") != s.workspace || jsondoc.Get(raw, "native_config") != s.peer.Environment["CURSOR_CONFIG_DIR"] {
				t.Fatalf("original resource binding: %v %v", raw, err)
			}
			operation := fixtureOperation(s.directory)
			operation.Provider, operation.Request, operation.RequestDigest = "cursor", request, definition.Digest(request)
			savedContext := identity + ":initialized"
			cause := workflow.ExecutionFailed
			sourcePath := filepath.Join(s.directory, "source.json")
			if completed {
				savedContext, cause = identity+":completed", workflow.ExecutionCompleted
				original, err := NativeJobSource("cursor", s.directory, ExecutionServices{})
				if err != nil || original["identity"] != identity || original["native_store"] != s.peer.Store ||
					original["native_request"] != "request-"+identity || jsondoc.Get(original["selection"], "model") != "native-default" {
					t.Fatalf("original result binding: %v %v", original, err)
				}
				if err := os.Remove(sourcePath); err != nil {
					t.Fatal(err)
				}
				if n, err := NativeJobSource("cursor", s.directory, ExecutionServices{}); err != nil || !jsondoc.ValuesEqual(n, original) {
					t.Fatalf("observing the original completed request changed its result: %v %v", n, err)
				}
				for key, wrong := range map[string]string{"identity": "11111111-1111-4111-8111-111111111111", "native_store": filepath.Join(s.workspace, "another.db")} {
					altered := maps.Clone(original)
					altered[key] = wrong
					if _, err := cursorVerifySource(s.directory, altered, ExecutionServices{}); err == nil {
						t.Fatalf("another %s qualified against the original source", key)
					}
				}
			} else {
				failure, err := readJSONFile(filepath.Join(s.directory, "native-error.json"))
				if err != nil || !strings.Contains(jsondoc.Text(jsondoc.Get(failure, "error")), refusal) ||
					!jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(raw, "process"), "exit_code"), 7) {
					t.Fatalf("original native error was lost: %v %v", failure, err)
				}
				if result, err := NativeJobSource("cursor", s.directory, ExecutionServices{}); err == nil || result != nil {
					t.Fatalf("failed invocation became a successful result: %v %v", result, err)
				}
				if _, err := os.Stat(sourcePath); !os.IsNotExist(err) {
					t.Fatalf("failed invocation published a result: %v", err)
				}
				sourcePath = ""
			}
			if saved := string(readBytes(t, s.peer.Store)); saved != savedContext {
				t.Fatalf("original persisted context=%q want %q", saved, savedContext)
			}
			observed, err := PerformExecution(t.Context(), operation, ExecutionServices{})
			if err != nil || observed.Ref != operation.Ref || observed.Kind != workflow.ExecutionEnded || observed.Cause != cause ||
				observed.RequestDigest != operation.RequestDigest || observed.Source != filepath.Join(s.directory, "exit.json") ||
				observed.SourceResult != sourcePath || !completed && !strings.Contains(observed.Reason, refusal) {
				t.Fatalf("original execution observation: %+v %v", observed, err)
			}
			operation.Kind = workflow.ExecutionStart
			repeated, err := PerformExecution(t.Context(), operation, ExecutionServices{})
			if err != nil || !reflect.DeepEqual(repeated, observed) || cursorCalls(t, s) != 2 {
				t.Fatalf("observing the existing execution changed its outcome or sent another prompt: %+v %v", repeated, err)
			}
		})
	}
}

func cursorInvocationServices(directory string) ExecutionServices {
	return ExecutionServices{
		AdmitWorkspace: func(owned string, request map[string]any) (worker.WorkspaceAccess, error) {
			original, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				return worker.WorkspaceAccess{}, err
			}
			if owned != directory || !jsondoc.ValuesEqual(request["engine"], jsondoc.Get(original, "engine")) {
				return worker.WorkspaceAccess{}, fmt.Errorf("Cursor invocation admission differs from original action/attempt")
			}
			return worker.WorkspaceAccess{}, nil
		},
		RecordToolWrite: func(string, map[string]any, map[string]any) error { return nil },
	}
}

// Credential-store selection is native input, independent of the caller's
// ambient environment when a captured invocation is resumed.
func TestCursorCredentialStoreRemainsBound(t *testing.T) {
	s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
	executable := jsondoc.Text(jsondoc.Get(jsondoc.Get(s.request["binding"], "launch"), "executable"))
	t.Setenv("PATH", filepath.Dir(executable)+":"+os.Getenv("PATH"))
	s.peer.Environment["AGENT_CLI_CREDENTIAL_STORE"] = "file"
	for key, value := range s.peer.Environment {
		t.Setenv(key, value)
	}
	binding, err := cursorPaths.capture()
	if err != nil {
		t.Fatal(err)
	}
	s.request["binding"] = binding
	s.request["probe"] = true
	s.save(t)
	t.Setenv("AGENT_CLI_CREDENTIAL_STORE", "memory")
	report, err := runNativeJob(s.directory, ExecutionServices{})
	if err != nil {
		t.Fatalf("captured native credential selection was lost: %v", err)
	}
	if jsondoc.Get(jsondoc.Get(binding, "environment"), "AGENT_CLI_CREDENTIAL_STORE") != "file" || !jsondoc.ValuesEqual(jsondoc.Get(report, "model_calls"), 0) {
		t.Fatalf("captured credential store/probe changed: %v %v", binding, report)
	}
	if cursorCalls(t, s) != 0 {
		t.Fatal("credential probe created or prompted a session")
	}
}

func TestCursorFreshConfigPathIdentity(t *testing.T) {
	for _, alias := range []bool{false, true} {
		t.Run(fmt.Sprintf("alias=%t", alias), func(t *testing.T) {
			s := newCursorScenario(t, "99999999-9999-4999-8999-999999999999", "model-a", "high", true)
			root := resolveNativePath(t.TempDir())
			real := filepath.Join(root, "real")
			if err := os.MkdirAll(real, 0755); err != nil {
				t.Fatal(err)
			}
			prefix := real
			if alias {
				prefix = filepath.Join(root, "link")
				if err := os.Symlink(real, prefix); err != nil {
					t.Fatal(err)
				}
			}
			requestedConfig := filepath.Join(prefix, "fresh", "config")
			t.Setenv("CURSOR_CONFIG_DIR", requestedConfig)
			t.Setenv("PATH", filepath.Dir(jsondoc.Text(jsondoc.Get(jsondoc.Get(s.request["binding"], "launch"), "executable")))+string(os.PathListSeparator)+os.Getenv("PATH"))
			for key, value := range s.peer.Environment {
				if key != "CURSOR_CONFIG_DIR" && key != "CURSOR_PEER_SCRIPT" {
					t.Setenv(key, value)
				}
			}
			binding, captureErr := cursorPaths.capture()
			if captureErr != nil {
				t.Fatal(captureErr)
			}
			binding["environment"].(map[string]any)["CURSOR_PEER_SCRIPT"] = s.script
			s.request["binding"] = binding
			config := jsondoc.Text(jsondoc.Get(jsondoc.Get(binding, "environment"), "CURSOR_CONFIG_DIR"))
			t.Logf("original captured config=%s", config)
			s.peer.Environment["CURSOR_CONFIG_DIR"] = config
			s.request["binding"].(map[string]any)["environment"].(map[string]any)["CURSOR_CONFIG_DIR"] = config
			sum := md5.Sum([]byte(s.workspace))
			s.peer.Store = filepath.Join(config, "chats", hex.EncodeToString(sum[:]), s.peer.UUID, "store.db")
			s.save(t)
			source, err := runNativeJob(s.directory, ExecutionServices{})
			t.Logf("original native calls=%d persisted-context=%q error=%v", cursorCalls(t, s), string(readBytes(t, s.peer.Store)), err)
			if err != nil {
				t.Fatalf("normal fresh Cursor config must complete: %v", err)
			}
			if source["identity"] != s.peer.UUID {
				t.Fatal("wrong original identity")
			}
			if string(readBytes(t, s.peer.Store)) != s.peer.UUID+":completed" {
				t.Fatal("native peer did not persist actual completion")
			}
		})
	}
}

func TestCursorPathFreezePreservesIndependentRootsAndSiblingProofs(t *testing.T) {
	root := resolveNativePath(t.TempDir())
	marker := filepath.Join(root, "executed")
	fixture := func(name string) (string, map[string]string) {
		t.Helper()
		bin := filepath.Join(root, name, "bin")
		if err := os.MkdirAll(bin, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"cursor-agent", "node", "index.js"} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nprintf executed > '"+marker+"'\nexit 91\n"), 0755); err != nil {
				t.Fatal(err)
			}
		}
		return bin, map[string]string{"HOME": filepath.Join(root, name, "home"), "CURSOR_CONFIG_DIR": filepath.Join(root, name, "config"), "CURSOR_DATA_DIR": filepath.Join(root, name, "data"), "NODE_COMPILE_CACHE": filepath.Join(root, name, "cache"), "AGENT_CLI_CREDENTIAL_STORE": "file"}
	}
	aBin, aEnv := fixture("a")
	bBin, bEnv := fixture("b")
	bEnv["AGENT_CLI_CREDENTIAL_STORE"] = "memory"
	link := filepath.Join(root, "linked-bin")
	if err := os.Symlink(aBin, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", link)
	for key, value := range aEnv {
		t.Setenv(key, value)
	}
	cap := int64(4000)
	effective := settings.Effective{Values: settings.Values{Native: map[string]string{"cursorExecutable": "cursor-agent", "workbuddyExecutable": "/missing/unselected", "zcodeExecutable": "/missing/unselected"}, Model: "chosen", ReasoningEffort: "high", Capacity: 3, QACapacity: 2, TokenCap: &cap}, Sources: map[string]string{"cursorExecutable": "default", "cursorHome": "default", "model": "project-config"}, Files: []string{"project-config"}}
	frozen, err := settings.Freeze("cursor", effective)
	if err != nil {
		t.Fatal(err)
	}
	wantValues := effective.Values
	wantValues.Native = frozen.Values.Native
	if !reflect.DeepEqual(frozen.Values, wantValues) || !reflect.DeepEqual(frozen.Files, effective.Files) || frozen.Sources["model"] != "project-config" || frozen.Values.Native["workbuddyExecutable"] != "/missing/unselected" || frozen.Values.Native["zcodeExecutable"] != "/missing/unselected" {
		t.Fatal("freeze changed common settings or unselected paths", frozen)
	}
	body, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	var restored settings.Effective
	if err := json.Unmarshal(body, &restored); err != nil || !reflect.DeepEqual(restored, frozen) {
		t.Fatal("persisted fields differ", restored, err)
	}
	for key, source := range map[string]string{"cursorExecutable": "PATH", "cursorHome": "HOME", "cursorConfigRoot": "CURSOR_CONFIG_DIR", "cursorDataRoot": "CURSOR_DATA_DIR", "cursorCompileCache": "NODE_COMPILE_CACHE", "cursorCredentialStore": "AGENT_CLI_CREDENTIAL_STORE"} {
		if restored.Sources[key] != source {
			t.Fatal("wrong path source", key, restored.Sources)
		}
	}
	t.Setenv("PATH", bBin)
	for key, value := range bEnv {
		t.Setenv(key, value)
	}
	var original map[string]any
	for i := 0; i < 2; i++ {
		binding, err := NativeBinding("cursor", restored.Values)
		if err != nil {
			t.Fatal(err)
		}
		wantLaunch := map[string]any{"executable": filepath.Join(aBin, "cursor-agent"), "node": filepath.Join(aBin, "node"), "script": filepath.Join(aBin, "index.js")}
		wantEnv := map[string]any{}
		for key, value := range aEnv {
			wantEnv[key] = value
		}
		if !reflect.DeepEqual(binding["launch"], wantLaunch) || !reflect.DeepEqual(binding["environment"], wantEnv) {
			t.Fatal("binding followed B", binding)
		}
		if original != nil && !reflect.DeepEqual(original, binding) {
			t.Fatal("binding changed frozen paths", binding)
		}
		original = binding
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("mapper or binding executed CLI", err)
	}
	for _, missing := range []string{"cursorExecutable", "cursorHome", "cursorConfigRoot", "cursorDataRoot", "cursorCompileCache", "cursorCredentialStore"} {
		native := map[string]string{}
		for key, value := range restored.Values.Native {
			native[key] = value
		}
		delete(native, missing)
		if _, err := NativeBinding("cursor", settings.Values{Native: native}); err == nil || !strings.Contains(err.Error(), "frozen native paths required") {
			t.Fatal("missing carrier discovered late", missing, err)
		}
	}
	for _, name := range []string{"cursor-agent", "node", "index.js"} {
		if err := os.WriteFile(filepath.Join(aBin, name), []byte("changed "+name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := registeredNativeImplementation(t, "cursor").validateBinding(original); err == nil {
			t.Fatal("changed sibling/executable accepted", name)
		}
		updated, err := NativeBinding("cursor", restored.Values)
		if err != nil || reflect.DeepEqual(updated["files"], original["files"]) {
			t.Fatal("new invocation failed current proofs", updated, err)
		}
		original = updated
	}
	fresh, err := settings.Freeze("cursor", effective)
	if err != nil || fresh.Values.Native["cursorExecutable"] != filepath.Join(bBin, "cursor-agent") || fresh.Values.Native["cursorHome"] != bEnv["HOME"] || fresh.Values.Native["cursorConfigRoot"] != bEnv["CURSOR_CONFIG_DIR"] || fresh.Values.Native["cursorDataRoot"] != bEnv["CURSOR_DATA_DIR"] || fresh.Values.Native["cursorCompileCache"] != bEnv["NODE_COMPILE_CACHE"] || fresh.Values.Native["cursorCredentialStore"] != "memory" {
		t.Fatal("fresh freeze failed B negative control", fresh, err)
	}
	maintenance, err := cursorPaths.capture()
	if err != nil || jsondoc.Get(maintenance["launch"], "executable") != filepath.Join(bBin, "cursor-agent") || jsondoc.Get(maintenance["environment"], "CURSOR_CONFIG_DIR") != bEnv["CURSOR_CONFIG_DIR"] {
		t.Fatal("maintenance did not use mapper", maintenance, err)
	}
	for key, value := range bEnv {
		if os.Getenv(key) != value {
			t.Fatal("global environment changed", key)
		}
	}
}

func TestCursorPathFreezePreservesHomeXDGAndCredentialPrecedence(t *testing.T) {
	root := resolveNativePath(t.TempDir())
	executable := filepath.Join(root, "cursor-agent")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nexit 91\n"), 0755); err != nil {
		t.Fatal(err)
	}
	home, explicit, config, data, cache, xdg := filepath.Join(root, "home"), filepath.Join(root, "explicit"), filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "cache"), filepath.Join(root, "xdg")
	t.Setenv("HOME", home)
	defaultCache := func(home string) string {
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Caches", "cursor-compile-cache")
		}
		return filepath.Join(home, ".cache", "cursor-compile-cache")
	}
	for _, tc := range []struct{ name, home, config, data, cache, xdg, store, wantConfig, configSource string }{
		{"environment", "", config, data, cache, xdg, "file", config, "CURSOR_CONFIG_DIR"},
		{"xdg", "", "", "", "", xdg, "memory", filepath.Join(xdg, "cursor"), "XDG_CONFIG_HOME"},
		{"default", "", "", "", "", "", "unknown", filepath.Join(home, ".cursor"), "cursorHome"},
		{"explicit", explicit, config, data, cache, xdg, "", filepath.Join(explicit, ".cursor"), "cursorHome"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for key, value := range map[string]string{"CURSOR_CONFIG_DIR": tc.config, "CURSOR_DATA_DIR": tc.data, "NODE_COMPILE_CACHE": tc.cache, "XDG_CONFIG_HOME": tc.xdg, "AGENT_CLI_CREDENTIAL_STORE": tc.store} {
				t.Setenv(key, value)
			}
			effective := settings.Effective{Values: settings.Values{Native: map[string]string{"cursorExecutable": executable, "cursorHome": tc.home}}, Sources: map[string]string{"cursorExecutable": "project-config", "cursorHome": "default"}}
			if tc.home != "" {
				effective.Sources["cursorHome"] = "home-config"
			}
			frozen, err := settings.Freeze("cursor", effective)
			if err != nil {
				t.Fatal(err)
			}
			wantHome, wantData, wantCache, wantStore := home, tc.data, tc.cache, tc.store
			if tc.home != "" {
				wantHome = tc.home
			}
			if wantData == "" || tc.home != "" {
				wantData = filepath.Join(wantHome, ".cursor")
			}
			if wantCache == "" || tc.home != "" {
				wantCache = defaultCache(wantHome)
			}
			if wantStore != "file" && wantStore != "memory" {
				wantStore = "default"
			}
			want := map[string]string{"cursorExecutable": executable, "cursorHome": wantHome, "cursorConfigRoot": tc.wantConfig, "cursorDataRoot": wantData, "cursorCompileCache": wantCache, "cursorCredentialStore": wantStore}
			if !reflect.DeepEqual(frozen.Values.Native, want) || frozen.Sources["cursorConfigRoot"] != tc.configSource || frozen.Sources["cursorExecutable"] != "project-config" || (tc.home != "" && frozen.Sources["cursorHome"] != "home-config") {
				t.Fatal("path precedence/source differs", frozen, want)
			}
		})
	}
}

func TestCursorPathFreezeProbeConsumesRestoredEnvironment(t *testing.T) {
	s := newCursorScenario(t, "11111111-1111-4111-8111-111111111111", "model-a", "high", true)
	executable := jsondoc.Text(jsondoc.Get(jsondoc.Get(s.request["binding"], "launch"), "executable"))
	t.Setenv("PATH", filepath.Dir(executable))
	s.peer.Environment["AGENT_CLI_CREDENTIAL_STORE"] = "file"
	for key, value := range s.peer.Environment {
		t.Setenv(key, value)
	}
	frozen, err := settings.Freeze("cursor", settings.Effective{Values: loadedNativeValues(t)})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	var restored settings.Effective
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"HOME", "CURSOR_CONFIG_DIR", "CURSOR_DATA_DIR", "NODE_COMPILE_CACHE", "PATH"} {
		t.Setenv(key, filepath.Join(t.TempDir(), "changed"))
	}
	t.Setenv("AGENT_CLI_CREDENTIAL_STORE", "memory")
	for i := 0; i < 2; i++ {
		binding, err := NativeBinding("cursor", restored.Values)
		if err != nil {
			t.Fatal(err)
		}
		s.request["binding"], s.request["probe"] = binding, true
		s.save(t)
		report, err := cursorExecute(s.request, s.directory, true, ExecutionServices{})
		if err != nil || report["model_calls"] != 0 {
			t.Fatal("probe lost frozen environment", report, err)
		}
	}
	if cursorCalls(t, s) != 0 {
		t.Fatal("probe allocated or prompted session")
	}
}
