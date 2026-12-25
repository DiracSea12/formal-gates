// Verify the issued operation boundary against the native Claude Mod methods.
import assert from 'node:assert/strict'
import {AsyncLocalStorage} from 'node:async_hooks'
import {createHash} from 'node:crypto'
import {readFileSync} from 'node:fs'
import {recordEvidence} from './claude_worker_evidence_fixture.mjs'
const source = readFileSync(new URL('../claude_worker.js', import.meta.url), 'utf8')
const service = 'mcp__plugin_formal-gates_formal-gates__'
const operation = (name, kind = 'start') => ({execution: {runId: 'run-' + name, task: 'work/' + name, generation: 1, attemptId: 'attempt-' + name, executionId: 'execution-' + name}, operation: kind, provider: 'claude-code', parent: 'parent', locator: name, directory: '/job/' + name, workspace: '/project', material: {actionId: 'action-' + name}, choice: {model: 'original-model', reasoningEffort: 'high'}, requestDigest: 'digest-' + name, request: {engine: {root: '/project'}, prompt: 'original prompt ' + name}})
function assertOperationFailure(input, original, reason) {
  assert.equal(input.operation, 'observe')
  assert.deepEqual(input.execution, original.execution)
  assert.equal(input.root, original.request.engine.root)
  assert.equal(input.runId, original.execution.runId)
  assert.deepEqual(input.observation, {execution: original.execution, requestDigest: original.requestDigest, reason,
    operation: original.operation, messageId: original.messageId, controlRequestId: original.controlRequestId,
    reference: original.reference ?? {provider: '', payload: null}, source: JSON.stringify({operation: original.operation, error: reason})})
}
const operationFailure = observation => observation !== undefined && observation.kind === undefined && observation.operation !== undefined
let serial = 0
async function fixture(files = new Map(), parent = 'parent', originalRoot = '/original', childPrefix = 'child-') {
  const {register} = await import('data:text/javascript;base64,' + Buffer.from(source + '\n//' + serial++).toString('base64'))
  const hooks = []
  register((event, filter, handler) => {
    const matcher = handler ? filter : undefined
    assert(matcher || !hooks.some(value => value.event === event && !value.filter), 'a native event permits only one unfiltered hook')
    hooks.push({event, filter: matcher, handler: handler ?? filter})
  })
  const frames = new AsyncLocalStorage(), origins = new Map()
  const hook = name => ($, event, next, origin) => {
    const inherited = origin ?? (['turn.start', 'turn.step', 'tool.call'].includes(name) ? origins.get(event.agentId) ?? [] : [])
    const matching = hooks.filter(value => value.event === name && !inherited.includes(value) &&
      Object.entries(value.filter ?? {}).every(([key, pattern]) => typeof event[key] === 'string' && pattern.test(event[key])))
    const invoke = (index, input) => {
      if (index === matching.length) return next(input)
      const frame = {inherited, registration: matching[index]}
      const continuation = Object.assign(forwarded => invoke(index + 1, forwarded), {origin: {plugin: inherited.length ? 'formal-gates' : 'engine'}})
      const result = frames.run(frame, () => matching[index].handler($, input, continuation))
      if (!result?.[Symbol.asyncIterator]) return result
      return {next: value => frames.run(frame, () => result.next(value)),
        return: value => frames.run(frame, () => result.return(value)),
        throw: error => frames.run(frame, () => result.throw(error)), [Symbol.asyncIterator]() {return this}}
    }
    return invoke(0, event)
  }
  const registry = new Map(), issued = new Map(), calls = [], delivery = []
  const references = new Map()
  const acknowledge = (args, result = {operations: []}) => {
    if (!args.observation) return result
    const original = issued.get(JSON.stringify(args.execution))
    assert(original, 'a native observation must belong to an issued original operation')
    if (args.observation.reference?.payload?.session) references.set(JSON.stringify(args.execution), args.observation.reference)
    const operations = args.observeOnly ? [] : [...(result.operations ?? [])]
    const reference = references.get(JSON.stringify(args.execution)) ?? original.reference ?? {provider: '', payload: null}
    const binding = {reference, released: ['ended', 'start-failed'].includes(args.observation.kind), running: args.observation.kind === 'running'}
    return {...result, operations, binding,
      acceptance: {kind: 'EXECUTION_OBSERVATION', status: 'ACCEPTED', actionId: original.material.actionId, eventId: args.observation.eventId}}
  }
  let reply = async args => ({result: acknowledge(args)})
  let beforeModel = async () => {}
  let responseNumber = 0, nativeCallNumber = 0
  const publish = (result, text = '', error = '') => {
    for (const operation of result?.operations ?? []) issued.set(JSON.stringify(operation.execution), operation)
    const body = JSON.stringify({result, text, error})
    const payloads = []
    // Each fixture part is independently below the official byte limit.
    // String iteration preserves Unicode characters at each boundary.
    let part = '', size = 0
    for (const character of body) {
      if (size + Buffer.byteLength(character) > 1024 * 1024) {
        const path = '/responses/payload-' + responseNumber++
        files.set(path, part)
        payloads.push(path)
        part = ''; size = 0
      }
      part += character
      size += Buffer.byteLength(character)
    }
    const path = '/responses/payload-' + responseNumber++
    files.set(path, part)
    payloads.push(path)
    return JSON.stringify({payloads})
  }
  // The service holds the facts of a finished call until the plugin asks for
  // them by the call's identity. One still running has none to hand over.
  const held = new Map()
  let handOver = facts => publish(facts)
  const $ = {
    env: {get: async () => undefined},
    prompt: {submit: async request => {
      assert.deepEqual(Object.keys(request), ['text'])
      calls.push(['submit', request])
      delivery.push({message: {type: 'user', content: [{type: 'text', text: request.text}]}})
      return {text: request.text, origin: {kind: 'plugin', name: 'formal-gates'}}
    }},
    state: {get: async ref => (assert.deepEqual(ref, {plugin: 'engine', key: 'mode'}), {value: 'bypassPermissions', version: 1})},
    session: {id: async () => parent, cwd: async () => '/project', send: async request => { calls.push(['send', request]); return {isDelivered: true} }, append: async request => {
      assert.deepEqual(Object.keys(request), ['message'], 'feedback must target the original main conversation')
      assert.equal(request.message.type, 'user')
      assert(request.message.content.every(block => block.type === 'text'))
      delivery.push(request)
      return {message: {...request.message, role: 'user', isMeta: true}, uuid: 'append-' + delivery.length}
    }},
    fs: {exists: async path => files.has(path), read: async path => {
      if (!files.has(path)) throw new Error('Missing original file: ' + path)
      if (Buffer.byteLength(files.get(path), 'utf8') > 4 * 1024 * 1024) throw new Error('File exceeds fs.read 4 MiB limit')
      return files.get(path)
    }, write: async (path, body) => files.set(path, body)},
    mcp: {connect: async name => { assert.equal(name, 'formal-gates'); return {server: 'connection'} }, call: async (connection, name, args) => {
      assert.equal(connection, 'connection'); assert.equal(name, 'worker'); assert.deepEqual(args.source, {session: parent, permissionMode: 'bypassPermissions'})
      const frame = frames.getStore()
      const origin = frame ? [...frame.inherited, frame.registration] : []
      const response = await hook('tool.call')($, {...args, tool: service + name, tool_use_id: 'toolu_plugin_' + nativeCallNumber++}, async input => {
        const {tool, tool_use_id, agentId, consent, requestMeta, $shadowed, ...arguments_} = input
        assert.equal(tool, service + name)
        if (args.operation === 'operations' && args.arguments?.call) {
          const facts = held.get(args.arguments.call) ?? null
          held.delete(args.arguments.call)
          return {text: facts ? handOver(facts) : publish(null), result: {}}
        }
        calls.push([args.operation === 'record' ? 'record' : 'worker', arguments_])
        const original = args.operation === 'record'
          ? {result: recordEvidence(files, arguments_, issued.get(JSON.stringify(args.execution)))}
          : await reply(arguments_)
        return {text: publish(original.result, original.text, original.error), result: {}}
      }, origin)
      if (response.deny) throw new Error(response.deny)
      return {content: [{type: 'text', text: response.text}], isError: response.isError ?? false}
    }},
    agent: {
      list: async () => [...registry.values()],
      register: async spec => { assert.match(spec.name, /^[A-Za-z0-9_-]{1,64}$/); calls.push(['register', spec]); return {agent: 'formal-gates:' + spec.name} },
      spawn: async request => {
        calls.push(['spawn', request]); const name = request.subagentType.slice('formal-gates:'.length), id = childPrefix + name
        const frame = frames.getStore()
        origins.set(id, [...frame.inherited, frame.registration])
        registry.set(id, {id, type: request.subagentType, status: 'running'})
        await hook('turn.start')($, {agentId: id, turnId: 'turn-' + id, text: request.prompt}, async () => ({}))
        await hook('classic.SubagentStart')($, {session_id: parent, agent_type: request.subagentType, agent_id: id, transcript_path: originalRoot + '/parent.jsonl'}, async () => ({}))
        assert(!calls.some(([method, args]) => method === 'worker' && args.observation?.reference?.payload?.session === id), 'a creation hook without provenance must not register a worker')
        registry.get(id).spawnedBy = 'formal-gates'
        files.set(originalRoot + '/parent/subagents/agent-' + id + '.jsonl', JSON.stringify({type: 'user', uuid: 'input-' + id, sessionId: parent, agentId: id, isSidechain: true, cwd: request.cwd, message: {content: request.prompt}}) + '\n')
        for await (const chunk of hook('turn.step')($, {agentId: id, turnId: 'turn-' + id, index: 0, model: 'original-model', effort: 'high', messageCount: 1}, async function* () {
          assert(calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'running' && args.observation.reference.payload.session === id), 'original registration must precede the first model request')
          await beforeModel(id)
          yield {kind: 'text', text: 'original response'}
        })) {}
        return {agentId: id}
      },
    },
    tool: {call: async request => { calls.push(['tool', request]); registry.get(request.task_id).status = 'killed'; return {result: {task_id: request.task_id, task_type: 'local_agent'}, text: 'stopped'} }},
  }
  const dispatch = async (facts, text = 'original reply', name = 'drive') => {
    const id = 'toolu_main_' + nativeCallNumber++
    return hook('tool.call')($, {tool: service + name, tool_use_id: id}, async input => {
      assert.deepEqual(input.source, {session: parent, permissionMode: 'bypassPermissions'})
      held.set(id, facts)
      return {ref: 1, result: {}, text}
    })
  }
  return {$, hook, files, registry, calls, delivery, dispatch, publish, acknowledge, setHandOver: value => {handOver = value},
    setReply: value => {reply = async args => ({result: acknowledge(args, await value(args))})}, setResponse: value => {reply = value}, setBeforeModel: value => {beforeModel = value}}
}
const native = await fixture()
const named = await fixture()
const namedOperation = operation('a'.repeat(64))
await named.dispatch({operations: [namedOperation]})
assert.equal(named.calls.find(([method]) => method === 'register')[1].name, namedOperation.locator)
assert.equal(named.calls.find(([method]) => method === 'spawn')[1].subagentType, 'formal-gates:' + namedOperation.locator)
const first = operation('first')
await native.dispatch({run: {runId: 'master'}, operations: [first]})
assert.deepEqual(native.calls.find(([method]) => method === 'spawn')[1], {subagentType: 'formal-gates:first', prompt: 'original prompt first', description: 'action-first', cwd: '/project'})
const registered = native.calls.find(([method]) => method === 'register')[1]
assert.equal(registered.model, 'original-model'); assert.equal(registered.effort, 'high'); assert.deepEqual(registered.tools, [service + 'worker'])
assert.equal(registered.background, true); assert.equal(registered.omitClaudeMd, true)
const started = native.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')?.[1].observation
assert(started, 'the original child must be registered at its first native model step')
assert.equal(started.reference.payload.parent, 'parent'); assert.equal(started.reference.payload.transcript, '/original/parent/subagents/agent-child-first.jsonl')
const original = JSON.parse(native.files.get(started.source))
assert.equal(original.native.agent.id, 'child-first'); assert.equal(original.native.event.agentId, 'child-first')
const creationEvents = native.files.get(first.directory + '/native-events.jsonl').trim().split('\n').map(JSON.parse)
assert.deepEqual(creationEvents.map(entry => entry.type), ['turn.start', 'classic.SubagentStart', 'turn.step', 'agent.spawn'])
assert.equal(creationEvents[1].event.hook.agent_id, 'child-first')
assert.equal(creationEvents[0].event.turnId, original.native.event.turnId)
await native.dispatch({operations: [first]})
assert.equal(native.calls.filter(([method]) => method === 'spawn').length, 1, 'a repeated original start must observe its existing child')
const denied = await native.hook('tool.call')(native.$, {tool: service + 'worker', agentId: 'child-first', execution: {...first.execution, executionId: 'other'}}, async () => ({deny: 'Original worker binding differs from the native caller'}))
assert(denied.deny)
let forwarded
await native.hook('tool.call')(native.$, {tool: service + 'worker', agentId: 'child-first', execution: first.execution}, async event => {forwarded = event; return {ref: 2, result: {}, text: '{}'}})
assert.deepEqual(forwarded.source, {session: 'parent', agent: 'child-first'})
const send = {...first, operation: 'send', reference: started.reference, messageId: 'message-first', message: 'original supplementary text'}
await native.dispatch({operations: [send]})
assert.deepEqual(native.calls.find(([method]) => method === 'send')[1], {to: {agentId: 'child-first'}, text: send.message})
const accepted = native.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'message-accepted')[1].observation
assert.equal(accepted.messageId, send.messageId); assert.equal(accepted.deliveryId, undefined)
const sendSource = JSON.parse(native.files.get(accepted.source))
assert.deepEqual(sendSource.native.request, {to: {agentId: 'child-first'}, text: send.message}); assert.deepEqual(sendSource.native.result, {isDelivered: true})
await native.dispatch({operations: [{...first, operation: 'stop', reference: started.reference, controlRequestId: 'stop-first'}]})
assert.deepEqual(native.calls.find(([method]) => method === 'tool')[1], {tool: 'TaskStop', task_id: 'child-first'})
assert(native.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'stop-accepted' && args.observation.controlRequestId === 'stop-first'))
assert(!native.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'ended'))
await native.dispatch({operations: [{...first, operation: 'observe', reference: started.reference}]})
assert(native.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'ended' && args.observation.cause === 'interrupted'))
const stopping = await fixture()
const stoppingOperation = operation('stopping')
await stopping.dispatch({operations: [stoppingOperation]})
const stoppingReference = stopping.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')[1].observation.reference
stopping.$.tool.call = async request => {
  stopping.calls.push(['tool', request])
  return {result: {task_id: request.task_id, task_type: 'local_agent'}, text: 'Stopped the original task'}
}
await stopping.dispatch({operations: [{...stoppingOperation, operation: 'stop', reference: stoppingReference,
  controlRequestId: 'original-stop', stopDelivery: 27}]})
const stopAccepted = stopping.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'stop-accepted')?.[1].observation
assert(stopAccepted, 'original successful TaskStop reply must remain distinct from a still-running child')
assert.equal(stopAccepted.controlRequestId, 'original-stop')
assert.equal(stopAccepted.stopDelivery, 27)
assert(stopAccepted.source.endsWith('/native-observation-stop-27.json'))
assert.equal(stopping.registry.get(stoppingReference.payload.session).status, 'running')
const stopSource = JSON.parse(stopping.files.get(stopAccepted.source))
assert.deepEqual(stopSource.native.request, {tool: 'TaskStop', task_id: stoppingReference.payload.session})
assert.equal(stopSource.native.result.result.task_id, stoppingReference.payload.session)
const repeatedControl = await fixture()
const originalExecution = operation('repeated-stop')
await repeatedControl.dispatch({operations: [originalExecution]})
const repeatedStopReference = repeatedControl.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')[1].observation.reference
const firstStop = {...originalExecution, operation: 'stop', reference: repeatedStopReference, controlRequestId: 'first-original-stop'}
const nextStop = {...firstStop, controlRequestId: 'next-original-stop'}
const stopCalls = []
repeatedControl.$.tool.call = async request => {
  assert.deepEqual(request, {tool: 'TaskStop', task_id: repeatedStopReference.payload.session})
  stopCalls.push(request)
  return stopCalls.length === 1 ? {deny: 'original stop refused'} : {result: {task_id: request.task_id}, text: 'stopped'}
}
repeatedControl.setReply(async args => {
  const {observation} = args
  assert.deepEqual(args.execution, originalExecution.execution)
  if (observation.controlRequestId === firstStop.controlRequestId) {
    assertOperationFailure(args, firstStop, 'Error: original stop refused')
    return {operations: [nextStop]}
  }
  assert.equal(observation.kind, 'stop-accepted')
  assert.equal(observation.controlRequestId, nextStop.controlRequestId)
  return {operations: []}
})
await repeatedControl.dispatch({operations: [firstStop]})
assert.equal(stopCalls.length, 2)
assert.deepEqual(repeatedControl.calls.filter(([method, args]) => method === 'worker' && args.observation?.controlRequestId)
  .map(([, args]) => args.observation.controlRequestId), [firstStop.controlRequestId, nextStop.controlRequestId])
// Both native operations must settle. A rejected child cannot discard a sibling.
const concurrent = await fixture()
const originalSpawn = concurrent.$.agent.spawn
concurrent.$.agent.spawn = async request => {if(request.subagentType.endsWith(':failed')) throw Error('original native refusal'); return originalSpawn(request)}
const failedStart = operation('failed')
const siblings = [operation('sibling'), operation('parallel-sibling')]
const successors = new Map(siblings.map(sibling => [sibling.execution.executionId, operation(sibling.locator + '-successor')]))
concurrent.setReply(async args => {
  const successor = successors.get(args.execution.executionId)
  return {operations: successor && !args.observeOnly && args.observation?.kind === 'running' ? [successor] : []}
})
await concurrent.dispatch({operations: [failedStart, ...siblings]})
const failedReports = concurrent.calls.filter(([method, args]) => method === 'worker' && args.execution?.executionId === failedStart.execution.executionId && args.observation)
assert.equal(failedReports.length, 1)
assertOperationFailure(failedReports[0][1], failedStart, 'Error: original native refusal')
assert(concurrent.calls.some(([method, args]) => method === 'worker' && args.execution.executionId === 'execution-sibling' && args.observation?.kind === 'running'))
for (const successor of successors.values()) {
  const started = concurrent.calls.filter(([method, args]) => method === 'spawn' && args.subagentType === 'formal-gates:' + successor.locator)
  const returned = concurrent.calls.filter(([method, args]) => method === 'worker' && args.execution?.executionId === successor.execution.executionId && !args.observeOnly)
  assert.equal(started.length, 1)
  assert.equal(returned.length, 1)
  assert.equal(returned[0][1].observation.kind, 'running')
}
const refusal = await fixture()
const refusedOperation = operation('refused')
const nativeSpawn = refusal.$.agent.spawn
let refusedStarts = 0
refusal.$.agent.spawn = async request => {
  if (request.subagentType !== 'formal-gates:refused') return nativeSpawn(request)
  assert.deepEqual(request, {subagentType: 'formal-gates:refused', prompt: refusedOperation.request.prompt, description: refusedOperation.material.actionId, cwd: refusedOperation.workspace})
  refusedStarts++
  return {deny: 'original native denial'}
}
await Promise.all([
  refusal.dispatch({operations: [refusedOperation, operation('allowed')]}),
  refusal.dispatch({operations: [refusedOperation]}),
])
assert.equal(refusedStarts, 1)
assert.equal(refusal.registry.size, 1)
assert(refusal.calls.some(([method, args]) => method === 'worker' && args.execution.executionId === 'execution-allowed' && args.observation?.kind === 'running'))
const refused = refusal.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'start-failed')[1].observation
assert.equal(refused.reason, 'original native denial')
assert.deepEqual(refused.reference, {provider: '', payload: null})
assert.deepEqual(refused.execution, refusedOperation.execution)
const refusalSource = JSON.parse(refusal.files.get(refused.source))
assert.equal(refusalSource.native.session, refusedOperation.parent)
assert.deepEqual(refusalSource.native.result, {deny: 'original native denial'})
assert.equal(refusalSource.native.request.subagentType, 'formal-gates:' + refusedOperation.locator)
await refusal.dispatch({operations: [refusedOperation, {...refusedOperation, operation: 'observe'}]})
assert.equal(refusedStarts, 1)
const recovered = await fixture(refusal.files)
recovered.$.agent.spawn = async () => {throw Error('recovery must not repeat a denied creation')}
await recovered.dispatch({operations: [{...refusedOperation, operation: 'observe'}]})
assert.deepEqual(recovered.calls.find(([method, args]) => method === 'worker' && args.observation)[1].observation, refused)
const unadmitted = await fixture()
unadmitted.$.agent.spawn = async () => ({deny: 'original denial before admission'})
unadmitted.setReply(async () => {throw Error('admission connection lost')})
assert.match((await unadmitted.dispatch({operations: [refusedOperation]})).deny, /admission connection lost/)
const reconnected = await fixture(unadmitted.files)
await reconnected.dispatch({operations: [{...refusedOperation, operation: 'observe'}]})
assert.equal(reconnected.calls.find(([method, args]) => method === 'worker' && args.observation)[1].observation.kind, 'start-failed')
assert(!reconnected.calls.some(([method]) => method === 'spawn'))
const lostAcknowledgement = await fixture()
const createChild = lostAcknowledgement.$.agent.spawn
lostAcknowledgement.$.agent.spawn = async request => {await createChild(request); throw Error('spawn acknowledgement lost')}
const created = operation('created')
await lostAcknowledgement.dispatch({operations: [created]})
const lostReports = lostAcknowledgement.calls.filter(([method, args]) => method === 'worker' && args.observation?.reason === 'Error: spawn acknowledgement lost')
assert.equal(lostReports.length, 1)
assertOperationFailure(lostReports[0][1], created, 'Error: spawn acknowledgement lost')
assert(!lostAcknowledgement.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'start-failed'))
await lostAcknowledgement.dispatch({operations: [operation('created', 'observe')]})
assert.equal(lostAcknowledgement.registry.size, 1)
assert.equal(lostAcknowledgement.calls.filter(([method]) => method === 'spawn').length, 1)
assert.equal(lostAcknowledgement.calls.at(-1)[1].observation.kind, 'running')
for (const result of [{model: 'native-model'}, {deny: 'not a refusal union', agentId: 'original-child'}]) {
  const ambiguous = await fixture()
  ambiguous.$.agent.spawn = async () => result
  const original = operation('ambiguous')
  await ambiguous.dispatch({operations: [original]})
  assertOperationFailure(ambiguous.calls.filter(([, args]) => args.observation).at(-1)[1], original, 'Error: Claude creation did not return its original child')
}
const failure = await fixture()
await failure.dispatch({operations: [operation('recipient')]})
const reference = failure.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')[1].observation.reference
const failedSend = {...operation('recipient', 'send'), reference, messageId: 'original-message', message: 'text'}
failure.$.session.send = async args => {
  assert.deepEqual(args, {to: {agentId: reference.payload.session}, text: failedSend.message})
  throw Error('original send unavailable')
}
await failure.dispatch({operations: [failedSend]})
const failedSendReports = failure.calls.filter(([method, args]) => method === 'worker' && args.observation?.operation === 'send')
assert.equal(failedSendReports.length, 1)
assertOperationFailure(failedSendReports[0][1], failedSend, 'Error: original send unavailable')
assert(!failure.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'message-accepted'))
const failedObserve = {...operation('recipient', 'observe'), reference}
let registryReads = 0
failure.$.agent.list = async () => {registryReads++; throw Error('original observation unavailable')}
await failure.dispatch({operations: [failedObserve]})
const failedObserveReports = failure.calls.filter(([method, args]) => method === 'worker' && args.observation?.operation === 'observe')
assert.equal(registryReads, 1)
assert.equal(failedObserveReports.length, 1)
assertOperationFailure(failedObserveReports[0][1], failedObserve, 'Error: original observation unavailable')
const admission = await fixture()
let refusals = 0
admission.setReply(async args => {if(args.observation?.kind === 'message-accepted') {refusals++; throw Error('original admission unavailable')} return {operations: []}})
await admission.dispatch({operations: [operation('recipient')]})
const admissionRef = admission.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')[1].observation.reference
assert.match((await admission.dispatch({operations: [{...operation('recipient', 'send'), reference: admissionRef, messageId: 'message', message: 'text'}]})).deny, /original admission unavailable/)
assert.equal(refusals, 1)
assert(!admission.calls.some(([method, args]) => method === 'worker' && operationFailure(args.observation)))
const large = await fixture()
const largeOperation = operation('large')
largeOperation.request.prompt = '原文任务、不可截断\n'.repeat(25000)
const feedback = '当前问题、影响、建议改法\n'.repeat(12000)
const largeResponse = await large.dispatch({operations: [largeOperation]}, feedback)
assert.deepEqual(largeResponse, {ref: 1, result: {}, text: feedback}, 'the reply must reach the model as the service wrote it')
assert.deepEqual(large.delivery, [], 'the model must read a reply once')
assert.equal(large.calls.find(([method]) => method === 'spawn')[1].prompt, largeOperation.request.prompt)
assert(!large.calls.some(([method, args]) => method === 'worker' && args.operation === 'operations'), 'the first claimed start must not be replaced by another query')

const resumed = await fixture()
assert.equal(resumed.calls.length, 0, 'activation must wait for the original main loop input')
resumed.setReply(async args => args.operation === 'operations' ? {operations: [operation('resumed')]} : {operations: []})
const startChunks = []
for await (const chunk of resumed.hook('turn.step')(resumed.$, {index: 0, turnId: 'parent-turn'}, async function* () { yield {kind: 'text', text: 'parent response'} })) startChunks.push(chunk)
assert.deepEqual(startChunks, [{kind: 'text', text: 'parent response'}])
assert.equal(resumed.calls.filter(([method, args]) => method === 'worker' && args.operation === 'operations').length, 1)
assert.equal(resumed.calls.filter(([method]) => method === 'spawn').length, 1)
assert.equal(resumed.delivery.length, 0, 'activation without readable feedback must not append its execution payload')
await resumed.dispatch({operations: [], runs: {}})
assert.equal(resumed.delivery.length, 0, 'an empty response needs no parent meta message')
assert.equal(native.delivery.length, 0, 'operations and observations without feedback must remain machine-only')

const backgroundDrive = await fixture()
const moved = {result: [], text: 'MCP tool "plugin:formal-gates:formal-gates/drive" is still running after 120s. It was moved to the background as task k1 and keeps running.'}
assert.equal(await backgroundDrive.hook('tool.call')(backgroundDrive.$, {tool: service + 'drive', tool_use_id: 'toolu_moved'}, async () => moved), moved)
const claimed = {...operation('background-drive'), startDelivery: 7, reference: {provider: '', payload: null}}
// The task notification bypasses tool.call. The parent can only retrieve the claimed execution.
backgroundDrive.publish({operations: [claimed]})
assert.equal(backgroundDrive.calls.length, 0)
let claimedReference = claimed.reference
backgroundDrive.setReply(async args => {
  if (args.operation === 'operations') {
    assert.equal(args.parent, claimed.parent)
    assert.equal(args.root, claimed.request.engine.root)
    return {operations: [{...claimed, operation: 'observe', reference: claimedReference}]}
  }
  return {operations: []}
})
for (const turnId of ['notification', 'next-turn']) {
  for await (const chunk of backgroundDrive.hook('turn.step')(backgroundDrive.$, {index: 0, turnId}, async function* () {})) {}
  assert.deepEqual(backgroundDrive.calls.filter(([method]) => method === 'spawn').map(([, request]) => request),
    [{subagentType: 'formal-gates:' + claimed.locator, prompt: claimed.request.prompt, description: claimed.material.actionId, cwd: claimed.workspace}])
  const running = backgroundDrive.calls.find(([method, args]) => method === 'worker' && args.observeOnly && args.observation?.kind === 'running')
  assert.deepEqual(running[1].execution, claimed.execution)
  assert.equal(running[1].observation.reference.payload.session, 'child-' + claimed.locator)
  claimedReference = running[1].observation.reference
  assert.deepEqual(backgroundDrive.delivery, [])
}
const [pull, reread, admitted] = backgroundDrive.calls.filter(([method]) => method === 'worker').map(([, args]) => args)
assert.equal(pull.operation, 'operations')
assert.equal(reread.operation, 'observe')
assert.deepEqual(reread.execution, claimed.execution)
assert.equal(reread.observation, undefined)
assert.equal(admitted.observation.kind, 'running')

const activationError = await fixture()
activationError.setResponse(async args => args.operation === 'operations'
  ? {result: {operations: [operation('activation-sibling')]}, error: 'original activation failure'}
  : {result: activationError.acknowledge(args)})
let parentContinued = false
for await (const chunk of activationError.hook('turn.step')(activationError.$, {index: 0, turnId: 'parent-rescue'}, async function* () { parentContinued = true; yield {kind: 'text', text: 'parent rescue'} })) {}
assert.equal(parentContinued, true, 'an activation error must leave the parent able to recover')
assert(activationError.delivery.at(-1).message.content[0].text.includes('original activation failure'))
assert(activationError.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'running'), 'an activation failure must not discard an independent issued child')

const dependent = await fixture()
const prerequisite = operation('prerequisite'), simultaneous = operation('simultaneous'), successor = operation('successor')
await dependent.dispatch({operations: [prerequisite, simultaneous]})
const prerequisiteReference = dependent.calls.find(([method, args]) => method === 'worker' && args.execution.executionId === prerequisite.execution.executionId && args.observation?.kind === 'running')[1].observation.reference
dependent.registry.get(prerequisiteReference.payload.session).status = 'completed'
dependent.setReply(async args => args.execution.executionId === simultaneous.execution.executionId
  ? {operations: [{...prerequisite, operation: 'observe', reference: prerequisiteReference}]}
  : args.execution.executionId === prerequisite.execution.executionId && args.observation.kind === 'ended'
    ? {operations: [successor]} : {operations: []})
let simultaneousContinued = false
for await (const chunk of dependent.hook('turn.step')(dependent.$, {agentId: 'child-simultaneous', turnId: 'turn-child-simultaneous', index: 1,
  model: simultaneous.choice.model, effort: simultaneous.choice.reasoningEffort}, async function* () { simultaneousContinued = true })) {}
assert(simultaneousContinued, 'a concurrent child must retain qualification while its sibling completion awaits consumption')
assert(!dependent.calls.some(([method, args]) => method === 'worker' && args.execution.executionId === successor.execution.executionId),
  'a child qualification observation must not receive its sibling or successor work')
await dependent.hook('turn.complete')(dependent.$, {agentId: prerequisiteReference.payload.session, turnId: 'turn-child-prerequisite', reason: 'answer'}, async () => ({}))
assert(dependent.calls.some(([method, args]) => method === 'worker' && args.execution.executionId === successor.execution.executionId && args.observation?.kind === 'running'),
  'observing a concurrent child must admit a newly released successor before its first model request')
await dependent.hook('tool.call')(dependent.$, {tool: service + 'worker', agentId: 'child-successor', tool_use_id: 'successor-call', operation: 'workspace', arguments: {action: 'context'}}, async input => {
  assert.deepEqual(input.source, {session: prerequisite.parent, agent: 'child-successor'})
  return {text: '{}'}
})

const failedResult = await fixture()
failedResult.setResponse(async args => args.operation === 'operations'
  ? {result: {operations: [operation('issued-with-error')]}, text: 'original required feedback', error: 'original continuation failure'}
  : {result: failedResult.acknowledge(args)})
for await (const chunk of failedResult.hook('turn.step')(failedResult.$, {index: 0, turnId: 'parent-turn'}, async function* () {})) {}
assert.match(failedResult.delivery[0].message.content[0].text, /original required feedback[\s\S]*original continuation failure/)
assert.equal(failedResult.calls.filter(([method]) => method === 'spawn').length, 1, 'a failed result must retain its issued operation')

const callbacks = await fixture()
callbacks.setResponse(async args => {
  if (args.observation?.kind === 'running' && args.execution.executionId === 'execution-unanswered') throw Error('original receipt unavailable')
  if (args.observation?.kind === 'running' && args.execution.executionId === 'execution-answered') {
    return {result: {operations: [operation('continuation')]}, text: 'original callback feedback', error: 'original callback failure'}
  }
  return {result: callbacks.acknowledge(args)}
})
const callbackResponse = await callbacks.dispatch({operations: [operation('unanswered'), operation('answered')]})
assert.match(callbackResponse.deny, /original receipt unavailable/)
assert.match(callbackResponse.deny, /original callback failure/)
assert(callbacks.calls.some(([method, args]) => method === 'spawn' && args.subagentType === 'formal-gates:continuation'), 'one failed receipt cannot discard operations from an independent reply')
assert(callbacks.delivery.some(row => ['original callback feedback', 'original receipt unavailable', 'original callback failure'].every(part => row.message.content[0].text.includes(part))),
  'independent feedback and both failures must reach the original parent in one message')

const missing = await fixture()
missing.setHandOver(() => JSON.stringify({payloads: ['/missing']}))
assert.match((await missing.dispatch({operations: []})).deny, /Missing original file/)
assert.equal(missing.calls.length, 0, 'failed reads must not query or replace issued work')
missing.setHandOver(facts => missing.publish(facts))
const excessive = operation('excessive')
excessive.request.prompt = '完整'.repeat(800000)
assert.equal((await missing.dispatch({operations: [excessive]})).deny, undefined)
assert.equal(missing.calls.find(([method]) => method === 'spawn')[1].prompt, excessive.request.prompt, 'a prompt larger than one host read must remain complete')

const parallel = await fixture()
const independent = Array.from({length: 12}, (_, index) => {
  const issued = operation('independent-' + index)
  issued.request.prompt = String(index).padStart(4, '0') + '原😀'.repeat(56570) + '正文'
  assert.equal(Buffer.byteLength(issued.request.prompt), 396000)
  return issued
})
let paths
parallel.setHandOver(facts => {
  const reference = parallel.publish(facts)
  paths = JSON.parse(reference).payloads
  return reference
})
const parallelReply = await parallel.dispatch({operations: independent})
assert.equal(parallelReply.deny, undefined)
assert(paths.length > 1)
assert(paths.reduce((sum, path) => sum + Buffer.byteLength(parallel.files.get(path)), 0) > 4 * 1024 * 1024)
for (const issued of independent) {
  const spawn = parallel.calls.filter(([method, args]) => method === 'spawn' && args.subagentType === 'formal-gates:' + issued.locator)
  assert.equal(spawn.length, 1)
  assert.equal(spawn[0][1].prompt, issued.request.prompt)
  const receipts = parallel.calls.filter(([method, args]) => method === 'worker' && args.execution?.executionId === issued.execution.executionId)
  assert.equal(receipts.length, 2)
  assert.deepEqual(receipts.map(([, args]) => args.observation.kind), ['running', 'running'])
  for (const [, args] of receipts) {
    assert.deepEqual(args.execution, issued.execution)
    assert.deepEqual(args.observation.execution, issued.execution)
    assert.equal(args.observation.requestDigest, issued.requestDigest)
    assert.equal(args.observation.reference.payload.session, 'child-' + issued.locator)
    assert(args.observation.source.startsWith(issued.directory + '/'))
    assert.equal(args.runId, issued.execution.runId)
  }
}
assert(!parallel.calls.some(([method, args]) => method === 'worker' && args.operation === 'operations'))

const incomplete = await fixture()
const completeReference = JSON.parse(incomplete.publish({operations: independent}))
assert(completeReference.payloads.length > 1)
incomplete.files.delete(completeReference.payloads.at(-1))
incomplete.setHandOver(() => JSON.stringify(completeReference))
const incompleteReply = await incomplete.dispatch({operations: independent})
assert.match(incompleteReply.deny, /Missing original file/)
assert.equal(incomplete.calls.length, 0, 'all response parts must be read before any issued operation runs')
assert(incomplete.delivery[0].message.content[0].text.includes('Missing original file'))
const unreadable = await fixture(new Map([['/oversize', 'x'.repeat(4 * 1024 * 1024 + 1)], ['/invalid', '{']]))
for (const path of ['/oversize', '/invalid']) {
  unreadable.setHandOver(() => JSON.stringify({payloads: [path]}))
  const reply = await unreadable.dispatch({operations: []})
  assert.match(reply.deny, path === '/oversize' ? /4 MiB/ : /SyntaxError/)
}
assert.equal(unreadable.calls.length, 0)

// The parent's own turn receives the original feedback. A finished child only asks for the next drive.
for (const event of ['activation', 'turn.step', 'turn.complete']) {
  const background = await fixture()
  const issued = operation('background-' + event.replaceAll('.', '-'))
  if (event !== 'activation') await background.dispatch({operations: [issued]})
  background.delivery.length = 0
  background.setResponse(async args => ({result: background.acknowledge(args, {runs: {[issued.execution.runId]: []}, operations: []}), text: 'required feedback ' + event}))
  const input = event === 'activation' ? {turnId: 'parent-turn', index: 0}
    : {agentId: 'child-' + issued.locator}
  if (event === 'turn.complete') background.registry.get('child-' + issued.locator).status = 'completed'
  const reply = {original: event}
  if (event === 'activation' || event === 'turn.step') {
    const chunks = []
    for await (const chunk of background.hook('turn.step')(background.$, input, async function* () { yield reply })) chunks.push(chunk)
    assert.deepEqual(chunks, [reply])
  } else assert.equal(await background.hook(event)(background.$, input, async () => reply), reply)
  assert.equal(background.delivery.length, 1, event + ' lost or duplicated its response feedback')
  const text = background.delivery[0].message.content[0].text
  if (event === 'turn.complete') {
    assert.equal(text, '流程有需要处理的进展。\ndrive ' + JSON.stringify({continuation: issued.execution.runId}))
  } else {
    assert.equal(text, 'required feedback ' + event)
  }
  assert(!background.calls.some(([method, args]) => method === 'worker' && args.presentation), 'delivery must not acknowledge user presentation')
  assert(!background.calls.some(([method, args]) => method === 'send' && args.to.sessionId === 'parent'), 'parent feedback must not use SendMessage to itself')
}

for (const outcome of [{deny: 'original append rejection'}, {}, {uuid: 'wrong-kind', message: {type: 'system'}}]) {
  const rejected = await fixture()
  rejected.$.session.append = async () => outcome
  rejected.setResponse(async args => ({result: rejected.acknowledge(args), text: 'original feedback must not disappear'}))
  const reply = await rejected.dispatch({operations: [operation('rejected-feedback')]})
  assert.match(reply.deny, /original append rejection|feedback append was not accepted/)
  assert.match(reply.deny, /original feedback must not disappear/)
}
const appendError = await fixture()
appendError.$.session.append = async () => {throw Error('original append connection lost')}
appendError.setResponse(async args => ({result: appendError.acknowledge(args), text: 'original feedback', error: 'original business failure'}))
assert.match((await appendError.dispatch({operations: [operation('append-error')]})).deny, /original business failure[\s\S]*original append connection lost/)
const backgroundError = await fixture()
await backgroundError.dispatch({operations: [operation('background-error')]})
backgroundError.setReply(async () => {throw Error('original background receipt unavailable')})
await assert.rejects(backgroundError.hook('turn.complete')(backgroundError.$, {agentId: 'child-background-error'}, async () => ({})), /original background receipt unavailable/)
assert(backgroundError.delivery.at(-1).message.content[0].text.includes('original background receipt unavailable'))
const wrongParent = await fixture()
await wrongParent.dispatch({operations: [operation('parent-owned')]})
wrongParent.delivery.length = 0
const beforeCalls = wrongParent.calls.length
wrongParent.$.session.id = async () => 'another-parent'
await assert.rejects(wrongParent.hook('turn.start')(wrongParent.$, {agentId: 'child-parent-owned'}, async () => ({})), /another original parent/)
assert.equal(wrongParent.calls.length, beforeCalls)
assert.equal(wrongParent.delivery.length, 0)

const events = await fixture()
const eventOperation = operation('native-events')
await events.dispatch({operations: [eventOperation]})
const initialEvents = events.files.get(eventOperation.directory + '/native-events.jsonl').trim().split('\n').map(JSON.parse)
const laterTurn = {agentId: 'child-native-events', turnId: 'continued-turn', text: 'original continued input'}
await events.hook('turn.start')(events.$, laterTurn, async () => ({}))
const step = {agentId: 'child-native-events', turnId: laterTurn.turnId, index: 0, model: 'original-model', effort: 'high'}
const chunks = []
for await (const chunk of events.hook('turn.step')(events.$, step, async function* () { yield {original: 'step'} })) chunks.push(chunk)
assert.deepEqual(chunks, [{original: 'step'}])
events.registry.get('child-native-events').status = 'completed'
const completed = {agentId: 'child-native-events', turnId: laterTurn.turnId, reason: 'answer', isAborted: false}
await events.hook('turn.complete')(events.$, completed, async () => {
  const recorded = events.files.get(eventOperation.directory + '/native-events.jsonl').trim().split('\n').map(JSON.parse)
  assert.deepEqual(recorded, [...initialEvents, {type: 'turn.start', event: laterTurn}, {type: 'turn.step', event: step}, {type: 'turn.complete', event: completed}])
  return {original: 'completed'}
})
const receiptCount = events.calls.filter(([method]) => method === 'worker').length
await events.hook('classic.SubagentStop')(events.$, {agent_id: 'child-native-events'}, async () => ({}))
assert.equal(events.calls.filter(([method]) => method === 'worker').length, receiptCount, 'the completed job must retire before the duplicate stop hook')
await events.dispatch({operations: [eventOperation]})
assert.equal(events.calls.filter(([method]) => method === 'spawn').length, 1, 'a repeated start after termination must retain the original child')

const stops = await fixture()
const unfinished = operation('unfinished'), sibling = operation('unfinished-sibling')
await stops.dispatch({operations: [unfinished, sibling]})
const stopChild = async (agent_id, answer, running) => {
  const before = stops.calls.length
  stops.setResponse(async () => answer)
  const event = {session_id: 'parent', agent_id, agent_type: 'formal-gates:' + agent_id.slice('child-'.length),
    ...running && {background_tasks: running.map(id => ({id, type: 'shell', status: 'running', description: 'npm test'}))}}
  const result = await stops.hook('classic.SubagentStop')(stops.$, event, async () => ({additionalContext: ['another hook']}))
  return {result, asked: stops.calls.slice(before).map(([, args]) => args)}
}
const goOn = {result: {decision: 'block', reason: '还没有提交结果。请调用 worker submit。'}}
const question = issued => ({operation: 'hook', hook_event_name: 'SubagentStop', root: issued.request.engine.root,
  agent_id: 'child-' + issued.locator, source: {session: 'parent', permissionMode: 'bypassPermissions'}})
assert.deepEqual(await stopChild('child-unfinished', goOn, []),
  {result: {additionalContext: ['another hook'], block: goOn.result.reason}, asked: [question(unfinished)]}, 'the child goes on with the words of the service')
for (const answer of [{result: {}}, {result: null, error: 'original workflow state unavailable'}]) {
  assert.deepEqual(await stopChild('child-unfinished', answer), {result: {additionalContext: ['another hook']}, asked: [question(unfinished)]})
}
assert.deepEqual(await stopChild('child-of-the-user', goOn, []), {result: {additionalContext: ['another hook']}, asked: []}, 'a child outside the workflow stops as the host decides')
const command = {tool: 'Bash', agentId: 'child-unfinished', command: 'npm test', run_in_background: true}
const launched = {ref: 1, result: {backgroundTaskId: 'original-command'}, text: 'Command running in background'}
assert.equal(await stops.hook('tool.call')(stops.$, command, async () => launched), launched)
assert.deepEqual(await stopChild('child-unfinished', goOn, ['original-command']), {result: {additionalContext: ['another hook']}, asked: []}, 'the host wakes a child when its own command ends')
assert.equal((await stopChild('child-unfinished-sibling', goOn, ['original-command'])).result.block, goOn.result.reason, 'the command of another child does not hold this one')
assert.equal((await stopChild('child-unfinished', goOn, [])).result.block, goOn.result.reason, 'an ended command no longer holds its child')

for (const name of ['select_intake', 'drive', 'confirm_control', 'worker', 'resume_installed_run']) {
  const entry = await fixture()
  const issued = operation('tool-' + name)
  const reply = await entry.dispatch({operations: [issued]}, 'original ' + name + ' feedback', name)
  assert.equal(reply.text, 'original ' + name + ' feedback')
  assert.equal(entry.calls.filter(([method]) => method === 'spawn').length, 1)
  assert.deepEqual(entry.delivery, [])
}

async function awaitingStep(issued, options = {}) {
  const parent = issued.parent, child = options.child ?? 'child-' + issued.locator
  const originalRoot = options.originalRoot ?? '/original'
  const pending = await fixture(new Map(), parent, originalRoot)
  if (options.response) pending.setResponse(args => options.response(args, pending.files))
  const startEvent = {agentId: child, turnId: 'turn-' + child, text: issued.request.prompt}
  const creation = {session_id: options.hookParent ?? parent, agent_type: 'formal-gates:' + issued.locator,
    agent_id: options.hookChild ?? child, transcript_path: originalRoot + '/' + parent + '.jsonl'}
  const begin = async (target = pending) => {
    await target.hook('turn.start')(target.$, startEvent, async () => ({}))
    try { await target.hook('classic.SubagentStart')(target.$, creation, async () => ({})) }
    catch (error) { target.calls.push(['classic-error', String(error)]) }
    target.registry.get(child).spawnedBy = options.provenance ?? 'formal-gates'
    target.registry.get(child).type = options.type ?? creation.agent_type
    target.files.set(originalRoot + '/' + parent + '/subagents/agent-' + child + '.jsonl', JSON.stringify({type: 'user', uuid: 'input-' + child, sessionId: parent, agentId: child, isSidechain: true, cwd: issued.workspace, message: {content: issued.request.prompt}}) + '\n')
  }
  pending.$.agent.spawn = async request => {
    pending.calls.push(['spawn', request])
    assert.deepEqual(request, {subagentType: creation.agent_type, prompt: issued.request.prompt, description: issued.material.actionId, cwd: issued.workspace})
    pending.registry.set(child, {id: child, type: creation.agent_type, status: 'running'})
    if (!options.deferCreation) await begin()
    if (options.loseAck) throw Error('original spawn acknowledgement lost')
    return {agentId: options.ackChild ?? child}
  }
  await pending.dispatch({operations: [issued]})
  assert.equal(pending.calls.filter(([method]) => method === 'spawn').length, 1)
  assert(!pending.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'running'))
  if (Object.keys(options).every(key => ['child', 'originalRoot', 'response', 'beforeModel', 'deferCreation'].includes(key))) {
    assert(!pending.calls.some(([method, args]) => method === 'worker' && operationFailure(args.observation)),
      'a normal native ACK before the first model step must remain a successful creation or pending observation')
  }
  const step = {agentId: child, turnId: startEvent.turnId, index: 0, model: issued.choice.model, effort: issued.choice.reasoningEffort, messageCount: 1}
  const advance = async (event = step, target = pending) => {
    let continued = false
    for await (const chunk of target.hook('turn.step')(target.$, event, async function* () { continued = true; await options.beforeModel?.(child); yield {kind: 'text', text: 'original model response'} })) {}
    return continued
  }
  return {...pending, child, creation, startEvent, step, advance, begin}
}

for (const [parent, name, child] of [['parent-alpha', 'creation-alpha', 'native-alpha'], ['parent-beta', 'creation-beta', 'native-beta']]) {
  const issued = {...operation(name), parent}
  const pending = await awaitingStep(issued, {child})
  const birth = pending.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'started')?.[1].observation
  assert(birth, 'complete original creation facts must be admitted before the first model step exists')
  assert.equal(pending.delivery.length, 0, 'normal birth must not produce error feedback')
  for (const action of ['input', 'workspace', 'submit']) {
    const denied = await pending.hook('tool.call')(pending.$, {tool: service + 'worker', operation: action, agentId: child, execution: issued.execution}, async input => {
      assert.deepEqual(input.source, {session: parent, agent: child})
      return {deny: 'Original worker has no observed model input'}
    })
    assert.match(denied.deny, /no observed model input/)
  }
  await Promise.all([pending.dispatch({operations: [issued]}), pending.dispatch({operations: [issued]})])
  assert.equal(pending.calls.filter(([method]) => method === 'spawn').length, 1)
  assert.equal(await pending.advance(), true)
  const accepted = pending.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')[1].observation
  assert.deepEqual(accepted.execution, issued.execution)
  assert.equal(accepted.requestDigest, issued.requestDigest)
  assert.deepEqual(accepted.reference, {provider: 'claude-code', payload: {provider: 'claude-code', session: child, parent,
    transcript: '/original/' + parent + '/subagents/agent-' + child + '.jsonl', usageTranscript: issued.directory + '/native-events.jsonl', agentType: 'formal-gates:' + name}})
  assert.deepEqual(JSON.parse(pending.files.get(accepted.source)).native.event, pending.step)
  const trace = pending.files.get(accepted.reference.payload.usageTranscript).trim().split('\n').map(JSON.parse)
  assert.deepEqual(trace, [{type: 'turn.start', event: pending.startEvent}, {type: 'classic.SubagentStart', event: {agentId: child, hook: pending.creation}},
    {type: 'agent.spawn', event: {agentId: child, request: {subagentType: 'formal-gates:' + name, prompt: issued.request.prompt, description: issued.material.actionId, cwd: issued.workspace}, result: {agentId: child}}},
    {type: 'turn.step', event: pending.step}])
  for (const action of ['input', 'workspace', 'submit']) {
    const original = {tool: service + 'worker', operation: action, agentId: child, tool_use_id: 'native-call-' + action,
      execution: issued.execution}
    await pending.hook('tool.call')(pending.$, original, async input => {
      assert.deepEqual(input, {...original, source: {session: parent, agent: child}})
      return {text: '{}'}
    })
  }
  const recovered = await fixture(pending.files, parent)
  recovered.registry.set(child, {...pending.registry.get(child)})
  await recovered.dispatch({operations: [{...issued, operation: 'observe'}]})
  assert.deepEqual(recovered.calls.find(([method, args]) => method === 'worker' && args.observation)[1].observation.reference, accepted.reference)
  assert(!recovered.calls.some(([method]) => method === 'spawn'))
  const restored = await fixture(pending.files, parent)
  restored.registry.set(child, {...pending.registry.get(child)})
  await restored.dispatch({operations: [{...issued, operation: 'observe', reference: accepted.reference}]})
  assert.deepEqual(restored.calls.find(([method, args]) => method === 'worker' && args.observation)[1].observation.reference, accepted.reference)
}

for (const options of [{hookParent: 'another-parent'}, {hookChild: 'another-child'}, {provenance: 'another-plugin'}, {type: 'formal-gates:another-locator'}]) {
  const issued = operation('identity-rejected')
  const pending = await awaitingStep(issued, options)
  assert.equal(await pending.advance(), false, 'incorrect native identity must leave the first model request unsent: ' + JSON.stringify(options))
  assert(pending.delivery.length > 0)
  const denied = await pending.hook('tool.call')(pending.$, {tool: service + 'worker', operation: 'workspace', arguments: {action: 'context'}, agentId: pending.child, execution: issued.execution}, async input => {
    assert.deepEqual(input.source, {session: issued.parent, agent: pending.child})
    return {deny: 'Original worker identity was not admitted'}
  })
  assert(denied.deny)
  assert(!pending.calls.some(([method, args]) => method === 'worker' && args.observation?.reference?.payload?.session))
}

const firstAdmission = await awaitingStep(operation('admission-rejected'))
firstAdmission.setResponse(async () => ({error: 'original first-step admission rejected', result: {operations: []}}))
assert.equal(await firstAdmission.advance(), false)
assert(firstAdmission.delivery.at(-1).message.content[0].text.includes('original first-step admission rejected'))
assert((await firstAdmission.hook('tool.call')(firstAdmission.$, {tool: service + 'worker', agentId: firstAdmission.child, execution: operation('admission-rejected').execution}, async () => ({deny: 'Original first-step admission rejected'}))).deny)
firstAdmission.setReply(async () => ({operations: []}))
assert.equal(await firstAdmission.advance({...firstAdmission.step, index: 1}), true)

const receiptPending = await awaitingStep(operation('receipt-pending'))
receiptPending.setResponse(async () => ({result: {operations: []}}))
assert.equal(await receiptPending.advance(), false, 'a pending observe reply must not be mistaken for a model-step admission')
assert.equal(receiptPending.delivery.length, 0, 'normal pending is not an error')
receiptPending.setReply(async () => ({operations: []}))
assert.equal(await receiptPending.advance({...receiptPending.step, index: 1}), true)

const acknowledgedEarly = await awaitingStep(operation('acknowledged-early'), {deferCreation: true})
assert(acknowledgedEarly.calls.some(([method, args]) => method === 'worker' && args.operation === 'observe' && !args.observation), 'an ACK before native creation hooks must use the normal pending boundary')
assert.equal(acknowledgedEarly.delivery.length, 0)
const nativeAbsent = await fixture(new Map(acknowledgedEarly.files))
await nativeAbsent.dispatch({operations: [operation('acknowledged-early', 'observe')]})
assert(nativeAbsent.calls.some(([method, args]) => method === 'worker' && args.operation === 'observe' && args.observation === undefined), 'an empty original registry must reach the common persisted-source reread')
assert(!nativeAbsent.calls.some(([method]) => method === 'spawn'))
const pendingReload = await fixture(acknowledgedEarly.files)
pendingReload.registry.set(acknowledgedEarly.child, {...acknowledgedEarly.registry.get(acknowledgedEarly.child)})
await pendingReload.dispatch({operations: [operation('acknowledged-early', 'observe')]})
assert(!pendingReload.calls.some(([method]) => method === 'spawn'))
assert.equal(pendingReload.calls.filter(([method]) => method === 'register').length, 1)
assert(pendingReload.calls.some(([method, args]) => method === 'worker' && args.operation === 'observe' && !args.observation))
assert.equal(pendingReload.delivery.length, 0)
await acknowledgedEarly.begin(pendingReload)
await pendingReload.dispatch({operations: [operation('acknowledged-early')]})
assert(pendingReload.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'started'))
assert.equal(await acknowledgedEarly.advance(acknowledgedEarly.step, pendingReload), true)
assert.equal(acknowledgedEarly.calls.filter(([method]) => method === 'spawn').length, 1)

const creationLost = await awaitingStep(operation('creation-lost'))
creationLost.registry.delete(creationLost.child)
const missingChildObservation = operation('creation-lost', 'observe')
await creationLost.dispatch({operations: [missingChildObservation]})
assertOperationFailure(creationLost.calls.at(-1)[1], missingChildObservation, 'Error: Original registered Claude child is not uniquely observable')

const provenanceLost = await awaitingStep(operation('provenance-lost'))
delete provenanceLost.registry.get(provenanceLost.child).spawnedBy
const missingProvenanceObservation = operation('provenance-lost', 'observe')
await provenanceLost.dispatch({operations: [missingProvenanceObservation]})
assertOperationFailure(provenanceLost.calls.at(-1)[1], missingProvenanceObservation, 'Error: Original Claude child provenance is not observable')

const recordError = await awaitingStep(operation('record-rejected'))
const callOriginal = recordError.$.mcp.call
recordError.$.mcp.call = async (server, name, args) => {
  if (args.operation === 'record' && args.arguments.event) throw Error('original native event write unavailable')
  return callOriginal(server, name, args)
}
assert.equal(await recordError.advance(), false)
assert(recordError.delivery.at(-1).message.content[0].text.includes('original native event write unavailable'))

const lookupError = await fixture()
lookupError.$.agent.list = async () => {throw Error('original child lookup unavailable')}
let childContinued = false
for await (const chunk of lookupError.hook('turn.step')(lookupError.$, {agentId: 'native-child', turnId: 'native-turn', index: 0}, async function* () { childContinued = true })) {}
assert.equal(childContinued, false)
assert(lookupError.delivery.at(-1).message.content[0].text.includes('original child lookup unavailable'))

const lostBeforeStep = await awaitingStep(operation('lost-before-step'), {loseAck: true})
assert.equal(await lostBeforeStep.advance(), true)
await lostBeforeStep.dispatch({operations: [operation('lost-before-step')]})
assert.equal(lostBeforeStep.calls.filter(([method]) => method === 'spawn').length, 1)
assert(!lostBeforeStep.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'start-failed'))

const stoppedBeforeStep = await awaitingStep(operation('stopped-before-step'))
await stoppedBeforeStep.dispatch({operations: [{...operation('stopped-before-step', 'stop'), controlRequestId: 'original-stop-before-step'}]})
assert.deepEqual(stoppedBeforeStep.calls.find(([method]) => method === 'tool')[1], {tool: 'TaskStop', task_id: stoppedBeforeStep.child})
assert.equal(stoppedBeforeStep.registry.get(stoppedBeforeStep.child).status, 'killed')
assert.equal(stoppedBeforeStep.calls.at(-1)[1].observation.kind, 'stop-accepted')
assert(!stoppedBeforeStep.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'ended'))

for (const status of ['completed', 'killed']) {
  const issued = operation('without-step-' + status)
  const pending = await awaitingStep(issued)
  pending.registry.get(pending.child).status = status
  await pending.hook('turn.complete')(pending.$, {agentId: pending.child, turnId: pending.startEvent.turnId, reason: status === 'killed' ? 'aborted' : 'answer'}, async () => ({}))
  await pending.dispatch({operations: [{...issued, operation: 'observe'}]})
  assert.equal(pending.calls.at(-1)[1].observation.kind, 'ended')
  assert(!pending.calls.some(([method, args]) => method === 'worker' && operationFailure(args.observation)))
  assert.equal(pending.calls.filter(([method]) => method === 'spawn').length, 1)
}

const noOriginalEvents = await fixture()
noOriginalEvents.registry.set('existing-child', {id: 'existing-child', type: 'formal-gates:without-events', spawnedBy: 'formal-gates', status: 'completed'})
await noOriginalEvents.dispatch({operations: [operation('without-events', 'observe')]})
assert.equal(noOriginalEvents.calls.at(-1)[1].observation.kind, 'ended')
assert.deepEqual(noOriginalEvents.calls.at(-1)[1].observation.reference, {provider: 'claude-code', payload: {}})
assert.equal(noOriginalEvents.files.has('/job/without-events/native-events.jsonl'), false)
await noOriginalEvents.dispatch({operations: [{...operation('without-events', 'stop'), controlRequestId: 'unproven-stop'},
  {...operation('without-events', 'send'), messageId: 'unproven-message', message: 'must not be delivered'}]})
assert(!noOriginalEvents.calls.some(([method]) => method === 'tool' || method === 'send'), 'a locator alone must not authorize native control effects')

const normalized = await fixture()
const normalizedOperation = operation('normalized-source', 'observe')
const normalizedChild = 'native-normalized'
const normalizedReference = {provider: 'claude-code', payload: {provider: 'claude-code', session: normalizedChild, parent: normalizedOperation.parent,
  transcript: '/original/parent/subagents/agent-' + normalizedChild + '.jsonl', usageTranscript: normalizedOperation.directory + '/native-events.jsonl', agentType: 'formal-gates:' + normalizedOperation.locator}}
normalized.registry.set(normalizedChild, {id: normalizedChild, type: normalizedReference.payload.agentType, status: 'running', spawnedBy: 'formal-gates'})
normalized.setResponse(async args => {
  const original = normalized.acknowledge({...args, observation: {...args.observation, reference: normalizedReference}})
  return {result: original}
})
await normalized.dispatch({operations: [normalizedOperation]})
assert.deepEqual(normalized.calls.find(([method, args]) => method === 'worker' && args.observation)[1].observation.reference, {provider: 'claude-code', payload: {}})
assert(!normalized.files.has(normalizedOperation.directory + '/native-events.jsonl'), 'identity recovery must not manufacture original turn events')
let normalizedContinued = 0
const normalizedStep = async index => {
  for await (const chunk of normalized.hook('turn.step')(normalized.$, {agentId: normalizedChild, turnId: 'native-normalized-turn', index,
    model: normalizedOperation.choice.model, effort: normalizedOperation.choice.reasoningEffort}, async function* () { normalizedContinued++; yield {original: index} })) {}
}
await normalizedStep(0)
await normalized.dispatch({operations: [{...normalizedOperation, operation: 'send', reference: normalizedReference, messageId: 'normalized-message', message: 'original normalized body'}]})
normalized.$.tool.call = async request => {normalized.calls.push(['tool', request]); return {result: {task_id: request.task_id, task_type: 'local_agent'}}}
await normalized.dispatch({operations: [{...normalizedOperation, operation: 'stop', reference: normalizedReference, controlRequestId: 'normalized-stop'}]})
await normalizedStep(1)
assert.equal(normalizedContinued, 2, 'accepted state identity must return to the same child before and after send/stop')
assert.deepEqual(normalized.calls.find(([method]) => method === 'send')[1], {to: {agentId: normalizedChild}, text: 'original normalized body'})
assert.deepEqual(normalized.calls.find(([method]) => method === 'tool')[1], {tool: 'TaskStop', task_id: normalizedChild})
assert(normalized.calls.filter(([method, args]) => method === 'worker' && args.observation?.kind === 'running').every(([, args]) => JSON.stringify(args.observation.reference) === JSON.stringify(normalizedReference)))
assert(!normalized.calls.some(([method]) => method === 'spawn'))

const unprojected = await fixture()
const unprojectedOperation = operation('unprojected', 'observe')
unprojected.registry.set('native-unprojected', {id: 'native-unprojected', type: 'formal-gates:unprojected', status: 'running', spawnedBy: 'formal-gates'})
unprojected.setResponse(async args => ({result: {acceptance: {kind: 'EXECUTION_OBSERVATION', status: 'ACCEPTED', actionId: unprojectedOperation.material.actionId}}}))
await unprojected.dispatch({operations: [unprojectedOperation]})
let unprojectedContinued = false
for await (const chunk of unprojected.hook('turn.step')(unprojected.$, {agentId: 'native-unprojected', turnId: 'native-unprojected-turn', index: 0,
  model: unprojectedOperation.choice.model, effort: unprojectedOperation.choice.reasoningEffort}, async function* () { unprojectedContinued = true })) {}
assert.equal(unprojectedContinued, false, 'an accepted input candidate cannot replace the missing accepted-state reference')

for (const variant of ['multiple', 'nested', 'plugin']) {
  const invalid = await fixture()
  const issued = operation('invalid-registry', 'observe')
  invalid.registry.set('native-invalid', {id: 'native-invalid', type: 'formal-gates:' + issued.locator, status: 'completed', spawnedBy: 'formal-gates',
    ...(variant === 'nested' ? {parentId: 'native-outer'} : {}), ...(variant === 'plugin' ? {spawnedBy: 'another-plugin'} : {})})
  if (variant === 'multiple') invalid.registry.set('native-other', {id: 'native-other', type: 'formal-gates:' + issued.locator, status: 'completed', spawnedBy: 'formal-gates'})
  await invalid.dispatch({operations: [issued]})
  const failures = invalid.calls.filter(([method, args]) => method === 'worker' && operationFailure(args.observation))
  assert.equal(failures.length, 1, variant)
  const reason = variant === 'multiple' ? 'Original registered Claude child is not uniquely observable' : 'Original Claude child registry differs from its issued creation'
  assertOperationFailure(failures[0][1], issued, 'Error: ' + reason)
  assert(!invalid.calls.some(([method, args]) => method === 'spawn' || method === 'worker' && args.observation === undefined), 'invalid original identity must not fall back to another source: ' + variant)
}

for (const firstEvent of ['turn.step', 'tool.call', 'turn.complete', 'classic.SubagentStop']) {
  const issued = operation('reload-' + firstEvent.replaceAll('.', '-'))
  const original = await fixture()
  await original.dispatch({operations: [issued]})
  const accepted = original.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')[1].observation
  const child = accepted.reference.payload.session
  const reloaded = await fixture(original.files)
  reloaded.registry.set(child, {...original.registry.get(child)})
  reloaded.setReply(async args => args.operation === 'operations'
    ? {operations: [{...issued, operation: 'observe', reference: accepted.reference}]} : {operations: []})
  await reloaded.hook('session.start')(reloaded.$, {cwd: issued.request.engine.root}, async event => ({cwd: event.cwd}))
  assert.equal(reloaded.calls.filter(([method]) => method === 'register').length, 1)
  assert(!reloaded.calls.some(([method]) => method === 'spawn'))
  assert(reloaded.calls.some(([method, args]) => method === 'worker' && args.operation === 'operations'))
  if (firstEvent === 'turn.step') {
    let continued = false
    for await (const chunk of reloaded.hook(firstEvent)(reloaded.$, {agentId: child, turnId: 'turn-' + child, index: 1,
      model: issued.choice.model, effort: issued.choice.reasoningEffort}, async function* () { continued = true })) {}
    assert(continued)
    const saved = reloaded.files.get(issued.directory + '/native-events.jsonl').trim().split('\n').map(JSON.parse)
    assert(saved.some(entry => entry.type === 'turn.step' && entry.event.index === 1 && entry.event.agentId === child))
  } else if (firstEvent === 'tool.call') {
    const input = {tool: service + 'worker', agentId: child, operation: 'workspace', arguments: {action: 'context'}, tool_use_id: 'reloaded-call'}
    const reply = {text: 'original context'}
    assert.equal(await reloaded.hook('tool.call')(reloaded.$, input, async forwarded => {
      assert.deepEqual(forwarded, {...input, source: {session: issued.parent, agent: child}})
      return reply
    }), reply)
  } else {
    reloaded.registry.get(child).status = 'completed'
    const event = firstEvent === 'turn.complete' ? {agentId: child, turnId: 'turn-' + child, reason: 'answer'} : {agent_id: child}
    await reloaded.hook(firstEvent)(reloaded.$, event, async () => ({text: 'original completion'}))
    if (firstEvent === 'classic.SubagentStop') {
      assert(!reloaded.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'ended'))
      await reloaded.hook('turn.complete')(reloaded.$, {agentId: child, turnId: 'turn-' + child, reason: 'answer'}, async () => ({text: 'original completion'}))
    }
    assert(reloaded.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'ended' && args.observation.cause === 'completed'))
  }
  for (const [, args] of reloaded.calls.filter(([method, args]) => method === 'worker' && args.observation)) {
    assert.deepEqual(args.execution, issued.execution)
    assert.equal(args.observation.requestDigest, issued.requestDigest)
    assert.deepEqual(args.observation.reference, accepted.reference)
  }
  assert.equal(reloaded.calls.filter(([method, args]) => method === 'worker' && args.operation === 'operations').length, 1)
}

const initialized = await fixture()
const initializingOperations = [operation('early-native'), operation('initialized-sibling')]
let replyRegistration, enteredRegistration
const registrationReady = new Promise(resolve => { replyRegistration = resolve })
const registrationEntered = new Promise(resolve => { enteredRegistration = resolve })
const initializeType = initialized.$.agent.register
initialized.$.agent.register = async spec => {
  if (spec.name === 'initialized-sibling') {
    enteredRegistration()
    await registrationReady
  }
  return initializeType(spec)
}
let replyParent, enteredParent, firstIdentity = true
const parentReady = new Promise(resolve => { replyParent = resolve })
const parentEntered = new Promise(resolve => { enteredParent = resolve })
initialized.$.session.id = async () => {
  if (firstIdentity) {
    firstIdentity = false
    enteredParent()
    await parentReady
  }
  return 'parent'
}
let replyOperations, enteredOperations
const operationsReady = new Promise(resolve => { replyOperations = resolve })
const operationsEntered = new Promise(resolve => { enteredOperations = resolve })
initialized.setReply(async args => {
  if (args.operation !== 'operations') return {operations: []}
  enteredOperations()
  await operationsReady
  return {operations: initializingOperations}
})
const initializedSpawn = initialized.$.agent.spawn
initialized.$.agent.spawn = async request => {
  assert.equal(initialized.calls.filter(([method]) => method === 'register').length, initializingOperations.length,
    'the complete original operation set must finish initialization before any native creation')
  if (!request.subagentType.endsWith(':early-native')) return initializedSpawn(request)
  initialized.calls.push(['spawn', request])
  const child = 'early-child', turnId = 'early-turn'
  assert(!initialized.registry.has(child))
  let began = false
  await initialized.hook('turn.start')(initialized.$, {agentId: child, turnId, text: request.prompt}, async () => { began = true; return {turnId} })
  assert(began, 'an early turn without a registry row must not wait for its own spawn')
  await initialized.hook('classic.SubagentStart')(initialized.$, {session_id: 'parent', agent_type: request.subagentType,
    agent_id: child, transcript_path: '/original/parent.jsonl'}, async () => ({}))
  initialized.registry.set(child, {id: child, type: request.subagentType, status: 'running', spawnedBy: 'formal-gates'})
  let continued = false
  for await (const chunk of initialized.hook('turn.step')(initialized.$, {agentId: child, turnId, index: 0,
    model: 'original-model', effort: 'high'}, async function* () { continued = true })) {}
  assert(continued)
  return {agentId: child}
}
const activation = initialized.hook('session.start')(initialized.$, {cwd: '/project'}, async () => ({cwd: '/project'}))
await parentEntered
let oldTurnContinued = false
const oldTurn = initialized.hook('turn.start')(initialized.$, {agentId: 'unrelated-existing-child', turnId: 'unrelated-existing-turn'}, async () => {
  oldTurnContinued = true
  return {turnId: 'unrelated-existing-turn'}
})
await Promise.resolve()
assert.equal(oldTurnContinued, false, 'callbacks must wait while the original session identity is still loading')
replyParent()
await operationsEntered
assert.equal(oldTurnContinued, false, 'callbacks must keep waiting until original operations finish initialization')
assert(!initialized.calls.some(([method]) => method === 'register' || method === 'spawn'))
replyOperations()
await registrationEntered
assert.equal(oldTurnContinued, false, 'callbacks must wait for the original job initialization to finish')
assert(!initialized.calls.some(([method]) => method === 'spawn'), 'native work must not start while another original type is still registering')
replyRegistration()
await Promise.all([activation, oldTurn])
assert.equal(oldTurnContinued, true)
assert.equal(initialized.calls.filter(([method]) => method === 'spawn').length, 2)
assert(initialized.calls.some(([method, args]) => method === 'worker' && args.execution?.executionId === initializingOperations[0].execution.executionId && args.observation?.kind === 'running'))
assert(initialized.calls.some(([method, args]) => method === 'worker' && args.execution?.executionId === initializingOperations[1].execution.executionId && args.observation?.kind === 'running'))

for (const reopened of [false, true]) {
  const original = await fixture()
  const sibling = operation('terminal-sibling')
  const waiting = operation('pending-sibling')
  const successor = operation('independent-native-successor')
  const afterTerminal = operation('after-independent-terminal')
  await original.dispatch({operations: [sibling, waiting]})
  const reference = child => original.calls.find(([method, args]) => method === 'worker' &&
    args.execution?.executionId === child.execution.executionId && args.observation?.kind === 'running')[1].observation.reference
  const originalSibling = {...sibling, operation: 'observe', reference: reference(sibling)}
  const pending = {...waiting, operation: reopened ? 'observe' : 'send', reference: reference(waiting),
    messageId: 'pending-original-message', message: 'original pending supplemental message'}
  const bridge = reopened ? await fixture(original.files) : original
  if (reopened) {
    for (const [id, agent] of original.registry) bridge.registry.set(id, {...agent})
  } else {
    bridge.registry.get(originalSibling.reference.payload.session).status = 'completed'
    await original.hook('turn.start')(original.$, {agentId: originalSibling.reference.payload.session, turnId: 'original-terminal-turn'}, async () => ({}))
    await original.hook('turn.complete')(original.$, {agentId: originalSibling.reference.payload.session, turnId: 'original-terminal-turn', reason: 'answer'}, async () => {
      // The original terminal remains in the native evidence for the next batch.
      return {text: 'original completion'}
    })
  }
  const held = Promise.withResolvers()
  const blocked = Promise.withResolvers()
  const startedSuccessor = Promise.withResolvers()
  const startedAfterTerminal = Promise.withResolvers()
  const trace = []
  const originalRegister = bridge.$.agent.register
  bridge.$.agent.register = async spec => {
    if (reopened && spec.name === pending.locator) {
      blocked.resolve()
      await held.promise
    }
    return originalRegister(spec)
  }
  const originalSpawn = bridge.$.agent.spawn
  bridge.$.agent.spawn = async args => {
    const item = [successor, afterTerminal].find(candidate => args.subagentType === 'formal-gates:' + candidate.locator)
    assert.ok(item, 'recovered original workers must not be spawned again')
    assert.deepEqual(args, {subagentType: 'formal-gates:' + item.locator, prompt: item.request.prompt,
      description: item.material.actionId, cwd: item.workspace})
    trace.push('spawn ' + item.locator)
    return originalSpawn(args)
  }
  bridge.$.session.send = async args => {
    assert.deepEqual(args, {to: {agentId: pending.reference.payload.session}, text: pending.message})
    throw Error('pending native error')
  }
  const accepted = new Map()
  bridge.setResponse(async args => {
    if (args.operation === 'operations') {
      assert(reopened)
      assert.deepEqual(args, {operation: 'operations', root: '/project', parent: 'parent', source: {session: 'parent', permissionMode: 'bypassPermissions'}})
      return {result: {operations: [pending, originalSibling]}}
    }
    assert.equal(args.operation, 'observe')
    const item = [pending, originalSibling, successor, afterTerminal].find(value => value.execution.executionId === args.execution.executionId)
    assert.deepEqual(args.execution, item.execution)
    assert.equal(args.runId, item.execution.runId)
    assert.equal(args.root, item.request.engine.root)
    assert.equal(args.observation?.requestDigest, item.requestDigest)
    if (!reopened && item === pending) {
      assertOperationFailure(args, pending, 'Error: pending native error')
      blocked.resolve()
      await held.promise
      return {result: bridge.acknowledge(args), error: 'pending native error for ' + pending.execution.executionId}
    }
    const next = item === originalSibling ? successor : item === successor ? afterTerminal : undefined
    const fact = args.observation
    if (!args.observeOnly && fact.kind === 'running') {
      if (item === successor) startedSuccessor.resolve()
      if (item === afterTerminal) startedAfterTerminal.resolve()
    }
    if (!args.observeOnly && next && fact.kind === 'ended' && !accepted.has(item.execution.executionId)) {
      assert.equal(fact.cause, 'completed')
      const evidence = JSON.parse(bridge.files.get(fact.source))
      assert.equal(evidence.native.agent.id, fact.reference.payload.session)
      assert.equal(evidence.native.agent.status, 'completed')
      assert.deepEqual(evidence.execution, item.execution)
      accepted.set(item.execution.executionId, fact.eventId)
      trace.push('terminal ' + item.locator)
      return {result: bridge.acknowledge(args, {operations: [next]})}
    }
    return {result: bridge.acknowledge(args)}
  })
  const activation = reopened
    ? bridge.hook('session.start')(bridge.$, {cwd: '/project'}, async () => ({}))
    : bridge.dispatch({operations: [pending, originalSibling]})
  const complete = async (item, agentId, turnId) => {
    await bridge.hook('turn.complete')(bridge.$, {agentId, turnId, reason: 'answer'}, async () => {
      bridge.registry.get(agentId).status = 'completed'
      return {text: 'native completion for ' + item.locator}
    })
  }
  const reachedWhilePending = async original => {
    let timeout
    try {
      return await Promise.race([original.then(() => true), new Promise(resolve => { timeout = setTimeout(() => resolve(false), 600) })])
    } finally {
      clearTimeout(timeout)
    }
  }
  await blocked.promise
  const originalCompletion = reopened ? complete(sibling, originalSibling.reference.payload.session, 'recovered-sibling-turn') : undefined
  const secondCompletion = await reachedWhilePending(startedSuccessor.promise)
    ? complete(successor, 'child-' + successor.locator, 'turn-child-' + successor.locator) : undefined
  if (secondCompletion) await reachedWhilePending(startedAfterTerminal.promise)
  const beforeRelease = [...trace]
  held.resolve()
  const [reply] = await Promise.all([activation, originalCompletion, secondCompletion])
  assert.deepEqual(beforeRelease, ['terminal ' + sibling.locator, 'spawn ' + successor.locator,
    'terminal ' + successor.locator, 'spawn ' + afterTerminal.locator], reopened ? 'original cold callback was blocked' : 'original warm callback was blocked')
  assert.deepEqual(trace, beforeRelease, 'late native responses must not start an original successor a second time')
  if (!reopened) assert.match(reply.deny, /pending native error for execution-pending-sibling/)
  console.log(JSON.stringify({case:reopened ? 'recovered sibling completes during original registration' : 'native sibling completes while the original message error is pending',
    beforeRelease, terminalEvents: [...accepted.values()]}))
}

const initializationError = await fixture()
const registerOriginal = initializationError.$.agent.register
initializationError.$.agent.register = async spec => {
  if (spec.name === 'unavailable-registration') throw Error('original native registration unavailable')
  return registerOriginal(spec)
}
initializationError.setReply(async args => args.operation === 'operations'
  ? {operations: [operation('unavailable-registration'), operation('available-registration')]} : {operations: []})
await initializationError.hook('session.start')(initializationError.$, {cwd: '/project'}, async () => ({cwd: '/project'}))
assert.equal(initializationError.calls.filter(([method]) => method === 'spawn').length, 1)
assert(initializationError.calls.some(([method, args]) => method === 'worker' && args.execution?.executionId === 'execution-unavailable-registration' && args.observation.reason?.includes('original native registration unavailable')))
assert(initializationError.calls.some(([method, args]) => method === 'worker' && args.execution?.executionId === 'execution-available-registration' && args.observation?.kind === 'running'))

const mixedOriginal = await fixture()
const mixedIssued = ['observed-native', 'messaged-native', 'stopped-native'].map(name => operation(name))
await mixedOriginal.dispatch({operations: mixedIssued})
const mixedReload = await fixture(mixedOriginal.files)
for (const [id, agent] of mixedOriginal.registry) mixedReload.registry.set(id, {...agent})
const mixedOperations = mixedIssued.map((issued, index) => ({...issued, operation: ['observe', 'send', 'stop'][index],
  reference: mixedOriginal.calls.find(([method, args]) => method === 'worker' && args.execution?.executionId === issued.execution.executionId && args.observation?.kind === 'running')[1].observation.reference,
  ...(index === 1 ? {messageId: 'original-reloaded-message', message: 'original reloaded body'} : {}),
  ...(index === 2 ? {controlRequestId: 'original-reloaded-stop'} : {})}))
mixedOperations.push(operation('new-native'))
mixedReload.setReply(async args => args.operation === 'operations' ? {operations: mixedOperations} : {operations: []})
await mixedReload.hook('session.start')(mixedReload.$, {cwd: '/project'}, async () => ({cwd: '/project'}))
assert.equal(mixedReload.calls.filter(([method]) => method === 'register').length, 4)
assert.equal(mixedReload.calls.filter(([method]) => method === 'spawn').length, 1)
assert.deepEqual(mixedReload.calls.find(([method]) => method === 'send')[1], {to: {agentId: mixedOperations[1].reference.payload.session}, text: mixedOperations[1].message})
assert.deepEqual(mixedReload.calls.find(([method]) => method === 'tool')[1], {tool: 'TaskStop', task_id: mixedOperations[2].reference.payload.session})
for (const operation of mixedOperations) assert(mixedReload.calls.some(([method, args]) => method === 'worker' && args.execution?.executionId === operation.execution.executionId && args.observation))

if (process.argv[2]) {
  const publicInput = JSON.parse(readFileSync(process.argv[2], 'utf8'))
  for (const [index, issued] of publicInput.operations.entries()) {
    const childPrefix = 'child-' + issued.parent + '-'
    const request = async body => (await fetch(publicInput.url, {method: 'POST', body: JSON.stringify({parent: issued.parent, ...body})})).json()
    const response = (args, files) => request({execution: issued.execution, observation: args.observation, observeOnly: args.observeOnly, files: [...files]})
    const beforeModel = async child => assert.deepEqual(await request({execution: issued.execution, child}), {qualified: true})
    if (index === 5) {
      const stored = await fixture(new Map(), issued.parent)
      stored.setResponse(args => response(args, stored.files))
      assert.equal((await stored.dispatch({operations: [{...issued, operation: 'observe'}]})).deny, undefined)
      assert(stored.calls.some(([method, args]) => method === 'worker' && args.operation === 'observe' && args.observation === undefined))
      assert.deepEqual(await request({execution: issued.execution, child: 'stored-native-child', terminal: true}), {terminated: true, cause: 'completed'})
      assert(!stored.calls.some(([method]) => method === 'spawn'))
      assert(!stored.files.has(issued.directory + '/native-events.jsonl'))
      const receipts = stored.calls.length
      await stored.hook('classic.SubagentStop')(stored.$, {agent_id: 'stored-native-child'}, async () => ({}))
      assert.equal(stored.calls.length, receipts, 'the accepted original terminal execution must retire its cache')
      continue
    }
    if (index === 6) {
      const restored = await fixture(new Map(), issued.parent)
      const child = 'native-recovered-' + issued.parent
      const config = issued.request.binding.environment.CLAUDE_CONFIG_DIR.replaceAll('\\', '/')
      const parentPath = config + '/projects/workspace/' + issued.parent + '.jsonl'
      const childPath = parentPath.slice(0, -'.jsonl'.length) + '/subagents/agent-' + child + '.jsonl'
      restored.files.set(parentPath, JSON.stringify({type: 'user', sessionId: issued.parent, cwd: issued.workspace}) + '\n')
      restored.files.set(childPath, JSON.stringify({type: 'user', sessionId: issued.parent, agentId: child, isSidechain: true, cwd: issued.workspace}) + '\n')
      restored.files.set(childPath.replace(/\.jsonl$/, '.meta.json'), JSON.stringify({agentType: 'formal-gates:' + issued.locator, pluginSteered: true}))
      restored.registry.set(child, {id: child, type: 'formal-gates:' + issued.locator, status: 'running', spawnedBy: 'formal-gates'})
      restored.setResponse(args => response(args, restored.files))
      assert.equal((await restored.dispatch({operations: [{...issued, operation: 'observe'}]})).deny, undefined)
      const birth = restored.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'started')[1].observation
      assert.deepEqual(birth.reference, {provider: 'claude-code', payload: {}})
      assert(!restored.files.has(issued.directory + '/native-events.jsonl'))
      let continued = false
      for await (const chunk of restored.hook('turn.step')(restored.$, {agentId: child, turnId: 'recovered-native-turn', index: 0,
        model: issued.choice.model, effort: issued.choice.reasoningEffort}, async function* () { await beforeModel(child); continued = true })) {}
      assert(continued, 'the canonical state reference must reach the first native step after a lost acknowledgement')
      const running = restored.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')[1].observation
      assert.equal(running.reference.payload.session, child)
      assert.equal(running.reference.payload.parent, issued.parent)
      assert.equal(running.reference.payload.agentType, 'formal-gates:' + issued.locator)
      assert(!restored.calls.some(([method]) => method === 'spawn'))
      continue
    }
    let live
    if (index === 0) {
      live = await fixture(new Map(), issued.parent, issued.directory + '/original', childPrefix)
      live.setResponse(args => response(args, live.files))
      live.setBeforeModel(beforeModel)
      assert.equal((await live.dispatch({operations: [issued]})).deny, undefined)
    } else {
      live = await awaitingStep(issued, {originalRoot: issued.directory + '/original', child: childPrefix + issued.locator, response, beforeModel, deferCreation: index === 2})
      if (index === 2) {
        const awaiting = await fixture(live.files, issued.parent, issued.directory + '/original', childPrefix)
        awaiting.registry.set(live.child, {...live.registry.get(live.child)})
        awaiting.setResponse(args => response(args, awaiting.files))
        assert.equal((await awaiting.dispatch({operations: [{...issued, operation: 'observe'}]})).deny, undefined)
        assert(!awaiting.calls.some(([method]) => method === 'spawn'))
        assert.equal(awaiting.calls.filter(([method]) => method === 'register').length, 1)
        const creation = live
        await creation.begin(awaiting)
        assert.equal((await awaiting.dispatch({operations: [{...issued, operation: 'observe'}]})).deny, undefined)
        live = {...awaiting, child: creation.child, startEvent: creation.startEvent, step: creation.step,
          advance: event => creation.advance(event, awaiting)}
      }
      if (index >= 3) {
        const reason = index === 3 ? 'aborted' : 'error', cause = index === 3 ? 'interrupted' : 'failed'
        live.registry.get(live.child).status = index === 3 ? 'killed' : 'failed'
        await live.hook('turn.complete')(live.$, {agentId: live.child, turnId: live.startEvent.turnId, reason, isAborted: index === 3}, async () => ({}))
        const restored = await fixture(live.files, issued.parent, issued.directory + '/original', childPrefix)
        restored.registry.set(live.child, {...live.registry.get(live.child)})
        restored.setResponse(args => response(args, restored.files))
        assert.equal((await restored.dispatch({operations: [{...issued, operation: 'observe'}]})).deny, undefined)
        assert.deepEqual(await request({execution: issued.execution, child: live.child, terminal: true}), {terminated: true, cause})
        assert(!live.calls.some(([method, args]) => method === 'worker' && args.observation?.kind === 'running'), 'a native abort or failure before a model request must not acquire a fabricated model step')
        assert.equal(live.delivery.length, 0)
        continue
      }
      assert.deepEqual(await request({execution: issued.execution, child: live.child, probe: true}), {pending: true})
      assert.equal(await live.advance(), true)
    }
    assert(!live.calls.some(([method, args]) => method === 'worker' && operationFailure(args.observation)), 'normal native creation order must never be recorded as unknown')
    const admitted = live.calls.find(([method, args]) => method === 'worker' && args.observation?.kind === 'running')?.[1].observation
    assert(admitted, 'the original first model step must produce a real running observation')
    const originalHandle = admitted.reference
    const recovered = await fixture(live.files, issued.parent, issued.directory + '/original', childPrefix)
    recovered.registry.set(originalHandle.payload.session, {...live.registry.get(originalHandle.payload.session)})
    recovered.setResponse(async args => request({execution: issued.execution, observation: args.observation, files: [...recovered.files]}))
    assert.equal((await recovered.dispatch({operations: [{...issued, operation: index === 0 ? 'start' : 'observe'}]})).deny, undefined)
    assert(!recovered.calls.some(([method]) => method === 'spawn'), 'reloading original creation facts must not repeat native creation')
    assert.equal(recovered.calls.filter(([method]) => method === 'register').length, 1)
    assert.deepEqual(recovered.calls.find(([method, args]) => method === 'worker' && args.observation)[1].observation.reference, originalHandle)
    await recovered.hook('tool.call')(recovered.$, {tool: service + 'worker', operation: 'workspace', arguments: {action: 'context'}, execution: issued.execution, agentId: originalHandle.payload.session}, async event => {
      assert.deepEqual(event.source, {session: issued.parent, agent: originalHandle.payload.session})
      assert.deepEqual(await request({execution: issued.execution, child: originalHandle.payload.session}), {qualified: true})
      return {text: '{}'}
    })
    let continued = false
    for await (const chunk of live.hook('turn.step')(live.$, {agentId: originalHandle.payload.session, turnId: 'turn-' + originalHandle.payload.session, index: 1, model: 'wrong-model', effort: 'high'}, async function* () { continued = true })) {}
    assert.equal(continued, false, 'the public selection verifier must block an unselected model')
    assert(live.delivery.at(-1).message.content[0].text.includes('model'))
  }
  console.log('Original observations passed the public verifier and persistent worker qualification before each first model continuation; unselected models stayed unsent')
}

console.log('Claude native operations, original registration, response payloads and callback ownership passed')
console.log(JSON.stringify({sourceSHA256: createHash('sha256').update(source).digest('hex'), parallelOperations: independent.length,
  originalResponseBytes: paths.reduce((sum, path) => sum + Buffer.byteLength(parallel.files.get(path)), 0),
  spawned: parallel.calls.filter(([method]) => method === 'spawn').length,
  observations: parallel.calls.filter(([method, args]) => method === 'worker' && args.observation).length,
  originalPromptBytes: Buffer.byteLength(independent[0].request.prompt)}))
