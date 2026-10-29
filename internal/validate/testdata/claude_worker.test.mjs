// Exercise native event ownership and reentry through the installed Mod hooks.
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'

const source = readFileSync(new URL('../claude_worker.js', import.meta.url), 'utf8')
const { register } = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'))
const hooks = []
register((event, filter, handler) => hooks.push({ event, filter: handler ? filter : undefined, handler: handler ?? filter }))
const generic = hooks.find(hook => hook.event === 'tool.call' && !hook.filter.tool.source.endsWith('drive$')).handler
const drive = hooks.find(hook => hook.event === 'tool.call' && hook.filter.tool.source.endsWith('drive$')).handler
const appendHooks = hooks.filter(hook => hook.event === 'session.append')
assert.deepEqual(appendHooks.map(hook => hook.filter), [{door: 'prompt'}, {door: 'delivery'}])
const append = async ($, event, next) => {
  const hook = appendHooks.find(hook => Object.entries(hook.filter).every(([key, value]) => value === event[key]))
  return hook ? hook.handler($, event, next) : next(event)
}
const step = hooks.find(hook => hook.event === 'turn.step').handler
const complete = hooks.find(hook => hook.event === 'turn.complete').handler
const nativeSpawn = hooks.find(hook => hook.event === 'agent.spawn')?.handler
const service = 'mcp__plugin_formal-gates_formal-gates__'
const managedWorkspace = fileURLToPath(new URL('./', import.meta.url))
const otherWorkspace = fileURLToPath(new URL('../../../', import.meta.url))
assert.notEqual(managedWorkspace, process.cwd())
assert.notEqual(otherWorkspace, process.cwd())
const issuedWorkspaces = new Map()
const result = view => ({text: JSON.stringify(view)})
const files = new Map(), reads = new Map(), created = []
let spawn = async () => { throw Error('unexpected native spawn') }
let tool = async () => { throw Error('unexpected native tool') }
let read = async path => files.get(path) ?? ''
const $ = {
  session: {id: async () => 'original-parent'},
  fs: {
    read: async path => { reads.set(path, (reads.get(path) ?? 0) + 1); return read(path) },
    write: async (path, body) => { files.set(path, body) },
  },
  agent: {
    register: async spec => {
      assert.equal(spec.model, 'opus')
      assert.equal(spec.effort, 'max')
      assert.deepEqual(spec.tools, [service + 'worker'])
      assert.equal(Object.hasOwn(spec, 'permissionMode'), false)
      return {agent: 'formal-gates:' + spec.name}
    },
    spawn: async request => {
      // The Agent tool schema strips direct cwd before its native spawn event.
      const {cwd, ...parsed} = request
      const event = {...parsed, provider: {plugin: 'formal-gates@skills-dir', tier: 'user'}, parentModel: 'sonnet', background: true, fork: false, tool_use_id: 'call-' + request.prompt}
      const next = Object.assign(async accepted => {
        assert.equal(accepted.cwd, issuedWorkspaces.get(request.prompt))
        const actual = {...parsed, cwd: accepted.cwd}
        created.push(actual)
        return spawn(actual)
      }, {origin: {plugin: 'formal-gates', tier: 'user'}})
      return nativeSpawn ? nativeSpawn($, event, next) : next(event)
    },
  },
  tool: {call: async request => tool(request)},
}
const worker = (directory, operation = 'start', session = '') => {
  const native = {directory, operation, workspace: directory.endsWith('two') ? otherWorkspace : managedWorkspace, prompt: 'input-' + directory, model: 'opus', reasoningEffort: 'max', reference: {session, usageTranscript: directory + '/native-events.jsonl'}}
  issuedWorkspaces.set(native.prompt, native.workspace)
  return {material: {path: 'original-material', digest: 'sha256:original-digest'}, state: 'pending', native}
}
const appendInput = async (agentId, prompt, door = 'prompt') => {
  const event = {agentId, door, message: {type: 'user', content: [{type: 'text', text: prompt}]}}
  await append($, event, async e => ({message: e.message, uuid: 'input-' + agentId}))
}
const events = directory => (files.get(directory + '/native-events.jsonl') ?? '').split('\n').filter(Boolean).map(JSON.parse)

// Only task inputs reach the listener; protected rows cannot claim a child.
tool = async () => result({boundary: 'ASK'})
await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [worker('filtered-input', 'observe')]}))
for (const door of ['attachment', 'hook-context', 'compaction', 'tool-message', 'note', 'command', 'response', 'tool-result', 'notice']) {
  const child = 'excluded-' + door
  await appendInput(child, 'input-filtered-input', door)
  const denied = await generic($, {agentId: child, material: 'original-material'}, async () => { throw Error('excluded row claimed a child') })
  assert.match(denied.deny, /no original issued material/)
  await complete($, {agentId: child, turnId: 'excluded-turn', reason: 'answer'}, async () => ({}))
  assert.deepEqual(events('filtered-input'), [])
}
for (const door of ['prompt', 'delivery']) {
  const directory = 'task-' + door
  const child = 'child-' + door
  const task = worker(directory, 'observe')
  await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [task]}))
  const text = door === 'delivery' ? 'The coordinator sent a message while you were working:\n' + task.native.prompt + '\n\nAddress this before completing your current task.' : task.native.prompt
  await appendInput(child, text, door)
  const input = {agentId: child, turnId: 'turn-' + door}
  const response = {type: 'text', text: 'native response'}
  const pieces = []
  for await (const piece of step($, input, async function* (event) { assert.equal(event, input); yield response })) pieces.push(piece)
  assert.deepEqual(pieces, [response])
  await complete($, {...input, reason: 'answer'}, async () => ({}))
  assert.deepEqual(events(directory).map(entry => entry.type), ['session.append', 'turn.step', 'turn.complete'])
  assert.equal(events(directory)[0].event.door, door)
  assert.equal(events(directory)[0].event.message.content[0].text, text)
  assert.equal(events(directory)[0].event.uuid, 'input-' + child)
}

// Two original jobs for the same material retain independent native evidence.
let calls = 0
spawn = async request => {
  const child = request.prompt === 'input-job-one' ? 'child-one' : 'child-two'
  await appendInput(child, request.prompt)
  return {agentId: child}
}
tool = async request => {
  assert.equal(request.tool, service + 'drive')
  calls++
  if (calls === 1) return result({hostWorkers: [worker('job-one', 'observe', 'child-one'), worker('job-two')]})
  await complete($, {agentId: 'child-one', turnId: 'turn-one', reason: 'answer'}, async () => ({}))
  await complete($, {agentId: 'child-two', turnId: 'turn-two', reason: 'answer'}, async () => ({}))
  return result({boundary: 'ASK'})
}
assert.equal(JSON.parse((await drive($, {tool: service + 'drive', root: 'original-root'}, async () => result({hostWorkers: [worker('job-one')]}))).text).boundary, 'ASK')
assert.equal(created.length, 2)
assert.notEqual(created[0].cwd, created[1].cwd)
assert.deepEqual(events('job-one').map(entry => entry.event.agentId), ['child-one', 'child-one'])
assert.deepEqual(events('job-two').map(entry => entry.event.agentId), ['child-two', 'child-two'])
assert.equal(reads.get('job-one/native-events.jsonl'), 1)
assert.equal(reads.get('job-two/native-events.jsonl'), 1)

// Independent starts are handed to the native host together before observing.
let releaseStarts
const bothStarted = new Promise(resolve => { releaseStarts = resolve })
const parallel = []
spawn = async request => {
  parallel.push(request.prompt)
  if (parallel.length === 2) releaseStarts()
  await bothStarted
  const child = request.prompt.replace('input-', 'child-')
  await appendInput(child, request.prompt)
  return {agentId: child}
}
tool = async () => result({boundary: 'ASK'})
await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [worker('parallel-one'), worker('parallel-two')]}))
assert.deepEqual(parallel.sort(), ['input-parallel-one', 'input-parallel-two'])
assert.deepEqual(events('parallel-one').map(entry => entry.event.agentId), ['child-parallel-one'])
assert.deepEqual(events('parallel-two').map(entry => entry.event.agentId), ['child-parallel-two'])

// Only the original registered spawn from this plugin receives its workspace.
const originalSpawn = {prompt: 'input-job-one', subagentType: created[0].subagentType, provider: {plugin: 'formal-gates@skills-dir', tier: 'user'}, cwd: 'native-parent-directory', tool_use_id: 'original-native-call'}
for (const [event, origin] of [
  [originalSpawn, {plugin: 'engine', tier: 'core'}],
  [{...originalSpawn, provider: {plugin: 'another-plugin', tier: 'user'}}, {plugin: 'engine', tier: 'core'}],
  [{...originalSpawn, subagentType: 'formal-gates:another-agent'}, {plugin: 'formal-gates', tier: 'user'}],
]) {
  let forwarded
  const next = Object.assign(async input => { forwarded = input; return {agentId: 'unrelated-child'} }, {origin})
  await nativeSpawn($, event, next)
  assert.equal(forwarded, event)
}
const unmatched = await nativeSpawn($, {...originalSpawn, prompt: 'another-issued-input'}, Object.assign(async () => { throw Error('unmatched input reached native spawn') }, {origin: {plugin: 'formal-gates', tier: 'user'}}))
assert.match(unmatched.deny, /no unique original issued workspace/)
const ambiguous = worker('duplicate-input-job')
ambiguous.native.prompt = originalSpawn.prompt
ambiguous.native.workspace = otherWorkspace
await assert.rejects(drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [ambiguous]})), /no unique original issued workspace/)
assert.equal(created.length, 4)

// An observe request cannot assign a child to a job before a real append.
tool = async () => result({boundary: 'ASK'})
await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [worker('unappended', 'observe', 'unowned-child')]}))
const denied = await generic($, {agentId: 'unowned-child', material: 'original-material'}, async () => { throw Error('unowned child reached MCP') })
assert.match(denied.deny, /no original issued material/)

// Concurrent observations share the original evidence read before publishing.
let releaseRead
read = async path => path === 'shared/native-events.jsonl' ? new Promise(resolve => { releaseRead = resolve }) : files.get(path) ?? ''
const view = () => result({hostWorkers: [worker('shared', 'observe')]})
const first = drive($, {tool: service + 'drive'}, view)
const second = drive($, {tool: service + 'drive'}, view)
while (!releaseRead) await Promise.resolve()
releaseRead('')
await Promise.all([first, second])
assert.equal(reads.get('shared/native-events.jsonl'), 1)
read = async path => files.get(path) ?? ''

// Mod waits only inside the original tool call; cancellation retains child facts.
const abort = new AbortController()
let waiting
const began = new Promise(resolve => { waiting = resolve })
tool = async request => {
  assert.equal(request.tool, service + 'drive')
  waiting()
  return new Promise((_, reject) => abort.signal.addEventListener('abort', () => reject(abort.signal.reason), {once: true}))
}
const pending = drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [worker('job-one', 'observe', 'child-one')]}))
await began
abort.abort(new Error('original request cancelled'))
await assert.rejects(pending, /original request cancelled/)
tool = async () => result({boundary: 'ASK'})
await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [worker('job-one', 'observe', 'child-one')]}))
assert.equal(created.length, 4)

// Child forwarding preserves pinned call identity and overwrites native scope.
let forwarded
const original = {agentId: 'child-one', material: 'original-material', tool_use_id: 'original-call', source: {session: 'model-value'}}
await generic($, original, async e => { forwarded = e; return result({claimed: true}) })
assert.equal(forwarded.tool_use_id, original.tool_use_id)
assert.equal(forwarded.agentId, original.agentId)
assert.deepEqual(forwarded.source, {session: 'original-parent', agent: 'child-one'})

// The actual SDK control return is evidence; only a later terminal event stops.
spawn = async request => {
  await appendInput('control-child', request.prompt)
  return {agentId: 'control-child'}
}
tool = async () => result({boundary: 'ASK'})
await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [worker('control-job')]}))
const controlRequest = worker('control-job', 'interrupt', 'control-child').native
controlRequest.reference.turn = 'control-turn'
const control = {actionId: 'signed-control', payloadDigest: 'signed-payload', native: controlRequest}
const nativeReturn = {result: {message: 'Successfully stopped task', task_id: 'control-child', task_type: 'local_agent'}, text: 'original native return'}
tool = async request => {
  if (request.tool === service + 'drive') return result({boundary: 'ASK'})
  assert.deepEqual(request, {tool: 'TaskStop', task_id: 'control-child'})
  return nativeReturn
}
await drive($, {tool: service + 'drive'}, async () => result({hostActions: [control]}))
const call = events('control-job').findLast(entry => entry.type === 'tool.call').event
assert.deepEqual(call.result, nativeReturn)
assert.deepEqual(call.input, {tool: 'TaskStop', task_id: 'control-child'})
assert.deepEqual(call.source, {session: 'original-parent'})
assert.equal(call.actionId, control.actionId)
assert.equal(call.payloadDigest, control.payloadDigest)
assert.equal(call.agentId, 'control-child')
assert.equal(call.turnId, 'control-turn')
assert.equal(events('control-job').some(entry => entry.type === 'turn.complete'), false)
for (const refused of [{deny: 'native permission declined'}, {isError: true, text: 'native operation failed'}]) {
  tool = async request => { assert.equal(request.tool, 'TaskStop'); return refused }
  await assert.rejects(drive($, {tool: service + 'drive'}, async () => result({hostActions: [control]})), /native (permission declined|operation failed)/)
  assert.deepEqual(events('control-job').findLast(entry => entry.type === 'tool.call').event.result, refused)
  assert.equal(events('control-job').some(entry => entry.type === 'turn.complete'), false)
}
for (const mode of ['returned-error', 'thrown-error', 'deny']) {
  const directory = 'completion-' + mode
  const child = 'child-' + mode
  spawn = async request => { await appendInput(child, request.prompt); return {agentId: child} }
  tool = async () => result({boundary: 'ASK'})
  await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [worker(directory)]}))
  const request = worker(directory, 'interrupt', child).native
  request.reference.turn = 'turn-' + mode
  const action = {actionId: 'signed-' + mode, payloadDigest: 'payload-' + mode, native: request}
  let reentries = 0
  tool = async input => {
    if (input.tool === service + 'drive') { reentries++; return result({boundary: 'ASK'}) }
    assert.deepEqual(input, {tool: 'TaskStop', task_id: child})
    await complete($, {agentId: child, turnId: request.reference.turn, reason: 'answer', isAborted: false}, async () => ({}))
    if (mode === 'thrown-error') throw new Error('Task is already completed')
    return mode === 'deny' ? {deny: 'native permission declined'} : {isError: true, text: 'Task is already completed'}
  }
  const pending = drive($, {tool: service + 'drive'}, async () => result({hostActions: [action]}))
  if (mode === 'deny') {
    await assert.rejects(pending, /native permission declined/)
    assert.equal(reentries, 0)
  } else {
    assert.equal(JSON.parse((await pending).text).boundary, 'ASK')
    assert.equal(reentries, 1)
  }
  assert.equal(events(directory).some(entry => entry.type === 'turn.complete' && entry.event.turnId === request.reference.turn), true)
  const returned = events(directory).findLast(entry => entry.type === 'tool.call').event
  assert.equal(mode === 'thrown-error' ? returned.error.message : returned.result[mode === 'deny' ? 'deny' : 'text'], mode === 'deny' ? 'native permission declined' : 'Task is already completed')
}
tool = async () => { throw new Error('original native call failed') }
await assert.rejects(drive($, {tool: service + 'drive'}, async () => result({hostActions: [control]})), /original native call failed/)

// A continued child keeps its registered tool boundary and original identity.
const continued = worker('continued-job', 'start', 'child-one')
continued.native.reference.transcript = 'continued-job/child.jsonl'
files.set('continued-job/child.meta.json', JSON.stringify({agentType: originalSpawn.subagentType}))
const starts = created.length
let messages = 0
let resumes = 0
let reentries = 0
tool = async request => {
  if (request.tool === service + 'drive') { reentries++; return result({boundary: 'ASK'}) }
  assert.deepEqual(request, {tool: 'SendMessage', to: 'child-one', message: continued.native.prompt})
  messages++
  const event = {...originalSpawn, prompt: request.message, cwd: managedWorkspace, resume: {agentId: request.to}}
  const resumed = await nativeSpawn($, event, Object.assign(async input => {
    assert.equal(input, event)
    assert.equal(input.cwd, managedWorkspace)
    assert.equal(input.subagentType, originalSpawn.subagentType)
    assert.equal(input.resume.agentId, 'child-one')
    resumes++
    return {agentId: input.resume.agentId}
  }, {origin: {plugin: 'formal-gates', tier: 'user'}}))
  if (resumed.deny) return {result: {success: false, message: 'a plugin declined the resume: ' + resumed.deny}}
  assert.equal(resumed.agentId, 'child-one')
  await appendInput('child-one', 'The coordinator sent a message while you were working:\n' + request.message + '\n\nAddress this before completing your current task.')
  return {result: {success: true, message: 'Resuming agent child-one', resumedAgentId: 'child-one'}}
}
await drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [continued]}))
assert.equal(messages, 1)
assert.equal(resumes, 1)
assert.equal(reentries, 1)
assert.equal(created.length, starts)
assert.equal(events('continued-job')[0].event.agentId, 'child-one')

// A native refusal preserves the original reservation and all saved sources.
for (const [mode, response, reason] of [
  ['unsuccessful', {result: {success: false, message: 'Native resume refused'}, text: 'fallback text'}, 'Native resume refused'],
  ['missing-success', {result: {message: 'Native success is absent'}}, 'Native success is absent'],
  ['deny', {deny: 'Native permission denied'}, 'Native permission denied'],
  ['error', {isError: true, result: {message: 'Native operation failed'}, text: 'fallback text'}, 'Native operation failed'],
  ['throw', undefined, 'Native continuation threw'],
]) {
  const directory = 'refused-continuation-' + mode
  const refused = worker(directory, 'start', 'child-one')
  refused.native.reference.transcript = directory + '/child.jsonl'
  files.set(directory + '/child.meta.json', JSON.stringify({agentType: originalSpawn.subagentType}))
  files.set(directory + '/native-events.jsonl', files.get('job-one/native-events.jsonl'))
  const sources = [...files]
  const reservation = structuredClone(refused.native)
  let resumedDrives = 0
  let deliveries = 0
  tool = async request => {
    if (request.tool === service + 'drive') { resumedDrives++; return result({boundary: 'ASK'}) }
    assert.deepEqual(request, {tool: 'SendMessage', to: 'child-one', message: refused.native.prompt})
    deliveries++
    if (mode === 'throw') throw new Error(reason)
    return response
  }
  await assert.rejects(drive($, {tool: service + 'drive'}, async () => result({hostWorkers: [refused]})), error => error.message === reason)
  assert.equal(deliveries, 1)
  assert.equal(resumedDrives, 0)
  assert.equal(created.length, starts)
  assert.deepEqual([...files], sources)
  assert.deepEqual(refused.native, reservation)
}
// The original structured value wins over model text, including native spills.
const fullFeedback = 'Original product conclusion\n' + '完整原审查正文\n'.repeat(3000)
const feedbackView = (runId = 'parent-run', text = fullFeedback) => ({boundary: 'REVIEW_FEEDBACK', run: {runId, reviewFeedback: text}})
const nativeResult = view => ({result: {data: [{type: 'text', text: JSON.stringify(view)}]}, text: 'mapped text is incomplete'})
// A feedback boundary returns intact so the controller can explain it first.
{
  const source = {runId: 'parent-run', request: 'original-ask', revision: '1'}
  const original = nativeResult({boundary: 'HOST_FEEDBACK', feedback: 'Actual original issue', feedbackSources: [source]})
  let appends = 0, forwarded = 0
  $.session.append = async () => { appends++; return {} }
  tool = async request => { forwarded++; assert.deepEqual(request.presentation, [{source}]); return nativeResult({boundary: 'ASK'}) }
  const returned = await drive($, {tool: service + 'drive'}, async () => original)
  assert.equal(appends, 0, 'the hook must not append original feedback as an explanation')
  assert.equal(forwarded, 0, 'the hook must not open the interaction before the explanation')
  assert.strictEqual(returned, original)
}
let hiddenFeedback = 0, automaticContinuation = 0
$.session.surfaces = async () => { throw Error('feedback does not require surface inspection') }
$.session.append = async () => { hiddenFeedback++; throw Error('feedback must return to the controller') }
tool = async () => { automaticContinuation++; throw Error('feedback must not advance automatically') }
let nextCalls = 0
const originalViews = [
  nativeResult(feedbackView()),
  {result: {mcpMeta: {structuredContent: feedbackView()}, data: [{type: 'text', text: 'human feedback is not business JSON'}]}, text: 'mapped truncated'},
  {result: feedbackView(), text: 'mapped truncated'},
  nativeResult({boundary: 'HOST_FEEDBACK'}),
]
for (const original of originalViews) {
  const returned = await drive($, {tool: service + 'drive', root: 'original-root', run: 1}, async () => { nextCalls++; return original })
  assert.strictEqual(returned, original)
}
assert.equal(nextCalls, originalViews.length)
const persisted = JSON.stringify(feedbackView())
const spill = (path, count = persisted.length) => `Error: result (${count.toLocaleString('en-US')} characters) exceeds maximum allowed tokens. Output has been saved to ${path}.\nFormat: JSON\n`
files.set('original-spill.json', persisted)
const originalSpill = {result: spill('original-spill.json'), text: 'unusable model view'}
assert.strictEqual(await drive($, {tool: service + 'drive'}, async () => originalSpill), originalSpill)
assert.equal(reads.get('original-spill.json'), 1)

// Parent and child feedback returns intact before unrelated work is dispatched.
const savedFeedbackSpawn = spawn
spawn = async () => { throw Error('feedback must precede dispatch') }
const childFeedback = nativeResult({boundary: 'WAIT', hostWorkers: [worker('waiting-for-feedback')], children: [feedbackView('child-run', 'Original technical child report')]})
assert.strictEqual(await drive($, {tool: service + 'drive'}, async () => childFeedback), childFeedback)
spawn = savedFeedbackSpawn

// A new invocation carries the exact source selected after the explanation.
const feedbackSources = [
  {runId: 'parent-run', request: 'original-ask', revision: '1'},
  {runId: 'parent-run', request: 'original-ask', revision: '2'},
]
const currentFeedback = (source, text) => ({boundary: 'HOST_FEEDBACK', run: {runId: 'parent-run'}, feedback: text, feedbackSources: [source]})
const currentViews = [nativeResult(currentFeedback(feedbackSources[0], '当前处理说明')), nativeResult(currentFeedback(feedbackSources[1], '更新后的处理说明')), nativeResult({boundary: 'ASK'})]
for (let index = 0; index < currentViews.length; index++) {
  const presentation = index === 0 ? undefined : [{source: feedbackSources[index - 1]}]
  const event = {tool: service + 'drive', root: 'original-root', run: 1, ...(presentation ? {presentation} : {})}
  const returned = await drive($, event, async input => {
    assert.equal(input, event)
    assert.deepEqual(input.presentation, presentation)
    return currentViews[index]
  })
  assert.strictEqual(returned, currentViews[index])
}
assert.equal(hiddenFeedback, 0)
assert.equal(automaticContinuation, 0)

// A reply route stays bound while the same native consumer dispatches work.
{
  const savedSpawn = spawn, savedTool = tool
  const source = {kind: 'native-reply', runId: 'original-run', requestId: 'original-request', replyDigest: 'original-reply'}
  spawn = async request => {
    await appendInput('reply-child', request.prompt)
    return {agentId: 'reply-child'}
  }
  tool = async request => {
    assert.equal(request.tool, service + 'drive')
    assert.deepEqual(request.presentation, [{source}])
    return nativeResult({boundary: 'WAIT', feedbackSources: [source]})
  }
  const response = await drive($, {tool: service + 'drive', presentation: [{source}]}, async () => nativeResult({boundary: 'HOST_WORKER', feedbackSources: [source], hostWorkers: [worker('reply-route')]}))
  assert.deepEqual(JSON.parse(response.result.data[0].text).feedbackSources, [source])
  spawn = savedSpawn
  tool = savedTool
}

// Model parameters never contribute native session identity.
for (const plugin of ['engine', 'another-plugin']) {
  await generic($, {tool: service + 'drive', origin: {plugin: 'formal-gates'}, source: {session: 'model', plugin: 'formal-gates'}}, Object.assign(async event => {
    assert.deepEqual(event.source, {session: 'original-parent'})
    return nativeResult({boundary: 'ASK'})
  }, {origin: {plugin}}))
}

// Incomplete native data and ordinary native errors retain their error boundaries.
tool = async () => { automaticContinuation++; throw Error('feedback was not ready') }
for (const [original, message] of [
  [{result: spill('original-spill.json', persisted.length + 1)}, /incomplete/],
  [{result: spill('original-spill.json') + 'Note: the saved file contains only the first 10 bytes'}, /truncated/],
  [{result: '{"boundary":'}, /JSON/],
  [{deny: 'original permission denied'}, /original permission denied/],
]) {
  await assert.rejects(drive($, {tool: service + 'drive'}, async () => original), message)
}
const originalRead = read
read = async path => { assert.equal(path, 'unreadable-spill.json'); throw Error('original native payload cannot be read') }
await assert.rejects(drive($, {tool: service + 'drive'}, async () => ({result: spill('unreadable-spill.json')})), /original native payload cannot be read/)
read = originalRead
assert.equal(automaticContinuation, 0)

// Native append and surface availability never decide the feedback boundary.
for (const appendResult of [undefined, {}, {deny: 'original notice declined'}]) {
  $.session.append = appendResult === undefined ? undefined : async () => { hiddenFeedback++; return appendResult }
  for (const surfaces of [undefined, async () => [], async () => { throw Error('surface query must not run') }]) {
    $.session.surfaces = surfaces
    for (const original of [nativeResult(feedbackView()), nativeResult(currentFeedback(feedbackSources[0], '当前处理说明'))]) {
      assert.strictEqual(await drive($, {tool: service + 'drive'}, async () => original), original)
    }
  }
}
assert.equal(hiddenFeedback, 0)
assert.equal(automaticContinuation, 0)

// Both native hook orders and held-ancestor filtering keep source local.
const injected = {session: 'model-session', plugin: 'formal-gates'}
for (const order of ['generic-outer', 'drive-outer', 'generic-held']) {
  let initialCalls = 0
  let forwardedCalls = 0
  let reentrySource
  const initial = {tool: service + 'drive', root: 'original-root', run: 1, origin: {plugin: 'formal-gates'}, source: injected}
  const engineOrigin = {plugin: 'engine'}
  const pluginOrigin = {plugin: 'formal-gates'}
  spawn = async request => { await appendInput('child-hook-' + order, request.prompt); return {agentId: 'child-hook-' + order} }
  const originalNext = Object.assign(async event => {
    initialCalls++
    assert.deepEqual(event.source, {session: 'original-parent'})
    return nativeResult({hostWorkers: [worker('hook-' + order)]})
  }, {origin: engineOrigin})
  tool = async request => {
    assert.equal(request.tool, service + 'drive')
    assert.equal(request.root, initial.root)
    assert.equal(request.run, initial.run)
    const accept = Object.assign(async event => {
      forwardedCalls++
      assert.deepEqual(event.source, {session: 'original-parent'})
      reentrySource = event.source
      return nativeResult({boundary: 'ASK'})
    }, {origin: pluginOrigin})
    return order === 'generic-held' ? accept(request) : generic($, request, accept)
  }
  if (order === 'generic-outer' || order === 'generic-held') {
    await generic($, initial, Object.assign(event => drive($, event, originalNext), {origin: engineOrigin}))
  } else if (order === 'drive-outer') {
    await drive($, initial, Object.assign(event => generic($, event, originalNext), {origin: engineOrigin}))
  }
  assert.equal(initialCalls, 1)
  assert.equal(forwardedCalls, 1)
  assert.notEqual(reentrySource, injected)
}

// An original signed interruption takes precedence over output and new work.
$.session.surfaces = async () => { throw Error('interruption must precede output') }
$.session.append = async () => { throw Error('interruption must precede append') }
spawn = async () => { throw Error('interruption and feedback must precede dispatch') }
const afterInterruption = nativeResult({...feedbackView(), hostWorkers: [worker('feedback-after-stop')]})
const interruptionOrder = []
tool = async request => {
  if (request.tool === 'TaskStop') { interruptionOrder.push('stop'); return nativeReturn }
  assert.equal(request.tool, service + 'drive')
  interruptionOrder.push('observe')
  return afterInterruption
}
const interruptedFeedback = nativeResult({...feedbackView(), hostActions: [control], hostWorkers: [worker('feedback-before-stop')]})
assert.strictEqual(await drive($, {tool: service + 'drive'}, async () => interruptedFeedback), afterInterruption)
assert.deepEqual(interruptionOrder, ['stop', 'observe'])

// A real native reply always returns before feedback, dispatch or interruption.
{
  const reply = {runId: 'original-run', requestId: 'original-request', callId: 'original-call', action: 'cancel', choice: '', reason: '  原始取消说明。\n保留原空白。  ', accepted: false, delivery: 'unknown'}
  const route = {kind: 'native-reply', runId: reply.runId, requestId: reply.requestId, replyDigest: 'original-route'}
  const pending = {boundary: 'HOST_FEEDBACK', feedback: '实际待处理说明', feedbackSources: [route], hostWorkers: [worker('reply-pending')], hostActions: [control]}
  const views = [
    {isError: true, text: 'native confirmation cancelled', result: {mcpMeta: {structuredContent: {boundary: 'BLOCKED', userReply: reply}}, data: [{type: 'text', text: 'native confirmation cancelled'}]}},
    {isError: true, text: 'native confirmation cancelled', result: {data: [{type: 'text', text: JSON.stringify({boundary: 'BLOCKED', userReply: reply})}]}},
    nativeResult({...pending, boundary: 'USER_REPLY', userReply: reply}),
    nativeResult({...pending, children: [{boundary: 'USER_REPLY', userReply: reply}]}),
  ]
  let sideEffects = 0
  spawn = async () => { sideEffects++; throw Error('reply must precede dispatch') }
  tool = async () => { sideEffects++; throw Error('reply must precede reentry or interruption') }
  $.session.append = async () => { sideEffects++; throw Error('reply must precede feedback') }
  for (const original of views) {
    assert.strictEqual(await drive($, {tool: service + 'drive'}, async () => original), original)
    assert.equal(sideEffects, 0, 'a native reply triggered feedback, dispatch or continuation')
  }
  await assert.rejects(drive($, {tool: service + 'drive'}, async () => ({isError: true, text: 'ordinary native failure', result: {mcpMeta: {structuredContent: {boundary: 'BLOCKED'}}}})), /ordinary native failure/)
  assert.equal(sideEffects, 0)
}
console.log('PASS: native ownership, parallel dispatch, cancellation, continuation, feedback, child scope and native spill readback')
