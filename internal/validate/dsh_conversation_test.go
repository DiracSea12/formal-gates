package validate

import (
	"os/exec"
	"testing"
)

func TestDSHNativeControlRequiresOriginalCandidate(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	script := `
import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'

const {nativeControls} = await import(pathToFileURL('dsh_plugin.mjs').href)
const scope = {
  get(key) {
    return key === 'tools'
      ? { executable() {} }
      : { async import() { return { ToolExecutionPipeline: class {
          prepare() { throw new Error('unexpected native operation') }
        } } } }
  },
}
const exec = {
  agent: {
    ctx: scope,
    get session() { throw new Error('control read the conversation store') },
  },
  callId: 'original',
  rootCallId: 'root',
  token: Symbol(),
}
;(async () => {
  const observe = await nativeControls(exec)
  await assert.rejects(
    observe({ operation: 'conversation' }, new AbortController().signal),
    /Invalid original control operation/,
  )
})().catch(error => {
  console.error(error)
  process.exitCode = 1
})
`
	if output, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
}
