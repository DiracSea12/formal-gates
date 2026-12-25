// Registered children forward semantic arguments unchanged without copied bindings.
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'
import {recordEvidence} from './claude_worker_evidence_fixture.mjs'

const source = readFileSync(new URL('../claude_worker.js', import.meta.url), 'utf8')
const driver = await import('data:text/javascript;base64,' + Buffer.from(source + '\nexport {remember, report};').toString('base64'))
function registeredHooks(register) {
  const hooks = []
  register((event, filter, handler) => {
    const matcher = handler ? filter : undefined
    assert(matcher || !hooks.some(entry => entry.event === event && !entry.filter), 'a native event permits only one unfiltered hook')
    hooks.push({event, filter: matcher, handler: handler ?? filter})
  })
  return (name, $, event, next) => {
    const matching = hooks.filter(entry => entry.event === name &&
      Object.entries(entry.filter ?? {}).every(([key, pattern]) => typeof event[key] === 'string' && pattern.test(event[key])))
    const invoke = (index, input) => index === matching.length ? next(input) : matching[index].handler($, input,
      Object.assign(forwarded => invoke(index + 1, forwarded), {origin: {plugin: 'engine'}}))
    return invoke(0, event)
  }
}
const dispatch = registeredHooks(driver.register)
const managed = ($, event, next) => dispatch('tool.call', $, event, next)
let requestNumber = 0
// Claude ToolCallInput keeps reserved event fields outside the tool arguments.
function nativeRequest(event) {
  const {tool, tool_use_id, agentId, consent, requestMeta, $shadowed, ...arguments_} = event
  assert.equal(tool, 'mcp__plugin_formal-gates_formal-gates__worker')
  assert.equal(typeof tool_use_id, 'string')
  return JSON.parse(JSON.stringify({jsonrpc: '2.0', id: ++requestNumber, method: 'tools/call',
    params: {name: 'worker', arguments: {...arguments_, ...$shadowed}, _meta: {'claudecode/toolUseId': tool_use_id}}}))
}
const operations = new Map()
const files = new Map()
const $ = {state: {get: async ref => (assert.deepEqual(ref, {plugin: 'engine', key: 'mode'}), {value: 'bypassPermissions', version: 1})},
  session: {id: async () => 'parent'}, prompt: {submit: async () => ({})}, fs: {exists: async path => files.has(path), read: async path => files.get(path)},
  agent: {register: async spec => ({agent: 'formal-gates:' + spec.name})},
  mcp: {connect: async () => ({server: 'original-server'}), call: async (server, name, args) => {
    assert.equal(server, 'original-server')
    assert.equal(name, 'worker')
    if (args.operation === 'record') {
      const result = recordEvidence(files, args, operations.get(args.execution.executionId))
      const path = '/reply/record-' + requestNumber++
      files.set(path, JSON.stringify({result}))
      return {text: JSON.stringify({payloads: [path]})}
    }
    assert.equal(args.operation, 'observe')
    const operation = operations.get(args.execution.executionId)
    assert(operation)
    assert.deepEqual(args.execution, operation.execution)
    assert.equal(args.observation.reference.payload.session, operation.reference.payload.session)
    const path = '/reply/' + operation.execution.executionId
    files.set(path, JSON.stringify({result: {binding: {reference: operation.reference, running: true},
      acceptance: {kind: 'EXECUTION_OBSERVATION', status: 'ACCEPTED', actionId: operation.material.actionId}}}))
    return {content: [{type: 'text', text: JSON.stringify({payloads: [path]})}]}
  }}}

const children = ['first-child', 'sibling-child']
for (const child of children) {
  const operation = {execution: {runId: 'run-' + child, task: {node: 'work', step: 'review'}, generation: 1,
    attemptId: 'attempt-' + child, executionId: 'execution-' + child}, operation: 'observe', provider: 'claude-code',
    parent: 'parent', locator: 'locator-' + child, directory: '/job/' + child, workspace: '/workspace/' + child,
    material: {actionId: 'action-' + child}, choice: {}, request: {engine: {root: '/project/' + child}},
    reference: {provider: 'claude-code', payload: {provider: 'claude-code', session: child, parent: 'parent', agentType: 'formal-gates:locator-' + child}}}
  operations.set(operation.execution.executionId, operation)
  await driver.remember($, operation)
  await driver.report($, operation, {kind: 'running', reference: operation.reference})
}
await Promise.all(children.map(async child => {
  const operation = operations.get('execution-' + child)
  for (const action of ['input', 'workspace', 'submit']) {
    for (let repeat = 0; repeat < 2; repeat++) {
      const original = {tool: 'mcp__plugin_formal-gates_formal-gates__worker', agentId: child, operation: action,
        tool_use_id: action + ':' + child + ':' + repeat, arguments: {originalSemanticInput: action + ':' + child + ':' + repeat}}
      let called = false
      await managed($, original, async forwarded => {
        called = true
        const request = nativeRequest(forwarded)
        assert.equal(request.method, 'tools/call')
        assert.deepEqual(request.params, {name: 'worker', arguments: {operation: action, arguments: original.arguments, source: {session: 'parent', agent: child}},
          _meta: {'claudecode/toolUseId': original.tool_use_id}})
        return {result: {}}
      })
      assert(called)
      const conflicting = {...original, execution: {...operation.execution, executionId: 'different-execution'}}
      await managed($, conflicting, async forwarded => {
        assert.deepEqual(nativeRequest(forwarded).params.arguments.execution, conflicting.execution)
        return {result: {}}
      })
    }
  }
}))
const unregistered = {tool: 'mcp__plugin_formal-gates_formal-gates__worker', tool_use_id: 'unregistered-call', agentId: 'unregistered-child', operation: 'workspace', arguments: {action: 'context'}}
const rejection = {deny: 'Original caller has no registered execution'}
assert.equal(await managed($, unregistered, async forwarded => {
  assert.deepEqual(nativeRequest(forwarded).params.arguments.source, {session: 'parent', agent: unregistered.agentId})
  return rejection
}), rejection)

if (process.argv[2]) {
  const input = JSON.parse(readFileSync(process.argv[2], 'utf8'))
  const reloaded = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64') + '#persisted-qualification')
  const invoke = registeredHooks(reloaded.register)
  const original = input.operation, native = original.reference.payload
  const storage = new Map([[original.directory + '/native-events.jsonl', input.events]])
  let beganObservation, finishObservation, responseNumber = 0, registrations = 0
  const observing = new Promise(resolve => { beganObservation = resolve })
  const observationReply = new Promise(resolve => { finishObservation = resolve })
  const publish = result => {
    const path = '/original-response-' + responseNumber++
    storage.set(path, JSON.stringify({result}))
    return {text: JSON.stringify({payloads: [path]})}
  }
  const runtime = {
    env: {get: async () => undefined},
    state: {get: async ref => (assert.deepEqual(ref, {plugin: 'engine', key: 'mode'}), {value: 'bypassPermissions', version: 1})},
    session: {id: async () => original.parent, append: async () => assert.fail('normal pending must not produce error feedback')},
    prompt: {submit: async () => ({})},
    fs: {exists: async path => storage.has(path), read: async path => {
      assert(storage.has(path), 'missing original file ' + path)
      return storage.get(path)
    }, write: async (path, text) => storage.set(path, text)},
    agent: {register: async spec => {
      registrations++
      assert.equal(spec.name, original.locator)
      return {agent: 'formal-gates:' + spec.name}
    }, list: async () => [{id: native.session, type: native.agentType, spawnedBy: 'formal-gates', status: 'running'}],
    spawn: async () => assert.fail('a reloaded registered child must not be spawned again')},
    mcp: {connect: async () => ({server: 'actual-server'}), call: async (server, name, args) => {
      assert.equal(server, 'actual-server')
      assert.equal(name, 'worker')
      assert.deepEqual(args.source, {session: original.parent, permissionMode: 'bypassPermissions'})
      if (args.operation === 'operations') return publish({operations: [original]})
      if (args.operation === 'record') return publish(recordEvidence(storage, args, original))
      assert.equal(args.operation, 'observe')
      assert.deepEqual(args.execution, original.execution)
      assert.equal(args.observation.kind, 'running')
      beganObservation()
      await observationReply
      return publish({operations: []})
    }},
  }
  const activation = invoke('session.start', runtime, {cwd: input.root}, async event => ({cwd: event.cwd}))
  await observing
  assert.equal(registrations, 1)
  try {
    for (const check of input.requests) {
      const event = {...check.arguments, tool: 'mcp__plugin_formal-gates_formal-gates__worker', tool_use_id: check.id, agentId: check.agent}
      const result = await invoke('tool.call', runtime, event, async forwarded => {
        const request = nativeRequest(forwarded)
        assert.deepEqual(request.params.arguments, {...check.arguments, source: {session: original.parent, agent: check.agent}})
        assert.deepEqual(request.params._meta, {'claudecode/toolUseId': check.id})
        return (await fetch(input.url, {method: 'POST', body: JSON.stringify(request)})).json()
      })
      if (check.error) {
        assert(result.deny, check.id + ' must be rejected by the common worker admission')
        if (check.contains) assert(result.deny.includes(check.contains), result.deny)
      } else {
        assert.equal(result.deny, undefined)
        assert(Array.isArray(result.result.lines), check.id + ' must return the child its own context')
      }
    }
  } finally {
    finishObservation()
    await activation
  }
  console.log('Persisted qualification admitted the original tool while reload observation remained pending; original caller and raw-tool negatives stayed rejected')
}
console.log('Registered Claude children preserve original semantic arguments and native scope without copied execution bindings')
