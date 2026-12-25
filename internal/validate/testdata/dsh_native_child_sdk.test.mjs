// Exercise the production plugin and reverse transport over real SDK-owned agents.
import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { join } from 'node:path'
import { copyFileSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { captureDshStep, loadDshPlugin, mountDshSDKTools, mountDshSessions } from './dsh_plugin_fixture.mjs'

const {apply: applyPlugin, nativeChildren} = await loadDshPlugin()
import { writeNativeChildStart } from './dsh_native_child_fixture.mjs'

const [modules, home, mode] = process.argv.slice(2)
const load = name => import(pathToFileURL(join(modules, '@deepseek-ai', name, 'lib', 'index.js')).href)
const [{ Context }, { Loader }, { SessionProjectionRegistry }, { AgentRegistry }, { AgentLoop }, { SystemPrompt }, { LlmRuntime, LlmAdapter }, { ShellExecutor }, { ApprovalService }, { SandboxPolicyService }, { PermissionPresetService }, { WorkingDirectoryService }, { SubagentRuntime }, spawn, { LocalFileSystem }, persistence, { SqliteSessionQueryEngine }, { createRuntimeResolution, PluginPackages }] = await Promise.all([
  'cordis', 'cordis-plugin-loader', 'dsh-session-projection', 'dsh-agent', 'dsh-agent-loop', 'dsh-system-prompt', 'dsh-llm', 'dsh-shell', 'dsh-user-approval', 'dsh-sandbox-policy', 'dsh-permission-presets', 'dsh-working-directory', 'dsh-subagent', 'dsh-subagent-spawn-in-process', 'dsh-fs-local', 'dsh-session-persistence-jsonl', 'dsh-session-query-sqlite', 'dsh-app-boot',
].map(load))
let modelSpyCalls = 0, localFeedbackCalls = 0, networkCalls = 0, shellCalls = 0
let heldModels = Promise.withResolvers()
let holdFeedbackModel
globalThis.fetch = async () => { networkCalls++; throw Error('network prohibited by SDK fixture') }
class BlockedModel extends LlmAdapter {
  async *stream(options) {
    modelSpyCalls++
    await new Promise(resolve => {
      const done = () => { options.signal?.removeEventListener('abort', done); resolve() }
      options.signal?.addEventListener('abort', done, { once: true })
      heldModels.promise.then(done)
      if (options.signal?.aborted) done()
    })
    throw Error('model dispatch blocked by SDK fixture')
  }
}
class LocalFeedbackModel extends LlmAdapter {
  async *stream() {
    localFeedbackCalls++
    await holdFeedbackModel?.promise
    yield {type: 'block-start', index: 0, blockType: 'text'}
    yield {type: 'block-end', index: 0, block: {type: 'text', text: 'fixture step completed'}}
    yield {type: 'finish', reason: {kind: 'stop'}}
  }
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
await mountDshSessions(ctx, load)
new SessionProjectionRegistry(ctx)
await ctx.plugin(AgentRegistry).await()
await ctx.plugin(SystemPrompt, {}).await()
await mountDshSDKTools(ctx, load)
const visibleTools = agent => ctx.tools.getAll ? ctx.tools.getAll(agent) : ctx.tools.schemas(agent)
new LlmRuntime(ctx)
ctx.llm.registerAdapter(['fixture-blocked'], new BlockedModel())
if (mode === 'feedback') ctx.llm.registerAdapter(['fixture-feedback'], new LocalFeedbackModel())
new BlockedShell(ctx)
await ctx.plugin(ApprovalService, { policy: 'ask' }).await()
await ctx.plugin(SandboxPolicyService, { mode: 'workspace-write', workspaceRoot: home }).await()
const sandboxPrefix = mode => [process.execPath, '--workspace', home, '--mode', mode, '--']
ctx.reflect.provide('sandbox', {async confine(argv, policy, signal) {
  signal?.throwIfAborted()
  assert.deepEqual(argv, [])
  assert.equal(policy.sessionId, undefined)
  assert.equal(policy.workspaceRoot, home)
  assert.notEqual(policy.mode, 'danger-full-access')
  return {argv: sandboxPrefix(policy.mode)}
}})
const presetConfig = { presets: { 'workspace-write': { sandbox: 'workspace-write', approval: 'ask' }, 'danger-full-access': { sandbox: 'danger-full-access', approval: 'never' } }, defaultPreset: 'workspace-write' }
await ctx.plugin(PermissionPresetService, presetConfig).await()
new LocalFileSystem(ctx, { cwd: home, diffBasisMaxBytes: 10 * 1024 * 1024 })
await ctx.plugin(WorkingDirectoryService, { defaultDirectory: home }).await()
await persistence.apply(ctx, { root: join(home, 'sessions'), compression: 'none', listConcurrency: 3 })
await ctx.plugin(SqliteSessionQueryEngine, { path: ':memory:', openAt: 'never' }).await()
await ctx.plugin(AgentLoop, { maxParallelToolCalls: 1 }).await()
await ctx.plugin(SubagentRuntime, { maxDepth: 1, maxActiveSubagents: 2 }).await()
spawn.apply(ctx, { providerName: 'spawn' })
const plugin = ctx.plugin(async function nativeChildFixture(owner) {
  owner.tools.register({ name: 'outside', description: 'outside', parameters: { type: 'object', properties: {} }, output: { schema: { type: 'object' }, render: () => [] }, execute() { throw Error('tool execution prohibited by SDK fixture') } })
  if (mode === 'feedback') {
    const conditional = {name: 'conditional', description: 'Only available to the fixture child',
      parameters: {type: 'object', properties: {}}, output: {schema: {type: 'object'}, render: () => []},
      execute() { throw Error('the parent did not admit this tool') }}
    if (owner.tools.include) {
      const {AgentToolRegistry} = await ctx.loader.import('@deepseek-ai/dsh-tools/pipeline')
      const children = new AgentToolRegistry()
      children.register(conditional)
      owner.tools.include(children)
      owner.on('agent/created', ({agent}) => {
        if (agent.session.header.parentSession) children.set(agent, [conditional.name])
      })
    } else {
      owner.tools.register(conditional, {when: ({agent}) => Boolean(agent.session.header.parentSession)})
    }
  }
  applyPlugin(owner, { provider: 'deepseek-harness' })
})
await plugin.await()
const deadline = Date.now() + 10000
while (!ctx.tools.get('drive')) {
  if (Date.now() > deadline) throw Error('original native control discovery timed out')
  await new Promise(resolve => setTimeout(resolve, 10))
}
const handle = await ctx.agents.create({ sessionId: 'actual-parent', meta: { cwd: home }, agentOptions: { provider: mode === 'feedback' ? 'fixture-feedback' : 'fixture-blocked', model: 'blocked' } })
const parent = handle.agent
const assertOriginalTask = (message, prompt) => {
  const content = [{type: 'text', text: prompt}]
  if (message.source?.kind === 'agent-message') {
    assert.deepEqual(message.source, {kind: 'agent-message', form: 'relay', senderSessionId: parent.id})
    content.unshift({type: 'text', text: `Agent ${ctx.subagents.namesOf(parent).self} sent a message: `})
  }
  assert.deepEqual(message.content, content)
}
const withParentTools = async (signal, callback) => {
  const step = await captureDshStep(parent, signal)
  try { return await callback({agent: parent, signal, ...step}) }
  finally { step.toolSet?.dispose() }
}
const invoke = request => withParentTools(new AbortController().signal, exec => ctx.tools.get('drive', parent).execute(request, exec))
if (mode === 'custom') (await ctx.loader.import('@deepseek-ai/dsh-sandbox-policy')).setSandboxMode(parent.session, 'read-only')
const bundle = agent => {
  const state = agent.ctx.sessionProjections.stateOf(agent.session, 'permissions')
  assert(state)
  const approval = agent.ctx.get('approval')
  return { sandbox: state.sandbox ?? agent.ctx.shell.sandboxMode, approval: approval.overrideOf(agent.session) ?? approval.config.policy ?? 'ask' }
}
const inherited = bundle(parent)
assert.equal(ctx.permissionPresets.current(parent.session), mode === 'custom' ? 'custom' : 'workspace-write')
const parentBefore = JSON.stringify(parent.session.snapshotEvents())
const globalsBefore = JSON.stringify({ presetConfig, approval: ctx.approval.config, sandbox: ctx.sandboxPolicy.defaultMode, shell: ctx.shell.sandboxMode })
const children = new Map(), inputCuts = new Map(), terminals = new Map(), creationHolds = new Map()
const settled = async child => {
  await child.whenIdle()
  const deadline = Date.now() + 10000
  while (!terminals.has(child.id)) {
    if (Date.now() > deadline) throw Error('original activation terminal was not published')
    await new Promise(resolve => setTimeout(resolve, 5))
  }
}
ctx.on('agent/created', async ({ agent, signal }) => {
  if (agent.session.header.parentSession === parent.id) children.set(agent.id, agent)
  const hold = creationHolds.get(agent.id)
  if (hold) {
    hold.agent = agent
    hold.signal = signal
    hold.entered.resolve()
    await hold.release.promise
  }
})
ctx.on('subagent/end', info => { terminals.set(info.id, info) })
ctx.on('session/event', (session, event) => {
  if (event.type !== 'agent/inbox/spliced' || inputCuts.has(session.id) || !children.has(session.id)) return
  const agent = children.get(session.id)
  inputCuts.set(session.id, { events: session.snapshotEvents(), bundle: bundle(agent), tools: visibleTools(agent).map(tool => tool.name) })
})
const requestFor = (label, directoryName, prompt, nativeCommands = false, root = home, runId = 'run', provider = 'fixture-blocked') => writeNativeChildStart({
  execution: {runId, task: 'work/agent', generation: 1, attemptId: label, executionId: label}, actionId: label,
  parent: parent.id, locator: label, directory: join(home, directoryName), workspace: home,
  choice: {model: JSON.stringify([provider, 'blocked'])}, prompt, nativeCommands, root,
})
if (mode === 'approval') {
  const {createUserMessage} = await load('dsh-llm')
  const {setApprovalPolicy} = await load('dsh-user-approval')
  const firstTurn = id => {
    const turn = Promise.withResolvers()
    const remove = ctx.on('session/event', (session, event) => {
      if (session.id === id && event.type === 'turn/start') {
        remove()
        turn.resolve()
      }
    })
    return turn.promise
  }
  const first = 'approval-worker-a'
  const ended = Promise.withResolvers(), admitEnded = Promise.withResolvers()
  let perform
  const owner = ctx.plugin(scope => {
    perform = nativeChildren({agent: parent}, scope, async (operation, observation) => {
      if (operation.locator === first && observation.kind === 'ended') {
        ended.resolve()
        await admitEnded.promise
      }
    })
  })
  await owner.await()
  const signal = new AbortController().signal
  const pendingReply = Promise.withResolvers(), shown = Promise.withResolvers()
  const visible = []
  const removeApproval = ctx.on('approval/request', (original, next) => {
    if (original.agent !== parent && original.agent.session.header.parentSession !== parent.id) return next()
    assert.equal(original.toolName, 'worker')
    assert.equal(original.signal, signal)
    visible.push({agent: original.agent.id, callId: original.callId})
    if (original.agent !== parent) return 'unavailable'
    assert.equal(original.callId, 'already-visible-in-parent')
    shown.resolve()
    return pendingReply.promise
  })
  const ask = async (agent, callId) => {
    const outcome = await agent.ctx.get('approval').request({agent, toolName: 'worker', callId, signal})
    const events = agent.session.snapshotEvents()
    const asked = events.find(event => event.type === 'approval/asked' && event.data.callId === callId)
    const decided = events.find(event => event.type === 'approval/decided' && event.data.id === asked?.data.id)
    assert.equal(decided?.data.outcome, outcome)
    return outcome
  }
  const policyRows = agent => agent.session.snapshotEvents().filter(event => event.type === 'approval/policy').map(event => event.data.policy)
  let reopened
  try {
    const active = await Promise.all([first, 'approval-worker-b'].map(async id => {
      const turn = firstTurn(id)
      const operation = requestFor(id, id, 'Observe the original approval policy')
      const started = await withParentTools(signal, authority => perform(operation, signal, authority))
      assert.equal(started.kind, 'started')
      await turn
      const child = ctx.agents.get(id)
      return {operation: {...operation, reference: started.reference}, child, initialRows: policyRows(child).length}
    }))
    for (const {child} of active) assert.equal(bundle(child).approval, 'ask')
    const parentTurn = firstTurn(parent.id)
    parent.followup(createUserMessage({content: [{type:'text', text:'Original parent turn'}], source:{kind:'user'}}))
    await parentTurn
    const openAsk = ask(parent, 'already-visible-in-parent')
    await shown.promise

    setApprovalPolicy(parent.session, 'never')
    setApprovalPolicy(parent.session, 'never')
    const denied = await Promise.all(active.map(({child}) => ask(child, 'host-disabled-questions')))
    assert.deepEqual(denied, ['rejected', 'rejected'])
    assert.deepEqual(visible, [{agent: parent.id, callId: 'already-visible-in-parent'}])
    for (const {child, initialRows} of active) assert.deepEqual(policyRows(child).slice(initialRows), ['never'])
    assert.equal(parent.session.snapshotEvents().some(event => event.type === 'approval/decided'), false)
    pendingReply.resolve('cancelled')
    assert.equal(await openAsk, 'cancelled')

    const stopped = await perform({...active[0].operation, operation:'stop'}, signal)
    assert.equal(stopped.kind, 'ended')
    await ended.promise
    const original = active[0].child
    const endedRows = policyRows(original)
    reopened = await ctx.agents.resume({resumeSessionId: original.id, agentOptions: parent.model.current()})
    assert.notEqual(reopened.agent, original)
    assert(visibleTools(reopened.agent).some(tool => tool.name === 'outside'))
    const oldRows = policyRows(reopened.agent)

    setApprovalPolicy(parent.session, 'ask')
    const available = await ask(active[1].child, 'host-reenabled-questions')
    assert.equal(available, 'unavailable')
    assert.deepEqual(policyRows(active[1].child).slice(active[1].initialRows), ['never', 'ask'])
    assert.deepEqual(policyRows(original), endedRows)
    assert.deepEqual(policyRows(reopened.agent), oldRows)
    assert.deepEqual(visible, [{agent: parent.id, callId: 'already-visible-in-parent'}, {agent: active[1].child.id, callId: 'host-reenabled-questions'}])
    const observed = await perform({...active[1].operation, operation:'observe'}, signal)
    assert.equal(observed.kind, 'running')
    assert.deepEqual(observed.reference, active[1].operation.reference)
    const transcript = readFileSync(observed.reference.payload.transcript, 'utf8').trim().split('\n').map(JSON.parse)
    assert.deepEqual(transcript.filter(row => row.event?.type === 'approval/policy').map(row => row.event.data.policy), policyRows(active[1].child))
    assert.equal((await perform({...active[1].operation, operation:'stop'}, signal)).kind, 'ended')
    assert.equal(networkCalls, 0)
    assert.equal(shellCalls, 0)
    const evidence = {mode, denied, available, visible, policyChanges: active.map(({child, initialRows}) => policyRows(child).slice(initialRows)), firstEnded: stopped.reference, reopenedPolicies: oldRows, observed: observed.reference, networkCalls, shellCalls, realModelCalls: 0}
    writeFileSync(join(home, 'sdk-child-evidence.json'), JSON.stringify(evidence))
    if (process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT) {
      const destination = process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT
      mkdirSync(destination, {recursive: true})
      copyFileSync(join(home, 'sdk-child-evidence.json'), join(destination, 'dsh-live-approval.json'))
    }
    console.log(JSON.stringify({status:'PASS', ...evidence}))
  } finally {
    removeApproval()
    pendingReply.resolve('cancelled')
    admitEnded.resolve()
    await reopened?.dispose()
    await owner.dispose()
    await plugin.dispose()
    await handle.dispose()
  }
  process.exit(0)
}

if (mode === 'capacity') {
  const controller = async () => {
    let perform
    const owner = ctx.plugin(scope => { perform = nativeChildren({agent: parent}, scope) })
    await owner.await()
    return {owner, execute: (operation, signal = new AbortController().signal) => withParentTools(signal, authority => perform(operation, signal, authority))}
  }
  const original = await controller()
  const {execute} = original
  const request = label => ({...requestFor(label, label, 'exact original capacity test input ' + label), startDelivery: 1})
  const occupied = []
  for (const label of ['occupied-alpha', 'occupied-beta']) {
    const operation = request(label)
    const result = await execute(operation)
    assert.equal(result.kind, 'started')
    occupied.push({...operation, reference: result.reference})
  }
  const queued = request('queued-original')
  const signed = readFileSync(join(queued.directory, 'native-request.json'))
  const refused = await execute(queued)
  assert.equal(refused.kind, 'start-deferred')
  assert.equal(refused.startDelivery, 1)
  assert.deepEqual(refused.execution, queued.execution)
  assert.deepEqual(refused.reference, {})
  const proof = readFileSync(refused.source)
  assert.equal(JSON.parse(proof).native.code, 'ACTIVATION_LIMIT_REACHED')
  assert.equal(children.has(queued.locator), false)
  await new Promise(resolve => setTimeout(resolve, 1200))
  assert.deepEqual(await execute(queued), refused)
  const reconnected = await controller()
  assert.deepEqual(await reconnected.execute({...queued, operation:'observe'}), refused)
  await reconnected.owner.dispose()
  const kept = ctx.agents.get(occupied[1].locator)
  assert(kept)
  assert.equal((await execute({...occupied[0], operation:'stop'})).kind, 'ended')
  assert.equal(ctx.agents.get(occupied[1].locator), kept)
  assert.deepEqual(await execute(queued), refused, 'the already returned refusal cannot launch that delivery again')
  const cancelled = new AbortController()
  cancelled.abort()
  await assert.rejects(execute({...queued, startDelivery: 2}, cancelled.signal), /abort/i)
  assert.equal(children.has(queued.locator), false)
  await assert.rejects(execute({...queued, startDelivery: 2, parent: 'foreign-parent'}), /original live parent/)
  const next = {...queued, startDelivery: 2}
  const hold = {entered: Promise.withResolvers(), release: Promise.withResolvers()}
  creationHolds.set(queued.locator, hold)
  const current = new AbortController()
  const starting = execute(next, current.signal)
  await hold.entered.promise
  current.abort()
  const duplicate = execute(next)
  hold.release.resolve()
  const attempts = await Promise.all([starting, duplicate])
  const started = attempts.find(fact => fact.kind === 'started')
  assert(started)
  assert(attempts.every(fact => fact.reference.payload.runId === started.reference.payload.runId))
  assert.equal(ctx.agents.get(queued.locator), children.get(queued.locator))
  assert.deepEqual(readFileSync(join(queued.directory, 'native-request.json')), signed)
  assert.deepEqual(readFileSync(refused.source), proof)
  assert.equal((await execute({...next, reference: started.reference, operation:'stop'})).kind, 'ended')
  assert.equal(ctx.agents.get(occupied[1].locator), kept)

  const failed = request('created-then-refused')
  const remove = ctx.on('agent/created', async ({agent, signal}) => {
    if (agent.id !== failed.locator) return
    const task = {parent, cwd: home, prompt: [{type:'text', text:'nested original capacity request'}], agentOptions: {provider:'fixture-blocked', model:'blocked'}}
    await ctx.subagents.startActivation({...task, request: task, provider:'spawn', childId:'nested-at-capacity', label:'Nested original', signal, delivery:'caller'})
  }, {prepend: true})
  await assert.rejects(execute(failed), error => error.code === 'ACTIVATION_LIMIT_REACHED')
  remove()
  assert.equal(ctx.agents.get(failed.locator), undefined)
  assert(await ctx.get('sessionPersistence').stat(failed.locator))
  assert(!readdirSync(failed.directory).some(file => file.startsWith('native-observation-start-')))
  assert.equal((await execute({...failed, startDelivery: 2})).kind, 'unobservable')
  assert.equal(ctx.agents.get(occupied[1].locator), kept)
  assert.equal((await execute({...occupied[1], operation:'stop'})).kind, 'ended')
  await original.owner.dispose()
  await plugin.dispose()
  await handle.dispose()
  assert.equal(networkCalls, 0)
  assert.equal(shellCalls, 0)
  const sdkVersion = JSON.parse(readFileSync(join(modules, '@deepseek-ai', 'dsh-agent', 'package.json'), 'utf8')).version
  const evidence = {mode, sdkVersion, refused, attempts, originalRequestPreserved: true, realModelCalls: 0, networkCalls, shellCalls}
  writeFileSync(join(home, 'sdk-child-evidence.json'), JSON.stringify(evidence))
  if (process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT) {
    const destination = process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT
    mkdirSync(destination, {recursive: true})
    writeFileSync(join(destination, 'dsh-sdk-capacity.json'), JSON.stringify(evidence))
    copyFileSync(refused.source, join(destination, 'dsh-sdk-capacity-original-proof.json'))
  }
  console.log(JSON.stringify({status:'PASS', ...evidence}))
  process.exit(0)
}
if (mode === 'feedback') {
  const path = join(home, 'dsh-feedback.json')
  const toolTrace = () => readFileSync(path + '.jsonl', 'utf8').trim().split('\n').map(line => JSON.parse(line))
  const assertAutomaticCall = (params, mode) => {
    const meta = params._meta
    const owner = meta['formal-gates/owner']
    const source = meta['formal-gates/native-command-source']
    assert(source?.policy, 'automatic dispatch lost the original parent policy')
    assert.equal(owner.session, parent.id)
    assert.equal(owner.transcript, ctx.sessionPersistence.locate(parent.session.header).path)
    assert(!('turn' in source || 'editChecks' in source || 'formal-gates/call-id' in meta))
    const record = JSON.parse(readFileSync(source.policy, 'utf8'))
    assert.equal(record.session, parent.id)
    assert.equal(record.transcript, owner.transcript)
    assert.equal(record.mode, mode)
    assert.equal(record.workspaceRoot, home)
    assert.deepEqual(source.sandbox, record.sandbox)
    if (mode === 'danger-full-access') assert(!('sandbox' in source))
    else assert.deepEqual(source.sandbox.argv, sandboxPrefix(mode))
  }
  const secondProject = join(home, 'second-project')
  mkdirSync(secondProject)
  const executionId = 'feedback-original'
  const view = (duration, eventId = 'original-outage', since = '2026-11-18T16:00:00Z') => ({boundary: 'BLOCKED', feedback: `Original SDK error, last state running, duration ${duration}, retain original permission and retry from the original parent.`,
    feedbackSources: [{kind: 'execution-observation', executionId, runId: 'run', eventId, source: `original-${eventId}.json`, since}]})
  const publish = (feedbackDeliveries, onEnded = {}, pending, after = []) => writeFileSync(path, JSON.stringify({feedbackDeliveries, onEnded, pending, after, projects: [secondProject]}))
  const initial = view('1s')
  publish([initial])
  const {createUserMessage} = await parent.ctx.get('loader').import('@deepseek-ai/dsh-llm')
  const wake = text => parent.followup(createUserMessage({content: [{type: 'text', text}], source: {kind: 'fixture-original-input'}}))
  const messages = () => parent.session.snapshotEvents().filter(event => event.type === 'user/message' && event.data.source?.feedbackSources).map(event => event.data)
  const checkMessage = (message, expected) => {
    assert.deepEqual(message.source, {kind: 'formal-gates', feedbackSources: expected.feedbackSources})
    assert.deepEqual(message.content, [{type: 'text', text: expected.feedback}])
  }
  let gate = 'reject'
  const remove = ctx.on('agent/pre-step', async (event, next) => {
    if (event.agent !== parent) return next()
    if (gate === 'reject') return {kind: 'reject'}
    if (gate === 'cancel') parent.cancel({kind: 'user'})
    return next()
  })
  wake('original input on rejected step')
  await parent.whenIdle()
  assert.equal(messages().length, 0)
  assert.equal(parent.session.snapshotEvents().findLast(event => event.type === 'turn/end').data.reason.kind, 'blocked')
  gate = 'cancel'
  wake('original input on cancelled step')
  await parent.whenIdle()
  assert.equal(messages().length, 0)
  assert.equal(parent.session.snapshotEvents().findLast(event => event.type === 'turn/end').data.reason.kind, 'aborted')
  remove()
  wake('original parent sends actual next turn')
  await parent.whenIdle()
  assertAutomaticCall(toolTrace().at(-1).request.params, 'workspace-write')
  assert.equal(messages().length, 1)
  checkMessage(messages()[0], initial)
  const {setSandboxMode} = await load('dsh-sandbox-policy')
  setSandboxMode(parent.session, 'danger-full-access')
  publish([view('10s')])
  wake('same pending source was already delivered')
  await parent.whenIdle()
  assertAutomaticCall(toolTrace().at(-1).request.params, 'danger-full-access')
  assert.equal(messages().length, 1)
  setSandboxMode(parent.session, 'read-only')
  publish([])
  wake('original execution available again')
  await parent.whenIdle()
  assertAutomaticCall(toolTrace().at(-1).request.params, 'read-only')
  ctx.permissionPresets.set(parent.session, 'workspace-write')
  assert.equal(messages().length, 1)
  const recurring = view('1s', 'original-outage', '2026-11-18T16:30:00Z')
  publish([recurring])
  wake('same exact native observation after a separate outage')
  await parent.whenIdle()
  assert.equal(messages().length, 2)
  checkMessage(messages()[1], recurring)
  const ended = view('2s', 'new-outage-after-recovery')
  publish([ended], {[executionId]: ended})
  const request = requestFor(executionId, executionId, 'original worker input before background outage')
  const result = await invoke(request)
  assert(!result.isError, JSON.stringify(result))
  const child = children.get(executionId)
  assert(child)
  child.cancel({kind: 'user'})
  await settled(child)
  const queuedBy = Date.now() + 10000
  while (!parent.inbox.nextStep.length && Date.now() < queuedBy) await new Promise(resolve => setTimeout(resolve, 5))
  assert.equal(parent.status, 'idle', 'background diagnostic must keep the original parent idle')
  const observed = toolTrace().findLast(({request}) => request.params.arguments.operation === 'observe')
  assertAutomaticCall(observed.request.params, 'workspace-write')
  assert.equal(parent.inbox.nextStep.length, 1)
  checkMessage(parent.inbox.nextStep[0], ended)
  wake('original parent chooses the next turn')
  await parent.whenIdle()
  assert.equal(messages().length, 3)
  checkMessage(messages()[2], ended)
  const automatic = requestFor('background-activation', 'automatic', 'original task delivered on parent pre-step', true)
  const removeOuter = parent.ctx.tools.restrict({deny: ['outside']})
  const refuseStart = async exec => {
    const refused = await ctx.tools.get('drive', parent).execute(automatic, exec)
    assert.equal(refused.isError, true)
    assert.match(refused.content[0].text, /HOST_CHILD_PERMISSION_UNAVAILABLE/)
    assert.equal(children.has(automatic.locator), false)
    assert.equal(await ctx.sessionPersistence.stat(automatic.locator), undefined)
  }
  const signal = new AbortController().signal
  await refuseStart({agent: parent, signal})
  const restoreWorker = parent.ctx.tools.restrict({deny: ['worker']})
  await withParentTools(signal, async exec => {
    restoreWorker()
    assert(ctx.tools.get('worker', parent))
    await refuseStart(exec)
  })
  await withParentTools(signal, async exec => {
    const worker = ctx.tools.get('worker', parent)
    const restore = parent.ctx.tools.register({...worker})
    assert.notEqual(ctx.tools.get('worker', parent), worker)
    await refuseStart(exec)
    restore()
  })
  publish([], {}, automatic)
  wake('original parent asks for pending workflow operations')
  await parent.whenIdle()
  const background = children.get(automatic.locator)
  assert.equal(background?.session.header.parentSession, parent.id)
  const automaticCut = inputCuts.get(automatic.locator)
  assertOriginalTask(automaticCut.events.at(-1).data.inserted[0], automatic.request.prompt)
  assert.deepEqual(automaticCut.tools.sort(), ['drive', 'worker'])
  removeOuter()
  publish([])
  background.cancel({kind: 'user'})
  await settled(background)

  const waitFor = async (check, description) => {
    const deadline = Date.now() + 3000
    while (!check()) {
      if (Date.now() > deadline) throw Error(description)
      await new Promise(resolve => setTimeout(resolve, 5))
    }
  }
  const hasCue = message => message.source?.kind === 'formal-gates-continuation'
  const completed = id => toolTrace().some(({result}) => result?.structuredContent?.acceptance?.eventId?.startsWith(id + ':') &&
    result.structuredContent.binding?.released)
  const parentEvents = () => parent.session.snapshotEvents()
  const startSource = async (label, root, runId) => {
    const source = requestFor(label, label, 'original worker before native continuation ' + label, false, root, runId)
    assert.equal((await invoke(source)).isError, false)
    return children.get(label)
  }
  const follow = (label, root, runId, nativeCommands = true) => requestFor(label, label, 'original signed continuation ' + label, nativeCommands, root, runId)
  const finishSource = async source => {
    source.cancel({kind: 'user'})
    await settled(source)
    await waitFor(() => completed(source.id), 'original terminal receipt was not accepted')
  }
  const assertStarted = async next => {
    await waitFor(() => children.has(next.locator), 'fresh native continuation did not start ' + next.locator)
    await parent.whenIdle()
    assert.equal(children.get(next.locator).session.header.parentSession, parent.id)
    assertOriginalTask(inputCuts.get(next.locator).events.at(-1).data.inserted[0], next.request.prompt)
    assert.equal(toolTrace().filter(({result}) => result?.structuredContent?.startedExecution?.executionId === next.locator).length, 1)
    assert(!parentEvents().some(event => event.type === 'user/message' && hasCue(event.data)))
    publish([])
    await finishSource(children.get(next.locator))
  }
  const held = requestFor('held-child', 'held-child', 'original worker that stops before it submits', false, home, 'run', 'fixture-feedback')
  const goOn = '还没有提交结果。请调用 worker submit。'
  const isGoOn = event => event.type === 'user/message' && event.data.source?.kind === 'formal-gates'
  const removeGoOn = ctx.on('session/event', (session, event) => {
    if (session.id === held.locator && isGoOn(event)) publish([])
  })
  writeFileSync(path, JSON.stringify({stopping: {[held.locator]: {decision: 'block', reason: goOn}}}))
  assert.equal((await invoke(held)).isError, false)
  const heldChild = children.get(held.locator)
  await settled(heldChild)
  removeGoOn()
  await waitFor(() => completed(held.locator), 'the continued child did not report its end')
  const heldEvents = heldChild.session.snapshotEvents()
  assert.deepEqual(heldEvents.filter(event => ['turn/start', 'step/start', 'turn/end'].includes(event.type)).map(event => event.type),
    ['turn/start', 'step/start', 'step/start', 'turn/end'], 'the child goes on inside the turn it was about to end')
  assert.deepEqual(heldEvents.filter(isGoOn).map(event => event.data.content), [[{type: 'text', text: goOn}]])
  const heldCalls = toolTrace().map(({request}) => request.params).filter(({arguments: value}) =>
    value.agent_id === held.locator || value.execution?.executionId === held.locator && value.observation?.kind === 'ended')
  assert.deepEqual(heldCalls.map(({arguments: value}) => value.operation), ['hook', 'hook', 'observe'])
  assertAutomaticCall(heldCalls[0], 'workspace-write')

  const parked = view('1s', 'parked-for-original-user')
  const idleSource = await startSource('idle-source', secondProject, 'second-run')
  const idleNext = follow('idle-next', secondProject, 'second-run')
  const beforeQuiet = localFeedbackCalls
  const removeScope = parent.ctx.tools.restrict({deny: ['outside']})
  publish([parked], {[idleSource.id]: parked}, idleNext, [idleSource.id])
  await finishSource(idleSource)
  await assertStarted(idleNext)
  assert.deepEqual(inputCuts.get(idleNext.locator).tools.sort(), ['drive', 'worker'])
  const altStart = toolTrace().find(({result}) => result?.structuredContent?.startedExecution?.executionId === idleNext.locator)
  assert.equal(altStart.request.params.arguments.root, secondProject)
  assertAutomaticCall(altStart.request.params, 'workspace-write')
  assert.deepEqual(altStart.result.structuredContent.startedExecution, idleNext.execution)
  removeScope()
  assert.equal(localFeedbackCalls, beforeQuiet, 'only a scheduling message reached the original model')
  assert.equal(parent.inbox.nextStep.length, 1)
  checkMessage(parent.inbox.nextStep[0], parked)

  const mixSource = await startSource('mixed-source')
  const mixNext = follow('mixed-next')
  const realMessage = createUserMessage({content: [{type: 'text', text: 'real input alongside native continuation'}], source: {kind: 'fixture-original-input'}})
  const removeMix = ctx.on('agent/inbox/inserted', ({agent, message}) => {
    if (agent === parent && hasCue(message)) parent.inbox.append('next-turn', realMessage)
  })
  publish([], {}, mixNext, [mixSource.id])
  await finishSource(mixSource)
  await assertStarted(mixNext)
  removeMix()
  assert.equal(localFeedbackCalls, beforeQuiet + 1)
  assert.equal(parentEvents().filter(event => event.type === 'user/message' && event.data.id === realMessage.id).length, 1)
  assert.equal(messages().filter(message => message.source.feedbackSources[0].eventId === 'parked-for-original-user').length, 1)

  const rejectedSource = await startSource('refused-source')
  const rejectedNext = follow('refused-next')
  const denyOriginal = ctx.on('agent/pre-step', (event, next) => event.agent === parent ? {kind: 'reject'} : next())
  publish([], {}, rejectedNext, [rejectedSource.id])
  await finishSource(rejectedSource)
  await waitFor(() => parentEvents().findLast(event => event.type === 'turn/end')?.data.reason.kind === 'blocked', 'native gate did not reject automatic continuation')
  await parent.whenIdle()
  assert(!children.has(rejectedNext.locator))
  assert.equal(localFeedbackCalls, beforeQuiet + 1)
  denyOriginal()
  wake('real input after the host now allows the step')
  await assertStarted(rejectedNext)

  const scopedSource = await startSource('scope-source')
  const scopedNext = follow('scope-next')
  const removeWorker = parent.ctx.tools.restrict({deny: ['worker']})
  const beforeScope = localFeedbackCalls
  const turnCount = parentEvents().filter(event => event.type === 'turn/start').length
  publish([], {}, scopedNext, [scopedSource.id])
  await finishSource(scopedSource)
  await waitFor(() => parentEvents().filter(event => event.type === 'turn/start').length > turnCount, 'SDK did not receive the original continuation')
  await parent.whenIdle()
  assert(!children.has(scopedNext.locator))
  assert.equal(localFeedbackCalls, beforeScope)
  removeWorker()
  wake('real input after the original worker tool is available')
  await assertStarted(scopedNext)

  const launchOne = await startSource('parallel-source-one')
  const launchTwo = await startSource('parallel-source-two')
  const afterBusy = follow('parallel-next', home, 'run', false)
  holdFeedbackModel = Promise.withResolvers()
  const beforeBusy = localFeedbackCalls
  wake('real input already being handled by the original agent')
  await waitFor(() => localFeedbackCalls === beforeBusy + 1, 'original parent did not enter its active step')
  publish([], {}, afterBusy, [launchOne.id, launchTwo.id])
  await Promise.all([finishSource(launchOne), finishSource(launchTwo)])
  assert.equal(parent.status, 'running')
  assert.equal(parent.inbox.nextStep.length, 0, 'continuation was queued while the original driver was busy')
  assert(!children.has(afterBusy.locator))
  const beforeLaunch = parentEvents().filter(event => event.type === 'turn/start').length
  const releaseModel = holdFeedbackModel
  holdFeedbackModel = undefined
  releaseModel.resolve()
  await assertStarted(afterBusy)
  assert.deepEqual(inputCuts.get(afterBusy.locator).tools, ['worker'])
  assert.equal(localFeedbackCalls, beforeBusy + 1)
  assert(parentEvents().filter(event => event.type === 'turn/start').length - beforeLaunch <= 1)

  const cancelSource = await startSource('cancel-source')
  const cancelNext = follow('cancel-next')
  holdFeedbackModel = Promise.withResolvers()
  const beforeCancel = localFeedbackCalls
  wake('original user turn that will be cancelled')
  await waitFor(() => localFeedbackCalls === beforeCancel + 1, 'original cancellable model step did not start')
  publish([], {}, cancelNext, [cancelSource.id])
  await finishSource(cancelSource)
  parent.cancel({kind: 'user'})
  const releaseCancel = holdFeedbackModel
  holdFeedbackModel = undefined
  releaseCancel.resolve()
  await parent.whenIdle()
  assert(!children.has(cancelNext.locator))
  assert.equal(localFeedbackCalls, beforeCancel + 1)
  wake('original owner resumes after cancellation')
  await assertStarted(cancelNext)

  const unloadSource = await startSource('unload-source')
  const unloadNext = follow('unload-next')
  const unloadEntered = Promise.withResolvers(), unloadResume = Promise.withResolvers()
  const removeUnload = ctx.on('agent/pre-step', async (event, next) => {
    if (event.agent === parent && event.messages.some(hasCue)) {
      unloadEntered.resolve()
      await unloadResume.promise
    }
    return next()
  })
  publish([], {}, unloadNext, [unloadSource.id])
  await finishSource(unloadSource)
  await unloadEntered.promise
  const beforeUnload = localFeedbackCalls
  await plugin.dispose()
  unloadResume.resolve()
  await parent.whenIdle()
  removeUnload()
  assert(!children.has(unloadNext.locator))
  assert.equal(localFeedbackCalls, beforeUnload)
  assert.equal(networkCalls, 0)
  assert.equal(shellCalls, 0)
  const sdkVersion = JSON.parse(readFileSync(join(modules, '@deepseek-ai', 'dsh-agent', 'package.json'), 'utf8')).version
  const evidence = {mode, sdkVersion, parent: parent.id, delivered: messages(), automatic: {child: automatic.locator, tools: automaticCut.tools},
    continuation: {idle: idleNext.locator, mixed: mixNext.locator, rejected: rejectedNext.locator, restricted: scopedNext.locator, parallel: afterBusy.locator,
      cancelled: cancelNext.locator, unloadedStayedPending: unloadNext.locator, quietModelCalls: 0}, realModelCalls: 0, networkCalls, shellCalls}
  writeFileSync(join(home, 'sdk-child-evidence.json'), JSON.stringify(evidence))
  if (process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT) {
    const destination = process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT
    mkdirSync(destination, {recursive: true})
    copyFileSync(path + '.jsonl', join(destination, 'dsh-sdk-feedback-mcp.jsonl'))
    writeFileSync(join(destination, 'dsh-sdk-feedback-parent-events.json'), JSON.stringify(parent.session.snapshotEvents()))
  }
  await handle.dispose()
  console.log(JSON.stringify({status: 'PASS', ...evidence}))
  process.exit(0)
}
const requests = ['child-a', 'child-b'].map(session => requestFor(session, session, 'original SDK worker input ' + session + '\ncomplete issued material 中文\noriginal final line'))
const results = []
for (const request of requests) {
  results.push(await invoke(request))
}

for (let index = 0; index < requests.length; index++) {
  assert(!results[index].isError, JSON.stringify(results[index]))
  requests[index].reference = JSON.parse(results[index].content[0].text).reference
}

// A second native controller can read lineage without becoming the child's parent.
const heldDeadline = Date.now() + 10000
while (modelSpyCalls < requests.length) {
  if (Date.now() > heldDeadline) throw Error('fixture model streams did not park')
  await new Promise(resolve => setTimeout(resolve, 5))
}
for (const request of requests) {
  const child = ctx.agents.get(request.reference.payload.session)
  assert(child)
  assert.equal(child.status, 'running')
  assert.equal(child.session.header.parentSession, parent.id)
  if (ctx.subagents.rootOf) assert.equal(ctx.subagents.rootOf(child), parent)
  else assert.equal(ctx.agents.isOwnedBy(child.id, parent), true)
  assert.deepEqual(bundle(child), inherited)
}
const otherHandle = await ctx.agents.create({ sessionId: 'other-parent', meta: { cwd: home }, agentOptions: { provider: 'fixture-blocked', model: 'blocked' } })
const other = otherHandle.agent
const originalChild = ctx.agents.get(requests[1].reference.payload.session)
assert(originalChild)
assert.equal(originalChild.session.header.parentSession, parent.id)
if (ctx.subagents.rootOf) {
  assert.equal(ctx.subagents.rootOf(originalChild), parent)
  assert.equal(ctx.subagents.rootOf(other), other)
} else {
  assert.equal(ctx.agents.isOwnedBy(originalChild.id, parent), true)
  assert.equal(ctx.agents.isOwnedBy(originalChild.id, other), false)
}
const originalEvents = JSON.stringify(originalChild.session.snapshotEvents())
const otherObservation = await other.ctx.get('sessionQuery').observeSession(originalChild.id, { projectionMode: 'none' })
assert.equal(otherObservation.header.id, originalChild.id)
assert.equal(otherObservation.header.parentSession, parent.id)
const originalInputId = inputCuts.get(originalChild.id).events.at(-1).data.inserted[0].id
const observedInput = otherObservation.events.find(event => event.type === 'user/message' && event.data.id === originalInputId)
assert(observedInput, 'a native observer must see the original task MessageID')
assertOriginalTask(observedInput.data, requests[1].request.prompt)
otherObservation[Symbol.dispose]()
await assert.rejects(ctx.subagents.sendMessage(other, originalChild.id, [{ type: 'text', text: 'foreign input must not be accepted' }], { signal: new AbortController().signal }), error => error.code === 'UNAUTHORIZED')
assert.equal(JSON.stringify(originalChild.session.snapshotEvents()), originalEvents)
assert.equal(modelSpyCalls, requests.length)
assert.equal(networkCalls, 0)
assert.equal(shellCalls, 0)
await otherHandle.dispose()
heldModels.resolve()

const observations = []
for (let index = 0; index < requests.length; index++) {
  const request = requests[index], result = results[index]
  assert(!result.isError, JSON.stringify(result))
  const returned = JSON.parse(result.content[0].text)
  assert.equal(returned.kind, 'started')
  const child = children.get(request.reference.payload.session)
  assert(child)
  await settled(child)
  const cut = inputCuts.get(child.id)
  assert(cut)
  assert.deepEqual(cut.bundle, inherited)
  assert.deepEqual(cut.tools, ['worker'])
  const firstInput = cut.events.at(-1)
  assert.equal(firstInput.type, 'agent/inbox/spliced')
  assert.equal(firstInput.data.inserted.length, 1)
  assertOriginalTask(firstInput.data.inserted[0], request.request.prompt)
  assert(!cut.events.slice(0, -1).some(event => ['turn/start', 'request/header', 'user/message'].includes(event.type)))
  assert(cut.events.some(event => event.type === 'approval/policy' && event.data.source === 'delegation' && event.data.policy === 'never'))
  assert.equal(cut.events.findLast(event => event.type === 'approval/policy').data.policy, inherited.approval)
  const native = readFileSync(request.reference.payload.transcript, 'utf8').trim().split('\n').map(JSON.parse)
  assert.equal(native[0].header.id, child.id)
  assert.equal(native[0].header.parentSession, parent.id)
  const nativeInput = native.find(record => record.event?.type === 'user/message' && record.event.data.id === firstInput.data.inserted[0].id)
  assert(nativeInput, 'the original source listener must publish the accepted native MessageID')
  assertOriginalTask(nativeInput.event.data, request.request.prompt)
  assert(native.some(record => record.event?.type === 'turn/end'), 'source collection must publish terminal native events')
  assert(!native.some(record => record.event?.type.startsWith('approval/') && record.event.type !== 'approval/policy'))
  assert(!native.some(record => record.event?.type === 'permission/preset' && record.event.data.preset === 'custom'))
  assert(!native.some(record => record.event?.type === 'user/message' && record.event.data.source?.kind === 'user-approval'))
  assert.equal(readFileSync(request.reference.payload.usageTranscript, 'utf8').includes('"sessionId":"' + child.id + '"'), true)
  observations.push({ child: child.id, acceptedMessageId: firstInput.data.inserted[0].id, cut, native })
}
assert.notEqual(observations[0].acceptedMessageId, observations[1].acceptedMessageId)
const duplicate = await invoke(requests[0])
assert(!duplicate.isError, JSON.stringify(duplicate))
assert.equal(JSON.parse(duplicate.content[0].text).kind, 'ended')
assert.equal(modelSpyCalls, 2, 'duplicate must observe the original native input')
const stopped = await invoke({...requests[0], operation: 'stop'})
assert(!stopped.isError, JSON.stringify(stopped))
assert.equal(JSON.parse(stopped.content[0].text).kind, 'ended')
assert.equal(ctx.agents.get(requests[0].reference.payload.session), undefined)
const originalSource = readFileSync(requests[0].reference.payload.transcript, 'utf8')
const successor = requestFor('child-c', 'successor', 'next issued SDK worker input')
const next = await invoke(successor)
assert(!next.isError, JSON.stringify(next))
const nextFact = JSON.parse(next.content[0].text)
assert.equal(nextFact.kind, 'started')
successor.reference = nextFact.reference
await settled(children.get(successor.reference.payload.session))
const successorCut = inputCuts.get(successor.reference.payload.session)
assert(successorCut)
assert.deepEqual(successorCut.bundle, inherited)
assert.deepEqual(successorCut.tools, ['worker'])
const successorNative = readFileSync(successor.reference.payload.transcript, 'utf8').trim().split('\n').map(JSON.parse)
const successorInputId = successorCut.events.at(-1).data.inserted[0].id
const successorInput = successorNative.find(record => record.event?.type === 'user/message' && record.event.data.id === successorInputId)
assert(successorInput)
assertOriginalTask(successorInput.event.data, successor.request.prompt)
assert.notEqual(successorInput.event.data.id, observations[0].acceptedMessageId)
assert.equal(readFileSync(requests[0].reference.payload.transcript, 'utf8'), originalSource)
assert.deepEqual(visibleTools(parent).map(tool => tool.name).sort(), ['drive', 'outside', 'worker'])
assert.equal(networkCalls, 0)
assert.equal(shellCalls, 0)
assert.equal(modelSpyCalls, 3)
heldModels = Promise.withResolvers()
const active = ['child-d', 'child-e'].map(id => requestFor(id, id, 'complete active material ' + id + '\nlast line 中文'))
for (const request of active) {
  const result = await invoke(request)
  assert(!result.isError, JSON.stringify(result))
  request.reference = JSON.parse(result.content[0].text).reference
}
const activeDeadline = Date.now() + 10000
while (modelSpyCalls < 5) {
  if (Date.now() > activeDeadline) throw Error('active model streams did not park')
  await new Promise(resolve => setTimeout(resolve, 5))
}
const [selected, sibling] = active.map(request => ctx.agents.get(request.locator))
assert.equal(selected.status, 'running')
assert.equal(sibling.status, 'running')
const recoveredControl = nativeChildren({agent: parent}, ctx)
const siblingSource = readFileSync(active[1].reference.payload.transcript, 'utf8')
const recoveredRunning = await recoveredControl({...active[1], operation: 'observe'}, new AbortController().signal)
assert.equal(recoveredRunning.kind, 'unobservable', 'a new controller must not invent the original activation disposer')
const recoveredStop = await recoveredControl({...active[1], operation: 'stop'}, new AbortController().signal)
assert.equal(recoveredStop.kind, 'unobservable')
assert.equal(ctx.agents.get(sibling.id), sibling)
assert.equal(sibling.status, 'running')
assert.equal(readFileSync(active[1].reference.payload.transcript, 'utf8'), siblingSource)
const unrelatedHandle = await ctx.agents.create({sessionId: 'unrelated-root', meta: {cwd: home}, agentOptions: {provider: 'fixture-blocked', model: 'blocked'}})
const unrelated = unrelatedHandle.agent, unrelatedEvents = JSON.stringify(unrelated.session.snapshotEvents())
const callWorker = async callId => {
  const signal = new AbortController().signal
  const step = await captureDshStep(sibling, signal)
  const calls = [{type: 'tool-call', id: callId, name: 'worker', arguments: JSON.stringify({operation: 'workspace', arguments: {action: 'context'}})}]
  const {results} = await ctx.tools.execute({calls, agent: sibling, signal, ...step}).finally(() => step.toolSet?.dispose())
  assert.equal(results.length, 1)
  assert.equal(results[0].callId, callId)
  return results[0].result
}
const readContext = async callId => {
  const result = await callWorker(callId)
  assert(!result.isError, JSON.stringify(result))
  const reply = result.value
  assert(!reply.isError, JSON.stringify(reply))
  const value = JSON.parse(reply.content[0].text)
  assert.equal(value.prompt, active[1].request.prompt)
  return value
}
const originalWorker = ctx.tools.get('worker', sibling)
const removeShadow = sibling.ctx.tools.register({...originalWorker, execute() { assert.fail('replacement worker dispatched') }})
assert.notEqual(ctx.tools.get('worker', sibling), originalWorker)
const denied = await callWorker('shadowed-worker')
assert.equal(denied.isError, true)
assert.match(denied.error.message, /outside the original parent permission/)
removeShadow()
const originalReply = await readContext('original-call')
process.kill(originalReply.peerPid)
const alive = pid => { try { process.kill(pid, 0); return true } catch { return false } }
const reconnectDeadline = Date.now() + 10000
while (alive(originalReply.peerPid)) {
  if (Date.now() > reconnectDeadline) throw Error('original control peer did not exit')
  await new Promise(resolve => setTimeout(resolve, 5))
}
let connectionObservation
try { connectionObservation = await invoke({...active[1], operation: 'observe'}) }
catch (error) { assert(error.code === 'EPIPE' || String(error).includes('control service closed'), String(error)) }
if (!connectionObservation || connectionObservation.isError) {
  if (connectionObservation) assert.match(JSON.stringify(connectionObservation), /control service closed|write EPIPE/)
  connectionObservation = await invoke({...active[1], operation: 'observe'})
}
assert(!connectionObservation.isError, JSON.stringify(connectionObservation))
assert.equal(JSON.parse(connectionObservation.content[0].text).kind, 'running')
const reconnected = await readContext('reconnected-call')
assert.notEqual(reconnected.peerPid, originalReply.peerPid)
assert.equal(ctx.agents.get(sibling.id), sibling)
assert.equal(modelSpyCalls, 5, 'control reconnection cannot open another native activation')
const siblingBefore = JSON.stringify(sibling.session.snapshotEvents())
const wrongEpoch = {...active[0].reference, payload: {...active[0].reference.payload, runId: active[1].reference.payload.runId}}
const refusedStop = await invoke({...active[0], operation: 'stop', reference: wrongEpoch})
assert(refusedStop.isError, JSON.stringify(refusedStop))
assert.match(JSON.stringify(refusedStop), /DSH original activation evidence differs/)
assert.equal(ctx.agents.get(selected.id), selected)
assert.equal(ctx.agents.get(sibling.id), sibling)
const stopSelected = await invoke({...active[0], operation: 'stop'})
assert(!stopSelected.isError, JSON.stringify(stopSelected))
assert.equal(JSON.parse(stopSelected.content[0].text).kind, 'ended')
assert.equal(ctx.agents.get(selected.id), undefined)
assert.equal(ctx.agents.get(sibling.id), sibling)
assert.equal(sibling.status, 'running')
assert.equal(JSON.stringify(sibling.session.snapshotEvents()), siblingBefore)
assert.equal(ctx.agents.get(unrelated.id), unrelated)
assert.equal(JSON.stringify(unrelated.session.snapshotEvents()), unrelatedEvents)
const stopRepeated = await invoke({...active[0], operation: 'stop'})
assert(!stopRepeated.isError, JSON.stringify(stopRepeated))
assert.equal(JSON.parse(stopRepeated.content[0].text).reference.payload.runId, active[0].reference.payload.runId)
const sent = await invoke({...active[1], operation: 'send', messageId: 'original-business-message', message: 'original follow-up 中文'})
assert(!sent.isError, JSON.stringify(sent))
const delivery = JSON.parse(sent.content[0].text)
assert.equal(delivery.kind, 'message-accepted')
assert.equal(delivery.messageId, 'original-business-message')
assert.notEqual(delivery.deliveryId, delivery.messageId)
const accepted = sibling.session.snapshotEvents().findLast(event => event.type === 'agent/inbox/spliced' && event.data.inserted.some(message => message.id === delivery.deliveryId))
assert(accepted)
assert.deepEqual(accepted.data.inserted[0].source, {kind: 'formal-gates', messageId: delivery.messageId})
assert.equal(accepted.data.inserted[0].content[0].text, 'original follow-up 中文')
assert.equal(modelSpyCalls, 5)
const stopSibling = await invoke({...active[1], operation: 'stop'})
assert(!stopSibling.isError, JSON.stringify(stopSibling))
assert.equal(JSON.parse(stopSibling.content[0].text).kind, 'ended')
assert.equal((await recoveredControl({...active[1], operation: 'observe'}, new AbortController().signal)).kind, 'ended')
for (const request of active) {
  const writer = await ctx.sessionPersistence.open(request.locator, 'write')
  assert.equal(writer.header.parentSession, parent.id)
  await writer.close()
}
await unrelatedHandle.dispose()
const pending = requestFor('child-f', 'pending-stop', 'original pending input')
const pendingHold = {entered: Promise.withResolvers(), release: Promise.withResolvers()}
creationHolds.set(pending.locator, pendingHold)
const pendingStart = invoke(pending)
await pendingHold.entered.promise
assert.equal(inputCuts.has(pending.locator), false)
let pendingStopped = false
const pendingStop = invoke({...pending, operation: 'stop'}).then(value => { pendingStopped = true; return value })
await new Promise(resolve => setTimeout(resolve, 20))
assert.equal(pendingStopped, false, 'stop must wait for the original activation receipt')
pendingHold.release.resolve()
const pendingStarted = await pendingStart
assert.equal(pendingStarted.isError, true)
assert.match(JSON.stringify(pendingStarted), /newer drive call from the same session/)
const pendingTerminal = await pendingStop
assert(!pendingTerminal.isError, JSON.stringify(pendingTerminal))
assert.equal(JSON.parse(pendingTerminal.content[0].text).kind, 'ended')
assert.equal(ctx.agents.get(pending.locator), undefined)
assert.equal(terminals.get(pending.locator).runId, JSON.parse(pendingTerminal.content[0].text).reference.payload.runId)
assertOriginalTask(inputCuts.get(pending.locator).events.at(-1).data.inserted[0], pending.request.prompt)
const pendingWriter = await ctx.sessionPersistence.open(pending.locator, 'write')
await pendingWriter.close()
const approvals = []
if (mode === 'named') {
  const {setApprovalPolicy} = await load('dsh-user-approval')
  const approvalHandle = await ctx.agents.create({sessionId: 'approval-parent', meta: {cwd: home}, agentOptions: parent.model.current()})
  const approvalParent = approvalHandle.agent
  const removeAuto = await ctx.permissionPresets.registerAuto(() => {})
  ctx.permissionPresets.set(approvalParent.session, 'auto')
  let perform
  const approvalOwner = ctx.plugin(scope => { perform = nativeChildren({agent: approvalParent}, scope) })
  await approvalOwner.await()
  const signal = new AbortController().signal
  const step = await captureDshStep(approvalParent, signal)
  try {
    const cases = [
      ['auto-never', 'never', 'never'],
      ['auto-ask', 'ask', 'ask'],
      ['auto-tightened', 'ask', 'never'],
      ['auto-relaxed', 'never', 'ask'],
    ]
    for (const [id, initialPolicy, policy] of cases) {
      setApprovalPolicy(approvalParent.session, initialPolicy)
      assert.equal(ctx.permissionPresets.current(approvalParent.session), 'auto')
      const operation = {...requestFor(id, id, 'Original approval request'), parent: approvalParent.id}
      const turn = Promise.withResolvers()
      const removeChange = ctx.on('agent/created', ({agent}) => {
        if (agent.id === id && initialPolicy !== policy) setApprovalPolicy(approvalParent.session, policy)
      }, {prepend: true})
      const removeTurn = ctx.on('session/event', (session, event) => {
        if (session.id === operation.locator && event.type === 'turn/start') turn.resolve()
      })
      const started = await perform(operation, signal, {agent: approvalParent, signal, ...step})
      removeChange()
      assert.equal(started.kind, 'started')
      await turn.promise
      removeTurn()
      const child = ctx.agents.get(operation.locator)
      const startEvents = child.session.snapshotEvents()
      const callId = 'original-' + id
      let requests = 0
      const removeApproval = ctx.on('approval/request', (original, next) => {
        if (original.agent !== child) return next()
        assert.equal(original.callId, callId)
        assert.equal(original.toolName, 'worker')
        assert.equal(original.signal, signal)
        requests++
        return 'allowed-once'
      })
      const outcome = await child.ctx.get('approval').request({agent: child, toolName: 'worker', callId, signal})
      removeApproval()
      const asked = child.session.snapshotEvents().find(event => event.type === 'approval/asked' && event.data.callId === callId)
      const decided = child.session.snapshotEvents().find(event => event.type === 'approval/decided' && event.data.id === asked?.data.id)
      assert.equal(bundle(child).approval, policy)
      assert.equal(ctx.permissionPresets.current(child.session), 'auto')
      assert.equal(outcome, policy === 'never' ? 'rejected' : 'allowed-once')
      assert.equal(requests, policy === 'never' ? 0 : 1)
      assert.equal(decided?.data.outcome, outcome)
      const policies = startEvents.filter(event => event.type === 'approval/policy').map(event => event.data.policy)
      assert.equal(policies.at(-1), policy)
      if (policy === 'never') assert(!policies.includes('ask'))
      assert.equal(bundle(approvalParent).approval, policy)
      assert.equal((await perform({...operation, operation: 'stop', reference: started.reference}, signal)).kind, 'ended')
      approvals.push({id, initialPolicy, policy, outcome, requests, policies})
    }
  } finally {
    step.toolSet?.dispose()
    await approvalOwner.dispose()
    await approvalHandle.dispose()
    await removeAuto()
  }
}
const unloadActive = requestFor('child-g', 'owner-active', 'original owner lifetime input')
const unloadActiveStart = await invoke(unloadActive)
assert(!unloadActiveStart.isError, JSON.stringify(unloadActiveStart))
unloadActive.reference = JSON.parse(unloadActiveStart.content[0].text).reference
const unloadPending = requestFor('child-h', 'owner-pending', 'original owner pending input')
const unloadHold = {entered: Promise.withResolvers(), release: Promise.withResolvers()}
creationHolds.set(unloadPending.locator, unloadHold)
const unloadPendingStart = invoke(unloadPending).catch(error => ({error: String(error)}))
await unloadHold.entered.promise
assert.equal(inputCuts.has(unloadPending.locator), false)
const unload = plugin.dispose()
const abortDeadline = Date.now() + 10000
while (!unloadHold.signal?.aborted) {
  if (Date.now() > abortDeadline) throw Error('owner unload did not cancel its original startup')
  await new Promise(resolve => setTimeout(resolve, 5))
}
unloadHold.release.resolve()
await unload
const unpublished = await unloadPendingStart
assert(unpublished.error || unpublished.isError, JSON.stringify(unpublished))
for (const request of [unloadActive, unloadPending]) {
  assert.equal(ctx.agents.get(request.locator), undefined)
  const writer = await ctx.sessionPersistence.open(request.locator, 'write')
  assert.equal(writer.header.parentSession, parent.id)
  await writer.close()
}
assert(terminals.has(unloadActive.locator))
assert.equal(terminals.has(unloadPending.locator), false, 'unpublished startup rollback must not invent an activation terminal')
const cleanupErrors = ctx.logger.buffer.filter(message => message.type === 'error' && message.args.some(value => String(value).includes('formal-gates native child cleanup failed')))
assert.equal(cleanupErrors.length, 0, JSON.stringify(cleanupErrors))
assert.equal(networkCalls, 0)
assert.equal(shellCalls, 0)
assert.equal(JSON.stringify(parent.session.snapshotEvents().slice(0, JSON.parse(parentBefore).length)), parentBefore)
assert.deepEqual(bundle(parent), inherited)
assert.equal(JSON.stringify({ presetConfig, approval: ctx.approval.config, sandbox: ctx.sandboxPolicy.defaultMode, shell: ctx.shell.sandboxMode }), globalsBefore)
for (const cut of inputCuts.values()) {
  assert.deepEqual(cut.bundle, inherited)
  assert.deepEqual(cut.tools, ['worker'])
}
assert.equal(readFileSync(requests[0].reference.payload.transcript, 'utf8'), originalSource)
writeFileSync(join(home, 'sdk-child-evidence.json'), JSON.stringify({ mode, inherited, approvals, modelSpyCalls, realModelCalls: 0, networkCalls, shellCalls, observations, successor: { cut: successorCut, native: successorNative }, lifecycle: {originalReply, reconnected, stopSelected: JSON.parse(stopSelected.content[0].text), stopSibling: JSON.parse(stopSibling.content[0].text), delivery, recoveredRunning, recoveredStop, pendingTerminal: JSON.parse(pendingTerminal.content[0].text), ownerUnpublished: unpublished} }))
if (process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT) {
  const destination = join(process.env.FORMAL_GATES_DSH_SDK_EVIDENCE_ROOT, mode)
  mkdirSync(destination, {recursive: true})
  copyFileSync(join(home, 'sdk-child-evidence.json'), join(destination, 'sdk-child-evidence.json'))
  for (const request of [...requests, successor, ...active, pending, unloadActive, unloadPending]) {
    const target = join(destination, request.locator)
    mkdirSync(target, {recursive: true})
    for (const name of readdirSync(request.directory)) copyFileSync(join(request.directory, name), join(target, name))
  }
}
await handle.dispose()
console.log(JSON.stringify({ status: 'PASS', mode, children: observations.length, inherited, modelSpyCalls, realModelCalls: 0, networkCalls, shellCalls }))
