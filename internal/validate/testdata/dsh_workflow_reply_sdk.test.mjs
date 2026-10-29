import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { apply } from '../dsh_plugin.mjs'

const [base, root, mode] = process.argv.slice(2)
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
const session = sessions.create('original-dsh-review', { meta: { cwd: root } })
session.append('turn/start', { turn: 0 })
new SessionQueryEngine(ctx)
const tools = new ToolRuntime(ctx)
applyNativeExecutor(ctx)
let questions = 0
const get = ctx.get.bind(ctx)
const questionsService = {
  async ask(request) {
    questions++
    if (questions === 1 && mode === 'cancel') throw Object.assign(new Error('cancelled by native user'), { code: 'ASK_CANCELLED' })
    assert.equal(request.questions.length, 1)
    const question = request.questions[0]
    assert.equal(question.multiSelect, true)
    const option = question.options.find(item => item.label.includes('暂缓处理'))
    assert(option)
    return { answers: [
      { id: question.id, selected: [option.label], ...(questions === 1 ? {} : { custom: 'The actual explicit disposition' }) },
    ] }
  },
}
const agent = { ctx: { get(name) { return name === 'userQuestions' ? questionsService : get(name) } }, session }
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

const feedback = await invoke('feedback-call', { root, run: 1 })
assert.equal(feedback.value.structuredContent.boundary, 'REVIEW_FEEDBACK')
const presentation = feedback.value.structuredContent.feedbackSources.map(source => ({ source }))
const original = await invoke('original-call', { root, run: 1, presentation }, false)
assert.equal(original.value.isError, mode === 'cancel')
assert.equal(original.value.structuredContent.boundary, mode === 'cancel' ? 'BLOCKED' : 'USER_REPLY')
assert.equal(original.value.structuredContent.userReply.accepted, false)
assert.equal(original.value.structuredContent.userReply.choice, mode === 'cancel' ? '' : 'DEFER')
if (mode === 'cancel') assert.equal(original.value.structuredContent.userReply.action, 'cancel')
assert.equal(questions, 1)

const recovered = await invoke('retry-call', { root, run: 1 })
const reply = recovered.value.structuredContent.userReply
assert.equal(recovered.value.structuredContent.boundary, 'USER_REPLY')
assert.equal(reply.accepted, false)
assert.equal(reply.choice, mode === 'cancel' ? '' : 'DEFER')
assert.equal(questions, 1)
assert.deepEqual(tools.get('drive', agent).presentResult({ root, run: 1 }, recovered).content, recovered.value.content)
assert.deepEqual(JSON.parse(recovered.content.find(block => block.text?.includes('structuredContent')).text).structuredContent.userReply, reply)

const presented = recovered.value.structuredContent.feedbackSources.filter(source => source.kind === 'native-reply').map(source => ({ source }))
const accepted = await invoke('new-decision', { root, run: 1, presentation: [...presentation, ...presented] })
assert.equal(accepted.value.isError, false)
assert.equal(accepted.value.structuredContent.userReply.accepted, true)
assert.equal(accepted.value.structuredContent.userReply.reason, 'The actual explicit disposition')
assert.equal(questions, 2)
console.log('PASS DSH real workflow response, unpresented reply recovery and new explicit decision')
