// Recover a materialized local child through the original persistence writer contract.
import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { join, resolve } from 'node:path'
import { mkdirSync, readFileSync, unlinkSync, writeFileSync } from 'node:fs'

const [pluginPath, home, operationPath] = process.argv.slice(2)
const { nativeChildren } = await import(pathToFileURL(resolve(pluginPath)).href)
const original = operationPath ? JSON.parse(readFileSync(operationPath, 'utf8')) : undefined
const parent = { id: original?.parent ?? 'recovery-parent' }
const records = new Map(), residents = new Map([[parent.id, parent]]), calls = []
const services = {
  agents: { get: id => residents.get(id) },
  subagents: { startActivation() { throw Error('observation must not start an activation') }, getProvider() { throw Error('observation must not select a provider') } },
  permissionPresets: { current() { throw Error('observation must not select permissions') } },
  sessionQuery: {
    async observeSession(id, options) {
      assert.deepEqual(options, { projectionMode: 'none' })
      const record = records.get(id)
      assert(record, 'query must use the original child identity')
      calls.push({ method: 'observeSession', id })
      return { header: record.header, events: [{ type: 'turn/end', data: { reason: { kind: 'interrupted' } } }],
        [Symbol.dispose]() { calls.push({ method: 'observation.dispose', id }) } }
    },
  },
  sessionPersistence: {
    async open(id, access) {
      const record = records.get(id)
      assert(record, 'open must use the original child identity')
      assert.equal(access, 'write')
      calls.push({ method: 'open', id, access })
      if (record.held) throw Error('SessionAlreadyOwnedError: ' + id)
      if (record.openFailure) throw Error(record.openFailure)
      record.held = true
      return { id, access, header: record.writerHeader ?? record.header,
        async close() {
          calls.push({ method: 'close', id })
          record.held = false
          if (record.closeFailure) throw Error(record.closeFailure)
        } }
    },
  },
}
parent.ctx = { get: name => services[name], effect() {} }
const owner = { on() {}, effect() {} }
const control = nativeChildren({ agent: parent }, owner)
assert(control)
const signal = new AbortController().signal
const create = (label, supplied) => {
  const operation = supplied ?? { execution: { runId: 'original-run', task: 'work/agent', generation: 1, attemptId: label, executionId: label },
    requestDigest: 'original-request-' + label, provider: 'deepseek-harness', parent: parent.id, locator: 'child-' + label,
    directory: join(home, label), workspace: home }
  operation.operation = 'observe'
  mkdirSync(operation.directory, { recursive: true })
  const start = { id: operation.locator, runId: 'activation-' + label, local: true, provider: 'spawn' }
  const reference = { provider: 'deepseek-harness', session: operation.locator, parent: parent.id, runId: start.runId,
    transcript: join(operation.directory, 'native-session.jsonl'), usageTranscript: join(operation.directory, 'native-events.jsonl') }
  operation.reference = { provider: 'deepseek-harness', payload: reference }
  const header = { version: 4, id: operation.locator, cwd: operation.workspace, parentSession: parent.id, origin: 'subagent', isSeeded: false }
  const record = { operation, start, header }
  records.set(operation.locator, record)
  writeFileSync(join(operation.directory, 'native-activation.json'), JSON.stringify({ start }) + '\n')
  const transcript = JSON.stringify({ header, inheritedEventCount: 0 }) + '\n' + JSON.stringify({ sessionId: header.id, event: { seq: 0, type: 'turn/start', data: { turn: 1 } } }) + '\n'
  writeFileSync(reference.transcript, transcript)
  return record
}
const probeCount = id => calls.filter(call => call.method === 'open' && call.id === id).length
const record = create('original', original)
const startPath = join(record.operation.directory, 'native-activation.json')
const before = readFileSync(startPath)
const transcriptBefore = readFileSync(record.operation.reference.payload.transcript)
record.held = true
const blocked = await control(record.operation, signal)
assert.equal(blocked.kind, 'unobservable')
assert(!blocked.cause, 'a synthesized read-side interruption is not a terminal')
record.held = false
const concurrent = await Promise.all([control(record.operation, signal), control(record.operation, signal)])
assert(concurrent.every(value => ['ended', 'unobservable'].includes(value.kind)))
assert.equal(record.held, false)
const ended = concurrent.find(value => value.kind === 'ended') ?? concurrent[0]
assert.equal(ended.kind, 'ended', 'released original writer must allow recovery')
assert.equal(ended.cause, 'interrupted')
const native = JSON.parse(readFileSync(ended.source, 'utf8')).native
assert.equal(native.id, record.operation.locator)
assert.equal(native.runId, record.start.runId)
assert.equal(native.writer.id, record.header.id)
assert.equal(native.writer.header.parentSession, parent.id)
assert.equal(native.writer.access, 'write')
assert.equal(native.writer.closed, true)
assert.equal(native.stopReason, undefined)
assert.equal(native.result, undefined)
assert.deepEqual(readFileSync(startPath), before, 'writer proof must not rewrite the original activation')
assert.deepEqual(readFileSync(record.operation.reference.payload.transcript), transcriptBefore, 'writer proof must not synthesize native turn completion')
const repeated = await control(record.operation, signal)
assert.deepEqual(repeated, ended)
const restarted = nativeChildren({ agent: parent }, owner)
assert.deepEqual(await restarted(record.operation, signal), ended, 'recreated controller must use the same facts')
record.held = true
assert.equal((await restarted(record.operation, signal)).kind, 'unobservable', 'a later writer must retain its ownership')
assert.equal(record.held, true)
record.held = false

for (const [label, change] of [
  ['remote', r => { r.start.local = false }],
  ['missing-provider', r => { r.start.provider = '' }],
  ['missing-start', r => { r.start = undefined }],
  ['foreign-parent', r => { r.header = { ...r.header, parentSession: 'another-parent' } }],
  ['foreign-child', r => { r.header = { ...r.header, id: 'another-child' } }],
  ['foreign-writer', r => { r.writerHeader = { ...r.header, parentSession: 'another-parent' } }],
  ['failed-close', r => { r.closeFailure = 'original writer close failed' }],
  ['failed-open', r => { r.openFailure = 'original storage open failed' }],
]) {
  const item = create(label)
  change(item)
  if (item.start) writeFileSync(join(item.operation.directory, 'native-activation.json'), JSON.stringify({ start: item.start }) + '\n')
  else unlinkSync(join(item.operation.directory, 'native-activation.json'))
  const result = await control(item.operation, signal)
  assert.equal(result.kind, 'unobservable', label)
  assert.equal(result.cause, undefined, label)
  if (item.closeFailure || item.openFailure) assert(result.reason.includes(item.closeFailure ?? item.openFailure))
  if (['remote', 'missing-provider', 'missing-start', 'foreign-parent', 'foreign-child'].includes(label)) assert.equal(probeCount(item.operation.locator), 0)
  if (label === 'foreign-writer' || label === 'failed-close') assert.equal(item.held, false)
  if (label === 'missing-start') {
    writeFileSync(join(item.operation.directory, 'native-activation.json'), JSON.stringify({ start: { id: item.operation.locator, runId: item.operation.reference.payload.runId, local: true, provider: 'spawn' } }) + '\n')
    assert.equal((await control(item.operation, signal)).cause, 'interrupted', 'a repeated observation must reread the original direct registration')
  }
}
for (const label of ['changed-run', 'changed-child']) {
  const item = create(label)
  if (label === 'changed-run') item.start.runId = 'another-activation'
  else item.start.id = 'another-child'
  writeFileSync(join(item.operation.directory, 'native-activation.json'), JSON.stringify({ start: item.start }) + '\n')
  await assert.rejects(control(item.operation, signal), /original activation evidence differs/)
  assert.equal(probeCount(item.operation.locator), 0)
}
const live = create('resident')
residents.set(live.header.id, { id: live.header.id })
assert.equal((await control(live.operation, signal)).kind, 'unobservable')
assert.equal(probeCount(live.header.id), 0, 'a resident successor must not be probed or disposed')
for (const [label, terminal] of [
  ['native-end', r => ({ end: { ...r.start, stopReason: 'completed' } })],
  ['native-result', r => ({ result: { id: r.start.id, runId: r.start.runId, result: { stopReason: 'aborted' }, disposed: true } })],
]) {
  const item = create(label)
  writeFileSync(join(item.operation.directory, 'native-activation.json'), JSON.stringify({ start: item.start, ...terminal(item) }) + '\n')
  assert.equal((await control(item.operation, signal)).kind, 'ended')
  assert.equal(probeCount(item.header.id), 0, 'SDK terminal evidence must precede writer probing')
}
const noPersistence = create('missing-persistence')
const persistence = services.sessionPersistence
delete services.sessionPersistence
assert.equal((await control(noPersistence.operation, signal)).kind, 'unobservable')
assert.equal(probeCount(noPersistence.header.id), 0)
services.sessionPersistence = persistence
const stopped = create('stop')
assert.equal((await control({ ...stopped.operation, operation: 'stop' }, signal)).cause, 'interrupted')

const started = { ...ended, kind: 'started', cause: undefined, source: join(record.operation.directory, 'native-observation-started.json') }
writeFileSync(started.source, JSON.stringify({ ...started, native: record.start }) + '\n')
writeFileSync(join(home, 'writer-recovery-results.json'), JSON.stringify({ started, blocked, ended, concurrent, calls }, null, 2) + '\n')
console.log('PASS original identity, writer contention/release, restart, concurrent observation, SDK priority, stop and error boundaries')
