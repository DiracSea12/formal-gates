import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { readFileSync, writeFileSync, appendFileSync } from 'node:fs'
import { createHash } from 'node:crypto'
import childProcess from 'node:child_process'
import { syncBuiltinESMExports } from 'node:module'
import { StringDecoder } from 'node:string_decoder'

const [sdk, root, mode, stateFile, evidence] = process.argv.slice(2)
const frames = []
const nativeSpawn = childProcess.spawn
childProcess.spawn = function (...args) {
  const child = nativeSpawn.apply(this, args)
  if (args[1]?.[0] === 'workflow' && args[1]?.[1] === 'serve') {
    const pending = new Map(), decoders = new Map()
    const observe = (direction, chunk) => {
      if (!decoders.has(direction)) decoders.set(direction, new StringDecoder('utf8'))
      const text = Buffer.isBuffer(chunk) ? decoders.get(direction).write(chunk) : String(chunk)
      const lines = ((pending.get(direction) ?? '') + text).split('\n')
      pending.set(direction, lines.pop())
      for (const line of lines.filter(Boolean)) {
        try { const frame = { direction, ...JSON.parse(line) }; frames.push(frame); appendFileSync(`${evidence}/protocol.jsonl`, JSON.stringify(frame) + '\n') } catch {}
      }
    }
    const write = child.stdin.write
    child.stdin.write = function (chunk, ...rest) { observe('host-to-program', chunk); return write.call(this, chunk, ...rest) }
    child.stdout.on('data', chunk => observe('program-to-host', chunk))
  }
  return child
}
syncBuiltinESMExports()
const { apply } = await import('../../validate/dsh_plugin.mjs')
const load = name => import(pathToFileURL(`${sdk}/@deepseek-ai/${name}/lib/index.js`).href)
const { Context } = await load('cordis')
const { SystemPrompt } = await load('dsh-system-prompt')
const { ToolRuntime } = await load('dsh-tools')
const { apply: applyNativeExecutor } = await load('dsh-tool-executor-native')
const { SessionStore } = await load('dsh-session')
const { SessionQueryEngine } = await load('dsh-session-query')
const { UserQuestionService } = await load('dsh-user-questions')
const { createToolResultMessage } = await load('dsh-llm')
const ctx = new Context()
new SystemPrompt(ctx, {})
const sessions = new SessionStore(ctx)
const session = sessions.create('original-dsh-form', { meta: { cwd: root } })
session.append('turn/start', { turn: 0 })
new SessionQueryEngine(ctx)
const tools = new ToolRuntime(ctx)
applyNativeExecutor(ctx)
const agent = { id: session.id, ctx, session }
ctx.provide('agents', { get: id => id === agent.id ? agent : undefined, roots: () => [agent] })
new UserQuestionService(ctx)
let asks = 0
const raw = '  SDK 原话\n保留🙂  '
const rejectFirst = ['missing-reason', 'text-only', 'cancel'].includes(mode)
ctx.on('user-questions/request', async request => {
  asks++
  assert.equal(request.agent, agent)
  assert(request.signal instanceof AbortSignal)
  assert.equal(request.questions.length, 1, 'choice and independent text must be one native question')
  const question = request.questions[0]
  assert.equal(question.id, 'choice')
  assert.equal(question.multiSelect, true)
  assert.equal(question.options.length, 3)
  if (asks === 1 && mode === 'cancel') throw Object.assign(new Error('user cancelled original question'), { code: 'ASK_CANCELLED' })
  if (asks === 1 && mode === 'text-only') return { answers: [{ id: question.id, selected: [], custom: raw }] }
  const choice = rejectFirst ? 'DEFER' : mode
  const index = { CONFIRM: 0, DISMISS: 1, DEFER: 2 }[choice]
  return { answers: [{ id: question.id, selected: [question.options[index].label], ...(asks === 1 && mode === 'missing-reason' ? {} : { custom: raw }) }] }
})
apply(ctx, { provider: 'deepseek-harness' })
for (let i = 0; !tools.get('drive', agent) && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert(tools.get('drive', agent))
async function invoke(callId, args, deliver = true) {
  const call = session.append('tool/call', { turn: 0, step: 0, callId, name: 'drive', arguments: JSON.stringify(args) })
  const batch = await tools.execute({ calls: [{ type: 'tool-call', id: callId, name: 'drive', arguments: JSON.stringify(args) }], agent, signal: new AbortController().signal })
  assert.equal(batch.results.length, 1)
  assert.equal(batch.results[0].callId, callId)
  const result = batch.results[0].result
  if (deliver) {
    const message = createToolResultMessage({ callId, content: result.content, isError: result.isError })
    session.append('tool/result', { turn: 0, step: 0, message, ...(result.meta ? { meta: result.meta } : {}) }, { surfaceOp: 'append', sourceEventSeqs: [call.seq] })
  }
  return result
}
const feedback = await invoke('feedback-form', { root, run: 1 })
assert.equal(feedback.isError, false, JSON.stringify(feedback))
assert.equal(feedback.value.structuredContent.boundary, 'REVIEW_FEEDBACK', JSON.stringify(feedback))
const presentation = feedback.value.structuredContent.feedbackSources.map(source => ({ source }))
const originalState = createHash('sha256').update(readFileSync(stateFile)).digest('hex')
let accepted
if (rejectFirst) {
  const rejected = await invoke('unaccepted-form', { root, run: 1, presentation }, false)
  const reply = rejected.value.structuredContent.userReply
  assert.equal(reply.accepted, false, JSON.stringify(rejected))
  assert.equal(asks, 1)
  assert.equal(createHash('sha256').update(readFileSync(stateFile)).digest('hex'), originalState, 'unaccepted question changed original candidate state')
  if (mode === 'cancel') assert.equal(reply.action, 'cancel')
  else {
    assert.equal(rejected.value.structuredContent.boundary, 'USER_REPLY')
    assert.equal(reply.action, 'accept')
    assert.equal(reply.choice, mode === 'text-only' ? '' : 'DEFER')
  }
  const recovered = await invoke('recover-form', { root, run: 1 })
  assert.equal(recovered.value.structuredContent.boundary, 'USER_REPLY', JSON.stringify(recovered))
  assert.equal(recovered.value.structuredContent.userReply.accepted, false)
  assert.equal(recovered.value.structuredContent.userReply.content, reply.content)
  assert.equal(asks, 1, 'recovery reopened question')
  const presented = recovered.value.structuredContent.feedbackSources.filter(source => source.kind === 'native-reply').map(source => ({ source }))
  accepted = await invoke('accepted-form', { root, run: 1, presentation: [...presentation, ...presented] })
} else accepted = await invoke('accepted-form', { root, run: 1, presentation })
assert.equal(accepted.isError, false, JSON.stringify(accepted))
assert.equal(accepted.value.isError, false, JSON.stringify(accepted))
const reply = accepted.value.structuredContent.userReply
assert.equal(reply.accepted, true)
assert.equal(reply.reason, raw)
const selected = rejectFirst ? 'DEFER' : mode
assert.equal(reply.choice, selected)
const acceptedFrame = frames.filter(frame => frame.direction === 'program-to-host' && frame.method === 'openai/elicitation/create').at(-1)
const advertised = acceptedFrame.params.requestedSchema.properties.choice.items['x-openai-suggestions']
assert.deepEqual(JSON.parse(reply.content), { choice: [advertised[{ CONFIRM: 0, DISMISS: 1, DEFER: 2 }[selected]].const, raw] })
assert.equal(asks, rejectFirst ? 2 : 1)
const inits = frames.filter(frame => frame.direction === 'host-to-program' && frame.method === 'initialize')
assert(inits.some(frame => frame.params.capabilities.extensions?.['openai/elicitation']?.form && typeof frame.params.capabilities.extensions['openai/elicitation'].form === 'object'))
const nativeRequests = frames.filter(frame => frame.direction === 'program-to-host' && frame.method === 'openai/elicitation/create')
assert.equal(nativeRequests.length, asks)
for (const frame of nativeRequests) {
  assert.equal(frame.params.mode, 'form')
  const properties = frame.params.requestedSchema.properties
  assert.equal(Object.keys(properties).length, 1)
  assert.equal(properties.choice.type, 'array')
  assert.equal(properties.choice.items.type, 'string')
  assert.deepEqual(properties.choice.items['x-openai-suggestions'].map(option => option.title), ['采纳，准备修订材料', '驳回这条意见', '暂缓处理，保留问题'])
  assert.equal(new Set(properties.choice.items['x-openai-suggestions'].map(option => option.const)).size, 3)
}
assert.equal(frames.filter(frame => frame.direction === 'program-to-host' && frame.method === 'elicitation/create').length, 0)
const controls = frames.filter(frame => frame.method === 'formal-gates/nativeControl').length
writeFileSync(`${evidence}/sdk-result.json`, JSON.stringify({ mode, asks, nativeControls: controls, userReply: reply, boundary: accepted.value.structuredContent.boundary }, null, 2))
console.log(JSON.stringify({ mode, asks, nativeControls: controls, accepted: reply.accepted, choice: reply.choice, rawText: reply.reason }))
