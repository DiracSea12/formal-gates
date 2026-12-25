package validate

import (
	"os/exec"
	"testing"
)

func TestDSHControlConnectionRetiresBeforeRejectingRequests(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	script := `
import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { register } from 'node:module'
import { pathToFileURL } from 'node:url'

// The plugin's own process and line-reader imports resolve to this fixture's peer.
const fakes = {
  'node:child_process': 'export const spawn = (...args) => globalThis.controlPeer.spawn(...args)',
  'node:readline': 'export const createInterface = (...args) => globalThis.controlPeer.createInterface(...args)',
}
register('data:text/javascript,' + encodeURIComponent(` + "`" + `
const fakes = ${JSON.stringify(fakes)}
export async function resolve(specifier, context, next) {
  if (fakes[specifier] && context.parentURL?.endsWith('/dsh_plugin.mjs')) {
    return {url: 'data:text/javascript,' + encodeURIComponent(fakes[specifier]), shortCircuit: true}
  }
  return next(specifier, context)
}` + "`" + `))
const {controlClient} = await import(pathToFileURL('dsh_plugin.mjs').href)

function peer() {
  const sent = []
  const retired = {child: 0, reader: 0}
  const child = new EventEmitter()
  child.stdin = Object.assign(new EventEmitter(), {write(body) { sent.push(JSON.parse(body)) }})
  child.stderr = new EventEmitter()
  child.stdout = new EventEmitter()
  child.kill = () => retired.child++
  const lines = Object.assign(new EventEmitter(), {close() { retired.reader++ }})
  globalThis.controlPeer = {spawn: () => child, createInterface: () => lines}
  const client = controlClient('original binary')
  return {child, client, sent, retired, lines}
}

const {child, client, sent, retired} = peer()
const original = client.request('tools/call', {name: 'drive', arguments: {operation: 'observe'}})
assert.deepEqual(sent.map(request => request.params.arguments.operation), ['observe'])
const brokenPipe = Object.assign(new Error('original pipe closed'), {code: 'EPIPE'})
child.stdin.emit('error', brokenPipe)
await assert.rejects(original, error => error === brokenPipe)
assert.equal(client.isClosed(), true, 'the failed peer must be retired before the caller reconnects')
const stale = () => client.request('tools/call', {name: 'drive', arguments: {operation: 'observe'}})
await assert.rejects(stale(), error => error === brokenPipe)
child.emit('close')
client.close()
await assert.rejects(stale(), error => error === brokenPipe)
assert.equal(sent.length, 1, 'stale requests must never be sent')
assert.deepEqual(retired, {child: 1, reader: 1})

const closed = peer()
closed.child.emit('close')
await assert.rejects(closed.client.request('tools/list', {}), /formal-gates control service closed/)
assert.equal(closed.sent.length, 0)

const brokenFrame = peer()
brokenFrame.lines.emit('line', '{')
await assert.rejects(brokenFrame.client.request('tools/list', {}), SyntaxError)
assert.deepEqual(brokenFrame.retired, {child: 1, reader: 1})
`
	if output, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
}
