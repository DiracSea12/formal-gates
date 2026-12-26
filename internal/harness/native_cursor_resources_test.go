package harness

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type cursorResourceInvocation struct {
	directory string
	ready     string
	release   string
}

// The peer only writes local native evidence. A selected Node executable can
// exercise the official runtime's Windows spawn without loading the host CLI.
func newCursorResourceInvocation(t *testing.T, outcome string, hold bool) cursorResourceInvocation {
	t.Helper()
	node := os.Getenv("FORMAL_GATES_CURSOR_RESOURCE_NODE")
	if node == "" {
		var err error
		node, err = exec.LookPath("node")
		if err != nil {
			t.Skip("Node is unavailable")
		}
	}
	directory := nativeSemanticToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	workspace := resolveNativePath(jsondoc.Text(jsondoc.Get(request, "workspace")))
	config := resolveNativePath(t.TempDir())
	identity, err := host.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	invocation := cursorResourceInvocation{directory: directory, ready: filepath.Join(directory, "peer-ready.json"), release: filepath.Join(directory, "peer-release")}
	shell := ""
	if runtime.GOOS == "windows" {
		shell, err = exec.LookPath("pwsh")
		if err != nil {
			shell, err = exec.LookPath("powershell")
		}
		if err != nil {
			t.Skip("PowerShell is unavailable")
		}
	}
	settings, _ := json.Marshal(map[string]any{"directory": directory, "workspace": workspace, "config": config, "identity": identity, "outcome": outcome, "hold": hold, "ready": invocation.ready, "release": invocation.release, "shell": shell})
	script := filepath.Join(directory, "native-peer.cjs")
	body := `const fs=require('node:fs'),path=require('node:path'),os=require('node:os'),assert=require('node:assert/strict'),crypto=require('node:crypto'),cp=require('node:child_process');
const settings=` + string(settings) + `;
const args=process.argv.slice(2);
assert.equal(process.cwd(),settings.workspace);assert.equal(process.env.CURSOR_CONFIG_DIR,settings.config);
if(args.length===1&&args[0]==='--version'){console.log('native-peer');process.exit(0);}
if(args.length===1&&args[0]==='--help'){console.log('--mode --model --resume stream-json create-chat --plugin-dir');process.exit(0);}
if(args.length===1&&args[0]==='models'){console.log('resource-model - Resource model (current, default)');process.exit(0);}
if(args.length===1&&args[0]==='create-chat'){console.log(settings.identity);process.exit(0);}
const source=JSON.parse(fs.readFileSync(path.join(settings.directory,'native-source.json'))),root=source.pluginRoot;
assert.equal(source.sessionId,settings.identity);assert.equal(args[args.indexOf('--resume')+1],settings.identity);
assert.equal(args[args.indexOf('--workspace')+1],settings.workspace);assert.equal(args[args.indexOf('--plugin-dir')+1],root);
assert.equal(fs.realpathSync(path.dirname(root)),fs.realpathSync(os.tmpdir()));assert.match(path.basename(root),/^formal-gates-cursor-.+/);
const server=JSON.parse(fs.readFileSync(path.join(root,'.mcp.json'))).mcpServers['gatetasks'];
assert.deepEqual(server.args,['harness','native-tools',settings.directory]);
let shellCwd=null;
if(process.platform==='win32'){
  const child=cp.spawnSync(settings.shell,['-ExecutionPolicy','Bypass','-NonInteractive','-Command','(Get-Location).Path'],{cwd:root,encoding:'utf8',stdio:['ignore','pipe','pipe']});
  assert.ifError(child.error);assert.equal(child.status,0,child.stderr);shellCwd=child.stdout.trim();assert.equal(fs.realpathSync(shellCwd),fs.realpathSync(root));
}

fs.writeFileSync(settings.ready,JSON.stringify({root,directory:settings.directory,identity:settings.identity,shellCwd,nodeVersion:process.version}));
(async()=>{
  if(settings.hold){const deadline=Date.now()+10000;while(!fs.existsSync(settings.release)){assert.ok(Date.now()<deadline,'release missing');await new Promise(resolve=>setTimeout(resolve,10));}}
  const store=path.join(settings.config,'chats',crypto.createHash('md5').update(settings.workspace).digest('hex'),settings.identity,'store.db');
  fs.mkdirSync(path.dirname(store),{recursive:true});fs.writeFileSync(store,settings.identity);
  fs.writeFileSync(path.join(settings.config,'cli-config.json'),JSON.stringify({model:{modelId:'resource-model',displayName:'Resource model'},selectedModel:{modelId:'resource-model',parameters:[]}}));
  console.log(JSON.stringify({type:'system',subtype:'init',session_id:settings.identity,cwd:settings.outcome==='invalid-init'?settings.directory:settings.workspace,model:'Resource model'}));
  console.log(JSON.stringify({type:'result',subtype:settings.outcome==='native-failure'?'error':'success',is_error:settings.outcome==='native-failure',session_id:settings.identity,request_id:'request-'+settings.identity}));
  if(settings.outcome==='process-failure'){process.exitCode=7;}
})().catch(error=>{console.error(error);process.exitCode=91;});
`
	if err := os.WriteFile(script, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	binding, err := buildCaptureBinding("cursor", map[string]any{"executable": node, "script": script})
	if err != nil {
		t.Fatal(err)
	}
	binding["environment"] = map[string]any{"CURSOR_CONFIG_DIR": config, "NODE_DISABLE_COMPILE_CACHE": "1"}
	object := jsondoc.Object(request)
	object["provider"], object["binding"], object["workspace"], object["prompt"] = "cursor", binding, workspace, "Submit "+identity
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), object); err != nil {
		t.Fatal(err)
	}
	if outcome == "success" {
		peerSubmitSemantics(directory, map[string]any{"identity": identity})
	}
	t.Cleanup(func() { os.WriteFile(invocation.release, nil, 0600) })
	return invocation
}

func TestCursorProbeDoesNotAllocateExecutionResources(t *testing.T) {
	for _, selection := range []bool{false, true} {
		invocation := newCursorResourceInvocation(t, "probe", false)
		request, err := readJSONFile(filepath.Join(invocation.directory, "native-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		jsondoc.Object(request)["probe"] = true
		jsondoc.Object(request)["selection_options"] = selection
		if err := writeAtomicJSON(filepath.Join(invocation.directory, "native-request.json"), request); err != nil {
			t.Fatal(err)
		}
		result, err := runNativeJob(invocation.directory, ExecutionServices{})
		if err != nil || jsondoc.Get(result, "model_calls") != 0 {
			t.Fatalf("probe did not remain a zero-model observation: %v %v", result, err)
		}
		for _, path := range []string{invocation.ready, filepath.Join(invocation.directory, "native-source.json"), filepath.Join(invocation.directory, "native-process.json")} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("probe entered an execution resource boundary: %s %v", path, err)
			}
		}
	}
}

func TestCursorInvocationRetiresResourcesAfterEveryReturn(t *testing.T) {
	for _, outcome := range []string{"success", "invalid-init", "native-failure", "process-failure", "missing-semantics", "launch-failure"} {
		t.Run(outcome, func(t *testing.T) {
			invocation := newCursorResourceInvocation(t, outcome, false)
			if outcome == "launch-failure" {
				if err := os.Mkdir(filepath.Join(invocation.directory, "host.stderr"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			_, err := runNativeJob(invocation.directory, ExecutionServices{})
			switch outcome {
			case "success":
				if err != nil {
					t.Fatal(err)
				}
			case "missing-semantics":
				if !errors.Is(err, ErrSemanticSubmissionMissing) {
					t.Fatalf("missing semantic submission changed: %v", err)
				}
			default:
				prefix := map[string]string{"invalid-init": "CURSOR_BINDING", "native-failure": "CURSOR_RESULT", "process-failure": "CURSOR_PROCESS", "launch-failure": "cannot open"}[outcome]
				if err == nil || !strings.Contains(err.Error(), prefix) {
					t.Fatalf("original native failure changed: %v", err)
				}
				if outcome != "launch-failure" {
					if _, ok := err.(*blockedError); !ok {
						t.Fatalf("resource retirement changed the native failure classification: %T", err)
					}
				}
			}
			source, readErr := readJSONFile(filepath.Join(invocation.directory, "native-source.json"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			root := jsondoc.Text(jsondoc.Get(source, "pluginRoot"))
			if root == "" {
				t.Fatal("allocated plugin root is missing from the original resource payload")
			}
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Fatalf("returned invocation retained its plugin root: %v", err)
			}
			if outcome != "launch-failure" {
				ready, err := readJSONFile(invocation.ready)
				if err != nil || jsondoc.Get(ready, "root") != root || jsondoc.Get(ready, "identity") != jsondoc.Get(source, "sessionId") {
					t.Fatalf("peer did not consume its actual resource binding: %v %v", ready, err)
				}
				t.Logf("actual native resource cwd=%s node=%s shell=%v", root, jsondoc.Get(ready, "nodeVersion"), jsondoc.Get(ready, "shellCwd"))
			}
		})
	}
}

func TestCursorConcurrentInvocationsOwnDistinctResources(t *testing.T) {
	first := newCursorResourceInvocation(t, "success", true)
	second := newCursorResourceInvocation(t, "success", true)
	finished := make(chan error, 2)
	for _, invocation := range []cursorResourceInvocation{first, second} {
		go func() {
			_, err := runNativeJob(invocation.directory, ExecutionServices{})
			finished <- err
		}()
	}
	roots := map[string]bool{}
	for _, invocation := range []cursorResourceInvocation{first, second} {
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(invocation.ready); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("native peer did not reach its resource boundary")
			}
			time.Sleep(10 * time.Millisecond)
		}
		ready, err := readJSONFile(invocation.ready)
		if err != nil {
			t.Fatal(err)
		}
		root := jsondoc.Text(jsondoc.Get(ready, "root"))
		if roots[root] || jsondoc.Get(ready, "directory") != invocation.directory {
			t.Fatal("concurrent invocation resources were shared or crossed", ready)
		}
		roots[root] = true
		if _, err := os.Stat(filepath.Join(root, ".mcp.json")); err != nil {
			t.Fatalf("active invocation lost its assets: %v", err)
		}
		if _, err := NativeJobSource("cursor", invocation.directory, ExecutionServices{}); err == nil {
			t.Fatal("active incomplete invocation became an accepted result")
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("active observation retired resources without a stop proof: %v", err)
		}
	}
	if err := os.WriteFile(first.release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	secondReady, err := readJSONFile(second.ready)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(jsondoc.Text(jsondoc.Get(secondReady, "root")), ".mcp.json")); err != nil {
		t.Fatalf("completed invocation retired another active invocation's assets: %v", err)
	}
	if err := os.WriteFile(second.release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	for root := range roots {
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("completed concurrent invocation retained assets: %v", err)
		}
	}
}
