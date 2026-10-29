// Exercise the production DSH adapter and production Go reverse-request router.
// Native services below enforce the original parent, creation window and inbox.
import assert from 'node:assert/strict'
import { join } from 'node:path'
import { mkdirSync, readFileSync } from 'node:fs'
import { createHash } from 'node:crypto'
import { apply } from '../dsh_plugin.mjs'

const home = process.argv[2]
const registered = [], effects = [], listeners = new Map(), agentsById = new Map()
const calls = { start: 0, continuation: 0, interrupt: 0, parentChanges: 0, coldReleases: 0 }
const on = (name, fn) => {
  const list = listeners.get(name) ?? []; list.push(fn); listeners.set(name, list)
  return () => { const index = list.indexOf(fn); if (index >= 0) list.splice(index, 1) }
}
const emit = (name, ...args) => { for (const fn of [...listeners.get(name) ?? []]) fn(...args) }
const sessionFor = (id, parent) => {
  const events = []
  const session = { header: { version: 4, id, cwd: home, parentSession: parent, origin: parent ? 'subagent' : undefined, isSeeded: false }, inheritedEventCount: 0, snapshotEvents: () => events.slice() }
  session.append = (type, data) => { const event = { seq: events.length, type, data }; events.push(event); emit('session/event', session, event) }
  return session
}
const presets = {
  current(session) {
    const events = session.snapshotEvents()
    const approval = events.findLast(event => event.type === 'approval/policy')?.data.policy ?? 'ask'
    return approval === 'ask' ? 'workspace-write' : 'danger-full-access'
  },
  resolve(name) { if (name === 'custom') throw Error('permission: unknown preset custom'); return { sandbox: name === 'workspace-write' ? 'workspace-write' : 'danger-full-access', approval: name === 'workspace-write' ? 'ask' : 'never' } },
  set(session, name) {
    if (session === parent.session) calls.parentChanges++
    const bundle = this.resolve(name)
    session.append('permission/preset', { preset: name })
    session.append('sandbox/mode', { mode: bundle.sandbox })
    session.append('approval/policy', { policy: bundle.approval })
  },
}
const agents = { get: id => agentsById.get(id), isOwnedBy: (id, owner) => agentsById.get(id)?.session.header.parentSession === owner.id }
const persisted = new Map()
const scope = { get: name => services[name], on, effect: fn => effects.push(fn), logger: { warn() {} }, tools: { restrict(filter) { assert.deepEqual(filter, { allow: ['worker'] }); return () => {} } } }
const parent = { id: 'actual-parent', session: sessionFor('actual-parent'), ctx: scope }
agentsById.set(parent.id, parent)
const appendInput = (child, prompt, turn) => {
  child.session.append('turn/start', { turn })
  child.session.append('user/message', { id: 'message-' + turn, role: 'user', content: [{ type: 'text', text: prompt }] })
  child.session.append('request/header', { header: { config: { provider: 'route-provider', model: 'route-model', reasoningEffort: 'high' } } })
}
const subagents = {
  list: () => ['external', 'native-fresh', 'native-fork'],
  getProvider(name) { return { name, capabilities: { agentOptions: true }, inheritsParentContext: name === 'native-fork', ...(name === 'external' ? {} : { prepareContinuable() {} }) } },
  async startActivation(spec) {
    calls.start++
    assert.equal(spec.request.parent, parent)
    assert.equal(spec.provider, 'native-fresh')
    assert.equal(spec.delivery, 'caller')
    assert.equal(spec.request.cwd, home)
    assert.deepEqual(spec.request.agentOptions, { provider: 'route-provider', model: 'route-model', reasoningEffort: 'high' })
    assert.ok(spec.signal instanceof AbortSignal)
    assert.equal(agents.get(spec.childId), undefined)
    const child = { id: spec.childId, session: sessionFor(spec.childId, parent.id), ctx: scope }
    agentsById.set(child.id, child); persisted.set(child.id, child.session)
    child.session.append('turn/start', { turn: 0 })
    child.session.append('subagent/descriptor', { version: 3, mode: 'continuable', provider: spec.provider, label: spec.label })
    child.session.append('sandbox/mode', { mode: 'workspace-write' })
    child.session.append('approval/policy', { policy: 'never' })
    emit('agent/created', { agent: child })
    assert.equal(presets.current(child.session), 'workspace-write', 'permission inherited before the first prompt')
    child.session.append('compaction/summary', { llmStreamCall: true, usage: { inputTokens: 2, cacheReadTokens: 1, outputTokens: 1 } })
    child.session.append('agent/inbox/spliced', { target: 'next-turn', start: 0, inserted: [{ id: 'native-input', content: spec.request.prompt }] })
    child.session.append('user/message', { id: 'native-input', role: 'user', content: spec.request.prompt })
    child.session.append('request/header', { header: { config: spec.request.agentOptions } })
    return { childId: child.id, messageId: 'native-input', result: new Promise(() => {}), dispose: async () => {} }
  },
  async prompt(request, signal) {
    calls.continuation++
    assert.equal(request.parentSessionId, parent.id)
    assert.equal(request.mode, 'continuable'); assert.equal(request.delivery, 'queue')
    assert.ok(signal instanceof AbortSignal)
    const session = persisted.get(request.childSessionId)
    let child = agents.get(request.childSessionId)
    if (!child) { child = { id: request.childSessionId, session, ctx: scope }; agentsById.set(child.id, child); emit('agent/created', { agent: child }) }
    appendInput(child, request.content[0].text, 1)
    return { messageId: 'message-1' }
  },
  interrupt(id, authority) {
    calls.interrupt++; assert.equal(authority.agent, parent); assert.equal(authority.kind, 'ancestor')
    const child = agents.get(id)
    child.session.append('turn/end', { turn: 1, reason: { kind: 'interrupted' } })
  },
}
const services = { subagents, agents, permissionPresets: presets, sessionPersistence: { stat: async id => persisted.get(id)?.header }, sessionQuery: { async observeSession(id) { const session = persisted.get(id); return { header: session.header, inheritedEventCount: 0, events: session.snapshotEvents(), [Symbol.dispose]() { calls.coldReleases++ } } } } }
const ctx = { logger: { warn() {} }, on, effect: fn => effects.push(fn), get: scope.get, tools: { register: tool => { registered.push(tool); return () => {} } }, inject(_names, fn) { return fn(this) } }
apply(ctx, { provider: 'deepseek-harness' })
for (let i = 0; registered.length === 0 && i < 400; i++) await new Promise(resolve => setTimeout(resolve, 5))
assert.equal(registered.length, 1)
const drive = registered[0]
const invoke = async request => {
  const value = await drive.execute(request, { agent: parent, signal: new AbortController().signal })
  if (value.isError) throw Error(value.content[0].text)
  return JSON.parse(value.content[0].text)
}
const requestFor = (session, directoryName, prompt) => {
  const directory = join(home, directoryName); mkdirSync(directory, { recursive: true })
  return { operation: 'start', directory, prompt, workspace: home, label: 'Original action', model: '["route-provider","route-model"]', reasoningEffort: 'high', reference: { provider: 'deepseek-harness', session, parent: parent.id, transcript: join(directory, 'native-session.jsonl'), usageTranscript: join(directory, 'native-events.jsonl'), inputDigest: 'sha256:' + createHash('sha256').update(prompt).digest('hex') } }
}
const first = requestFor('original-child', 'first', 'original material claim')
try {
  const started = await invoke(first)
  assert.equal(started.accepted, true); assert.equal(started.turn, 0)
  await invoke(first); assert.equal(calls.start, 1, 'duplicate keeps original native input')
  await assert.rejects(invoke({ ...first, reference: { ...first.reference, parent: 'foreign-parent' } }), /original parent/)
  const parallel = requestFor('parallel-child', 'parallel', 'parallel material claim')
  await invoke(parallel); assert.equal(calls.start, 2)
  const child = agents.get(first.reference.session)
  child.session.append('assistant/message', { turn: 0, step: 0, usage: { inputTokens: 7, cacheReadTokens: 3, outputTokens: 2 } })
  child.session.append('turn/end', { turn: 0, reason: { kind: 'completed' } })
  const frozen = readFileSync(first.reference.transcript, 'utf8')
  assert.match(readFileSync(first.reference.usageTranscript, 'utf8'), /compaction\/summary/, 'native compaction before input commit remains metered for its original turn')
  agentsById.delete(child.id)
  const observed = await invoke({ ...first, operation: 'observe' })
  assert.equal(observed.terminal, true); assert.equal(calls.coldReleases, 1)
  const continuation = requestFor(child.id, 'continuation', 'follow original accepted result')
  await invoke({ ...continuation, operation: 'continue' }); assert.equal(calls.continuation, 1)
  await invoke({ ...continuation, operation: 'continue' }); assert.equal(calls.continuation, 1)
  assert.equal(readFileSync(first.reference.transcript, 'utf8'), frozen, 'later native turn preserves original completed evidence')
  await invoke({ ...continuation, operation: 'interrupt' }); assert.equal(calls.interrupt, 1)
  assert.equal(calls.parentChanges, 0, 'native child setup never changes parent permission')
  assert.equal(calls.start, 2, 'cold continuation never creates a root session')
  const queued = requestFor('queued-child', 'queued', 'original queued input')
  const pending = sessionFor('queued-child', parent.id)
  pending.append('subagent/descriptor', { version: 3, mode: 'continuable' })
  pending.append('agent/inbox/spliced', { target: 'next-turn', start: 0, inserted: [{ id: 'preserved-native-message', content: [{ type: 'text', text: queued.prompt }] }] })
  persisted.set('queued-child', pending)
  await assert.rejects(invoke({ ...queued, operation: 'continue' }), /HOST_CHILD_RESUME_UNAVAILABLE/)
  assert.equal(calls.start, 2); assert.equal(calls.continuation, 1, 'parked input is never duplicated to wake the runtime')
  assert.equal(pending.snapshotEvents().at(-1).data.inserted[0].id, 'preserved-native-message')
  console.log('PASS original parent/model/policy, duplicate, parallel, cold observe, continuation, terminal evidence and interruption')
} finally { for (const effect of effects) { const cleanup = effect(); if (typeof cleanup === 'function') cleanup() } }
