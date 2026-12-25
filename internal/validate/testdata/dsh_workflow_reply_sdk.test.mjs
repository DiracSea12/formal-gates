import assert from 'node:assert/strict'
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
import { assertNoDshAnswer, captureDshConfirmationDisplay, captureDshRecords, createDshSession, dshReplyText, dshReplyWork, loadDshPlugin, mountDshSDKTools, mountDshSessions, reopenDshReview, waitForDshReview } from './dsh_plugin_fixture.mjs'

const {apply} = await loadDshPlugin()

const [base, root, mode] = process.argv.slice(2)
const load = name => import(pathToFileURL(`${base}/@deepseek-ai/${name}/lib/index.js`).href)
const { Context } = await load('cordis')
const { Loader } = await load('cordis-plugin-loader')
const { createRuntimeResolution, PluginPackages } = await load('dsh-app-boot')
const { SystemPrompt } = await load('dsh-system-prompt')
const { SessionQueryEngine } = await load('dsh-session-query')
const { createToolResultMessage } = await load('dsh-llm')
const persistence = await load('dsh-session-persistence-jsonl')
const ctx = new Context()
const installAnchor = join(base, '@deepseek-ai', 'dsh', 'package.json')
process.env.DSH_HOME = join(root, '.gates', 'tmp', 'original-dsh')
mkdirSync(process.env.DSH_HOME, {recursive: true})
ctx.baseUrl = pathToFileURL(installAnchor).href
new PluginPackages(ctx, {resolution: await createRuntimeResolution({installAnchor, home: process.env.DSH_HOME})})
new Loader(ctx, {baseUrl: ctx.baseUrl})
new SystemPrompt(ctx, SystemPrompt.Config({}))
const sessions = await mountDshSessions(ctx, load)
ctx.reflect.provide('sandboxPolicy', {resolve: ({session}) => ({mode: 'danger-full-access', workspaceRoot: session.header.cwd})})
await persistence.apply(ctx, {root: join(process.env.DSH_HOME, 'sessions'), compression: 'zstd', listConcurrency: 1})
const session = await createDshSession(ctx, 'original-dsh-review', {cwd: root})
session.append('turn/start', { turn: 0 })
await sessions.flush(session)
await waitForDshReview(ctx, session)
new SessionQueryEngine(ctx)
const {tools, batchAPI} = await mountDshSDKTools(ctx, load)
const runId = 'native-reply'
let questions = 0
const get = ctx.get.bind(ctx)
const questionsService = {
  async ask(request) {
    assert.equal(request.agent, agent)
    questions++
    if (questions === 1 && mode === 'cancel') {
      throw Object.assign(new Error('cancelled by native user'), { code: 'ASK_CANCELLED' })
    }
    assert.equal(request.questions.length, 1)
    const [{id, options}] = request.questions
    const [, dismiss] = options.map(option => option.label)
    assert.equal(dismiss, '2: 不采纳')
    return { answers: [{ id, selected: [dismiss], ...(questions === 1 ? {} : { custom: 'The actual explicit disposition' }) }] }
  },
}
const agent = { id: session.id, ctx: { effect: ctx.effect.bind(ctx), get(name) {
  return name === 'userQuestions' ? questionsService : get(name)
} }, session }
ctx.reflect.provide('agents', {get: id => id === agent.id ? agent : undefined})
const acknowledgeDisplay = captureDshConfirmationDisplay(ctx)
const takeDisplay = captureDshRecords(ctx)
const plugin = ctx.plugin({apply: scope => apply(scope, {provider: 'deepseek-harness'})})
for (let i = 0; !tools.get('drive', agent) && i < 200; i++) {
  await new Promise(resolve => setTimeout(resolve, 10))
}
assert(tools.get('drive', agent))

async function invoke(callId, args) {
  const call = session.append('tool/call', { turn: 0, step: 0, callId, name: 'drive', arguments: JSON.stringify(args) })
  const signal = new AbortController().signal
  let result
  if (batchAPI) {
    const batch = await tools.execute({ calls: [{ type: 'tool-call', id: callId, name: 'drive', arguments: JSON.stringify(args) }], agent, signal })
    assert.equal(batch.results.length, 1)
    assert.equal(batch.results[0].callId, callId)
    result = batch.results[0].result
  } else {
    result = await tools.execute({callId, name: 'drive', arguments: args, agent, signal})
  }
  const message = createToolResultMessage({ callId, content: result.content, isError: result.isError })
  session.append('tool/result', { turn: 0, step: 0, message, ...(result.meta ? { meta: result.meta } : {}) }, { surfaceOp: 'append', sourceEventSeqs: [call.seq] })
  return result
}

const feedback = await invoke('feedback-call', { root, run: 1 })
assert.equal(feedback.isError, false, JSON.stringify(feedback))
const [suggestion, ...others] = dshReplyWork(dshReplyText(feedback.value))
assert.deepEqual([suggestion?.kind, others.length], ['SHOW', 0], JSON.stringify(feedback))
assert(suggestion.item.startsWith(runId + '/SHOW/'))
assert.match(suggestion.message, /reply\.fix/)
assert.match(suggestion.quoted, /missing documentation detail/)
assert.equal(questions, 0)
const fix = 'Document the original command and its expected output.'
function originalDisplay(args, result) {
  assert.equal(result.isError, false, JSON.stringify(result))
  assertNoDshAnswer(dshReplyText(result.value))
  const display = takeDisplay(session, result)
  assert(display.body.includes(fix))
  assert.match(display.body, /missing documentation detail/)
  assert.deepEqual(tools.get('drive', agent).presentResult(args, result).content, result.value.content)
  return display
}
const originalArguments = {root, reply: {item: suggestion.item, fix}}
const original = await invoke('original-call', originalArguments)
assert.equal(questions, 0)
const displayed = await acknowledgeDisplay(agent.id, originalDisplay(originalArguments, original))
assert.deepEqual(displayed, {ok: true})
assert.equal(questions, 1)

const recovered = await invoke('retry-call', { root, run: 1 })
assert.equal(recovered.isError, false, JSON.stringify(recovered))
const recoveredText = dshReplyText(recovered.value)
assert.equal(questions, 1)
assert.deepEqual(tools.get('drive', agent).presentResult({ root, run: 1 }, recovered).content, recovered.value.content)
assert.deepEqual(recovered.content, recovered.value.content)

if (mode === 'decline') {
  // Only the browser reads the reply to a display receipt, so the next call tells the conversation what the user chose.
  assert.match(recoveredText, /用户在表单中的回答：\n处置审查意见\n[^]*第1项：.*：未勾选/)
  assert.equal(recoveredText.match(/用户在表单中的回答：/g).length, 1)
  const repeated = await invoke('repeated-call', { root, run: 1 })
  assertNoDshAnswer(dshReplyText(repeated.value))
} else {
  const reopen = reopenDshReview(recoveredText, runId)
  const nextArguments = { root, reply: reopen }
  const next = await invoke('new-decision', nextArguments)
  assert.equal(questions, 1)
  assert.deepEqual(await acknowledgeDisplay(agent.id, originalDisplay(nextArguments, next)), {ok: true})
  const accepted = await invoke('decision-reply', { root, run: 1 })
  assert.equal(accepted.isError, false, JSON.stringify(accepted))
  const acceptedText = dshReplyText(accepted.value)
  console.log(acceptedText)
  assert.match(acceptedText, /用户在表单中的回答：/)
  const [delivery] = dshReplyWork(acceptedText).filter(task => task.kind === 'SHOW')
  assert.equal(delivery.quoted, 'The actual explicit disposition')
  const acknowledged = await invoke('acknowledge-reply', {root, reply: {item: delivery.item}})
  assert.equal(acknowledged.isError, false, JSON.stringify(acknowledged))
  assertNoDshAnswer(dshReplyText(acknowledged.value))
  assert.equal(questions, 2)
}
console.log('PASS DSH real workflow response, unpresented reply recovery and new explicit decision')
await plugin.dispose()
