import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { readFileSync, writeFileSync, appendFileSync } from 'node:fs'
import { createHash } from 'node:crypto'
import { join } from 'node:path'
import childProcess from 'node:child_process'
import { syncBuiltinESMExports } from 'node:module'
import { StringDecoder } from 'node:string_decoder'
import { assertNoDshAnswer, captureDshRecords, createDshSession, dshReplyText, dshReplyWork, loadDshPlugin, mountDshDisplay, mountDshSDKTools, mountDshSessions, reopenDshReview, waitForDshReview } from '../../validate/testdata/dsh_plugin_fixture.mjs'

const [sdk, root, mode, stateFile, evidence] = process.argv.slice(2)
const frames = []
const nativeSpawn = childProcess.spawn
childProcess.spawn = function (...args) {
  const child = nativeSpawn.apply(this, args)
  if (args[1]?.[0] === 'workflow' && args[1]?.[1] === 'serve') {
    const pending = new Map()
    const decoders = new Map()
    const observe = (direction, chunk) => {
      if (!decoders.has(direction)) {
        decoders.set(direction, new StringDecoder('utf8'))
      }
      const text = Buffer.isBuffer(chunk) ? decoders.get(direction).write(chunk) : String(chunk)
      const lines = ((pending.get(direction) ?? '') + text).split('\n')
      pending.set(direction, lines.pop())
      for (const line of lines.filter(Boolean)) {
        try {
          const frame = { direction, connection: child.pid, ...JSON.parse(line) }
          frames.push(frame)
          appendFileSync(`${evidence}/protocol.jsonl`, JSON.stringify(frame) + '\n')
        } catch {}
      }
    }
    const write = child.stdin.write
    child.stdin.write = function (chunk, ...rest) {
      observe('host-to-program', chunk)
      return write.call(this, chunk, ...rest)
    }
    child.stdout.on('data', chunk => observe('program-to-host', chunk))
  }
  return child
}
syncBuiltinESMExports()
const { apply } = await loadDshPlugin()
const load = name => import(pathToFileURL(`${sdk}/@deepseek-ai/${name}/lib/index.js`).href)
const { Context } = await load('cordis')
const { Loader } = await load('cordis-plugin-loader')
const { SystemPrompt } = await load('dsh-system-prompt')
const { SessionQueryEngine } = await load('dsh-session-query')
const { UserQuestionError, UserQuestionService } = await load('dsh-user-questions')
const { createToolResultMessage } = await load('dsh-llm')
const { apply: applyPersistence } = await load('dsh-session-persistence-jsonl')
const context = new Context()
context.baseUrl = pathToFileURL(join(sdk, '@deepseek-ai', 'dsh', 'package.json')).href
new Loader(context, {baseUrl: context.baseUrl})
new SystemPrompt(context, SystemPrompt.Config({}))
const sessions = await mountDshSessions(context, load)
context.reflect.provide('sandboxPolicy', {resolve: ({session}) => ({mode: 'danger-full-access', workspaceRoot: session.header.cwd})})
await applyPersistence(context, {root: join(evidence, 'sessions'), listConcurrency: 1})
const session = await createDshSession(context, 'original-dsh-form', {cwd: root})
session.append('turn/start', { turn: 0 })
await sessions.flush(session)
const {transcript, requestId} = await waitForDshReview(context, session)
new SessionQueryEngine(context)
const {tools, batchAPI} = await mountDshSDKTools(context, load)
assert(batchAPI, 'the SDK fixture requires native batch execution')
const agent = { id: session.id, ctx: context, session }
context.reflect.provide('agents', { get: id => id === agent.id ? agent : undefined, roots: () => [agent] })
new UserQuestionService(context)
const endpoint = '/api/formal-gates/confirmation-display'
const takeDisplay = captureDshRecords(context)
let displayRoute
mountDshDisplay(context, route => {
  assert.equal(displayRoute, undefined)
  assert.equal(route.path, endpoint)
  assert.deepEqual(route.methods, ['POST'])
  assert.equal(route.requestBody, 'buffered')
  displayRoute = route.fetch
})
let asks = 0
const raw = '  SDK 原话\n保留🙂  '
const rejectFirst = mode === 'cancel'
context.on('user-questions/request', async request => {
  asks++
  assert.equal(request.agent, agent)
  assert(request.signal instanceof AbortSignal)
  assert.equal(request.questions.length, 1)
  const [{id, options}] = request.questions
  const labels = options.map(option => option.label)
  const separately = mode === 'text-only' && asks === 2
  assert.deepEqual(labels, separately ? ['1: 采纳', '2: 不采纳'] : ['1: 采纳', '2: 不采纳', '3: 选择并写说明'])
  assert(!JSON.stringify(request.questions).includes('missing documentation detail'), 'the native card carries no body')
  if (asks === 1 && mode === 'cancel') {
    throw new UserQuestionError('user cancelled original question', 'ASK_CANCELLED')
  }
  if (mode === 'text-only' && asks === 1) {
    return { answers: [{ id, selected: [], custom: raw }] }
  }
  const dismiss = mode === 'cancel' || mode === 'DISMISS'
  return { answers: [{ id, selected: [labels[dismiss ? 1 : 0]], ...(separately || mode === 'no-comment' ? {} : { custom: raw }) }] }
})
async function mountPlugin() {
  const plugin = context.plugin({ apply: scope => apply(scope, { provider: 'deepseek-harness' }) })
  for (let attempt = 0; !tools.get('drive', agent) && attempt < 200; attempt++) {
    await new Promise(resolve => setTimeout(resolve, 10))
  }
  assert(tools.get('drive', agent))
  return plugin
}
let plugin = await mountPlugin()
async function invoke(callId, args) {
  const call = session.append('tool/call', { turn: 0, step: 0, callId, name: 'drive', arguments: JSON.stringify(args) })
  const batch = await tools.execute({ calls: [{ type: 'tool-call', id: callId, name: 'drive', arguments: JSON.stringify(args) }], agent, signal: new AbortController().signal })
  assert.equal(batch.results.length, 1)
  assert.equal(batch.results[0].callId, callId)
  const result = batch.results[0].result
  const message = createToolResultMessage({ callId, content: result.content, isError: result.isError })
  session.append('tool/result', { turn: 0, step: 0, message, ...(result.meta ? { meta: result.meta } : {}) }, { surfaceOp: 'append', sourceEventSeqs: [call.seq] })
  return result
}

async function display(prepared) {
  assert.equal(prepared.isError, false, JSON.stringify(prepared))
  assertNoDshAnswer(dshReplyText(prepared.value))
  const card = takeDisplay(session, prepared)
  const published = frames.findLast(frame => frame.direction === 'program-to-host' &&
    frame.method === 'formal-gates/confirmation-display' && frame.params.receipt === card.receipt)
  assert.deepEqual(published?.params, card)
  const accepted = frames.find(frame => frame.direction === 'host-to-program' &&
    frame.connection === published.connection && frame.id === published.id && frame.result)
  assert.deepEqual(accepted?.result, {ok: true})
  assert(!prepared.content.some(block => block.type === 'text' && block.text.includes(card.body)), 'private display body reached the model result')
  const rpcId = `display:${card.receipt}`
  const cursor = frames.length
  const response = await displayRoute(new Request(`http://localhost${endpoint}`, {
    method: 'POST', headers: {'content-type': 'application/json'},
    body: JSON.stringify({rpcId, payload: {session: session.id, receipt: card.receipt}}),
  }))
  assert.equal(response.status, 200)
  const reply = await response.json()
  assert.equal(reply.type, 'server-response')
  assert.equal(reply.rpcId, rpcId)
  assert.deepEqual(reply.result, {ok: true})
  const after = frames.slice(cursor)
  const calls = after.filter(frame => frame.direction === 'host-to-program' && frame.method === 'tools/call' && frame.params.name === 'record_confirmation_display')
  assert.equal(calls.length, 1)
  const [call] = calls
  assert.equal(call.connection, published.connection, 'display reply changed its original root connection')
  assert.deepEqual(call.params.arguments, {receipt: card.receipt})
  assert.deepEqual(call.params._meta['formal-gates/owner'], {provider: 'deepseek-harness', session: session.id, transcript})
  const original = after.find(frame => frame.direction === 'program-to-host' && frame.connection === call.connection && frame.id === call.id)?.result
  assert.equal(original?.isError, false, JSON.stringify(original))
  return original
}

const feedback = await invoke('feedback-form', { root, run: 1 })
const runId = 'native-form'
assert.equal(asks, 0, 'the native question opened before the display receipt')
const originalState = createHash('sha256').update(readFileSync(stateFile)).digest('hex')
let accepted
let backgroundAcceptance = false
if (rejectFirst) {
  const rejected = await display(feedback)
  assert.equal(asks, 1)
  assert.equal(createHash('sha256').update(readFileSync(stateFile)).digest('hex'), originalState, 'unaccepted question changed original candidate state')
  const reopen = reopenDshReview(dshReplyText(rejected), runId)
  const recovered = await invoke('recover-form', { root, run: 1 })
  assert.equal(recovered.isError, false, JSON.stringify(recovered))
  assert.deepEqual(reopenDshReview(dshReplyText(recovered.value), runId), reopen)
  assert.equal(asks, 1, 'recovery reopened question')
  accepted = await display(await invoke('accepted-form', { root, reply: reopen }))
  const current = dshReplyText(accepted)
  if (!current.includes('用户在表单中的回答：')) {
    backgroundAcceptance = true
    // The foreground may return the original Ask while its receiver is still
    // attached. Only collect the reply after that call completes the original form.
    assert(current.startsWith(`流程：${runId}\n流程正在等待决定。`), current)
    let decision
    for (let attempt = 0; !decision && attempt < 1000; attempt++) {
      decision = JSON.parse(readFileSync(stateFile)).content.decisions[requestId]
      if (!decision) await new Promise(resolve => setTimeout(resolve, 10))
    }
    assert.equal(asks, 2, 'the original receiver did not deliver exactly one second native form')
    assert.equal(decision?.userInput?.choice, 'review-findings', JSON.stringify(decision))
    assert.equal(decision.userInput.text, raw, JSON.stringify(decision))
    const collected = await invoke('collect-accepted-form', { root, run: 1 })
    assert.equal(collected.isError, false, JSON.stringify(collected))
    accepted = collected.value
  }
} else {
  accepted = await display(feedback)
}
assert.equal(accepted.isError, false, JSON.stringify(accepted))
const reply = dshReplyText(accepted)
console.log(reply)
const shown = dshReplyWork(reply).filter(task => task.kind === 'SHOW')
assert.deepEqual(shown.map(task => task.quoted), mode === 'no-comment' ? [] : [raw])
if (mode === 'no-comment') assert.deepEqual(dshReplyWork(reply).map(task => task.kind), ['REVISE'])
if (mode === 'DISMISS') {
  assert(reply.includes('流程已完成。'), reply)
  const driveCall = callId => frames.findLast(frame => frame.direction === 'host-to-program' && frame.method === 'tools/call' &&
    frame.params.name === 'drive' && frame.params._meta['formal-gates/call-id'] === callId)
  const initialConnection = driveCall('feedback-form').connection
  await plugin.dispose()
  displayRoute = undefined
  plugin = await mountPlugin()
  const recovered = await invoke('reconnect-original-reply', {root, run: 1})
  assert.equal(recovered.isError, false, JSON.stringify(recovered))
  assert.notEqual(driveCall('reconnect-original-reply').connection, initialConnection)
  assert(dshReplyText(recovered.value).includes('流程已完成。'))
  assert.deepEqual(dshReplyWork(dshReplyText(recovered.value)), shown)
  const received = await invoke('acknowledge-original-reply', {root, reply: {item: shown[0].item}})
  assert.equal(received.isError, false, JSON.stringify(received))
  assert(dshReplyText(received.value).includes('流程已完成。'))
  assertNoDshAnswer(dshReplyText(received.value))
  const settled = await invoke('after-original-reply-acknowledgement', {root, run: 1})
  assert.equal(settled.isError, true, JSON.stringify(settled))
  assert.match(settled.error.message, /run number is not in the current choices/)
}
assert.equal(asks, rejectFirst || mode === 'text-only' ? 2 : 1)
const inits = frames.filter(frame => frame.direction === 'host-to-program' && frame.method === 'initialize')
assert(inits.some(frame => frame.params.capabilities.extensions?.['openai/elicitation']?.form && typeof frame.params.capabilities.extensions['openai/elicitation'].form === 'object'))
const nativeRequests = frames.filter(frame => frame.direction === 'program-to-host' && frame.method === 'openai/elicitation/create')
assert.equal(nativeRequests.length, asks)
const responses = nativeRequests.map(frame => {
  assert.equal(frame.params.mode, 'form')
  assert.deepEqual(Object.keys(frame.params.requestedSchema.properties), ['choice'])
  return frames.find(answer => answer.direction === 'host-to-program' &&
    answer.connection === frame.connection && answer.id === frame.id && answer.result).result
})
if (rejectFirst) assert.deepEqual(responses[0], {action: 'cancel'})
const response = responses.at(-1)
assert.equal(response.action, 'accept')
assert.equal(JSON.stringify(responses).includes(JSON.stringify(raw)), mode !== 'no-comment')
assert.equal(frames.filter(frame => frame.direction === 'program-to-host' && frame.method === 'elicitation/create').length, 0)
const controls = frames.filter(frame => frame.method === 'formal-gates/nativeControl').length
assert.equal(controls, 0, 'a business decision must stay on the original form channel')
writeFileSync(`${evidence}/sdk-result.json`, JSON.stringify({ mode, asks, nativeControls: controls, reply, backgroundAcceptance }, null, 2))
console.log(JSON.stringify({ mode, asks, nativeControls: controls, response, backgroundAcceptance }))
await plugin.dispose()
