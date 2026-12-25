package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestDSHPluginAppliesAndVerifiesSessionPermissions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	_, source, _, _ := runtime.Caller(0)
	script := `
import assert from 'node:assert/strict'
import { existsSync, mkdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
const [plugin, root] = process.argv.slice(1)
const { apply } = await import(pathToFileURL(plugin))
function run(name, {
  readOnly = false, level = readOnly ? 'read-only' : 'danger-full-access', resume = false, unlockRole = false,
  initialSandbox = 'workspace-write', initialApproval = 'ask', auto = false,
  toolAPI = 'getAll', nativeCommands = false, lookupError,
} = {}) {
  const directory = join(root, name)
  mkdirSync(directory)
  const wanted = { launch: 'launch-' + name, sandbox: level, approval: 'never', resume, unlockRole }
  let sandbox = initialSandbox, approval = initialApproval
  const writes = []
  const session = {
    id: name, header: {},
    append(event, data) {
      writes.push(event)
      if (event === 'sandbox/mode') sandbox = data.mode
      else if (event === 'approval/policy') approval = data.policy
      else throw new Error('unexpected policy event: ' + event)
    },
  }
  const services = {
    approval: { effectivePolicy(actual) { assert.equal(actual, session); return approval } },
    sandboxPolicy: {
      overrideOf(actual) { assert.equal(actual, session); return sandbox },
      resolve({ session: actual }) { assert.equal(actual, session); return { mode: sandbox } },
    },
    permissionPresets: {
      current(actual) { assert.equal(actual, session); return auto ? 'auto' : sandbox },
    },
  }
  const handlers = {}
  const registered = ['shell', 'ask_user_question'].map(name => ({
    name, description: name, parameters: { type: 'object' }, execute() { assert.fail('unexpected tool execution') },
  }))
  const restrictions = []
  const get = name => services[name]
  const agent = { session, ctx: { get, tools: { restrict(filter) { restrictions.push(filter) } } } }
  let guard
  const ctx = {
    agentDefaultModel: { currentSelection: () => ({ provider: 'p', model: 'm' }) },
    get,
    on(name, fn) { handlers[name] = fn },
    tools: {
      register(tool) {
        registered.push(tool)
        return () => {}
      },
      guard(fn) {
        guard = fn
        return () => {}
      },
      [toolAPI](scope) {
        assert.equal(this, ctx.tools)
        assert.equal(scope, agent)
        assert.deepEqual(restrictions, [])
        if (lookupError) throw lookupError
        if (toolAPI === 'getAll') return registered
        return registered.map(({ name, description, parameters }) => ({ name, description, parameters }))
      },
    },
    effect() {},
    provide() {},
  }
  const tools = ['workspace', 'submit_semantics'].map(name => ({ name, description: name, inputSchema: { type: 'object' } }))
  if (lookupError) ctx.tools.schemas = () => assert.fail('retried a failed tool lookup')
  apply(ctx, {
    directory, read_only: readOnly, permissions: wanted, executable: process.execPath,
    managed_tools: true, native_commands: nativeCommands, tools,
  })
  const opened = () => handlers['agent/created']({ agent })
  const policyPath = join(directory, 'tool-policy.json')
  if (lookupError) {
    assert.throws(opened, error => error === lookupError)
    assert.deepEqual(restrictions, [])
    assert.equal(existsSync(policyPath), false)
    return
  }
  if (auto) {
    assert.throws(opened, /DSH_PERMISSION_UNAVAILABLE/)
    assert.deepEqual(writes, [])
    return
  }
  opened()
  const changed = !resume || (unlockRole && initialSandbox === 'read-only' && initialApproval === 'never')
  const applied = changed ? wanted : {sandbox: initialSandbox, approval: initialApproval}
  const restricted = ['ask_user_question', 'workspace', 'submit_semantics']
  const available = ['shell', ...restricted]
  assert.deepEqual(JSON.parse(readFileSync(policyPath)), {
    read_only: readOnly, available, allowed: nativeCommands ? available : restricted,
    permissions: { session: name, launch: wanted.launch, sandbox: applied.sandbox, approval: applied.approval },
  })
  if (nativeCommands) {
    assert.deepEqual(restrictions, [])
    assert.equal(guard, undefined)
    assert.equal(typeof handlers['tools/pre-execute'], 'function')
  } else {
    assert.deepEqual(restrictions, [{ allow: ['workspace', 'submit_semantics', 'ask_user_question'] }])
    assert.ok(guard({ name: 'shell', agent }))
    for (const name of restricted) assert.equal(guard({ name, agent }), undefined)
  }
  const knobs = [...(initialSandbox === wanted.sandbox ? [] : ['sandbox/mode']), ...(initialApproval === wanted.approval ? [] : ['approval/policy'])]
  assert.deepEqual(writes, changed ? knobs : [])
}
run('fresh')
run('workspace-level', { level: 'workspace-write', nativeCommands: true })
run('review', { readOnly: true })
run('resumed', { resume: true, initialSandbox: 'danger-full-access', initialApproval: 'never', toolAPI: 'schemas', nativeCommands: true })
run('restricted-resume', { resume: true, toolAPI: 'schemas' })
run('unavailable-root', { lookupError: new Error('tool registry unavailable') })
run('auto-resume', { resume: true, initialSandbox: 'danger-full-access', initialApproval: 'never', auto: true })
run('writable-implementation', { resume: true, unlockRole: true, initialSandbox: 'read-only', initialApproval: 'never' })
run('workspace-implementation', { level: 'workspace-write', resume: true, unlockRole: true, initialSandbox: 'read-only', initialApproval: 'never' })
run('different-approval-on-resume', { resume: true, unlockRole: true, initialSandbox: 'read-only' })
`
	cmd := exec.Command(node, "--input-type=module", "-e", script, filepath.Join(filepath.Dir(source), "native_dsh.mjs"), t.TempDir())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("DSH session permission adapter: %v\n%s", err, output)
	}
}

// signedTestLevel is a DSH runner level as the program signs it in
// binding.execution_grant.
func signedTestLevel(sandbox string) map[string]any {
	return map[string]any{"method": "executor", "executor": map[string]any{"sandbox": sandbox, "approval": "never"}}
}

func TestDSHRequestedPermissionsFollowTheSignedLevel(t *testing.T) {
	for _, sandbox := range []string{"read-only", "workspace-write", "danger-full-access"} {
		request := map[string]any{"engine": map[string]any{}, "read_only": sandbox == "read-only", "binding": map[string]any{"execution_grant": signedTestLevel(sandbox)}}
		requested, err := dshRequestedPermissions(request, nil)
		if err != nil || requested == nil || requested.Sandbox != sandbox || requested.Approval != "never" || requested.Launch == "" {
			t.Fatalf("%s level was not requested as signed: %+v %v", sandbox, requested, err)
		}
	}
	handoff := map[string]any{"engine": map[string]any{}, "binding": map[string]any{"execution_grant": map[string]any{"method": "handoff", "handoff": map[string]any{"provider": "codex"}}}}
	if requested, err := dshRequestedPermissions(handoff, nil); requested != nil || err != nil {
		t.Fatalf("a command handoff requested a DSH level: %+v %v", requested, err)
	}
	incomplete := map[string]any{"engine": map[string]any{}, "binding": map[string]any{"execution_grant": map[string]any{"method": "executor", "executor": map[string]any{"sandbox": "workspace-write"}}}}
	if _, err := dshRequestedPermissions(incomplete, nil); err == nil || !strings.Contains(err.Error(), "DSH_PERMISSION_UNAVAILABLE") {
		t.Fatalf("a level without its native approval was requested: %v", err)
	}
}

func TestDSHRequiresOriginalPermissionProofBeforePrompt(t *testing.T) {
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	model := `["provider","model"]`
	executable, echo := startPeer(t, peerScript{Workspace: workspace, Steps: []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}`},
		{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"native-session","configOptions":[{"id":"model","currentValue":"model","options":[{"value":"model"}]}]}}`, Files: []peerFile{
			{Path: filepath.Join(directory, "tool-policy.json"), Body: `{"permissions":{"launch":"previous-launch","session":"native-session","sandbox":"read-only","approval":"never"}}`},
		}},
		{On: `"method":"session/close"`, Params: map[string]any{"sessionId": "native-session"}, Send: `{"id":"@ID@","result":{}}`},
	}})
	material := filepath.Join(directory, "worker.json")
	const action = "product-review"
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: definition.HandlerReviewWorker, Pending: workflow.PendingAction{ActionID: action}, Review: &workflow.WorkerReviewInput{}}
	if err := writeAtomicJSON(material, worker.Material{Input: input}); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{
		"package_root": nativeTestPackage(t), "provider": "dsh", "workspace": workspace, "read_only": true, "model": model,
		"binding": map[string]any{"provider": "dsh", "launch": map[string]any{"executable": executable},
			"execution_grant": signedTestLevel("read-only")},
		"engine": map[string]any{"workerMaterial": map[string]any{"path": material, "actionId": action}},
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if _, err := dshNative.run(request, directory, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "DSH_PERMISSION_UNAVAILABLE") {
		t.Fatalf("stale permission proof admitted: %v", err)
	}
	if frames := readTestFile(t, echo); !strings.Contains(frames, `"method":"session/close"`) || strings.Contains(frames, `"method":"session/prompt"`) {
		t.Fatalf("unverified policy reached a prompt or leaked the session:\n%s", frames)
	}
	if _, err := os.Stat(filepath.Join(directory, "identity.json")); !os.IsNotExist(err) {
		t.Fatalf("unverified policy acknowledged a session: %v", err)
	}
}
