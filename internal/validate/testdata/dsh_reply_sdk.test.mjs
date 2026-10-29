import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { apply } from '../dsh_plugin.mjs'

const [base] = process.argv.slice(2)
const load = name => import(pathToFileURL(`${base}/@deepseek-ai/${name}/lib/index.js`).href)
const { Context } = await load('cordis')
const { SystemPrompt } = await load('dsh-system-prompt')
const { ToolRuntime } = await load('dsh-tools')
const { apply: applyNativeExecutor } = await load('dsh-tool-executor-native')
const { SessionStore } = await load('dsh-session')
const { SessionQueryEngine } = await load('dsh-session-query')
const { createToolResultMessage } = await load('dsh-llm')

const ctx = new Context()
new SystemPrompt(ctx, {})
const sessions = new SessionStore(ctx)
const session = sessions.create('original-reply-session', { meta: { cwd: '/original-project' } })
session.append('turn/start', { turn: 0 })
new SessionQueryEngine(ctx)
const tools = new ToolRuntime(ctx)
applyNativeExecutor(ctx)
const agent = { ctx, session }
apply(ctx, { provider: 'deepseek-harness' })
for (let i = 0; !tools.get('drive', agent) && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert(tools.get('drive', agent))

async function invoke(mode, callId, record) {
  let call
  if (record) call = session.append('tool/call', { turn: 0, step: 0, callId, name: 'drive', arguments: JSON.stringify({ mode }) })
  const batch = await tools.execute({ calls: [{ type: 'tool-call', id: callId, name: 'drive', arguments: JSON.stringify({ mode }) }], agent, signal: new AbortController().signal })
  assert.equal(batch.results.length, 1)
  assert.equal(batch.results[0].callId, callId)
  const result = batch.results[0].result
  if (record) {
    const message = createToolResultMessage({ callId, content: result.content, isError: result.isError })
    session.append('tool/result', { turn: 0, step: 0, message, ...(result.meta ? { meta: result.meta } : {}) }, { surfaceOp: 'append', sourceEventSeqs: [call.seq] })
  }
  return result
}

const original = await invoke('original', 'first-call', true)
assert.equal(original.isError, false)
assert.equal(original.value.structuredContent.userReply.accepted, false)
const visible = tools.get('drive', agent).presentResult({ mode: 'original' }, original)
assert.deepEqual(visible.content, original.value.content)
assert.equal(visible.content.some(block => block.text?.includes('structuredContent')), false)
const modelReply = original.content.find(block => block.text?.includes('structuredContent'))
assert.deepEqual(JSON.parse(modelReply.text).structuredContent.userReply, original.value.structuredContent.userReply)
const observed = await ctx.get('sessionQuery').readSession(session.id)
assert.equal(observed.session.id, session.id)
assert(observed.events.some(event => event.type === 'tool/result'))

const continued = await invoke('continued', 'second-call', true)
assert.equal(continued.isError, false, JSON.stringify(continued))
assert.equal(continued.value.structuredContent.boundary, 'ASK')
assert.equal(continued.value.structuredContent.originalCall, 'first-call')

const indirect = await invoke('indirect', 'ptc-inner', false)
assert.equal(indirect.isError, false)
assert.equal(indirect.value.structuredContent.boundary, 'USER_INPUT_UNAVAILABLE')
console.log('PASS DSH SDK original tool result, friendly UI and unobservable indirect call')
