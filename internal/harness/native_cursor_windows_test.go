//go:build windows

package harness

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

func TestCursorWindowsRuntimePreservesOriginalNativeInvocation(t *testing.T) {
	node := os.Getenv("FORMAL_GATES_CURSOR_RESOURCE_NODE")
	if node == "" {
		var err error
		node, err = exec.LookPath("node")
		if err != nil {
			t.Skip("Node is unavailable")
		}
	}
	for _, versioned := range []bool{false, true} {
		name := "packaged runtime"
		if versioned {
			name = "installed versions"
		}
		t.Run(name, func(t *testing.T) {
			local := resolveNativePath(t.TempDir())
			profile := resolveNativePath(t.TempDir())
			appData := resolveNativePath(t.TempDir())
			root := filepath.Join(local, "cursor-agent")
			alias := "cursor-agent.cmd"
			runtimeRoot := root
			cache := filepath.Join(local, "cursor-compile-cache")
			ambientCache := ""
			if versioned {
				alias = "agent.cmd"
				runtimeRoot = filepath.Join(root, "versions", "2026.11.19-f005e9d")
				for _, name := range []string{"2026.9.30-a1b2", "2026.11.20-a1b2.previous"} {
					if err := os.MkdirAll(filepath.Join(root, "versions", name), 0700); err != nil {
						t.Fatal(err)
					}
				}
				cache = filepath.Join(local, "original cache")
				ambientCache = cache
			}
			t.Setenv("LOCALAPPDATA", local)
			t.Setenv("USERPROFILE", profile)
			t.Setenv("APPDATA", appData)
			t.Setenv("CURSOR_INVOKED_AS", "ambient alias")
			t.Setenv("CURSOR_CONFIG_DIR", "")
			t.Setenv("CURSOR_DATA_DIR", "")
			t.Setenv("XDG_CONFIG_HOME", "")
			t.Setenv("NODE_COMPILE_CACHE", ambientCache)
			t.Setenv("PATH", local)
			launcher, entry := writeWindowsCursorRuntime(t, node, root, runtimeRoot, alias)
			values := map[string]string{"cursorExecutable": launcher}
			if !versioned {
				values["cursorExecutable"] = "cursor-agent"
			}
			if err := cursorPaths.resolve(values, map[string]string{}); err != nil {
				t.Fatal(err)
			}
			binding, err := NativeBinding("cursor", settings.Values{Native: values})
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("APPDATA", t.TempDir())
			launch := jsondoc.Get(binding, "launch")
			expectedNode := filepath.Join(runtimeRoot, "node.exe")
			if jsondoc.Get(launch, "executable") != expectedNode || jsondoc.Get(launch, "script") != entry || len(jsondoc.Object(jsondoc.Get(binding, "files"))) != 2 {
				t.Fatal("original Node and script were not frozen", binding)
			}
			if versioned {
				// A later installation cannot change a captured binding, even if
				// a new capture would now fail on that incomplete version.
				newer := filepath.Join(root, "versions", "2026.11.21-abcd")
				if err := os.Mkdir(newer, 0700); err != nil {
					t.Fatal(err)
				}
				if _, err := NativeBinding("cursor", settings.Values{Native: values}); err == nil || !strings.Contains(err.Error(), "runtime is incomplete") {
					t.Fatal("incomplete official version fell back to another executable", err)
				}
			}
			for _, prompt := range []string{"first line\n第二行 !", ""} {
				directory := nativeSemanticToolFixture(t)
				path := filepath.Join(directory, "native-request.json")
				request, err := readJSONFile(path)
				if err != nil {
					t.Fatal(err)
				}
				workspace := resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace")))
				identity, err := host.NewSessionID()
				if err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(map[string]any{"directory": directory, "node": expectedNode, "entry": entry, "profile": profile, "appData": appData, "root": root, "alias": alias, "cache": cache, "workspace": workspace, "identity": identity, "prompt": prompt})
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("FORMAL_GATES_CURSOR_CASE", string(body))
				object := jsondoc.Object(request)
				object["provider"], object["binding"], object["prompt"] = "cursor", binding, prompt
				if prompt != "" {
					object["probe"], object["selection_options"] = true, true
					if err := writeAtomicJSON(path, object); err != nil {
						t.Fatal(err)
					}
					result, err := runNativeJob(directory, ExecutionServices{})
					catalogue, ok := jsondoc.Get(result, "selection_options").(host.SelectionCatalogue)
					if err != nil || !ok || len(catalogue.Models) != 1 || catalogue.Models[0].Value != "portable" {
						t.Fatal("native model catalogue changed", result, err)
					}
					delete(object, "probe")
					delete(object, "selection_options")
				}
				if err := writeAtomicJSON(path, object); err != nil {
					t.Fatal(err)
				}
				if prompt != "" {
					peerSubmitSemantics(directory, map[string]any{"identity": identity})
				}
				source, err := runNativeJob(directory, ExecutionServices{})
				if prompt == "" {
					if err == nil || !strings.Contains(err.Error(), "original native refusal") {
						t.Fatal("original empty-prompt result changed", source, err)
					}
					continue
				}
				if err != nil || jsondoc.Get(source, "identity") != identity {
					t.Fatal("actual multiline invocation did not finish", source, err)
				}
				log := filepath.Join(directory, "peer-calls.log")
				calls := string(readBytes(t, log))
				if calls != "models\ncreate-chat\nprint\n" {
					t.Fatal("unexpected native invocation sequence", calls)
				}
				observed, err := NativeJobSource("cursor", directory, ExecutionServices{})
				if err != nil || !jsondoc.ValuesEqual(observed, source) || string(readBytes(t, log)) != calls {
					t.Fatal("original native observation changed or replayed the worker", observed, err)
				}
			}
		})
	}
}

func TestCursorWindowsPrefersStandaloneCLIToDesktopWorker(t *testing.T) {
	appData, cliDirectory := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	local := resolveNativePath(t.TempDir())
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("APPDATA", appData)
	t.Setenv("PATHEXT", ".EXE;.CMD")
	t.Setenv("PATH", cliDirectory)
	cli := filepath.Join(cliDirectory, "cursor-agent.exe")
	if err := os.WriteFile(cli, nil, 0700); err != nil {
		t.Fatal(err)
	}
	resolve := func(executable, want, source string) {
		t.Helper()
		values, sources := map[string]string{"cursorExecutable": executable}, map[string]string{}
		if err := cursorPaths.resolve(values, sources); err != nil {
			t.Fatal(err)
		}
		if values["cursorExecutable"] != want || sources["cursorExecutable"] != source || values["cursorAppData"] != appData {
			t.Fatal("native launch or original account directory changed", values, sources)
		}
	}
	resolve("cursor-agent", cli, "PATH")
	worker := filepath.Join(appData, "Cursor", "User", "globalStorage", "anysphere.cursor-agent-worker", "agent-cli", ".local", "share", "cursor-agent", "versions", "2026.11.13-eacade1", "cursor-agent.cmd")
	if err := os.MkdirAll(filepath.Dir(worker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worker, nil, 0700); err != nil {
		t.Fatal(err)
	}
	resolve("cursor-agent", cli, "PATH")
	resolve(worker, worker, "configured")
	t.Setenv("PATH", filepath.Dir(worker)+string(os.PathListSeparator)+cliDirectory)
	resolve("cursor-agent", cli, "PATH")
	t.Setenv("PATH", filepath.Dir(worker))
	resolve("cursor-agent", worker, "bundle")
	resolve(cli, cli, "configured")
	installed := filepath.Join(local, "cursor-agent", "cursor-agent.cmd")
	if err := os.MkdirAll(filepath.Dir(installed), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, nil, 0700); err != nil {
		t.Fatal(err)
	}
	resolve("cursor-agent", installed, "bundle")
	t.Setenv("PATH", cliDirectory)
	resolve("cursor-agent", cli, "PATH")
}

func TestCursorContinuationUsesTheOriginalChatAndNewTurn(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is unavailable")
	}
	root, profile, workspace := t.TempDir(), t.TempDir(), resolveNativePath(t.TempDir())
	const alias = "cursor-agent.cmd"
	launcher, entry := writeWindowsCursorRuntime(t, node, root, root, alias)
	t.Setenv("CURSOR_CONFIG_DIR", "")
	t.Setenv("CURSOR_DATA_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("NODE_COMPILE_CACHE", "")
	values := map[string]string{"cursorExecutable": launcher, "cursorHome": profile}
	if err := cursorPaths.resolve(values, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	binding, err := NativeBinding("cursor", settings.Values{Native: values})
	if err != nil {
		t.Fatal(err)
	}
	const identity = "11111111-1111-4111-8111-111111111111"
	const fresh = "22222222-2222-4222-8222-222222222222"
	const firstRequest = "original-request"
	const secondRequest = "continuing-request"
	store := cursorStore(nativeBindingEnvironment(binding)["CURSOR_CONFIG_DIR"], workspace, identity)
	run := func(name, allocated, requestID string, continuation any) (string, map[string]any, error) {
		t.Helper()
		directory := t.TempDir()
		prompt := "original task: " + name
		request := map[string]any{"provider": "cursor", "binding": binding, "workspace": workspace, "read_only": true, "prompt": prompt,
			"model": "portable", "reasoning_effort": "low"}
		if continuation != nil {
			request["engine"] = map[string]any{"execution": map[string]any{"executionId": name}}
			request["sourceResult"] = "accepted-original-progress"
			request["continuation"] = continuation
		}
		if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
			t.Fatal(err)
		}
		launch := jsondoc.Get(binding, "launch")
		fixture, err := json.Marshal(map[string]any{"directory": directory, "node": jsondoc.Get(launch, "executable"), "entry": entry, "profile": profile,
			"root": root, "alias": alias, "cache": nativeBindingEnvironment(binding)["NODE_COMPILE_CACHE"], "workspace": workspace,
			"identity": identity, "allocatedIdentity": allocated, "request": requestID, "prompt": prompt, "effort": "low", "mode": "ask"})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("FORMAL_GATES_CURSOR_CASE", string(fixture))
		_, err = cursorNative.run(request, directory, ExecutionServices{})
		var source map[string]any
		if errors.Is(err, ErrSemanticSubmissionMissing) {
			source, err = cursorSource(directory)
		}
		return directory, source, err
	}
	first, initial, err := run("start", identity, firstRequest, nil)
	if err != nil || jsondoc.Get(initial, "native_request") != firstRequest {
		t.Fatalf("initial task: %v %v", initial, err)
	}
	original, err := cursorContinuationEvidence(first, identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cursorContinuationEvidence(first, fresh); err == nil {
		t.Fatal("issued continuation for a different native session")
	}
	body, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	continuation, err := jsondoc.Decode(body)
	if err != nil || !jsondoc.ValuesEqual(jsondoc.Get(continuation, "payload"), map[string]any{"sessionId": identity, "requestId": firstRequest, "store": store}) {
		t.Fatalf("continuation does not carry the original session, store and native request: %v %v", continuation, err)
	}
	second, completed, err := run("continue", fresh, secondRequest, continuation)
	if err != nil || jsondoc.Get(completed, "identity") != identity || jsondoc.Get(completed, "native_request") != secondRequest {
		calls, _ := os.ReadFile(filepath.Join(second, "peer-calls.log"))
		refusal, _ := os.ReadFile(filepath.Join(second, "host.stderr"))
		t.Fatalf("continuation lost its original chat or new request: %v %v\noriginal calls: %s\nnative refusal: %s", completed, err, calls, refusal)
	}
	if calls := string(readBytes(t, filepath.Join(first, "peer-calls.log"))); calls != "create-chat\nprint\n" {
		t.Fatalf("unexpected initial calls: %q", calls)
	}
	if calls := string(readBytes(t, filepath.Join(second, "peer-calls.log"))); calls != "print\n" {
		t.Fatalf("continuation created another chat: %q", calls)
	}
	firstPlugin := string(readBytes(t, filepath.Join(first, "peer-plugin.log")))
	secondPlugin := string(readBytes(t, filepath.Join(second, "peer-plugin.log")))
	if firstPlugin == secondPlugin {
		t.Fatal("successor reused the original invocation's plugin")
	}
	for _, plugin := range []string{firstPlugin, secondPlugin} {
		if _, err := os.Stat(plugin); !os.IsNotExist(err) {
			t.Fatalf("invocation plugin did not close: %v", err)
		}
	}
	observed, err := cursorSource(second)
	if err != nil || !jsondoc.ValuesEqual(completed, observed) || string(readBytes(t, filepath.Join(second, "peer-calls.log"))) != "print\n" {
		t.Fatalf("rereading replayed the new turn: %v %v", observed, err)
	}
	if _, _, err := run("stale terminal", fresh, firstRequest, continuation); err == nil || !strings.Contains(err.Error(), "resumed result repeats the original request") {
		t.Fatalf("the original terminal was accepted as a new result: %v", err)
	}
	wrong := map[string]any{"provider": "cursor", "payload": map[string]any{"sessionId": identity, "requestId": firstRequest, "store": filepath.Join(workspace, "store.db")}}
	if _, _, err := run("other store", fresh, secondRequest, wrong); err == nil || !strings.Contains(err.Error(), "original session store differs") {
		t.Fatalf("unrelated original store was accepted: %v", err)
	}
	if err := os.Remove(store); err != nil {
		t.Fatal(err)
	}
	missing, _, err := run("missing original chat", fresh, secondRequest, continuation)
	if err == nil || !strings.Contains(err.Error(), "original session has no persisted store") {
		t.Fatalf("missing original chat did not surface its reason: %v", err)
	}
	if _, err := os.Stat(filepath.Join(missing, "peer-calls.log")); !os.IsNotExist(err) {
		t.Fatalf("missing original chat caused a native launch: %v", err)
	}
}

func TestCursorWindowsRuntimeDoesNotGuessVersions(t *testing.T) {
	root := t.TempDir()
	versions := filepath.Join(root, "versions")
	for _, name := range []string{"2026.11.19-f005e9d", "2026.11.19-12-34-56-a1b2"} {
		if err := os.MkdirAll(filepath.Join(versions, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cursorWindowsRuntimeRoot(root, false); err == nil || !strings.Contains(err.Error(), "multiple latest versions") {
		t.Fatal("the official date-only order was guessed", err)
	}
	if err := os.Mkdir(filepath.Join(versions, "2026.11.21-ffff.new"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := cursorWindowsRuntimeRoot(root, true); err == nil || !strings.Contains(err.Error(), "update has staged") {
		t.Fatal("new binding bypassed the official staged update", err)
	}
}

func writeWindowsCursorRuntime(t *testing.T, node, root, runtimeRoot, alias string) (string, string) {
	t.Helper()
	if err := os.MkdirAll(runtimeRoot, 0700); err != nil {
		t.Fatal(err)
	}
	launcher, entry := filepath.Join(root, alias), filepath.Join(runtimeRoot, "index.js")
	const batch = "@echo off\r\nset \"CURSOR_INVOKED_AS=%~nx0\"\r\nset \"SCRIPT_DIR=%~dp0\"\r\npowershell.exe -NoProfile -File \"%SCRIPT_DIR%\\cursor-agent.ps1\" %*\r\n"
	const powershell = `& "$scriptPath\node.exe" "$scriptPath\index.js" $args
& "$nodePath" "$scriptPath\versions\$versionName\index.js" $args`
	for path, content := range map[string]string{launcher: batch, filepath.Join(root, "cursor-agent.ps1"): powershell, entry: cursorWindowsRuntimePeer} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(runtimeRoot, "node.exe"), readBytes(t, node), 0700); err != nil {
		t.Fatal(err)
	}
	return launcher, entry
}

const cursorWindowsRuntimePeer = `const assert = require('node:assert/strict'), fs = require('node:fs'), path = require('node:path'), crypto = require('node:crypto');
const expected = JSON.parse(process.env.FORMAL_GATES_CURSOR_CASE), args = process.argv.slice(2), config = path.join(expected.profile, '.cursor');
assert.deepEqual(process.argv.slice(0, 2), [expected.node, expected.entry]);
assert.equal(process.cwd(), expected.workspace);
assert.equal(process.env.CURSOR_INVOKED_AS, expected.alias);
assert.equal(process.env.SCRIPT_DIR, expected.root);
assert.equal(process.env.HOME, expected.profile);
if (expected.appData) assert.equal(process.env.APPDATA, expected.appData);
assert.equal(process.env.NODE_COMPILE_CACHE, expected.cache);
assert.equal(process.env.CURSOR_CONFIG_DIR, config);
assert.equal(process.env.CURSOR_DATA_DIR, config);
const record = method => fs.appendFileSync(path.join(expected.directory, 'peer-calls.log'), method + '\n');
if (args[0] === 'models') {
  assert.deepEqual(args, ['models']);
  record('models'); console.log('portable - 原生 Cursor (current, default)'); process.exit(0);
}
if (args[0] === 'create-chat') {
  assert.deepEqual(args, ['create-chat']);
  record('create-chat'); console.log(expected.allocatedIdentity ?? expected.identity); process.exit(0);
}
assert.equal(args[0], '-p');
assert.equal(args[args.indexOf('--workspace') + 1], expected.workspace);
assert.equal(args[args.indexOf('--resume') + 1], expected.identity);
assert.equal(args[args.indexOf('--output-format') + 1], 'stream-json');
assert.equal(args.at(-1), expected.prompt);
if (expected.effort) assert.equal(args[args.indexOf('--model') + 1], 'portable[effort=' + expected.effort + ']');
if (expected.mode) assert.equal(args[args.indexOf('--mode') + 1], expected.mode);
const plugin = args[args.indexOf('--plugin-dir') + 1];
assert.deepEqual(JSON.parse(fs.readFileSync(path.join(plugin, '.mcp.json'))).mcpServers['gatetasks'].args.slice(-1), [expected.directory]);
fs.writeFileSync(path.join(expected.directory, 'peer-plugin.log'), plugin);
record('print');
const store = path.join(config, 'chats', crypto.createHash('md5').update(expected.workspace).digest('hex'), expected.identity, 'store.db');
fs.mkdirSync(path.dirname(store), {recursive: true}); fs.writeFileSync(store, expected.identity);
const parameters = expected.effort ? [{id:'effort',value:expected.effort}] : [];
fs.writeFileSync(path.join(config, 'cli-config.json'), JSON.stringify({model:{modelId:'portable',displayName:'原生 Cursor'},selectedModel:{modelId:'portable',parameters}}));
console.log(JSON.stringify({type:'system',subtype:'init',session_id:expected.identity,cwd:expected.workspace,model:'原生 Cursor'}));
const failed = expected.prompt === '';
console.log(JSON.stringify({type:'result',subtype:failed?'error':'success',is_error:failed,result:failed?'original native refusal':'',session_id:expected.identity,request_id:expected.request ?? ('request-'+expected.identity)}));
if (failed) process.exitCode = 7;
`
