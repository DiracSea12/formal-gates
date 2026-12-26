package harness

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/jsondoc"
)

func TestWorkBuddyFailedExecutionReleasesInvocationWorkspace(t *testing.T) {
	const auth = "Authentication required. Please use /login command to sign in to your account"
	for _, failure := range []struct {
		name, errorText string
	}{
		{"launch", "cannot start"},
		{"initialize", "initialize: native initialization rejected"},
		{"authentication", "WORKBUDDY_AUTH: " + auth},
	} {
		t.Run(failure.name, func(t *testing.T) {
			root, directory, workspace := t.TempDir(), t.TempDir(), t.TempDir()
			t.Setenv("TMP", root)
			t.Setenv("TEMP", root)
			t.Setenv("TMPDIR", root)
			base := filepath.Join(root, "formal-gates-workbuddy")
			sibling := filepath.Join(base, "other-invocation")
			if err := os.MkdirAll(sibling, 0700); err != nil {
				t.Fatal(err)
			}
			finished := filepath.Join(directory, "peer-exited")
			launch := map[string]any{"executable": filepath.Join(root, "missing-codebuddy.exe")}
			if failure.name != "launch" {
				node, err := exec.LookPath("node")
				if err != nil {
					t.Skip("Node is unavailable")
				}
				script := filepath.Join(root, "workbuddy-peer.cjs")
				peer := `const fs = require('node:fs');
const assert = require('node:assert/strict');
if(process.argv.includes('--help')){console.log('--session-id stream-json --mcp-config --tools --permission-mode');process.exit(0);}
const cwd = process.cwd();
const args = process.argv.slice(2);
const identity = args[args.indexOf('--session-id') + 1];
assert.equal(args[args.indexOf('--permission-mode') + 1], 'plan');
assert.equal(require('node:path').basename(cwd), identity);
const rejectInit = ` + strconv.FormatBool(failure.name == "initialize") + `;
const output = frame => process.stdout.write(JSON.stringify(frame) + '\n');
let inputs = 0;
require('node:readline').createInterface({ input: process.stdin })
  .on('line', line => {
    const frame = JSON.parse(line);
    if (++inputs === 1) {
      assert.equal(frame.type, 'control_request');
      assert.deepEqual(frame.request, { subtype: 'initialize', capabilities: { askUserQuestion: true, elicitation: { form: true } } });
      assert.ok(frame.request_id);
      output({ type: 'control_response', response: rejectInit
        ? { subtype: 'error', request_id: frame.request_id, error: 'native initialization rejected' }
        : { subtype: 'success', request_id: frame.request_id, response: { currentModelId: 'example-model' } } });
      return;
    }
    assert.equal(rejectInit, false);
    assert.equal(inputs, 2);
    assert.equal(frame.type, 'user');
    assert.equal(frame.session_id, identity);
    assert.deepEqual(frame.message, { role: 'user', content: 'original prompt' });
    output({ type: 'system', subtype: 'init', session_id: identity, cwd, model: 'example-model', permissionMode: 'plan' });
    output({ type: 'assistant', session_id: identity, parent_tool_use_id: null,
      message: { content: [{ type: 'text', text: ` + strconv.Quote(auth) + ` }], usage: { input_tokens: 0, output_tokens: 0 } } });
  })
  .on('close', () => {
    assert.equal(inputs, rejectInit ? 1 : 2);
    fs.statSync(cwd);
    fs.writeFileSync(` + strconv.Quote(finished) + `, identity);
  });`
				if err := os.WriteFile(script, []byte(peer), 0600); err != nil {
					t.Fatal(err)
				}
				launch = map[string]any{"executable": node, "script": script}
			}
			request := map[string]any{
				"workspace": workspace, "read_only": true, "prompt": "original prompt", "model": "example-model",
				"options": map[string]any{"permission_mode": "plan"}, "binding": map[string]any{"launch": launch},
			}
			if result, err := workbuddyNative.run(request, directory, ExecutionServices{}); result != nil || err == nil || !strings.Contains(err.Error(), failure.errorText) {
				t.Fatalf("wanted the original %s failure, got %v, %v", failure.name, result, err)
			} else if failure.name == "authentication" {
				var blocked *blockedError
				if !errors.As(err, &blocked) || blocked.Error() != failure.errorText {
					t.Fatalf("native auth failure lost its type or message: %T %v", err, err)
				}
			}
			source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
			if err != nil {
				t.Fatal(err)
			}
			cwd := jsondoc.Text(jsondoc.Get(source, "nativeWorkspace"))
			if filepath.Dir(cwd) != base || jsondoc.Get(source, "workspace") != workspace {
				t.Fatalf("native source lost the invocation binding: %v", source)
			}
			if failure.name != "launch" {
				if id, err := os.ReadFile(finished); err != nil || string(id) != filepath.Base(cwd) {
					t.Errorf("native process failed to read its cwd before exiting: %q, %v", id, err)
				}
			}
			if failure.name == "authentication" && jsondoc.Get(source, "sessionId") != filepath.Base(cwd) {
				t.Errorf("native failure changed the original session identity: %v", source)
			}
			if _, err := os.Stat(cwd); !os.IsNotExist(err) {
				t.Errorf("failed execution retained native workspace: %v", err)
			}
			if _, err := os.Stat(sibling); err != nil {
				t.Errorf("failed execution changed another invocation workspace: %v", err)
			}
			if _, err := os.Stat(filepath.Join(directory, "source.json")); !os.IsNotExist(err) {
				t.Errorf("failed execution published a successful source: %v", err)
			}
		})
	}
}
