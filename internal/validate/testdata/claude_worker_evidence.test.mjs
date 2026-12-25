// Original native evidence uses the bound worker record transport before observation admission.
import assert from 'node:assert/strict'
import {createHash} from 'node:crypto'
import {readFileSync} from 'node:fs'
import {recordEvidence} from './claude_worker_evidence_fixture.mjs'

const source = readFileSync(new URL('../claude_worker.js', import.meta.url), 'utf8')
const publicInput = process.argv[2] ? JSON.parse(readFileSync(process.argv[2], 'utf8')) : undefined
let serial = 0
const deferred = () => { let resolve; const promise = new Promise(yes => {resolve = yes}); return {promise, resolve} }
const flush = () => new Promise(resolve => setImmediate(resolve))
const operation = name => ({provider: 'claude-code', parent: 'parent-' + name, directory: '/native/' + name,
  locator: name, choice: {},
  execution: {runId: 'run-' + name, executionId: 'execution-' + name}, requestDigest: 'digest-' + name,
  request: {engine: {root: '/workspace/' + name}}, reference: {provider: 'claude-code', payload: {provider: 'claude-code', session: 'child-' + name,
    parent: 'parent-' + name, agentType: 'formal-gates:' + name, transcript: '/original/' + name + '.jsonl'}}})

async function fixture(original, events = [], remote) {
  const driver = await import('data:text/javascript;base64,' + Buffer.from(source + '\nexport {record, fact, nativeEvidence, remember};').toString('base64') + '#' + serial++)
  const files = new Map(), requests = [], reads = []
  const eventPath = original.directory + '/native-events.jsonl'
  const initial = remote ? readFileSync(eventPath) : Buffer.from(events.map(event => JSON.stringify(event) + '\n').join(''))
  if (initial.length && !remote) files.set(eventPath, initial.toString())
  const job = {operation: original, reference: original.reference.payload, agentType: original.reference.payload.agentType,
    events: JSON.parse(JSON.stringify(events)), eventOffset: initial.length, writes: Promise.resolve()}
  let before = async () => {}, change = result => result
  const $ = {
    state: {get: async ref => (assert.deepEqual(ref, {plugin: 'engine', key: 'mode'}), {value: 'bypassPermissions', version: 1})},
    session: {id: async () => original.parent},
    agent: {register: async spec => {
      assert.equal('formal-gates:' + spec.name, original.reference.payload.agentType)
      return {agent: original.reference.payload.agentType}
    }},
    fs: {read: async path => {
      const text = files.has(path) ? files.get(path) : readFileSync(path, 'utf8')
      assert(Buffer.byteLength(text) <= 4 * 1024 * 1024, 'the actual native fs.read limit still applies to response fragments')
      reads.push({path, bytes: Buffer.byteLength(text)})
      return text
    }, write: async () => assert.fail('evidence cannot use the non-atomic native fs.write'),
      exists: async () => assert.fail('original evidence existence is returned by its bound owner')},
    mcp: {connect: async name => {assert.equal(name, 'formal-gates'); return {server: 'original-server'}}, call: async (server, tool, args) => {
      assert.equal(server, 'original-server'); assert.equal(tool, 'worker')
      const wire = JSON.parse(JSON.stringify({method: 'tools/call', params: {name: tool, arguments: args}}))
      requests.push(wire)
      await before(wire.params.arguments)
      if (remote) {
        const response = await (await fetch(remote, {method: 'POST', body: JSON.stringify(wire)})).json()
        if (response.error) throw new Error(response.error)
        assert(Array.isArray(response.result?.payloads), 'the actual native response must use its original payload envelope')
        return {text: JSON.stringify(response.result)}
      }
      const result = change(recordEvidence(files, wire.params.arguments, original))
      const payload = '/response/' + requests.length
      files.set(payload, JSON.stringify({result}))
      return {text: JSON.stringify({payloads: [payload]})}
    }},
  }
  const body = path => remote ? readFileSync(path, 'utf8') : files.get(path)
  return {driver, $, job, files, requests, reads, body, setBefore: value => {before = value}, setResult: value => {change = value}}
}

for (const original of publicInput ? [publicInput.operation] : [operation('first'), operation('sibling')]) {
  const initial = publicInput?.events ?? [], runtime = await fixture(original, initial, publicInput?.url)
  const native = original.reference.payload, entered = deferred(), release = deferred()
  runtime.setBefore(async args => {
    if (args.arguments.event?.type === 'turn.start') {
      entered.resolve()
      await release.promise
    }
  })
  const first = {agentId: native.session, turnId: 'evidence-first-turn', text: '原始 Unicode 😀 ' + original.execution.executionId}
  const second = {agentId: native.session, turnId: 'evidence-next-turn', index: 7, detail: {original: ['different', original.requestDigest]}}
  const earlier = runtime.driver.record(runtime.$, runtime.job, 'turn.start', first)
  await entered.promise
  const later = runtime.driver.record(runtime.$, runtime.job, 'turn.step', second)
  first.text = 'mutated after the original snapshot was captured'
  await flush()
  assert.equal(runtime.requests.length, 1, 'job.writes serializes the original events')
  release.resolve()
  await Promise.all([earlier, later])
  const writes = runtime.requests.map(frame => frame.params.arguments.arguments)
  assert.deepEqual(writes.map(write => Object.keys(write).sort()), Array.from({length: 2}, () => ['event', 'offset', 'requestDigest']))
  assert.deepEqual(writes.map(write => write.event.type), ['turn.start', 'turn.step'])
  assert(writes[0].event.event.text.startsWith('原始 Unicode 😀 '), 'queued events retain their original values')
  const expected = [...initial, ...writes.map(write => write.event)]
  const path = original.directory + '/native-events.jsonl'
  assert.deepEqual(runtime.body(path).trim().split('\n').map(JSON.parse), expected)
  const stored = await runtime.driver.nativeEvidence(runtime.$, runtime.job, {read: 'events'}, path)
  assert.equal(stored.text, runtime.body(path))
  assert.equal(stored.offset, Buffer.byteLength(stored.text))
  assert.equal(writes[1].offset, stored.offset - Buffer.byteLength(JSON.stringify(writes[1].event) + '\n'))
  assert.deepEqual(stored.text.trim().split('\n').map(JSON.parse), expected)
  const restored = await runtime.driver.remember(runtime.$, original)
  assert.deepEqual(restored.events, expected, 'the actual module reload parses the complete original event snapshot')
  assert.equal(restored.eventOffset, stored.offset)
  const missingSource = original.directory + '/native-observation-start.json'
  assert.deepEqual(await runtime.driver.nativeEvidence(runtime.$, runtime.job, {read: 'start-failed'}, missingSource), {source: missingSource})
  const agent = {id: native.session, type: native.agentType, spawnedBy: 'formal-gates', status: 'running'}
  const event = {agentId: native.session, turnId: 'evidence-observation-turn', index: 3, detail: '完整原件 😀 ' + original.execution.executionId}
  const fact = await runtime.driver.fact(runtime.$, runtime.job, 'running', agent, event)
  const artifact = JSON.parse(runtime.body(fact.source))
  assert.deepEqual(artifact.native, {session: original.parent, agent, event})
  assert.deepEqual(artifact.execution, original.execution)
  assert.deepEqual(artifact.reference.payload, native)
  const {eventId, source: location, native: originalNative, ...observation} = artifact
  const hash = createHash('sha256').update(JSON.stringify({observation, native: originalNative})).digest('hex')
  assert.equal(eventId, original.execution.executionId + ':sha256:' + hash)
  assert.equal(location, original.directory + '/native-observation-' + hash + '.json')
  const record = runtime.requests.find(frame => frame.params.arguments.arguments.observation)?.params.arguments
  assert.deepEqual(record.arguments.observation, artifact)
  assert.equal(record.arguments.events, undefined)
  assert(runtime.reads.every(value => value.bytes <= 4 * 1024 * 1024))
  if (publicInput) {
    const retained = runtime.body(fact.source)
    await assert.rejects(runtime.driver.nativeEvidence(runtime.$, runtime.job,
      {observation: {...artifact, source: original.directory + '/another-observation.json'}}, fact.source), /source differs from its original execution event/)
    assert.equal(runtime.body(fact.source), retained, 'a refused source cannot change the original fact')
  }
}

if (!publicInput) {
  for (const kind of ['events', 'observation', 'read']) {
    const runtime = await fixture(operation('wrong-source-' + kind))
    runtime.setResult(result => ({...result, source: '/another-original-location'}))
    const attempt = kind === 'events' ? runtime.driver.record(runtime.$, runtime.job, 'turn.start', {agentId: runtime.job.reference.session})
      : kind === 'read' ? runtime.driver.nativeEvidence(runtime.$, runtime.job, {read: 'events'}, runtime.job.operation.directory + '/native-events.jsonl')
        : runtime.driver.fact(runtime.$, runtime.job, 'running', {id: runtime.job.reference.session}, {})
    await assert.rejects(attempt, /source differs from its issued location/)
  }
  const failed = await fixture(operation('rejected'))
  failed.setBefore(async () => {throw new Error('original evidence publication refused')})
  await assert.rejects(failed.driver.record(failed.$, failed.job, 'turn.start', {agentId: failed.job.reference.session}), /original evidence publication refused/)
  await assert.rejects(failed.driver.record(failed.$, failed.job, 'turn.step', {agentId: failed.job.reference.session}), /original evidence publication refused/)
  assert.equal(failed.requests.length, 1, 'a failed original write chain cannot publish a later snapshot out of order')
  const absent = await fixture(operation('absent'))
  assert.deepEqual(await absent.driver.nativeEvidence(absent.$, absent.job, {read: 'start-failed'}, '/native/absent/native-observation-start.json'),
    {source: '/native/absent/native-observation-start.json'})
  absent.files.set('/native/absent/native-observation-start.json', '')
  assert.deepEqual(await absent.driver.nativeEvidence(absent.$, absent.job, {read: 'start-failed'}, '/native/absent/native-observation-start.json'),
    {source: '/native/absent/native-observation-start.json', text: ''}, 'an existing empty original is distinct from a missing artifact')
}

console.log(JSON.stringify({status: 'PASS', transport: publicInput ? 'original native response/public worker record' : 'native record wire fixture',
  sourceSHA256: createHash('sha256').update(source).digest('hex')}))
