// Recover the original native creation when its acknowledgement was not admitted.
import assert from 'node:assert/strict'
import { readFileSync, writeFileSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { pathToFileURL } from 'node:url'
import { nativeChildFixtureLoader } from './dsh_plugin_fixture.mjs'

const [pluginPath, input, output] = process.argv.slice(2)
const { nativeChildren } = await import(pathToFileURL(resolve(pluginPath)).href)
const operation = JSON.parse(readFileSync(input, 'utf8'))
const listeners = new Map(), residents = new Map(), calls = []
const parent = { id: operation.parent, session: { header: { id: operation.parent } } }
const header = { version: 4, id: operation.locator, cwd: operation.workspace, parentSession: parent.id, origin: 'subagent', isSeeded: false }
const events = []
const session = { header, inheritedEventCount: 0, get seq() { return events.length }, snapshotEvents: () => [...events],
  get approvalOverride() { return events.findLast(event => event.type === 'approval/policy')?.data.policy },
  append(type, data) { events.push({seq: events.length, type, data}) },
}
const worker = {name: 'worker'}
const executor = {describe: definitions => ({schemas: definitions})}
const toolSet = {view: () => new Map([[worker.name, worker]])}
const tools = {
  get: name => name === worker.name ? worker : undefined,
  executable: (name, _agent, admission) => admission?.view().get(name),
  definitions: (_agent, admission) => [...admission.view().values()],
  selectExecutor: () => executor,
  restrict() {},
  guard() {},
}
const scope = { get: name => services[name], effect() {}, tools, logger: { warn() {} } }
parent.ctx = scope
residents.set(parent.id, parent)
let starts = 0, held = true, unavailable = false
const emit = (name, event) => { for (const handler of listeners.get(name) ?? []) handler(event) }
const owner = {
  on(name, handler) {
    const handlers = listeners.get(name) ?? []
    handlers.push(handler)
    listeners.set(name, handlers)
    return () => handlers.splice(handlers.indexOf(handler), 1)
  },
  effect() {},
}
const services = {
  tools,
  loader: nativeChildFixtureLoader(scope),
  approval: {config: {policy: 'ask'}, overrideOf: value => value.approvalOverride},
  agents: { get: id => residents.get(id) },
  permissionPresets: { current: () => 'workspace-write', resolve: () => ({ sandbox: 'workspace-write', approval: 'ask' }), set() {} },
  subagents: {
    getProvider: name => { assert.equal(name, 'spawn'); return { name, capabilities: { agentOptions: true }, inheritsParentContext: false, prepareContinuable() {} } },
    async startActivation(spec) {
      starts++
      assert.equal(spec.childId, operation.locator)
      assert.equal(spec.request.parent, parent)
      assert.equal(spec.parent, parent)
      assert.equal(spec.prompt, spec.request.prompt)
      assert.equal(spec.request.cwd, operation.workspace)
      assert.deepEqual(spec.request.prompt, [{ type: 'text', text: operation.request.prompt }])
      const child = { id: spec.childId, session, ctx: scope, status: 'running' }
      residents.set(child.id, child)
      child.session.append('approval/policy', {policy: 'never', source: 'delegation'})
      emit('agent/created', { agent: child })
      assert.equal(child.session.approvalOverride, 'ask')
      emit('subagent/start', { id: child.id, runId: 'original-native-activation', local: true, provider: spec.provider })
      return { childId: child.id, messageId: 'original-native-message', result: new Promise(() => {}), dispose() {} }
    },
  },
  sessionQuery: {
    async observeSession(id, options) {
      assert.equal(id, operation.locator)
      assert.deepEqual(options, { projectionMode: 'none' })
      calls.push({ method: 'observeSession', id })
      if (unavailable) throw Error('original session storage unavailable')
      return { header, [Symbol.dispose]() {} }
    },
  },
  sessionPersistence: {
    async open(id, access) {
      assert.equal(id, operation.locator)
      assert.equal(access, 'write')
      calls.push({ method: 'open', id, access })
      if (held) throw Error('SessionAlreadyOwnedError: ' + id)
      held = true
      return { id, access, header, async close() { held = false; calls.push({ method: 'close', id }) } }
    },
  },
}
const signal = new AbortController().signal
const original = nativeChildren({ agent: parent }, owner)
const started = await original(operation, signal, {agent: parent, signal, toolSet})
assert.equal(started.kind, 'started')
const activationPath = join(operation.directory, 'native-activation.json')
const before = readFileSync(activationPath)
const transcriptBefore = readFileSync(started.reference.payload.transcript)
assert.equal(JSON.parse(before).start.runId, started.reference.payload.runId)
assert.equal(operation.reference?.provider ?? '', '', 'creation acknowledgement must remain unadmitted')
residents.delete(operation.locator)
const recovered = nativeChildren({ agent: parent }, owner)
const observe = { ...operation, operation: 'observe' }
const blocked = await recovered(observe, signal)
assert.equal(blocked.kind, 'unobservable')
assert.deepEqual(blocked.reference, started.reference)
assert.match(blocked.reason, /SessionAlreadyOwnedError/)
assert.equal((await nativeChildren({ agent: parent }, owner)(observe, signal)).kind, 'unobservable')
unavailable = true
const unknown = await recovered(observe, signal)
assert.equal(unknown.kind, 'unobservable')
assert.match(unknown.reason, /original session storage unavailable/)
unavailable = false
held = false
const concurrent = await Promise.all([recovered(observe, signal), nativeChildren({ agent: parent }, owner)(observe, signal)])
assert(concurrent.every(fact => fact.kind === 'ended' || fact.kind === 'unobservable'))
const ended = concurrent.find(fact => fact.kind === 'ended')
assert(ended, 'released original writer must prove interrupted termination')
assert.equal(ended.cause, 'interrupted')
assert.deepEqual(ended.reference, started.reference)
assert.deepEqual(await recovered(observe, signal), ended)
assert.deepEqual(await nativeChildren({ agent: parent }, owner)(observe, signal), ended)
assert.deepEqual(await recovered({ ...observe, reference: started.reference }, signal), ended)
assert.equal((await nativeChildren({ agent: parent }, owner)({ ...observe, operation: 'start' }, signal)).cause, 'interrupted')
assert.equal((await nativeChildren({ agent: parent }, owner)({ ...observe, operation: 'stop' }, signal)).cause, 'interrupted')
const conflicting = { provider: operation.provider, payload: { ...started.reference.payload, runId: 'another-native-activation' } }
const rejected = nativeChildren({ agent: parent }, owner)
await assert.rejects(rejected({ ...observe, reference: conflicting }, signal), /original activation evidence differs/)
assert.deepEqual(await rejected(observe, signal), ended, 'a rejected handle must not replace the original registration')
await assert.rejects(recovered({ ...observe, reference: conflicting }, signal), /original activation evidence differs/)
assert.equal(starts, 1, 'recovery must not create another native activation')
assert.equal(held, false)
assert.deepEqual(readFileSync(activationPath), before, 'recovery must preserve the original activation evidence')
assert.deepEqual(readFileSync(started.reference.payload.transcript), transcriptBefore, 'recovery must not invent a completed native turn')
writeFileSync(output, JSON.stringify({ started, blocked, unknown, ended, concurrent, starts, calls }, null, 2) + '\n')
console.log('PASS original creation, lost acknowledgement, writer contention/release, unavailable storage, restart, concurrent observation and exact activation conflict')
