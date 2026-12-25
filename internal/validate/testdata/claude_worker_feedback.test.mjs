// A child's report asks the idle parent for one drive and never holds or interrupts its turn.
import assert from 'node:assert/strict'
import {AsyncLocalStorage} from 'node:async_hooks'
import {createHash} from 'node:crypto'
import {readFileSync} from 'node:fs'
import {recordEvidence} from './claude_worker_evidence_fixture.mjs'

const source = readFileSync(process.argv[2] ?? new URL('../claude_worker.js', import.meta.url), 'utf8')
const service = 'mcp__plugin_formal-gates_formal-gates__'
let serial = 0
const deferred = () => {
  let resolve, reject
  const promise = new Promise((yes, no) => { resolve = yes; reject = no })
  return {promise, resolve, reject}
}
const flush = () => new Promise(resolve => setImmediate(resolve))
async function returnsBeforeConsumption(promise) {
  let timeout
  try {
    return await Promise.race([promise.then(() => true), new Promise(resolve => { timeout = setTimeout(() => resolve(false), 3000) })])
  } finally {
    clearTimeout(timeout)
  }
}
const operation = name => ({provider: 'claude-code', operation: 'observe', parent: 'original-parent',
  locator: name, directory: '/execution/' + name, workspace: '/workspace', choice: {},
  execution: {runId: 'run-' + name, executionId: 'execution-' + name, attemptId: 'attempt-' + name,
    task: {node: 'work', step: name}, generation: 1}, requestDigest: 'digest-' + name,
  request: {engine: {root: '/workspace'}}, material: {actionId: 'action-' + name},
  reference: {provider: 'claude-code', payload: {provider: 'claude-code', parent: 'original-parent',
    session: 'child-' + name, agentType: 'formal-gates:' + name, transcript: '/original/' + name + '.jsonl',
    usageTranscript: '/execution/' + name + '/native-events.jsonl'}}})

const drives = operations => operations.map(value => 'drive ' + JSON.stringify({continuation: value.execution.runId}))
const progress = (...operations) => ['流程有需要处理的进展。', ...drives(operations)].join('\n')
const texts = runtime => runtime.submitted.map(value => value.text)

async function fixture(operations = [operation('review')], state) {
  const {register} = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64') + '#' + serial++)
  const hooks = [], frames = new AsyncLocalStorage()
  register((name, filter, handler) => hooks.push({name, filter: handler ? filter : {}, handler: handler ?? filter}))
  const invoke = (name, event, next = async value => value) => {
    const matching = hooks.filter(hook => hook.name === name && Object.entries(hook.filter).every(([key, pattern]) => pattern.test(event[key] ?? '')))
    const call = (index, input) => index === matching.length ? next(input) : frames.run({name, child: input.agentId}, () => matching[index].handler($, input,
      Object.assign(forwarded => call(index + 1, forwarded), {origin: {plugin: 'engine'}})))
    return call(0, event)
  }
  state ??= {operations: new Map(operations.map(value => [value.execution.executionId, value])),
    registry: new Map(operations.map(value => [value.reference.payload.session,
      {id: value.reference.payload.session, type: value.reference.payload.agentType, spawnedBy: 'formal-gates', status: 'running'}])),
    files: new Map(), receipts: [], responseNumber: 0}
  const appended = [], submitted = [], pending = []
  // Claude Code opens a turn with a prompt submitted while idle. A prompt
  // submitted during a turn is queued until that turn ends.
  const queued = []
  let open = false
  const startTurn = async () => {
    open = true
    await invoke('turn.start', {turnId: 'parent-turn'})
  }
  const endTurn = async () => {
    open = false
    const completed = {turnId: 'parent-turn', reason: 'answer', isAborted: false}
    assert.equal(await invoke('turn.complete', completed), completed)
    queued.shift()?.()
    await flush()
  }
  let submit = async args => {
    if (open) await new Promise(resolve => queued.push(resolve))
    await startTurn()
    return {text: args.text, origin: {kind: 'plugin', name: 'formal-gates'}}
  }
  // The service holds the facts of a finished call for the plugin.
  const held = new Map()
  let reportText = value => 'Original feedback ' + value.execution.executionId
  let error
  let pendingText = ''
  const publish = result => {
    const path = '/original-response/' + state.responseNumber++
    state.files.set(path, JSON.stringify(result))
    return {text: JSON.stringify({payloads: [path]})}
  }
  const $ = {
    env: {get: async () => undefined},
    state: {get: async ref => (assert.deepEqual(ref, {plugin: 'engine', key: 'mode'}), {value: 'bypassPermissions', version: 1})},
    session: {id: async () => 'original-parent', cwd: async () => '/workspace', append: async args => {
      assert.deepEqual(Object.keys(args), ['message'])
      assert.equal(args.message.type, 'user')
      appended.push(args)
      return {uuid: 'original-append-' + appended.length, message: {...args.message, isMeta: true}}
    }, send: async () => assert.fail('feedback cannot use a peer or child send')},
    prompt: {submit: args => {
      const frame = frames.getStore()
      assert(frame.name !== 'classic.SubagentStop' && (frame.name !== 'tool.call' || frame.child), 'a hook holding the parent cannot submit its prompt')
      assert.deepEqual(Object.keys(args), ['text'], 'program feedback keeps the native plugin origin and main destination')
      submitted.push(args)
      const promise = submit(args)
      pending.push(promise)
      return promise
    }},
    fs: {exists: async path => state.files.has(path), read: async path => {
      assert(state.files.has(path), path)
      return state.files.get(path)
    }, write: async (path, text) => state.files.set(path, text)},
    agent: {register: async spec => ({agent: 'formal-gates:' + spec.name}),
      list: async () => [...state.registry.values()], spawn: async () => assert.fail('recovery cannot respawn an original child')},
    mcp: {connect: async name => { assert.equal(name, 'formal-gates'); return {server: 'original-server'} },
      call: async (server, name, args) => {
        assert.equal(server, 'original-server'); assert.equal(name, 'worker')
        assert.deepEqual(args.source, {session: 'original-parent', permissionMode: 'bypassPermissions'})
        if (args.arguments?.call) return publish({result: held.get(args.arguments.call) ?? null})
        if (args.operation === 'operations') {
          const operations = [...state.operations.values()]
          const runs = Object.fromEntries(operations.map(({execution: {runId}}) => [runId, []]))
          return publish({result: {operations, runs}, text: pendingText})
        }
        if (args.operation === 'record') return publish({result: recordEvidence(state.files, args,
          state.operations.get(args.execution.executionId) ?? operations.find(value => value.execution.executionId === args.execution.executionId))})
        if (args.operation === 'hook') return publish({result: {}})
        assert.equal(args.operation, 'observe')
        const original = state.operations.get(args.execution.executionId) ?? operations.find(value => value.execution.executionId === args.execution.executionId)
        assert(original, 'the original app owns every execution')
        assert.deepEqual(args.execution, original.execution)
        assert.equal(args.observation.requestDigest, original.requestDigest)
        assert.deepEqual(args.observation.reference, original.reference)
        const artifact = JSON.parse(state.files.get(args.observation.source))
        assert.deepEqual(artifact.execution, original.execution)
        assert.equal(artifact.native.session, original.parent)
        assert.equal(artifact.native.agent.id, original.reference.payload.session)
        state.receipts.push(args)
        if (args.observation.kind === 'ended') state.operations.delete(original.execution.executionId)
        return publish({result: {runs: {[original.execution.runId]: []}, operations: [], binding: {reference: original.reference, released: args.observation.kind === 'ended', running: args.observation.kind === 'running'},
          acceptance: 'ACCEPTED'},
          text: args.observation.kind === 'ended' ? reportText(original) : '', error})
      }},
  }
  const activate = () => invoke('session.start', {cwd: '/workspace'})
  const complete = async (original = operations[0], reason = 'answer') => invoke('turn.complete',
    {agentId: original.reference.payload.session, turnId: 'turn-' + original.locator, reason, isAborted: reason === 'aborted'}, async event => {
      state.registry.get(event.agentId).status = {answer: 'completed', aborted: 'killed', error: 'failed'}[reason]
      return {original: event.turnId}
    })
  const dispatch = (text, facts = {operations: []}) => {
    const id = 'toolu_main_' + state.responseNumber++
    return invoke('tool.call', {tool: service + 'drive', tool_use_id: id}, async () => {
      held.set(id, facts)
      return {text}
    })
  }
  return {state, $, invoke, activate, complete, dispatch, startTurn, endTurn, appended, submitted, pending,
    setError: value => {error = value},
    setSubmit: value => {submit = value}, setReportText: value => {reportText = value},
    setPendingText: value => {pendingText = value}}
}

for (const parent of ['idle', 'busy']) {
  const runtime = await fixture()
  await runtime.activate()
  if (parent === 'busy') await runtime.startTurn()
  const consumption = deferred()
  runtime.setSubmit(() => consumption.promise)
  const completion = runtime.complete()
  const finished = await returnsBeforeConsumption(completion)
  assert(finished, parent + ' parent completion must return before the queued prompt is consumed')
  if (parent === 'busy') {
    assert.deepEqual(runtime.submitted, [], 'a report waits for the parent turn to end')
    await runtime.endTurn()
  }
  assert.deepEqual(texts(runtime), [progress(operation('review'))], 'the prompt asks for a drive and repeats no result')
  assert.equal(runtime.appended.length, 0, 'queue submission must not append the same feedback twice')
  const receipts = runtime.state.receipts.length
  await runtime.complete()
  await runtime.invoke('classic.SubagentStop', {agent_id: 'child-review'})
  assert.equal(runtime.submitted.length, 1, 'repeated completion must not submit a second prompt')
  assert.equal(runtime.state.receipts.length, receipts, 'a retired execution cannot write another observation')
  consumption.resolve({text: runtime.submitted[0].text})
  await completion
}

{
  // The service answers the last child's end once the workflow itself is done.
  const runtime = await fixture()
  await runtime.activate()
  runtime.setReportText(() => '流程已完成。')
  const checked = deferred(), nativeCall = runtime.$.mcp.call
  let ended
  runtime.$.mcp.call = async (...args) => {
    if (args[2].observation?.kind === 'ended') {
      ended = args[2]
      await checked.promise
    }
    return nativeCall(...args)
  }
  const completion = runtime.complete()
  while (!ended) await flush()
  assert.deepEqual(Object.keys(ended).sort(), ['execution', 'observation', 'operation', 'root', 'runId', 'source'])
  assert.equal(runtime.submitted.length, 0, 'the idle parent is not woken while the program still works')
  checked.resolve()
  await completion
  assert.deepEqual(texts(runtime), [progress(operation('review'))], 'the completion wakes the idle parent once')
}

{
  // The service leaves out the text of a report the parent does not need.
  const runtime = await fixture()
  await runtime.activate()
  runtime.setReportText(() => '')
  await runtime.startTurn()
  await runtime.complete()
  await runtime.endTurn()
  assert.deepEqual([runtime.submitted, runtime.appended], [[], []], 'a silent report reaches the parent in no form')
}

{
  const runtime = await fixture()
  await runtime.activate()
  runtime.setError('original engine failure')
  await assert.rejects(runtime.complete(), /original engine failure/)
  assert.deepEqual(texts(runtime), [progress(operation('review'))], 'the prompt carries no error text')
  assert.deepEqual(runtime.appended.map(value => value.message.content[0].text), ['Error: original engine failure'])
}

const ordered = await fixture()
await ordered.activate()
ordered.state.registry.get('child-review').status = 'completed'
const beforeStop = ordered.state.receipts.length
await ordered.invoke('classic.SubagentStop', {agent_id: 'child-review'})
assert.equal(ordered.state.receipts.length, beforeStop, 'the holding stop hook cannot consume completion before its native event')
assert.equal(ordered.submitted.length, 0)
await Promise.all([ordered.complete(), ordered.complete()])
assert.equal(ordered.submitted.length, 1, 'concurrent duplicate completion has one original feedback owner')
assert.equal(ordered.state.receipts.filter(value => value.observation.kind === 'ended').length, 1)
const recorded = ordered.state.files.get('/execution/review/native-events.jsonl').trim().split('\n').map(JSON.parse)
assert.deepEqual(recorded.map(value => value.type), ['turn.complete'])

const turns = await fixture([operation('turns')])
await turns.activate()
const entered = deferred(), release = deferred()
const nativeCall = turns.$.mcp.call
let held = false
turns.$.mcp.call = async (...args) => {
  if (!held && args[2].operation === 'observe') {
    held = true
    entered.resolve()
    await release.promise
  }
  return nativeCall(...args)
}
const handoffs = []
const firstTurn = turns.invoke('turn.complete', {agentId: 'child-turns', turnId: 'original-turn'}, async () => {
  handoffs.push('original')
  return {turn: 'original'}
})
await entered.promise
const sameTurn = turns.invoke('turn.complete', {agentId: 'child-turns', turnId: 'original-turn'}, async () => {
  handoffs.push('duplicate')
  return {turn: 'duplicate'}
})
const otherTurn = turns.invoke('turn.complete', {agentId: 'child-turns', turnId: 'another-original-turn'}, async () => {
  handoffs.push('another')
  turns.state.registry.get('child-turns').status = 'completed'
  return {turn: 'another'}
})
assert.deepEqual(await sameTurn, {turn: 'duplicate'}, 'each duplicate callback hands back its own next result')
assert.deepEqual(handoffs, ['original', 'duplicate'], 'a different native turn waits for the existing observation owner')
release.resolve()
assert.deepEqual(await firstTurn, {turn: 'original'})
assert.deepEqual(await otherTurn, {turn: 'another'}, 'a different native turn is never merged with its predecessor')
assert.equal(turns.submitted.length, 1)
assert.deepEqual(turns.state.files.get('/execution/turns/native-events.jsonl').trim().split('\n').map(JSON.parse)
  .map(value => value.event.turnId), ['original-turn', 'another-original-turn'])

for (const firstOwner of ['synchronous', 'completion']) {
  const original = operation('overlap-' + firstOwner), runtime = await fixture([original])
  await runtime.activate()
  runtime.state.registry.get(original.reference.payload.session).status = 'completed'
  const entered = deferred(), release = deferred(), nativeCall = runtime.$.mcp.call
  let held = false
  runtime.$.mcp.call = async (...args) => {
    if (!held && args[2].observation?.kind === 'ended') {
      held = true
      entered.resolve()
      await release.promise
    }
    return nativeCall(...args)
  }
  const synchronous = () => runtime.dispatch('original reply', {operations: [original]})
  const first = firstOwner === 'synchronous' ? synchronous() : runtime.complete(original)
  await entered.promise
  const second = firstOwner === 'synchronous' ? runtime.complete(original) : synchronous()
  await flush()
  release.resolve()
  await Promise.all([first, second])
  assert.equal(runtime.state.receipts.filter(value => value.observation.kind === 'ended').length, 1,
    'simultaneous entrances must share one original native terminal report')
  assert.equal(runtime.submitted.length, firstOwner === 'completion' ? 1 : 0)
  assert.equal(runtime.appended.length, firstOwner === 'synchronous' ? 1 : 0,
    'the first terminal consumer retains its original feedback channel')
}

for (const reason of ['aborted', 'error']) {
  const runtime = await fixture([operation(reason)])
  await runtime.activate()
  await runtime.complete(operation(reason), reason)
  assert.equal(runtime.submitted.length, 1)
  assert.equal(runtime.state.receipts.at(-1).observation.cause, reason === 'aborted' ? 'interrupted' : 'failed')
}

for (const failure of ['drop', 'reject', 'throw', 'reject once']) {
  const original = operation('refused'), later = operation('later')
  const runtime = await fixture([original, later])
  await runtime.activate()
  const settled = deferred()
  runtime.setSubmit(() => {if (failure === 'throw') throw Error('original submit synchronous rejection'); return settled.promise})
  await runtime.complete(original)
  if (failure === 'reject once') runtime.setSubmit(async args => ({text: args.text}))
  if (failure === 'drop') settled.resolve({drop: 'original Stop discarded the queued prompt'})
  if (failure.startsWith('reject')) settled.reject(Error('original submit connection rejected'))
  await flush()
  const prompt = progress(original)
  assert.deepEqual(texts(runtime), failure === 'drop' ? [prompt] : [prompt, prompt], 'a refused prompt is submitted once more at once')
  assert.deepEqual(runtime.appended.map(value => value.message.content[0].text),
    failure === 'drop' ? ['original Stop discarded the queued prompt\n\n' + prompt] : [], 'only a discarded prompt becomes a note')
  const submitted = runtime.submitted.length
  runtime.setSubmit(async args => ({text: args.text}))
  await runtime.complete(original)
  await runtime.startTurn()
  await runtime.endTurn()
  assert.equal(runtime.submitted.length, submitted, 'neither a child event nor a later parent turn repeats the prompt')
  await runtime.complete(later)
  assert.deepEqual(texts(runtime).slice(submitted), [progress(later)], 'a lost prompt does not hold back the next one')
}

for (const source of ['reports', 'startup']) {
  for (const answered of [0, 1, 2]) {
    const originals = [operation('loading'), operation('waiting')]
    const runtime = await fixture(originals)
    if (source === 'startup') runtime.setPendingText('Questions for both workflows')
    await runtime.startTurn()
    await runtime.activate()
    if (source === 'reports') for (const value of originals) await runtime.complete(value)
    for (const {execution: {runId}} of originals.slice(0, answered)) await runtime.dispatch('Answered ' + runId, {runs: {[runId]: []}})
    assert.deepEqual(runtime.submitted, [], 'nothing is sent within the parent turn')
    await runtime.endTurn()
    const waiting = originals.slice(answered)
    assert.deepEqual(texts(runtime), waiting.length ? [progress(...waiting)] : [], 'one prompt names every run without a returned drive')
    await runtime.endTurn()
    assert.equal(runtime.submitted.length, waiting.length ? 1 : 0)
  }
}

for (const handled of ['other', 'own', 'parent']) {
  const original = operation('question')
  const runtime = await fixture([original])
  await runtime.activate()
  await runtime.startTurn()
  const input = {tool: service + 'worker', operation: 'input', agentId: original.reference.payload.session}
  await runtime.invoke('tool.call', input, async () => ({text: '{}'}))
  const {runId} = original.execution
  await runtime.dispatch('Original question', {runs: handled === 'own' ? {[runId]: []} : {top: handled === 'parent' ? [runId] : []}})
  assert.deepEqual(runtime.submitted, [])
  for (let turn = 0; turn < 2; turn++) {
    await runtime.endTurn()
    assert.equal(runtime.submitted.length, handled === 'other' ? 1 : 0, 'the question belongs only to its own run and its receiving parent')
  }
  if (handled === 'other') assert.match(runtime.submitted[0].text, /开发者正在等待回答提问.*\ndrive /)
  assert.deepEqual(runtime.appended, [], 'the drive result itself carries the question')
}

{
  const originals = [operation('loading'), operation('waiting')]
  const runtime = await fixture(originals)
  runtime.setPendingText('Questions for both workflows')
  await runtime.activate()
  assert.deepEqual(texts(runtime), [progress(...originals)], 'a restored conversation is idle before its first turn')
}

const asking = await fixture()
await asking.activate()
const answer = deferred()
const input = {tool: service + 'worker', operation: 'input', agentId: 'child-review', arguments: {message: 'Original question body'}}
let asked
const question = asking.invoke('tool.call', input, async event => { asked = event; return answer.promise })
await flush()
assert.deepEqual(asked, {...input, source: {session: 'original-parent', agent: 'child-review'}}, 'the question reaches the program before anyone answers it')
assert.equal(asking.submitted.length, 1, 'a waiting question asks the idle parent for one drive')
assert(asking.submitted[0].text.endsWith('\n' + drives([operation('review')])))
assert(!asking.submitted[0].text.includes('Original question body'), 'the program alone presents the question')
answer.resolve({text: 'original answer'})
assert.deepEqual(await question, {text: 'original answer'})
await asking.invoke('tool.call', {tool: service + 'worker', operation: 'workspace', arguments: {action: 'context'}, agentId: 'child-review'}, async () => ({text: 'original context'}))
assert.equal(asking.submitted.length, 1, 'other child calls leave the parent alone')
assert.equal(asking.appended.length, 0)

const foreground = await fixture()
assert.equal((await foreground.dispatch('Original synchronous tool feedback')).text, 'Original synchronous tool feedback')
assert.equal(foreground.appended.length, 0)
assert.equal(foreground.submitted.length, 0)

for (const failure of ['original MCP connection unavailable', 'original workflow payload unreadable']) {
  const runtime = await fixture([])
  if (failure === 'original MCP connection unavailable') {
    runtime.$.mcp.connect = async () => ({reason: failure})
  } else {
    runtime.setPendingText('Feedback from the original workflow')
    runtime.$.fs.read = async () => { throw new Error(failure) }
  }
  await runtime.activate()
  assert.deepEqual(runtime.submitted, [], 'startup must receive original feedback before starting a turn')
  assert.deepEqual(runtime.appended.map(value => value.message.content[0].text), ['Error: ' + failure])
}

for (const runner of [undefined, '1']) {
  const runtime = await fixture([])
  runtime.$.env = {get: async name => {
    assert.equal(name, 'FORMAL_GATES_CLAUDE_RUNNER')
    return runner
  }}
  const calls = []
  runtime.$.mcp.call = async (server, tool, args) => {
    calls.push({server, tool, args})
    return {deny: 'policy'}
  }
  const start = {cwd: '/workspace', isInteractive: false}
  assert.equal(await runtime.invoke('session.start', start), start)
  const step = {index: 0, turnId: 'original-turn'}
  const chunks = []
  for await (const chunk of runtime.invoke('turn.step', step, async function* (input) {
    assert.equal(input, step)
    yield 'original model response'
  })) chunks.push(chunk)
  assert.deepEqual(chunks, ['original model response'])
  if (runner) {
    assert.deepEqual(calls, [], 'a runner cannot request host operations at startup or on its first turn')
    assert.deepEqual(runtime.submitted, [], 'the issued runner prompt owns the first turn')
    assert.deepEqual(runtime.appended, [], 'the runner must receive no host feedback')
  } else {
    assert.deepEqual(calls, Array(2).fill({server: 'original-server', tool: 'worker',
      args: {operation: 'operations', root: '/workspace', parent: 'original-parent', source: {session: 'original-parent', permissionMode: 'bypassPermissions'}}}))
    assert.deepEqual(runtime.submitted, [])
    assert.deepEqual(runtime.appended.map(value => value.message.content[0].text), ['Error: policy', 'Error: policy'])
  }
}

const recoverable = operation('recoverable')
const original = await fixture([recoverable])
await original.activate()
original.state.registry.get('child-recoverable').status = 'completed'
const restored = await fixture([recoverable], original.state)
await restored.activate()
assert.equal(restored.submitted.length, 1, 'session.start recovery submits the app original terminal feedback')
assert.equal(restored.appended.length, 0)
await restored.complete(recoverable)
assert.equal(restored.submitted.length, 1)
const reloaded = await fixture([recoverable], original.state)
await reloaded.activate()
await reloaded.complete(recoverable)
assert.equal(reloaded.submitted.length, 0, 'the app projection retires completed work across module reload')

const brothers = [operation('first'), operation('sibling')]
const parallel = await fixture(brothers)
await parallel.activate()
await Promise.all(brothers.map(value => parallel.complete(value)))
assert.equal(parallel.submitted.length, 1, 'the first prompt opens the turn that the other report waits for')
await parallel.endTurn()
assert.deepEqual(texts(parallel).sort(), brothers.map(value => progress(value)).sort(), 'each sibling asks for its own drive once')
assert.equal(parallel.state.receipts.filter(value => value.observation.kind === 'ended').length, 2,
  'an application projection must share the original terminal report of a completing sibling')
assert.equal(parallel.state.operations.size, 0)

console.log(JSON.stringify({status: 'PASS', sourceSHA256: createHash('sha256').update(source).digest('hex'),
  boundaries: ['parent idle/busy non-await', 'drive request without result content', 'completion after program work', 'silent report', 'report error', 'sequential/concurrent duplicates', 'stop-before-completion',
    'separate native turns and next results', 'child question', 'synchronous/completion overlap', 'aborted/failed child', 'drop/rejection/synchronous throw',
    'single retry', 'one prompt per parent turn', 'run and child wake ownership', 'holding tool feedback', 'startup source failures', 'host and runner entry points', 'idle startup', 'session.start/module recovery', 'parallel siblings']}))
