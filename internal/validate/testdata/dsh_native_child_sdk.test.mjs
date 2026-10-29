// Exercise the production plugin and reverse transport over real SDK-owned agents.
import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { join } from 'node:path'
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { createHash } from 'node:crypto'
import { apply as applyPlugin } from '../dsh_plugin.mjs'

const [modules, home, mode] = process.argv.slice(2)
const load = name => import(pathToFileURL(join(modules, '@deepseek-ai', name, 'lib', 'index.js')).href)
const { apply: applyNativeExecutor } = await load('dsh-tool-executor-native')
const [{ Context }, { Loader }, { SessionStore }, { SessionProjectionRegistry }, { AgentRegistry }, { AgentLoop }, { SystemPrompt }, { ToolRuntime }, { LlmRuntime, LlmAdapter }, { ShellExecutor }, { ApprovalService }, { SandboxPolicyService }, { PermissionPresetService }, { WorkingDirectoryService }, { SubagentRuntime }, spawn, { LocalFileSystem }, persistence, { SqliteSessionQueryEngine }, { createRuntimeResolution, PluginPackages }] = await Promise.all([
  'cordis', 'cordis-plugin-loader', 'dsh-session', 'dsh-session-projection', 'dsh-agent', 'dsh-agent-loop', 'dsh-system-prompt', 'dsh-tools', 'dsh-llm', 'dsh-shell', 'dsh-user-approval', 'dsh-sandbox-policy', 'dsh-permission-presets', 'dsh-working-directory', 'dsh-subagent', 'dsh-subagent-spawn-in-process', 'dsh-fs-local', 'dsh-session-persistence-jsonl', 'dsh-session-query-sqlite', 'dsh-app-boot',
].map(load))
let modelSpyCalls = 0, networkCalls = 0, shellCalls = 0
let releaseModels
const heldModels = new Promise(resolve => { releaseModels = resolve })
globalThis.fetch = async () => { networkCalls++; throw Error('network prohibited by SDK fixture') }
class BlockedModel extends LlmAdapter {
  async *stream() { modelSpyCalls++; await heldModels; throw Error('model dispatch blocked by SDK fixture') }
}
class BlockedShell extends ShellExecutor {
  get sandboxMode() { return 'workspace-write' }
  resolve() { shellCalls++; throw Error('shell prohibited by SDK fixture') }
  execute() { shellCalls++; throw Error('shell prohibited by SDK fixture') }
}
const ctx = new Context()
ctx.baseUrl = pathToFileURL(join(process.env.DSH_HOME, 'profiles', 'fixture', 'root.yml')).href
new PluginPackages(ctx, { resolution: await createRuntimeResolution({ installAnchor: join(modules, '@deepseek-ai', 'dsh', 'package.json'), home: process.env.DSH_HOME }) })
new Loader(ctx, { baseUrl: ctx.baseUrl })
new SessionStore(ctx)
new SessionProjectionRegistry(ctx)
await ctx.plugin(AgentRegistry).await()
new SystemPrompt(ctx, {})
new ToolRuntime(ctx, {})
applyNativeExecutor(ctx)
new LlmRuntime(ctx)
ctx.llm.registerAdapter(['fixture-blocked'], new BlockedModel())
new BlockedShell(ctx)
await ctx.plugin(ApprovalService, { policy: 'ask' }).await()
await ctx.plugin(SandboxPolicyService, { mode: 'workspace-write', workspaceRoot: home }).await()
const presetConfig = { presets: { 'workspace-write': { sandbox: 'workspace-write', approval: 'ask' }, 'danger-full-access': { sandbox: 'danger-full-access', approval: 'never' } }, defaultPreset: 'workspace-write' }
await ctx.plugin(PermissionPresetService, presetConfig).await()
new LocalFileSystem(ctx, { cwd: home, diffBasisMaxBytes: 10 * 1024 * 1024 })
await ctx.plugin(WorkingDirectoryService, { defaultDirectory: home }).await()
await persistence.apply(ctx, { root: join(home, 'sessions'), compression: 'none', listConcurrency: 3 })
await ctx.plugin(SqliteSessionQueryEngine, { path: ':memory:', openAt: 'never' }).await()
await ctx.plugin(AgentLoop, { agents: [], maxParallelToolCalls: 1 }).await()
await ctx.plugin(SubagentRuntime, { maxDepth: 1, maxActiveSubagents: 8 }).await()
spawn.apply(ctx, { providerName: 'spawn' })
const plugin = ctx.plugin(function nativeChildFixture(owner) {
  for (const name of ['worker', 'outside']) owner.tools.register({ name, description: name, parameters: { type: 'object', properties: {} }, output: { schema: { type: 'object' }, render: () => [] }, execute() { throw Error('tool execution prohibited by SDK fixture') } })
  applyPlugin(owner, { provider: 'deepseek-harness' })
})
await plugin.await()
const deadline = Date.now() + 10000
while (!ctx.tools.get('drive')) {
  if (Date.now() > deadline) throw Error('original native control discovery timed out')
  await new Promise(resolve => setTimeout(resolve, 10))
}
const handle = await ctx.agents.create({ sessionId: 'actual-parent', meta: { cwd: home }, agentOptions: { provider: 'fixture-blocked', model: 'blocked' } })
const parent = handle.agent
if (mode === 'custom') (await ctx.loader.import('@deepseek-ai/dsh-sandbox-policy')).setSandboxMode(parent.session, 'read-only')
const bundle = agent => {
  const state = agent.ctx.sessionProjections.stateOf(agent.session, 'permissions')
  assert(state)
  return { sandbox: state.sandbox ?? agent.ctx.shell.sandboxMode, approval: state.approval ?? agent.ctx.approval.config.policy ?? 'ask' }
}
const inherited = bundle(parent)
assert.equal(ctx.permissionPresets.current(parent.session), mode === 'custom' ? 'custom' : 'workspace-write')
const parentBefore = JSON.stringify(parent.session.snapshotEvents())
const globalsBefore = JSON.stringify({ presetConfig, approval: ctx.approval.config, sandbox: ctx.sandboxPolicy.defaultMode, shell: ctx.shell.sandboxMode })
const children = new Map(), inputCuts = new Map()
ctx.on('agent/created', ({ agent }) => { if (agent.session.header.parentSession === parent.id) children.set(agent.id, agent) })
ctx.on('session/event', (session, event) => {
  if (event.type !== 'agent/inbox/spliced' || inputCuts.has(session.id) || !children.has(session.id)) return
  const agent = children.get(session.id)
  inputCuts.set(session.id, { events: session.snapshotEvents(), bundle: bundle(agent), tools: agent.ctx.tools.schemas(agent).map(tool => tool.name) })
})
const requestFor = (session, directoryName, prompt, operation = 'start') => {
  const directory = join(home, directoryName)
  mkdirSync(directory, { recursive: true })
  return { operation, directory, prompt, workspace: home, label: session, model: '["fixture-blocked","blocked"]', reference: { provider: 'deepseek-harness', parent: parent.id, session, inputDigest: 'sha256:' + createHash('sha256').update(prompt).digest('hex'), transcript: join(directory, 'native-session.jsonl'), usageTranscript: join(directory, 'native-events.jsonl') } }
}
const requests = ['child-a', 'child-b'].map(session => requestFor(session, session, 'original SDK worker input ' + session))
const results = await Promise.all(requests.map(request => ctx.tools.get('drive', parent).execute(request, { agent: parent, signal: new AbortController().signal })))

// A second native controller can read lineage without becoming the child's parent.
const heldDeadline = Date.now() + 10000
while (modelSpyCalls < requests.length) {
  if (Date.now() > heldDeadline) throw Error('fixture model streams did not park')
  await new Promise(resolve => setTimeout(resolve, 5))
}
const otherHandle = await ctx.agents.create({ sessionId: 'other-parent', meta: { cwd: home }, agentOptions: { provider: 'fixture-blocked', model: 'blocked' } })
const other = otherHandle.agent
const originalChild = ctx.agents.get(requests[1].reference.session)
assert(originalChild)
assert.equal(ctx.agents.isOwnedBy(originalChild.id, parent), true)
assert.equal(ctx.agents.isOwnedBy(originalChild.id, other), false)
const originalEvents = JSON.stringify(originalChild.session.snapshotEvents())
const otherObservation = await other.ctx.get('sessionQuery').observeSession(originalChild.id, { projectionMode: 'none' })
assert.equal(otherObservation.header.id, originalChild.id)
assert.equal(otherObservation.header.parentSession, parent.id)
assert(otherObservation.events.some(event => event.type === 'user/message' && event.data.content[0]?.text === requests[1].prompt))
otherObservation[Symbol.dispose]()
await assert.rejects(ctx.subagents.sendMessage(other, originalChild.id, [{ type: 'text', text: 'foreign input must not be accepted' }], { signal: new AbortController().signal }), /another parent/)
assert.equal(JSON.stringify(originalChild.session.snapshotEvents()), originalEvents)
assert.equal(modelSpyCalls, requests.length)
assert.equal(networkCalls, 0)
assert.equal(shellCalls, 0)
await otherHandle.dispose()
releaseModels()

const observations = []
for (let index = 0; index < requests.length; index++) {
  const request = requests[index], result = results[index]
  assert(!result.isError, JSON.stringify(result))
  const returned = JSON.parse(result.content[0].text)
  assert.equal(returned.accepted, true)
  const child = children.get(request.reference.session)
  assert(child)
  await child.whenIdle()
  const cut = inputCuts.get(child.id)
  assert(cut)
  assert.deepEqual(cut.bundle, inherited)
  assert.deepEqual(cut.tools, ['worker'])
  const firstInput = cut.events.at(-1)
  assert.equal(firstInput.type, 'agent/inbox/spliced')
  assert.equal(firstInput.data.inserted.length, 1)
  assert.equal(firstInput.data.inserted[0].content[0].text, request.prompt)
  assert(!cut.events.slice(0, -1).some(event => ['turn/start', 'request/header', 'user/message'].includes(event.type)))
  assert(cut.events.some(event => event.type === 'approval/policy' && event.data.source === 'delegation' && event.data.policy === 'never'))
  assert.equal(cut.events.findLast(event => event.type === 'approval/policy').data.policy, inherited.approval)
  const native = readFileSync(request.reference.transcript, 'utf8').trim().split('\n').map(JSON.parse)
  assert.equal(native[0].header.id, child.id)
  assert.equal(native[0].header.parentSession, parent.id)
  const nativeInput = native.find(record => record.event?.type === 'user/message' && record.event.data.id === firstInput.data.inserted[0].id)
  assert(nativeInput, 'the original source listener must publish the accepted native MessageID')
  assert.equal(nativeInput.event.data.content[0].text, request.prompt)
  assert(native.some(record => record.event?.type === 'turn/end'), 'source collection must publish terminal native events')
  assert(!native.some(record => record.event?.type.startsWith('approval/') && record.event.type !== 'approval/policy'))
  assert(!native.some(record => record.event?.type === 'permission/preset' && record.event.data.preset === 'custom'))
  assert(!native.some(record => record.event?.type === 'user/message' && record.event.data.source?.kind === 'user-approval'))
  assert.equal(readFileSync(request.reference.usageTranscript, 'utf8').includes('"sessionId":"' + child.id + '"'), true)
  observations.push({ child: child.id, acceptedMessageId: firstInput.data.inserted[0].id, cut, native })
}
assert.notEqual(observations[0].acceptedMessageId, observations[1].acceptedMessageId)
const invoke = request => ctx.tools.get('drive', parent).execute(request, { agent: parent, signal: new AbortController().signal })
const duplicate = await invoke(requests[0])
assert(!duplicate.isError, JSON.stringify(duplicate))
assert.equal(JSON.parse(duplicate.content[0].text).terminal, true)
assert.equal(modelSpyCalls, 2, 'duplicate must observe the original native input')
await ctx.subagents.drainChildren(parent, [requests[0].reference.session])
assert.equal(ctx.agents.get(requests[0].reference.session), undefined)
const originalSource = readFileSync(requests[0].reference.transcript, 'utf8')
inputCuts.delete(requests[0].reference.session)
const continuation = requestFor(requests[0].reference.session, 'continuation', 'follow original SDK worker input', 'continue')
const continued = await invoke(continuation)
assert(!continued.isError, JSON.stringify(continued))
assert.equal(JSON.parse(continued.content[0].text).accepted, true)
await children.get(continuation.reference.session).whenIdle()
const continuedCut = inputCuts.get(continuation.reference.session)
assert(continuedCut)
assert.deepEqual(continuedCut.bundle, inherited)
assert.deepEqual(continuedCut.tools, ['worker'])
const continuedNative = readFileSync(continuation.reference.transcript, 'utf8').trim().split('\n').map(JSON.parse)
const continuedInput = continuedNative.find(record => record.event?.type === 'user/message' && record.event.data.content[0]?.text === continuation.prompt)
assert(continuedInput)
assert.notEqual(continuedInput.event.data.id, observations[0].acceptedMessageId)
assert.equal(readFileSync(requests[0].reference.transcript, 'utf8'), originalSource)
assert.equal(JSON.stringify(parent.session.snapshotEvents().slice(0, JSON.parse(parentBefore).length)), parentBefore)
assert.deepEqual(bundle(parent), inherited)
assert.deepEqual(parent.ctx.tools.schemas(parent).map(tool => tool.name).sort(), ['drive', 'outside', 'worker'])
assert.equal(JSON.stringify({ presetConfig, approval: ctx.approval.config, sandbox: ctx.sandboxPolicy.defaultMode, shell: ctx.shell.sandboxMode }), globalsBefore)
assert.equal(networkCalls, 0)
assert.equal(shellCalls, 0)
assert.equal(modelSpyCalls, 3)
writeFileSync(join(home, 'sdk-child-evidence.json'), JSON.stringify({ mode, inherited, modelSpyCalls, realModelCalls: 0, networkCalls, shellCalls, observations, continuation: { cut: continuedCut, native: continuedNative } }))
await handle.dispose()
await plugin.dispose()
console.log(JSON.stringify({ status: 'PASS', mode, children: observations.length, inherited, modelSpyCalls, realModelCalls: 0, networkCalls, shellCalls }))
