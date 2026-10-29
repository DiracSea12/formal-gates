import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { apply } from '../dsh_plugin.mjs'

const [base, root, mode, kind = 'conversation'] = process.argv.slice(2)
const operation = kind === 'native' ? 'confirm_native' : 'confirm_conversation'
const load = name => import(pathToFileURL(`${base}/@deepseek-ai/${name}/lib/index.js`).href)
const { Context } = await load('cordis')
const { Loader } = await load('cordis-plugin-loader')
const { SystemPrompt } = await load('dsh-system-prompt')
const { ToolRuntime } = await load('dsh-tools')
const { apply: applyNativeExecutor } = await load('dsh-tool-executor-native')
const { SessionStore } = await load('dsh-session')
const { SessionProjectionRegistry } = await load('dsh-session-projection')
const { ApprovalService } = await load('dsh-user-approval')
const { createUserMessage } = await load('dsh-llm')
const ctx = new Context()
ctx.baseUrl = pathToFileURL(`${base}/@deepseek-ai/dsh/package.json`).href
new Loader(ctx)
new SystemPrompt(ctx, {})
const sessions = new SessionStore(ctx)
new SessionProjectionRegistry(ctx)
const session = sessions.create('isolated-native-control', { meta: { cwd: root } })
session.append('turn/start', { turn: 0 })
await ctx.plugin(ApprovalService, { policy: 'ask' }).await()
const tools = new ToolRuntime(ctx)
applyNativeExecutor(ctx)
const agent = { ctx, session }
let parent
let completed
const nestedContext = createUserMessage({ source: { kind: 'fixture-control' }, content: [{ type: 'text', text: 'Exact nested context' }] })
const trace = []
ctx.on('tools/pre-execute', async (exec, next) => {
  if (exec.name === 'drive') parent = exec
  if (kind === 'native' && exec.name === 'confirm_control') return { kind: 'deny', reason: 'This isolated fixture exercises its original native permission only' }
  if (exec.name !== operation) return next()
  trace.push('pre')
  assert.equal(exec.agent, agent)
  if (kind === 'native') {
    assert.equal(exec.parent, parent.token)
    assert.equal(exec.rootCallId, parent.rootCallId)
    assert.equal(exec.toolSet, parent.toolSet)
    assert(exec.toolSet)
  } else {
    assert.equal(exec.parent, undefined)
    assert.equal(exec.rootCallId, exec.callId)
  }
  assert.equal(exec.arguments.root, root)
  assert.equal(exec.arguments.run, 1)
  if (kind === 'native') assert.equal(typeof exec.arguments.material, 'string')
  else assert.equal(exec.arguments.candidate, 1)
  return { kind: mode === 'allow' ? 'allow' : 'ask', reason: exec.arguments.summary }
})
tools.guard(exec => { if (exec.name === operation) trace.push('guard') })
ctx.on('tools/execute', async (exec, next) => {
  if (exec.name !== operation) return next()
  trace.push('body')
  if (kind === 'native') {
    exec.deferContext(nestedContext)
    exec.concludeTurn()
  }
  return next()
})
ctx.on('tools/post-execute', async (exec, result, next) => { if (exec.name === operation) trace.push('post'); return next() })
ctx.on('tools/result', (exec, result) => { if (exec.name === operation) { trace.push('result'); completed = { exec, result } } })
ctx.on('approval/request', async request => {
  assert.equal(request.agent, agent)
  trace.push('approval')
  return { accept: 'allowed-once', reject: 'rejected', cancel: 'cancelled' }[mode]
})
apply(ctx, { provider: 'deepseek-harness' })
for (let i = 0; !tools.get('drive', agent) && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert(tools.get('drive', agent))
async function execute(callId, args, name = 'drive') {
  const signal = new AbortController().signal
  const toolSet = await tools.resolve({ agent, modelSelection: { provider: 'fixture', model: 'fixture' }, signal })
  try {
    const batch = await tools.execute({ calls: [{ type: 'tool-call', id: callId, name, arguments: JSON.stringify(args) }], agent, toolSet, signal })
    assert.equal(batch.results.length, 1)
    assert.equal(batch.results[0].callId, callId)
    return batch.results[0].result
  } finally { toolSet.dispose() }
}
if (kind === 'conversation') {
  const pending = await execute('pending-drive', { root, run: 1 })
  assert.equal(pending.isError, false, JSON.stringify(pending))
  assert.equal(pending.value?.structuredContent?.boundary, 'ASK', JSON.stringify(pending))
  assert.equal(trace.length, 0, 'the plan remains pending for the explicit conversation decision')
  const shown = tools.get('drive', agent).presentResult({ root, run: 1 }, pending)
  assert.equal(shown, undefined)
}
const result = kind === 'native'
  ? await execute('original-drive', { root, run: 1 })
  : await execute('original-control', { root, run: 1, candidate: 1 }, operation)
assert.equal(result.isError, kind !== 'native' && mode !== 'allow' && mode !== 'accept', JSON.stringify(result))
assert.equal(trace.filter(value => value === 'pre').length, 1, JSON.stringify(result))
assert.equal(trace.includes('body'), mode === 'allow' || mode === 'accept', JSON.stringify({ trace, result }))
assert.equal(trace.includes('approval'), mode !== 'allow', JSON.stringify({ trace, result }))
assert.equal(trace.filter(value => value === 'post').length, 1)
assert.equal(trace.filter(value => value === 'result').length, 1)
assert(Object.isFrozen(completed.exec))
if (kind === 'native' && (mode === 'allow' || mode === 'accept')) {
  assert.deepEqual(result.additionalContexts, [nestedContext])
  assert.equal(result.concludesTurn, true)
} else {
  assert.equal(result.additionalContexts, undefined)
  assert.equal(result.concludesTurn, undefined)
}
const records = Array.from({ length: session.seq }, (_, index) => session.eventAt(index)).filter(event => event.type === 'approval/asked' || event.type === 'approval/decided')
assert.equal(records.length, mode === 'allow' ? 0 : 2)
console.log(JSON.stringify({ mode, trace, approvalEvents: records.map(event => event.type), result: result.isError ? 'host refusal' : result.value?.isError ? 'workflow boundary' : 'returned' }))
