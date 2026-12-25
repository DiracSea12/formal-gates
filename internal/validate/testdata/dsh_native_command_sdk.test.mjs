import assert from 'node:assert/strict'
import {mkdirSync, existsSync, readFileSync, writeFileSync} from 'node:fs'
import {join} from 'node:path'
import {pathToFileURL} from 'node:url'
import {nativeControls} from '../dsh_plugin.mjs'
import { captureDshStep, mountDshSDKTools, mountDshSessions } from './dsh_plugin_fixture.mjs'

const [modules, workspace, powershell, node = process.execPath] = process.argv.slice(2)
const packaged = modules.includes('.asar')
process.env.DSH_HOME = join(workspace, 'dsh-home')
mkdirSync(process.env.DSH_HOME, {recursive: true})
const load = name => import(pathToFileURL(join(modules, '@deepseek-ai', name, 'lib', 'index.js')).href)
const [{Context}, {Loader}, {SessionProjectionRegistry}, {AgentRegistry}, {SystemPrompt}, {TOOL_ABORTED, TOOL_ABORTED_BEFORE_DISPATCH},
  {WorkingDirectoryService}, {SandboxPolicyService}, {ApprovalService}, {LocalSubprocessRuntime}, {PwshLocalExecutor},
  shellEnv, shellTool, {LlmRuntime, LlmAdapter}, {createRuntimeResolution, PluginPackages}, {AgentLoop}, {LocalFileSystem}, persistence, {LocalJobRegistry}, {LocalSandboxProvider}] = await Promise.all([
  'cordis', 'cordis-plugin-loader', 'dsh-session-projection', 'dsh-agent', 'dsh-system-prompt', 'dsh-tools',
  'dsh-working-directory', 'dsh-sandbox-policy', 'dsh-user-approval', 'dsh-subprocess-local', 'dsh-pwsh-local',
  'dsh-shell-env', 'dsh-tool-pwsh', 'dsh-llm', 'dsh-app-boot', 'dsh-agent-loop', 'dsh-fs-local', 'dsh-session-persistence-jsonl', 'dsh-jobs-local', 'dsh-sandbox-local',
].map(load))
const ctx = new Context()
const installAnchor = join(modules, '@deepseek-ai', 'dsh', 'package.json')
ctx.baseUrl = pathToFileURL(installAnchor).href
new PluginPackages(ctx, {resolution: await createRuntimeResolution({installAnchor, home: process.env.DSH_HOME})})
new Loader(ctx, {baseUrl: ctx.baseUrl})
if (packaged) assert(ctx.loader.internal, 'packaged runtime must use its installed loader')
await mountDshSessions(ctx, load)
new SessionProjectionRegistry(ctx)
new LlmRuntime(ctx)
ctx.llm.registerAdapter(['fixture'], new class extends LlmAdapter { async *stream() { throw Error('fixture forbids model calls') } }())
await ctx.plugin(AgentRegistry).await()
await ctx.plugin(SystemPrompt, {}).await()
await mountDshSDKTools(ctx, load)
await ctx.plugin(LocalSubprocessRuntime).await()
new LocalFileSystem(ctx, {cwd:workspace, diffBasisMaxBytes:1024*1024})
await ctx.plugin(WorkingDirectoryService, {defaultDirectory: workspace}).await()
await ctx.plugin(SandboxPolicyService, {mode: 'danger-full-access', workspaceRoot: workspace}).await()
await ctx.plugin(LocalSandboxProvider, {}).await()
await ctx.plugin(ApprovalService, {policy: 'never'}).await()
await ctx.plugin(PwshLocalExecutor, {cwd: workspace, pwshPath: powershell, timeoutMs:1200}).await()
await ctx.plugin(LocalJobRegistry, {}).await()
const detachJobs = ctx.jobs.attachController('original-sdk-test')
shellEnv.apply(ctx)
shellTool.apply(ctx, {})
await persistence.apply(ctx, {root:join(workspace, 'sessions'), compression:'zstd', listConcurrency:1})
await ctx.plugin(AgentLoop, {maxParallelToolCalls: 1}).await()
const agentHandle = await ctx.agents.create({sessionId:'original-controller', meta:{cwd:workspace}, agentOptions:{provider:'fixture', model:'no-model'}})
const agent = agentHandle.agent
agent.session.append('turn/start', {turn:0})
assert.equal(agent.ctx.get('sandboxPolicy').resolve({session:agent.session}).mode, 'danger-full-access')
assert(!agent.session.snapshotEvents().some(event => event.type === 'sandbox/mode'))
const transcript = ctx.sessionPersistence.locate(agent.session.header).path
assert.match(transcript, /\.zstd$/)
const rootSignal = new AbortController().signal
const admission = await captureDshStep(agent, rootSignal)
const rootCall = 'original-root-call'
agent.session.append('tool/call', {turn:0, step:0, callId:rootCall, name:'drive', arguments:'{}'})
await agent.ctx.get('loader').import('@deepseek-ai/dsh-tools/pipeline')
const token = Symbol('original-parent-token')
const controls = await nativeControls({agent, ...admission, token, callId:rootCall, rootCallId:rootCall})
assert.equal(controls.commandTurn, '0')
assert.equal(controls.editChecks, true)
const observed = []
ctx.on('tools/result', (exec, result) => { if (exec.name === 'pwsh') observed.push({exec, result}) })
const requests = []
const execute = async (name, command, abort = new AbortController(), prepared = () => {}) => {
  const request = {root:workspace, session:agent.id, turn:'0', callId:`${rootCall}:${name}`, marker:`marker-${name}`, workspace,
    command, resultPath:join(workspace, `${name}.json`)}
  requests.push(request)
  await controls(request, abort.signal, prepared, true)
  return JSON.parse(readFileSync(request.resultPath, 'utf8'))
}
try {
  const result = await execute('completed', "[Console]::Out.Write('original stdout'); [Console]::Error.Write('original stderr'); exit 7")
  assert.match(result.result.stdout.text, /original stdout/)
  assert.match(result.result.stderr.text, /original stderr/)
  assert.equal(result.result.exitCode, 7)
  assert.equal(result.result.cwd, workspace)
  assert.equal(result.callId, requests[0].callId)
  assert.equal(observed.at(-1).exec.callId, result.callId)
  assert.equal(observed.at(-1).exec.rootCallId, rootCall)
  assert.equal(observed.at(-1).exec.agent, agent)
  const original = observed.at(-1).exec
  if (admission.toolStep) {
    assert.equal(original.toolStep, admission.toolStep)
    assert.equal(original.parent.token, token)
    assert(admission.toolStep.declares(original.definition))
  } else {
    assert.equal(original.parent, token)
    assert.equal(original.toolSet, admission.toolSet)
  }
  await assert.rejects(controls({...requests[0], turn:'other-turn'}, rootSignal, () => {}, true), /Invalid original native command/)
  assert.equal(observed.length, 1)
  const remove = ctx.on('tools/pre-execute', (exec, next) => exec.callId.endsWith(':rejected') ? {kind:'ask', reason:'Original permission policy'} : next())
  const rejected = await execute('rejected', "[Console]::Out.Write('must not run')")
  assert.equal(rejected.result.dispatched, false)
  assert.deepEqual(rejected.result.error, observed.at(-1).result.error)
  assert.equal(agent.session.snapshotEvents().findLast(event => event.type === 'approval/decided')?.data.outcome, 'rejected')
  remove()
  const early = new AbortController()
  early.abort()
  const cancelled = await execute('cancelled-before', "[Console]::Out.Write('must not run')", early)
  assert.equal(cancelled.result.dispatched, false)
  assert.deepEqual(cancelled.result.error, observed.at(-1).result.error)
  assert.match(cancelled.result.error.message, /abort.*before dispatch/i)
  if (cancelled.result.error.info) assert.equal(cancelled.result.error.info.code, TOOL_ABORTED_BEFORE_DISPATCH)
  const active = new AbortController()
  const pending = execute('cancelled-running', "Set-Content -LiteralPath 'original-process-entered' -Value 'yes'; Start-Sleep -Seconds 30", active)
  for (const deadline=Date.now()+5000; !existsSync(join(workspace, 'original-process-entered')); await new Promise(resolve=>setTimeout(resolve,20))) {
    assert(Date.now()<deadline,'the original native process did not start')
  }
  active.abort()
  const stopped = await pending
  assert.equal(stopped.result.dispatched, true)
  assert.deepEqual(stopped.result.error, observed.at(-1).result.error)
  assert.match(stopped.result.error.message, /abort/i)
  if (stopped.result.error.info) assert.equal(stopped.result.error.info.code, TOOL_ABORTED)
  assert.equal(observed.at(-1).exec.callId, stopped.callId)
  const promoted = await execute('promoted', "[Console]::Out.Write('early output'); Start-Sleep -Milliseconds 1800; [Console]::Error.Write('late error'); exit 9")
  assert.equal(promoted.result.kind, 'promoted')
  assert.equal(promoted.result.status, 'completed')
  assert.equal(promoted.result.exitCode, 9)
  assert.deepEqual(promoted.result.output.chunks.map(({channel, text}) => [channel, text]), [['stdout','early output'], ['stderr','late error']])
  const promotedCancel = new AbortController()
  const continuing = execute('cancelled-promoted', "[Console]::Out.Write('stopping original'); Start-Sleep -Seconds 30", promotedCancel)
  for (const deadline=Date.now()+5000; observed.at(-1)?.result.value?.kind !== 'promoted' || !observed.at(-1).exec.callId.endsWith(':cancelled-promoted'); await new Promise(resolve=>setTimeout(resolve,20))) {
    assert(Date.now()<deadline,'the original native process was not promoted')
  }
  assert(!existsSync(requests.at(-1).resultPath))
  promotedCancel.abort()
  const jobStopped = await continuing
  assert.equal(jobStopped.result.status, 'killed')
  assert(jobStopped.result.output.chunks.some(({channel,text}) => channel === 'stdout' && text === 'stopping original'))
  const script = join(workspace, 'original-check.cjs')
  writeFileSync(script, `const fs = require('node:fs');
    fs.writeSync(2, Buffer.from([0,255,128,10]));
    if (process.argv.includes('--linger')) { fs.writeFileSync('check-is-running','yes'); setInterval(() => {},1000) }
    else { fs.writeSync(1, JSON.stringify({argv:process.argv.slice(2), cwd:process.cwd(), value:process.env.FORMAL_GATES_WORKSPACE,
      stdin:fs.readFileSync(0,'utf8'), scrubbed:process.env.OPENAI_API_KEY === undefined})); process.exit(7) }`)
  process.env.OPENAI_API_KEY = 'a synthetic credential to prove the actual native scrub'
  const runCheck = (name, args, signal = rootSignal) => {
    const directory = join(workspace, name)
    mkdirSync(directory)
    const request = {root:workspace, session:agent.id, turn:'0', callId:`${rootCall}:${name}`, marker:`marker-${name}`, workspace, command:'', resultPath:join(directory,'exit.json'),
      editCheck:{edit:1, check:1, argv:[node,script,...args], stdin:'原始输入\r\n', environment:{FORMAL_GATES_WORKSPACE:workspace}, source_digest:'source digest', request_digest:'a'.repeat(64)}}
    return controls(request, signal, () => {}, true).then(() => ({directory, request, exit:JSON.parse(readFileSync(request.resultPath,'utf8')).result}))
  }
  const exactArgs = ['', 'a b', '中文', '*', '$name', 'x|y']
  const typed = await runCheck('typed',exactArgs)
  assert.deepEqual(JSON.parse(readFileSync(join(typed.directory,'stdout.log'),'utf8')),
    {argv:exactArgs, cwd:workspace, value:workspace, stdin:'原始输入\r\n', scrubbed:true})
  assert.equal(readFileSync(join(typed.directory,'stderr.log')).toString('hex'), '00ff800a')
  assert.equal(typed.exit.exit_code, 7)
  assert.equal(typed.exit.request_digest, typed.request.editCheck.request_digest)
  assert.equal(typed.exit.source_digest, typed.request.editCheck.source_digest)
  assert.match(typed.exit.environment_digest, /^[0-9a-f]{64}$/)
  assert.equal(JSON.parse(readFileSync(join(typed.directory,'process.json'),'utf8')).exit.exitCode, 7)
  const rejectCheck = ctx.on('tools/pre-execute', (exec, next) => exec.callId.endsWith(':typed-denied') ? {kind:'ask', reason:'Original permission policy'} : next())
  const typedDenied = await runCheck('typed-denied',[])
  assert.equal(typedDenied.exit.dispatched, false)
  assert.equal(typedDenied.exit.exit_code, 127)
  assert(!existsSync(join(typedDenied.directory,'process.json')))
  assert.equal(agent.session.snapshotEvents().findLast(event => event.type === 'approval/decided')?.data.outcome, 'rejected')
  rejectCheck()
  const cancelCheck = new AbortController()
  const checking = runCheck('typed-cancelled',['--linger'],cancelCheck.signal)
  for (const deadline=Date.now()+5000; !existsSync(join(workspace,'check-is-running')); await new Promise(resolve=>setTimeout(resolve,20))) {
    assert(Date.now()<deadline,'the approved native check did not start')
  }
  cancelCheck.abort()
  const typedStopped = await checking
  assert.equal(typedStopped.exit.exit_code, 130)
  assert.equal(typedStopped.exit.error, 'CANCELLED')
  assert.equal(readFileSync(join(typedStopped.directory,'stderr.log')).toString('hex'), '00ff800a')
  assert.equal(JSON.parse(readFileSync(join(typedStopped.directory,'process.json'),'utf8')).exit.exitCode, 1)
  const shell = ctx.tools.get('pwsh', agent)
  const replace = agent.ctx.tools.register({...shell, execute() { assert.fail('replacement shell dispatched') }})
  assert.notEqual(ctx.tools.get('pwsh', agent), shell)
  const replacement = await execute('replacement', 'exit 0')
  assert.equal(replacement.result.error.info.code, 'UNKNOWN_TOOL')
  replace()
  const unhide = agent.ctx.tools.restrict({deny: ['pwsh']})
  const hidden = await captureDshStep(agent, rootSignal)
  unhide()
  assert.equal(ctx.tools.get('pwsh', agent), shell)
  const unavailable = await nativeControls({agent, ...hidden, token, callId:rootCall, rootCallId:rootCall})
  assert.equal(unavailable.commandTurn, undefined)
  hidden.toolSet?.dispose()
  if (admission.toolStep) {
    const {PtcToolRegistry} = await ctx.loader.import('@deepseek-ai/dsh-tool-registry-ptc')
    const ptc = new PtcToolRegistry(agent.ctx, {name: 'run_code'})
    agent.ctx.tools.setRoot(ptc)
    const program = await captureDshStep(agent, rootSignal)
    assert.deepEqual(program.toolStep.declarations.map(tool => tool.name), ['run_code'])
    assert(ptc.bindings(agent, program.toolStep).includes(shell))
    const programControl = await nativeControls({agent, ...program, token, callId:rootCall, rootCallId:rootCall})
    assert.equal(programControl.commandTurn, undefined)
  }
  console.log('original DSH preserved exit, streams, scope, rejection, cancellation and promoted job results')
} finally {
  admission.toolSet?.dispose()
  detachJobs()
  await agentHandle.dispose()
}
