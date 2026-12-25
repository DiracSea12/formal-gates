import assert from 'node:assert/strict'
import { existsSync, mkdirSync, readFileSync } from 'node:fs'
import { once } from 'node:events'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { pathToFileURL } from 'node:url'
import { captureDshConfirmationDisplay, captureDshRecords, captureDshStep, dshReplyText, dshReplyWork, loadDshPlugin, mountDshSDKTools, mountDshSessions } from './dsh_plugin_fixture.mjs'

const {apply} = await loadDshPlugin()

const [base, root, mode, kind = 'conversation'] = process.argv.slice(2)
const operation = kind === 'native' ? 'confirm_native' : 'confirm_conversation'
const approvals = {
  reject: 'APPROVAL_REJECTED',
  cancel: 'APPROVAL_CANCELLED',
  unavailable: 'APPROVAL_UNAVAILABLE',
  never: 'APPROVAL_REJECTED',
}
const requiresApproval = mode === 'accept' || Object.hasOwn(approvals, mode)
const ruleReason = 'Original policy detail excluded from model-facing content'
const load = name => import(pathToFileURL(`${base}/@deepseek-ai/${name}/lib/index.js`).href)
const { Context } = await load('cordis')
const { Loader } = await load('cordis-plugin-loader')
const { SystemPrompt } = await load('dsh-system-prompt')
const { SessionProjectionRegistry } = await load('dsh-session-projection')
const { ApprovalService } = await load('dsh-user-approval')
const { SandboxPolicyService } = await load('dsh-sandbox-policy')
const { createUserMessage, LlmAdapter, LlmRuntime } = await load('dsh-llm')
const { AgentRegistry } = await load('dsh-agent')
const { AgentLoop } = await load('dsh-agent-loop')
const { createRuntimeResolution, PluginPackages } = await load('dsh-app-boot')
const persistence = await load('dsh-session-persistence-jsonl')
const ctx = new Context()
const installAnchor = join(base, '@deepseek-ai', 'dsh', 'package.json')
process.env.DSH_HOME = join(root, '.gates', 'tmp', 'original-dsh')
mkdirSync(process.env.DSH_HOME, {recursive: true})
ctx.baseUrl = pathToFileURL(installAnchor).href
new PluginPackages(ctx, {resolution: await createRuntimeResolution({installAnchor, home: process.env.DSH_HOME})})
new Loader(ctx, {baseUrl: ctx.baseUrl})
const sessions = await mountDshSessions(ctx, load)
new SessionProjectionRegistry(ctx)
new LlmRuntime(ctx)
ctx.llm.registerAdapter(['fixture'], new class extends LlmAdapter { async *stream() { throw Error('fixture forbids model calls') } }())
await ctx.plugin(AgentRegistry).await()
await ctx.plugin(SystemPrompt, {}).await()
await ctx.plugin(SandboxPolicyService, {mode: 'danger-full-access', workspaceRoot: root}).await()
await ctx.plugin(ApprovalService, { policy: mode === 'never' ? 'never' : 'ask' }).await()
const {tools} = await mountDshSDKTools(ctx, load)
await persistence.apply(ctx, {root: join(process.env.DSH_HOME, 'sessions'), compression: 'zstd', listConcurrency: 1})
await ctx.plugin(AgentLoop, {maxParallelToolCalls: 1}).await()
const handle = await ctx.agents.create({ sessionId: 'isolated-native-control', meta: { cwd: root }, agentOptions: { provider: 'fixture', model: 'fixture' } })
const {agent} = handle
const {session} = agent
session.append('turn/start', { turn: 0 })
await sessions.flush(session)
const transcript = ctx.sessionPersistence.locate(session.header).path
assert(existsSync(transcript), 'original SDK did not persist its session')
const ready = createInterface({ input: process.stdin })
const goReady = once(ready, 'line')
console.log(JSON.stringify({ session: session.id, provider: 'deepseek-harness', transcript }))
assert.deepEqual(await goReady, ['ready'])
ready.close()
let parent
let completed
const nestedContext = createUserMessage({ source: { kind: 'fixture-control' }, content: [{ type: 'text', text: 'Exact nested context' }] })
const trace = []
let businessForms = 0
const takeDisplay = captureDshRecords(ctx)
let acknowledgeDisplay
if (kind === 'conversation') {
  acknowledgeDisplay = captureDshConfirmationDisplay(ctx)
  ctx.reflect.provide('userQuestions', {
    async ask(request) {
      assert.equal(request.agent, agent)
      businessForms++
      console.log(JSON.stringify({stage:'business-form', questions:request.questions}))
      assert.equal(request.questions.length, 1)
      const [{id, detail, options}] = request.questions
      assert(detail.includes('第1项：开发计划改动'), detail)
      assert.deepEqual(options.map(option => option.label), ['1: 采纳', '2: 不采纳', '3: 选择并写说明'])
      return {answers: [{id, selected: [options[0].label]}]}
    },
  })
}
ctx.on('tools/pre-execute', async (exec, next) => {
  if (exec.name === 'drive') parent = exec
  if (kind === 'native' && exec.name === 'confirm_control') return { kind: 'deny', reason: 'This isolated fixture exercises its original native permission only' }
  if (exec.name !== operation) return next()
  trace.push('pre')
  assert.equal(exec.agent, agent)
  if (kind === 'native') {
    if (parent.toolStep) {
      assert.equal(exec.parent.token, parent.token)
      assert.equal(exec.parent.host, parent.host)
      assert.equal(exec.toolStep, parent.toolStep)
      assert(parent.toolStep.declares(exec.definition))
    } else {
      assert.equal(exec.parent, parent.token)
      assert.equal(exec.toolSet, parent.toolSet)
      assert(exec.toolSet)
    }
    assert.equal(exec.rootCallId, parent.rootCallId)
  } else {
    assert.equal(exec.parent, undefined)
    assert.equal(exec.rootCallId, exec.callId)
  }
  assert.equal(exec.arguments.root, root)
  assert.equal(exec.arguments.run, 1)
  if (kind === 'native') assert.equal(typeof exec.arguments.material, 'string')
  else assert.equal(exec.arguments.candidate, 1)
  if (mode === 'rule') {
    return { kind: 'deny', reason: 'The original tool was denied by policy', info: { name: 'PolicyError', code: 'POLICY_DENIED', reason: ruleReason } }
  }
  return { kind: requiresApproval ? 'ask' : 'allow', reason: exec.arguments.summary }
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
  assert.equal(request.toolName, operation)
  trace.push('approval')
  return { accept: 'allowed-once', reject: 'rejected', cancel: 'cancelled' }[mode]
})
const plugin = ctx.plugin({apply: scope => apply(scope, {provider:'deepseek-harness'})})
for (let i = 0; !tools.get('drive', agent) && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert(tools.get('drive', agent))
let step = 0
async function execute(callId, args, name = 'drive') {
  const signal = new AbortController().signal
  const admission = await captureDshStep(agent, signal)
  try {
    const batch = await tools.execute({ calls: [{ type: 'tool-call', id: callId, name, arguments: JSON.stringify(args) }], agent, ...admission, signal, log: {turn: 0, step: step++} })
    assert.equal(batch.results.length, 1)
    assert.equal(batch.results[0].callId, callId)
    return batch.results[0].result
  } finally { admission.toolSet?.dispose() }
}
const originalArguments = {root, run: 1, candidate: 1}
const result = kind === 'native'
  ? await execute('original-drive', { root, run: 1 })
  : await execute('original-control', originalArguments, operation)
const want = mode === 'allow' || mode === 'accept'
// DSH Desktop 0.14.0 ships the rc.1 approval service without error codes.
const {version} = JSON.parse(readFileSync(`${base}/@deepseek-ai/dsh-tools/package.json`))
const rejected = kind === 'native' && version !== '0.2.2-rc.1' && approvals[mode] === 'APPROVAL_REJECTED'
console.log(JSON.stringify({stage:'original', error:result.error?.message, trace, nestedInfo:completed?.result?.error?.info}))
// A drive names what stopped the run in its reply. Only a call's own input makes that call fail.
assert.equal(result.isError, kind === 'conversation' && !want, result.error?.message)
if (kind === 'conversation') {
  assert.equal(businessForms, 0)
  if (want) {
    assert.deepEqual(dshReplyWork(dshReplyText(result.value)), [])
    assert.deepEqual(tools.get(operation, agent).presentResult(originalArguments, result).content, result.value.content)
    const display = takeDisplay(session, result)
    assert.match(display.body, /安排理由：新增「two independent components and their mainline integration」/)
    assert.deepEqual(await acknowledgeDisplay(agent.id, display), {ok: true})
  }
  assert.equal(businessForms, want ? 1 : 0)
}
if (kind === 'native' && !want) {
  const info = completed.result.error.info
  const reply = dshReplyText(result.value)
  assert(reply.includes('流程正在等待决定。'), reply)
  assert.equal(reply.includes('流程停在下面的问题，处理后继续'), !rejected, reply)
  if (!rejected) {
    const rpcError = JSON.parse(reply.split('host formal-gates/nativeControl failed: ')[1].split('\n')[0])
    assert.equal(rpcError.message, completed.result.error.message)
    assert.deepEqual(rpcError.data, info && { name: info.name, code: info.code })
  }
  if (mode === 'rule') {
    assert.deepEqual(info, { name: 'PolicyError', code: 'POLICY_DENIED', reason: ruleReason })
    assert(!reply.includes(ruleReason), reply)
  } else {
    assert.deepEqual(info, version === '0.2.2-rc.1' ? undefined : { name: 'ApprovalError', code: approvals[mode] })
  }
}
assert.equal(trace.filter(value => value === 'pre').length, 1, JSON.stringify(result))
assert.equal(trace.includes('body'), want, JSON.stringify({ trace, result }))
assert.equal(trace.includes('approval'), requiresApproval && mode !== 'never', JSON.stringify({ trace, result }))
assert.equal(trace.filter(value => value === 'post').length, 1)
assert.equal(trace.filter(value => value === 'result').length, 1)
assert(Object.isFrozen(completed.exec))
if (kind === 'native' && want) {
  assert.deepEqual(result.additionalContexts, [nestedContext])
  assert.equal(result.concludesTurn, true)
} else {
  assert.equal(result.additionalContexts, undefined)
  assert.equal(result.concludesTurn, undefined)
}
const records = Array.from({ length: session.seq }, (_, index) => session.eventAt(index)).filter(event => event.type === 'approval/asked' || event.type === 'approval/decided')
assert.equal(records.length, requiresApproval ? 2 : 0)
if (requiresApproval) {
  assert.equal(records[0].data.callId, completed.exec.callId)
  assert.equal(records[1].data.id, records[0].data.id)
}
console.log(JSON.stringify({ mode, trace, approvalEvents: records.map(event => event.type), result: result.isError ? 'host refusal' : result.value?.isError ? 'workflow boundary' : 'returned' }))

await plugin.dispose()
await handle.dispose()
