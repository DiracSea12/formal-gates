// Original DSH creation, observation and exact operations cross the Go reverse transport.
import assert from 'node:assert/strict'
import { join } from 'node:path'
import { copyFileSync, mkdirSync, readFileSync, writeFileSync, existsSync, statSync } from 'node:fs'
import fs from 'node:fs'
import { syncBuiltinESMExports } from 'node:module'
import { writeNativeChildStart } from './dsh_native_child_fixture.mjs'
import { loadDshPlugin, nativeChildFixtureLoader } from './dsh_plugin_fixture.mjs'

const append = fs.appendFileSync
let interruptUsageAppend = false
fs.appendFileSync = (path, value, ...options) => {
  if (interruptUsageAppend && typeof path === 'string' && path.endsWith('native-events.jsonl')) {
    interruptUsageAppend = false
    append(path, Buffer.from(value).subarray(0, 20), ...options)
    throw Error('original usage write interrupted after a partial append')
  }
  return append(path, value, ...options)
}
syncBuiltinESMExports()
const {apply} = await loadDshPlugin()

const home = process.argv[2]
const registered = [], effects = [], listeners = new Map(), agentsById = new Map(), persisted = new Map()
const calls = { starts: 0, injected: 0, restrictions: [], parentChanges: 0, observationsReleased: 0, writerProbes: 0, snapshots: 0 }
const capturedRanges = []
let feedbackMessages = 0
const on = (name, fn) => {
  const handlers = listeners.get(name) ?? []
  handlers.push(fn); listeners.set(name, handlers)
  return () => { const index = handlers.indexOf(fn); if (index >= 0) handlers.splice(index, 1) }
}
const emit = (name, ...args) => { for (const fn of [...listeners.get(name) ?? []]) fn(...args) }
const sessionFor = (id, parentSession) => {
  const events = []
  return {id, header: {version: 4, id, cwd: home, parentSession, origin: parentSession ? 'subagent' : undefined, isSeeded: false}, inheritedEventCount: 0,
    get approvalOverride() { return events.findLast(event => event.type === 'approval/policy')?.data.policy },
    get seq() { return events.length }, snapshotEvents(from = 0, to = events.length) { calls.snapshots++; capturedRanges.push({id, from, to}); return events.slice(from, to) }, append(type, data) { const event = {seq: events.length, type, data}; events.push(event); emit('session/event', this, event) }}
}
const executor = {describe: definitions => ({schemas: definitions})}
const toolSet = {view: () => new Map(registered.map(tool => [tool.name, tool]))}
const tools = {
  get: name => registered.find(tool => tool.name === name),
  executable: (name, _agent, admission) => admission?.view().get(name),
  definitions: (_agent, admission) => admission ? [...admission.view().values()] : registered,
  selectExecutor: () => executor,
  restrict(filter) { calls.restrictions.push(filter); return () => {} },
  guard(check) { assert.equal(typeof check, 'function'); return () => {} },
}
const warnings = []
const scope = {get: name => services[name], on, effect: fn => effects.push(fn), logger: {warn(message) { warnings.push(message) }}, tools}
const parent = {id: 'actual-parent', session: sessionFor('actual-parent'), ctx: scope, inbox: {nextStep: []},
  inject(message) { this.inbox.nextStep.push(message) }}
const feedbackFixture = join(home, 'dsh-feedback.json')
const feedbackFor = (executionId, eventId, duration) => ({boundary: 'BLOCKED',
  feedback: `${executionId}: 原 SDK 错误，已持续 ${duration}。最后 running，已有原结果及副作用，已试连接，使用原父 operations 恢复。`,
  feedbackSources: [{kind: 'execution-observation', runId: 'run', executionId, eventId, source: `original-${eventId}.json`}],
})
const publishFeedback = (feedbackDeliveries = [], onEnded = {}, runs = {}) => writeFileSync(feedbackFixture, JSON.stringify({runs, onEnded, feedbackDeliveries}))
publishFeedback()
const input = {id: 'original-user-input', role: 'user', source: {kind: 'user'}, content: [{type: 'text', text: '原父保持本轮真实输入'}]}
const enter = () => ({kind: 'enter', messages: [input], startsRequestSeries: true})
const step = async (next = enter, signal = new AbortController().signal, claim = []) => {
  for (const message of claim) emit('agent/inbox/claimed', {agent: parent, message, turn: 1})
  for (const assemble of listeners.get('system-prompt/assemble') ?? []) {
    await assemble({}, {agent: parent, signal, toolSet}, async () => {})
  }
  const handlers = [...listeners.get('agent/pre-step') ?? []]
  const proceed = index => index === handlers.length ? next() : handlers[index]({agent: parent, signal, messages: [input, ...claim], turn: 1}, () => proceed(index + 1))
  return proceed(0)
}
const admitStep = decision => {
  assert.equal(decision.kind, 'enter')
  assert.equal(decision.startsRequestSeries, true)
  assert.equal(decision.messages[0], input)
  for (const message of decision.messages) parent.session.append('user/message', message)
  parent.session.append('turn/end', {turn: 1, reason: {kind: 'completed'}})
}
const assertDelivery = (message, view) => {
  assert(message, 'the original parent step did not include the workflow feedback')
  assert.deepEqual(message.content, [{type: 'text', text: view.feedback}])
  assert.deepEqual(message.source, {kind: 'formal-gates', feedbackSources: view.feedbackSources})
}
const waitFor = async check => {
  for (let retry = 0; retry < 400; retry++) {
    if (check()) return
    await new Promise(resolve => setTimeout(resolve, 5))
  }
  throw Error('original callback did not reach DSH')
}
agentsById.set(parent.id, parent)
const presets = {
  current(session) { return session.approvalOverride === 'never' ? 'custom' : 'workspace-write' },
  resolve(name) { assert.equal(name, 'workspace-write'); return {sandbox: 'workspace-write', approval: 'ask'} },
  set(session, name) { if (session === parent.session) calls.parentChanges++; session.append('permission/preset', {preset: name}); session.append('approval/policy', {policy: 'ask'}) },
}
const agents = {get: id => agentsById.get(id)}
const subagents = {
  getProvider(name) { assert.equal(name, 'spawn'); return {capabilities: {agentOptions: true}, name, inheritsParentContext: false, prepareContinuable() {}} },
  async startActivation(spec) {
    calls.starts++
    assert.equal(spec.request.parent, parent)
    assert.equal(spec.parent, parent)
    assert.equal(spec.prompt, spec.request.prompt)
    assert.equal(spec.cwd, spec.request.cwd)
    assert.equal(spec.agentOptions, spec.request.agentOptions)
    assert.equal(spec.provider, 'spawn')
    assert.equal(spec.delivery, 'caller')
    assert.equal(spec.request.cwd, home)
    assert.deepEqual(spec.request.agentOptions, {provider: 'route-provider', model: 'route-model', reasoningEffort: 'high'})
    assert(spec.signal instanceof AbortSignal)
    assert.equal(agents.get(spec.childId), undefined)
    const result = Promise.withResolvers()
    const child = {id: spec.childId, session: sessionFor(spec.childId, parent.id), ctx: scope, status: 'running', signal: spec.signal,
      steered: [], steer(message) { this.steered.push(message) },
      inject(message) { calls.injected++; this.session.append('agent/inbox/enqueued', {message}); this.injected = message }}
    const info = {id: child.id, runId: 'activation-' + calls.starts, local: true, provider: spec.provider}
    let closed
    child.finish = reason => closed ??= (async () => {
      child.session.append('assistant/message', {content: [{type: 'text', text: 'original final ' + child.id}], usage: {inputTokens: 7, outputTokens: 2}})
      child.session.append('turn/end', {turn: 0, reason: {kind: reason === 'completed' ? 'completed' : 'aborted'}})
      agentsById.delete(child.id)
      emit('agent/disposed', {agent: child})
      await child.beforeEnd?.()
      emit('subagent/end', {...info, stopReason: reason})
      result.resolve({stopReason: reason})
    })()
    agentsById.set(child.id, child); persisted.set(child.id, child)
    child.session.append('approval/policy', {policy: 'never', source: 'delegation'})
    emit('agent/created', {agent: child})
    child.session.append('turn/start', {turn: 0})
    child.session.append('subagent/descriptor', {version: 3, mode: 'continuable'})
    child.session.append('user/message', {id: 'input-' + child.id, role: 'user', content: spec.request.prompt})
    emit('subagent/start', info)
    return {childId: child.id, messageId: 'input-' + child.id, result: result.promise, dispose: () => child.finish('aborted')}
  },
}
const services = {subagents, agents, permissionPresets: presets, tools,
  sandboxPolicy: {resolve: ({session}) => ({mode: 'workspace-write', workspaceRoot: session.header.cwd})},
  sandbox: {confine: (argv, policy) => ({argv: [process.execPath, '--workspace', policy.workspaceRoot, '--mode', policy.mode, '--', ...argv]})},
  approval: {config: {policy: 'ask'}, overrideOf: session => session.approvalOverride},
  sessionPersistence: {locate(header) { return {path: join(home, header.id + '.jsonl')} }, open() { calls.writerProbes++; throw Error('in-memory activation must retain its SDK lifecycle') }},
  loader: nativeChildFixtureLoader(scope, value => {
    const id = value.source.feedbackSources ? 'native-feedback-' + (++feedbackMessages) : 'native-message-' + (calls.injected + 1)
    return {id, role: 'user', ...value}
  }),
  sessionQuery: {async observeSession(id) { const child = persisted.get(id); assert(child); return {header: child.session.header, [Symbol.dispose]() { calls.observationsReleased++ }} }},
}
const ctx = {logger: scope.logger, on, effect: fn => effects.push(fn), get: scope.get, tools: {register(tool) { registered.push(tool); return () => {} }}, inject(_names, fn) { return fn(this) }}
apply(ctx, {provider: 'deepseek-harness'})
for (let i = 0; !registered.some(tool => tool.name === 'drive') && i < 400; i++) await new Promise(resolve => setTimeout(resolve, 5))
const drive = registered.find(tool => tool.name === 'drive')
assert(drive)
const invoke = async operation => {
  const response = await drive.execute(operation, {agent: parent, signal: new AbortController().signal, toolSet})
  if (response.isError) throw Error(response.content[0].text)
  return JSON.parse(response.content[0].text)
}
const requestFor = (label, nativeCommands = false) => writeNativeChildStart({
  execution: {runId: 'run', task: 'work/agent', generation: 1, attemptId: label, executionId: label}, actionId: label,
  parent: parent.id, locator: 'execution-' + label, directory: join(home, label), workspace: home,
  choice: {model: '["route-provider","route-model"]', reasoningEffort: 'high'},
  prompt: 'complete issued material ' + label + '\noriginal final line 中文', nativeCommands,
})
let unloading
const contextCall = '{"operation":"workspace","arguments":{"action":"context"}}'
try {
  const first = requestFor('first'), sibling = requestFor('sibling')
  const start = await invoke(first)
  assert.equal(start.kind, 'started'); assert.deepEqual(start.execution, first.execution)
  first.reference = start.reference
  sibling.reference = (await invoke(sibling)).reference
  assert.equal(calls.starts, 2)
  assert.deepEqual(calls.restrictions, [{allow: ['worker']}, {allow: ['worker']}])
  const publication = () => [first.reference.payload.transcript, first.reference.payload.usageTranscript].map(path => {
    const {ino, mtimeNs} = statSync(path, {bigint: true})
    return {ino, mtimeNs, bytes: readFileSync(path)}
  })
  const originalPublication = publication()
  const previousSnapshots = calls.snapshots
  for (let repeat = 0; repeat < 4; repeat++) assert.equal((await invoke(first)).kind, 'running')
  assert.equal(calls.snapshots, previousSnapshots)
  assert.deepEqual(publication(), originalPublication)
  assert.equal(calls.starts, 2)
  await assert.rejects(invoke({...first, parent: 'other-parent'}), /original live parent/)
  const child = agents.get(first.locator)
  for (const handler of [...listeners.get('agent/pre-step') ?? []]) await handler({agent: child, turn: 0, signal: new AbortController().signal}, async () => {})
  assert(!readFileSync(first.reference.payload.transcript, 'utf8').includes('request/header'))
  child.session.append('request/header', {header: {config: {provider: 'route-provider', model: 'route-model', reasoningEffort: 'high'}}})
  child.session.append('assistant/message', {turn: 0, step: 1, usage: {inputTokens: 7, cacheReadTokens: 3, outputTokens: 2}})
  child.session.append('tool/call', {turn: 0, step: 1, callId: 'first-call', name: 'worker', arguments: contextCall})
  const worker = registered.find(tool => tool.name === 'worker')
  const execution = {agent: child, signal: new AbortController().signal, name: 'worker', callId: 'first-call', arguments: contextCall}
  const handlers = [...listeners.get('tools/pre-execute') ?? []]
  const dispatch = index => index === handlers.length ? worker.execute(JSON.parse(contextCall), execution) : handlers[index](execution, () => dispatch(index + 1))
  const firstReply = await dispatch(0)
  assert.equal(calls.snapshots, previousSnapshots + 1)
  const firstPublication = publication()
  assert.notDeepEqual(firstPublication[0].bytes, originalPublication[0].bytes)
  assert.notDeepEqual(firstPublication[1].bytes, originalPublication[1].bytes)
  for (const [index, current] of firstPublication.entries()) {
    const original = originalPublication[index]
    assert.equal(current.ino, original.ino, 'native evidence must append through its original file')
    assert.deepEqual(current.bytes.subarray(0, original.bytes.length), original.bytes, 'native evidence must preserve the exact prefix')
  }
  assert(capturedRanges.at(-1).from > 0, 'SDK read must consume only the new native events')
  assert.equal((await invoke(first)).kind, 'running')
  assert.equal(calls.snapshots, previousSnapshots + 1)
  assert.deepEqual(publication(), firstPublication)
  assert(!firstReply.isError, JSON.stringify(firstReply))
  assert.equal(JSON.parse(firstReply.content[0].text).prompt, 'complete issued material first\noriginal final line 中文')
  const captured = readFileSync(first.reference.payload.transcript, 'utf8').trim().split('\n').map(JSON.parse)
  assert.equal(captured[0].header.id, child.id)
  assert.equal(captured[0].header.parentSession, parent.id)
  assert.deepEqual(captured.find(row => row.event?.type === 'user/message').event.data.content, [{type: 'text', text: first.request.prompt}])
  assert.deepEqual(captured.find(row => row.event?.type === 'request/header').event.data.header.config, {provider: 'route-provider', model: 'route-model', reasoningEffort: 'high'})
  assert.deepEqual(captured.at(-1).event.data, {turn: 0, step: 1, callId: 'first-call', name: 'worker', arguments: contextCall})
  child.session.append('tool/result', {turn: 0, step: 1, message: {toolCallId: 'first-call', content: firstReply.content, isError: false}})
  child.session.append('tool/call', {turn: 0, step: 1, callId: 'repeated-call', name: 'worker', arguments: contextCall})
  execution.callId = 'repeated-call'
  const repeatedReply = await dispatch(0)
  assert(!repeatedReply.isError, JSON.stringify(repeatedReply))
  assert.equal(JSON.parse(repeatedReply.content[0].text).prompt, JSON.parse(firstReply.content[0].text).prompt)
  assert.equal(readFileSync(first.reference.payload.transcript, 'utf8').trim().split('\n').map(JSON.parse).at(-1).event.data.callId, 'repeated-call')
  assert(!readFileSync(sibling.reference.payload.transcript, 'utf8').includes('first-call'))
  const beforeIncomplete = publication()
  child.session.append('assistant/message', {turn: 0, step: 1, usage: {inputTokens: 2, outputTokens: 1}, content: [{type: 'text', text: 'original incremental usage'}]})
  interruptUsageAppend = true
  await assert.rejects(invoke({...first, operation:'observe'}), /original usage write interrupted/)
  const afterIncomplete = publication()
  assert.deepEqual(afterIncomplete[1].bytes, beforeIncomplete[1].bytes)
  assert.deepEqual(afterIncomplete[0].bytes.subarray(0, beforeIncomplete[0].bytes.length), beforeIncomplete[0].bytes)
  assert.equal((await invoke({...first, operation:'observe'})).kind, 'running')
  const retriedPublication = publication()
  assert.deepEqual(retriedPublication[0], afterIncomplete[0], 'usage retry must keep the already published transcript byte-for-byte')
  const usageBytes = retriedPublication[1].bytes
  assert.deepEqual(usageBytes.subarray(0, beforeIncomplete[1].bytes.length), beforeIncomplete[1].bytes)
  assert.match(usageBytes.subarray(beforeIncomplete[1].bytes.length).toString('utf8'), /original incremental usage/)
  const peerPid = JSON.parse(firstReply.content[0].text).peerPid
  const rejectedFront = feedbackFor(first.execution.executionId, 'pre-step-same-event', '1s')
  publishFeedback([rejectedFront])
  assert.deepEqual(await step(() => ({kind: 'reject'})), {kind: 'reject'})
  const cancellation = new AbortController()
  assert.deepEqual(await step(() => { cancellation.abort(); return enter() }, cancellation.signal), enter())
  const abandoned = await step()
  assertDelivery(abandoned.messages[1], rejectedFront)
  // The native turn cancelled after its waterfall and never appends user/message.
  parent.session.append('turn/end', {turn: 1, reason: {kind: 'aborted'}})
  const recoveredFront = await step()
  assertDelivery(recoveredFront.messages[1], rejectedFront)
  admitStep(recoveredFront)
  process.kill(peerPid)
  const alive = pid => { try { process.kill(pid, 0); return true } catch { return false } }
  for (let i = 0; alive(peerPid) && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 5))
  assert(!alive(peerPid))
  let reconnected
  try { reconnected = await invoke({...first, operation: 'observe'}) } catch (error) {
    assert.match(String(error), /control service closed/)
    reconnected = await invoke({...first, operation: 'observe'})
  }
  assert.equal(reconnected.kind, 'running')
  publishFeedback([feedbackFor(first.execution.executionId, 'pre-step-same-event', '10s')])
  assert.deepEqual(await step(), enter(), 'duration and MCP reconnection retain the admitted source identity')
  child.session.append('tool/call', {turn: 0, step: 1, callId: 'reconnected-call', name: 'worker', arguments: contextCall})
  execution.callId = 'reconnected-call'
  const reconnectedReply = await dispatch(0)
  assert(!reconnectedReply.isError, JSON.stringify(reconnectedReply))
  assert.notEqual(JSON.parse(reconnectedReply.content[0].text).peerPid, peerPid)
  assert.equal(JSON.parse(reconnectedReply.content[0].text).prompt, JSON.parse(firstReply.content[0].text).prompt)
  const reconnectedSnapshot = readFileSync(first.reference.payload.transcript, 'utf8').trim().split('\n').map(JSON.parse)
  assert.equal(reconnectedSnapshot.at(-1).event.data.callId, 'reconnected-call')
  assert.equal(calls.starts, 2, 'reconnecting the service must reuse the original native owner and activations')
  console.log(JSON.stringify({firstCallPrompt: JSON.parse(firstReply.content[0].text).prompt, firstCallSnapshot: captured,
    reconnectedCall: reconnectedSnapshot.at(-1), nativeActivations: calls.starts}))
  const sent = await invoke({...first, operation: 'send', messageId: 'business-message', message: 'original message'})
  assert.equal(sent.kind, 'message-accepted'); assert.equal(sent.deliveryId, 'native-message-1')
  assert.equal(child.injected.content[0].text, 'original message')
  assert.deepEqual(child.injected.source, {kind: 'formal-gates', messageId: 'business-message'})
  assert.equal(calls.starts, 2, 'send cannot create or wake an activation')
  const stopTurn = async (agent, answer) => {
    writeFileSync(feedbackFixture, JSON.stringify({stopping: {[agent.id]: answer}}))
    for (const handler of [...listeners.get('agent/turn-stopping')]) {
      assert.equal(await handler({agent, turn: 0, signal: new AbortController().signal}), undefined, 'a returned value would keep later listeners from the stopping turn')
    }
    return agent.steered.splice(0).map(({content, source}) => ({content, source}))
  }
  const goOn = {decision: 'block', reason: '还没有提交结果。请调用 worker submit。'}
  assert.deepEqual(await stopTurn(child, goOn), [{content: [{type: 'text', text: goOn.reason}], source: {kind: 'formal-gates'}}])
  assert.deepEqual(await stopTurn(child, undefined), [])
  assert.deepEqual(await stopTurn(child, {error: 'original workflow state unavailable'}), [], 'a failed service call leaves the completed turn as it is')
  assert.match(warnings.at(-1), /original workflow state unavailable/)
  const outsider = {id: 'child-of-the-user', steered: [], steer: child.steer}
  assert.deepEqual(await stopTurn(outsider, goOn), [], 'a child outside the workflow stops as the host decides')
  const detached = Promise.withResolvers(), releaseEnd = Promise.withResolvers()
  const nextEntered = Promise.withResolvers(), nextReleased = Promise.withResolvers()
  const front = feedbackFor(first.execution.executionId, 'racing-background-event', '20s')
  const callback = feedbackFor(first.execution.executionId, 'racing-background-event', '21s')
  publishFeedback([front], {[first.execution.executionId]: callback})
  const simultaneous = step(async () => { nextEntered.resolve(); await nextReleased.promise; return enter() })
  await nextEntered.promise
  child.beforeEnd = async () => { detached.resolve(); await releaseEnd.promise }
  const finishing = child.finish('completed')
  await detached.promise
  assert.equal((await invoke({...first, operation: 'observe'})).kind, 'unobservable')
  assert.equal(calls.writerProbes, 0, 'a pending SDK terminal must not be replaced by writer evidence')
  releaseEnd.resolve()
  await finishing
  await waitFor(() => parent.inbox.nextStep.length === 1)
  assertDelivery(parent.inbox.nextStep[0], callback)
  nextReleased.resolve()
  assert.deepEqual(await simultaneous, enter(), 'front and background may not duplicate the same pending native source')
  const claimed = parent.inbox.nextStep.splice(0)
  const claimedDecision = await step(() => ({...enter(), messages: [input, ...claimed]}), undefined, claimed)
  assert.deepEqual(claimedDecision.messages, [input, ...claimed], 'a claimed SDK message is still owned by its current turn')
  admitStep(claimedDecision)
  const ended = await invoke({...first, operation: 'observe'})
  assert.equal(ended.kind, 'ended'); assert.equal(ended.cause, 'completed')
  assert.match(readFileSync(ended.reference.payload.transcript, 'utf8'), /original final execution-first/)
  assert.match(readFileSync(ended.reference.payload.transcript, 'utf8'), /turn\/end/)
  assert.match(readFileSync(ended.reference.payload.transcript, 'utf8'), /reconnected-call/)
  assert.equal(agents.get(first.locator), undefined)
  assert.equal((await invoke({...sibling, operation: 'observe'})).kind, 'running')
  const newFault = feedbackFor(first.execution.executionId, 'fault-after-recovery', '1s')
  newFault.feedbackSources[0].since = '2026-11-18T16:00:00Z'
  const siblingFault = feedbackFor(sibling.execution.executionId, 'fault-after-recovery', '1s')
  const newSource = feedbackFor(sibling.execution.executionId, 'fault-after-recovery', '2s')
  newSource.feedbackSources[0].source = 'distinct-original-source.json'
  publishFeedback([newFault, siblingFault, newSource], {}, {run: {children: {unrelated: feedbackFor('foreign', 'foreign-event', '1s')}}})
  assert.deepEqual(await step(() => { agentsById.set(parent.id, {...parent}); return enter() }), enter(), 'a re-created native parent cannot receive the old agent’s feedback')
  agentsById.set(parent.id, parent)
  const distinct = await step()
  assert.equal(distinct.messages.length, 4)
  for (const [index, view] of [newFault, siblingFault, newSource].entries()) assertDelivery(distinct.messages[index + 1], view)
  admitStep(distinct)
  assert.deepEqual(await step(), enter(), 'an admitted source never feeds itself on subsequent pre-steps')
  assert.equal(agents.get(sibling.locator).status, 'running')
  assert.equal(agents.get(sibling.locator).injected, undefined)
  publishFeedback()
  assert.deepEqual(await step(), enter(), 'available original execution produces no outage message')
  const recurring = feedbackFor(first.execution.executionId, 'fault-after-recovery', '1s')
  recurring.feedbackSources[0].since = '2026-11-18T16:30:00Z'
  publishFeedback([recurring])
  const recurred = await step()
  assert.equal(recurred.messages.length, 2)
  assertDelivery(recurred.messages[1], recurring)
  admitStep(recurred)
  publishFeedback()
  const stopped = await invoke({...sibling, operation: 'stop', controlRequestId: 'stop-request'})
  assert.equal(stopped.kind, 'ended')
  assert.equal(agents.get(sibling.locator), undefined)
  const developer = requestFor('developer', true)
  developer.reference = (await invoke(developer)).reference
  assert.deepEqual(calls.restrictions.at(-1).allow.sort(), ['drive', 'worker'])
  assert.equal(calls.parentChanges, 0)
  await agents.get(developer.locator).finish('completed')
  await new Promise(resolve => setTimeout(resolve, 20))
  for (const operation of [first, sibling, developer]) assert.equal(existsSync(join(operation.directory, 'native-callback-error.json')), false)
  unloading = requestFor('owner-lifetime')
  unloading.reference = (await invoke(unloading)).reference
  assert(agents.get(unloading.locator))
} finally {
  for (const effect of [...effects].reverse()) { const cleanup = effect(); if (typeof cleanup === 'function') await cleanup() }
}
assert.equal(agents.get(unloading.locator), undefined)
assert.equal(JSON.parse(readFileSync(join(unloading.directory, 'native-activation.json'), 'utf8')).end.stopReason, 'aborted')
assert.equal(existsSync(join(unloading.directory, 'native-callback-error.json')), false)
if (process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT) {
  const destination = process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT
  mkdirSync(destination, {recursive: true})
  copyFileSync(feedbackFixture + '.jsonl', join(destination, 'dsh-feedback-mcp.jsonl'))
  writeFileSync(join(destination, 'dsh-feedback-parent-events.json'), JSON.stringify(parent.session.snapshotEvents()))
}
console.log('PASS original execution, parent, model, policy, send, terminal contents, exact stop and owner unload over reverse transport')
console.log('PASS original feedback source, native admission, cancellation, reconnection, front/background deduplication, and sibling continuation')
