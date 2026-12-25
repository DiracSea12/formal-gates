import { spawn } from 'node:child_process'
import { delimiter, dirname, isAbsolute, join } from 'node:path'
import { tmpdir } from 'node:os'
import { createInterface } from 'node:readline'
import { appendFileSync, createWriteStream, existsSync, statSync, truncateSync, writeFileSync, renameSync, readFileSync, rmSync } from 'node:fs'
import { createHash, randomUUID } from 'node:crypto'
import { AsyncLocalStorage } from 'node:async_hooks'
import { pipeline as streamPipeline } from 'node:stream/promises'

export const name = 'formal-gates-dsh'

const DEFAULT_TIMEOUT_MS = 30000
const nativeControlMethod = 'formal-gates/nativeControl'
const nativeCommandMethod = 'formal-gates/nativeCommand'
const nativeChildMethod = 'formal-gates/nativeChild'
const nativeWakeMethod = 'formal-gates/wakeParent'
const relatedRequestKey = 'formal-gates/related-request-id'
const nativeChildStartKey = 'formal-gates/native-child-start'
const confirmationDisplay = 'formal-gates/confirmation-display'
const confirmationMetadata = 'formal-gates/confirmation'
const continuationSource = 'formal-gates-continuation'
const issuedNativeCommand = new AsyncLocalStorage()
const editCheckTool = 'formal_gates_edit_check'

function headerOf(agent) {
  return agent && agent.session && agent.session.header ? agent.session.header : undefined
}

function writeNativeEvidence(path, value) {
  const temporary = path + '.' + randomUUID() + '.tmp'
  writeFileSync(temporary, value, {mode: 0o600})
  renameSync(temporary, path)
}

function checkEnvironment(scrubbedParentEnv, overrides) {
  const ambient = Object.entries(scrubbedParentEnv())
  const explicit = Object.entries(overrides)
  const keys = new Set(explicit.map(([key]) => process.platform === 'win32' ? key.toUpperCase() : key))
  const entries = ambient.filter(([key]) => !keys.has(process.platform === 'win32' ? key.toUpperCase() : key)).concat(explicit)
  entries.sort(([left], [right]) => Buffer.compare(Buffer.from(left), Buffer.from(right)))
  return {env: Object.fromEntries(entries), digest: createHash('sha256').update(JSON.stringify(Object.fromEntries(entries))).digest('hex')}
}

async function nativeCheckStream(input, path) {
  const hash = createHash('sha256')
  let size = 0
  const temporary = path + '.' + randomUUID() + '.tmp'
  await streamPipeline(input, async function* (source) {
    for await (const bytes of source) {
      size += bytes.length
      hash.update(bytes)
      yield bytes
    }
  }, createWriteStream(temporary, {mode: 0o600, flags: 'wx', flush: true}))
  renameSync(temporary, path)
  return {sha256: hash.digest('hex'), size}
}

async function runNativeEditCheck(args, exec, directory, scrubbedParentEnv, markSpawned) {
  const scope = exec.agent.ctx
  const policy = scope.get('sandboxPolicy').resolve({session: exec.agent.session})
  const argv = policy.mode === 'danger-full-access' ? args.argv : (await scope.get('sandbox').confine(args.argv, policy, exec.signal)).argv
  const environment = checkEnvironment(scrubbedParentEnv, args.environment)
  const process = scope.get('subprocess').spawn({argv, cwd: args.cwd, env: environment.env, graceMs: 3000, signal: exec.signal,
    stdio: {stdin: {data: args.stdin}, stdout: 'pipe', stderr: 'pipe'}})
  markSpawned()
  const [outcome, stdout, stderr] = await Promise.allSettled([process.done,
    nativeCheckStream(process.stdout, join(directory, 'stdout.log')), nativeCheckStream(process.stderr, join(directory, 'stderr.log'))])
  if (!await process.waitForExit() || stdout.status !== 'fulfilled' || stderr.status !== 'fulfilled') {
    throw new Error('Original native check did not retain its process range and both streams')
  }
  const physical = {environment_digest: environment.digest, streams: {'stdout.log': stdout.value, 'stderr.log': stderr.value},
    ...(outcome.status === 'fulfilled' ? {exit: outcome.value} : {error: String(outcome.reason?.message ?? outcome.reason)})}
  const body = JSON.stringify(physical)
  writeNativeEvidence(join(directory, 'process.json'), body)
  return {...physical, digest: createHash('sha256').update(body).digest('hex')}
}

function completeNativeEditCheck(params, result, physical, spawned, signal, scrubbedParentEnv) {
  if (!physical && spawned) throw new Error('HOST_COMMAND_UNRESOLVED: the original native edit check has no physical result')
  const check = params.editCheck
  const directory = dirname(params.resultPath)
  let streams
  if (!physical) {
    const empty = {sha256: createHash('sha256').digest('hex'), size: 0}
    streams = {'stdout.log': empty, 'stderr.log': empty}
    for (const stream of Object.keys(streams)) writeNativeEvidence(join(directory, stream), '')
  }
  const cancelled = result.isError && (signal.aborted || ['ABORTED', 'ABORTED_BEFORE_DISPATCH'].includes(result.error?.info?.code))
  const exitCode = cancelled ? 130 : result.isError ? 127 : physical?.exit?.exitCode ?? 127
  const error = cancelled ? 'CANCELLED' : result.error?.message ?? physical?.error ?? physical?.exit?.signal ?? (exitCode === 0 ? '' : `exit status ${exitCode}`)
  return {exit_code: exitCode, error, streams, request_digest: check.request_digest, source_digest: check.source_digest,
    environment_digest: physical?.environment_digest ?? checkEnvironment(scrubbedParentEnv, check.environment).digest,
    ...(physical ? {native_process_digest: physical.digest} : {}), dispatched: spawned}
}

function originalCommandTurn({agent, callId}) {
  const session = agent.session
  if (!Number.isSafeInteger(session.seq) || typeof session.snapshotEvents !== 'function') return
  for (let end = session.seq; end > session.inheritedEventCount;) {
    const start = Math.max(session.inheritedEventCount, end - 64)
    for (const {type, data} of session.snapshotEvents(start, end).toReversed()) {
      if (type === 'turn/start' || type === 'turn/end') return
      if (type === 'tool/call' && data.callId === callId && Number.isSafeInteger(data.turn)) return String(data.turn)
    }
    end = start
  }
}

async function finishNativeCommandJob(value, exec, callId, from, signal) {
  const {agent, rootCallId} = exec
  const session = agent.session
  const originalJob = ({data}) => data.jobId === value.jobId && data.owner === agent.id &&
    data.toolCall?.callId === callId && data.toolCall?.rootCallId === rootCallId
  const jobs = agent.ctx.get('jobs')
  if (!jobs || !session.snapshotEvents(from, session.seq).some(event => event.type === 'job/registered' && originalJob(event))) {
    throw new Error('HOST_COMMAND_UNRESOLVED: the native job could not be tied to the original command')
  }
  let view = jobs.get(value.jobId, agent.id)
  while (view.status === 'running' || view.status === 'stopping') {
    if (signal.aborted) {
      if (view.status === 'running') jobs.kill(value.jobId, agent.id, 'Original workflow command cancelled')
      view = await jobs.wait(value.jobId, DEFAULT_TIMEOUT_MS, agent.id)
    } else {
      try {
        view = await jobs.wait(value.jobId, DEFAULT_TIMEOUT_MS, agent.id, signal)
      } catch (error) {
        if (!signal.aborted) throw error
        view = jobs.get(value.jobId, agent.id)
      }
    }
  }
  const settled = session.snapshotEvents(from, session.seq).findLast(event => event.type === 'job/settled' && originalJob(event))?.data
  if (!settled?.producerReported) throw new Error('HOST_COMMAND_UNRESOLVED: the native job did not report its result')
  const output = jobs.readAt(value.jobId, 0, agent.id)
  // Shell job outcomes expose either an exitCode or the canonical exit detail.
  const exitDetail = settled.status === 'completed' && /^exit code: (-?\d+)(?:;|$)/.exec(settled.detail ?? '')
  const exitCode = view.exitCode ?? (exitDetail ? Number(exitDetail[1]) : undefined)
  return {kind: value.kind, cwd: value.cwd, jobId: value.jobId, status: settled.status, exitCode, detail: settled.detail, output}
}

// workspaceAuthority records the parent's current sandbox mode and workspace
// root with the shell a call lent under them. A changed mode records no shell
// until the next call lends one.
function workspaceAuthority(entry, policy, sandbox) {
  const authority = entry.commandPolicy
  const record = JSON.stringify({session: entry.agent.session.id, transcript: authority.transcript, mode: policy?.mode,
    workspaceRoot: policy?.workspaceRoot, sandbox, pid: process.pid, owner: authority.owner})
  if (authority.record === record && existsSync(authority.path)) return
  writeNativeEvidence(authority.path, record)
  authority.record = record
  authority.mode = policy?.mode
}

// lentSandbox is the shell the parent lends formal-gates for the processes it
// runs under a confined mode: the sandbox's own launch prefix without a
// session's private grants, ending with its argv separator, and named by
// absolute path because it starts outside this process. Under Electron that
// program is the application itself, which runs as Node only with
// ELECTRON_RUN_AS_NODE.
async function lentSandbox(scope, policy, signal) {
  if (policy.mode === 'danger-full-access') return
  const sandbox = scope.get('sandbox')
  const [program, ...args] = (await sandbox?.confine?.([], {...policy, sessionId: undefined}, signal))?.argv ?? []
  if (!program) throw new Error('HOST_PERMISSION_UNAVAILABLE: the DSH parent cannot supply its sandbox launcher')
  return {argv: [absoluteProgram(program), ...args], ...(process.versions.electron ? {environment: {ELECTRON_RUN_AS_NODE: '1'}} : {})}
}

function absoluteProgram(program) {
  if (isAbsolute(program)) return program
  const found = (process.env.PATH ?? '').split(delimiter).map(directory => join(directory, program)).find(path => isAbsolute(path) && existsSync(path))
  return found ?? program
}

function closeWorkspaceAuthority(entry) {
  const authority = entry.commandPolicy
  if (authority && existsSync(authority.path) && JSON.parse(readFileSync(authority.path, 'utf8')).owner === authority.owner) {
    rmSync(authority.path, {force: true})
  }
}

// A model step admits exact definitions. A removed or replaced registration
// cannot be used by a later dispatch from that step.
function stepTool(tools, name, agent, step) {
  if (!tools.getAll) return tools.executable(name, agent, step)
  if (!step || step.agent !== agent) return undefined
  const definition = tools.get(name, agent)
  return definition && step.declares(definition) ? definition : undefined
}

function nativeToolAuthority({agent, signal, toolSet, toolStep}) {
  const step = toolStep ?? toolSet
  if (!agent || headerOf(agent)?.parentSession || !signal || signal.aborted || !step) return undefined
  const tools = agent.ctx.get('tools')
  const worker = tools?.get('worker')
  if (!worker || stepTool(tools, 'worker', agent, step) !== worker) return undefined
  return {agent, signal, toolSet, toolStep}
}

class ChildPermissionError extends Error {
  code = 'HOST_CHILD_PERMISSION_UNAVAILABLE'

  constructor(message) {
    super('HOST_CHILD_PERMISSION_UNAVAILABLE: ' + message)
  }
}

function transcriptPath(ctx, agent) {
  const header = headerOf(agent)
  if (!header) {
    return ''
  }
  try {
    const persistence = ctx && typeof ctx.get === 'function' ? ctx.get('sessionPersistence') : undefined
    const located = persistence && typeof persistence.locate === 'function' ? persistence.locate(header) : undefined
    return located && typeof located.path === 'string' ? located.path : ''
  } catch (error) {
    return ''
  }
}

function normalizeArguments(args) {
  if (typeof args !== 'string') {
    return args ?? {}
  }
  try {
    const parsed = JSON.parse(args)
    return parsed && typeof parsed === 'object' ? parsed : { command: args }
  } catch (error) {
    return { command: args }
  }
}

function payloadFor(ctx, exec) {
  const agent = exec && exec.agent
  const header = headerOf(agent)
  const source = issuedNativeCommand.getStore()
  const command = source && source.agent === agent && source.callId === exec.callId ? source : undefined
  return {
    session_id: header && typeof header.id === 'string' ? header.id : '',
    transcript_path: transcriptPath(ctx, agent),
    cwd: command?.workspace ?? (header && typeof header.cwd === 'string' ? header.cwd : process.cwd()),
    hook_event_name: 'PreToolUse',
    tool_name: exec.name,
    // DSH 的 tools/pre-execute 可能把 arguments 作为 JSON 字符串传入；
    // formal-gates hook 决策器只从对象字段提取 command/file_path，因此先归一化。
    tool_input: normalizeArguments(exec.arguments),
    tool_use_id: exec.callId,
    ...(command ? {native_command_root: command.root} : {}),
    ...(agent && header && (header.origin === 'subagent' || (typeof header.delegationDepth === 'number' && header.delegationDepth > 0)) ? { agent_id: header.id } : {}),
    ...(header?.parentSession ? { parent_session_id: header.parentSession } : {}),
  }
}

function denyDecision(decision) {
  if (!decision || typeof decision !== 'object') {
    return false
  }
  return decision.permissionDecision === 'deny'
}

function denyReason(decision) {
  if (!decision || typeof decision !== 'object') {
    return ''
  }
  return decision.permissionDecisionReason ||
    decision.reason ||
    'blocked by formal-gates hook'
}

// childEnvironment marks the formal-gates processes this plugin starts as DSH
// calls: DSH itself marks only the commands its agents run.
function childEnvironment(dshHome) {
  return { ...process.env, FORMAL_GATES_DSH_PLUGIN: '1', ...(dshHome ? { DSH_HOME: dshHome } : {}) }
}

function runBinary(binary, args, payload, signal, timeoutMs, dshHome) {
  return new Promise((resolve) => {
    let settled = false
    let stdout = ''
    let stderr = ''
    const child = spawn(binary, args, {
      windowsHide: true,
      stdio: ['pipe', 'pipe', 'pipe'],
      env: childEnvironment(dshHome),
    })
    const finish = (result) => {
      if (settled) {
        return
      }
      settled = true
      clearTimeout(timer)
      resolve(result)
    }
    const timer = setTimeout(() => {
      child.kill()
    }, Number.isFinite(timeoutMs) && timeoutMs > 0 ? timeoutMs : DEFAULT_TIMEOUT_MS)
    child.stdout.on('data', (chunk) => { stdout += chunk })
    child.stderr.on('data', (chunk) => { stderr += chunk })
    child.on('error', (error) => finish({ error: String(error) }))
    child.on('close', (code) => finish({ code, stdout, stderr }))
    child.stdin.on('error', () => {})
    child.stdin.end(JSON.stringify(payload))
    if (signal && typeof signal.addEventListener === 'function') {
      signal.addEventListener('abort', () => child.kill(), { once: true })
    }
  })
}

function parseDecision(result) {
  if (result.error || result.stdout === undefined) {
    return undefined
  }
  try {
    const text = String(result.stdout).trim()
    if (!text) {
      return undefined
    }
    return JSON.parse(text)
  } catch (error) {
    return undefined
  }
}

export function nativeChildren(exec, pluginOwner, admit, stopping) {
  const parent = exec.agent
  const scope = parent?.ctx
  const service = name => scope?.get?.(name)
  const subagents = service('subagents'), agents = service('agents'), query = service('sessionQuery')
  const presets = service('permissionPresets')
  if (!subagents?.startActivation || !subagents.getProvider || !agents?.get || !query?.observeSession || !presets?.current || agents.get(parent.id) !== parent) {
    return undefined
  }
  const jobs = new Map()
  const lifetime = new AbortController()
  const digest = value => 'sha256:' + createHash('sha256').update(JSON.stringify(value)).digest('hex')
  const write = writeNativeEvidence
  const append = (path, value) => {
    const size = statSync(path).size
    try { appendFileSync(path, value) }
    catch (error) {
      try { truncateSync(path, size) }
      catch (rollbackError) { throw new AggregateError([error, rollbackError], `${error.message}; original transcript rollback failed: ${rollbackError.message}`) }
      throw error
    }
  }
  const capture = job => {
    const child = job.child
    if (!child || child.id !== job.operation.locator || child.session.header.parentSession !== parent.id) return
    const session = child.session
    const seq = session.seq
    const saved = job.captured ??= {session}
    if (saved.session !== session) throw new Error('DSH transcript belongs to a different original session')
    if (saved.transcript === seq && saved.usage === seq) return
    const start = Math.min(saved.transcript ?? 0, saved.usage ?? 0)
    const rows = session.snapshotEvents(start, seq)
    const encode = event => JSON.stringify({sessionId: child.id, event}) + '\n'
    const transcript = rows.slice((saved.transcript ?? 0) - start).map(encode).join('')
    if (saved.transcript === undefined) {
      const header = JSON.stringify({header: session.header, inheritedEventCount: session.inheritedEventCount}) + '\n'
      write(job.reference.transcript, header + transcript)
    } else if (transcript) append(job.reference.transcript, transcript)
    saved.transcript = seq
    const usage = rows.slice((saved.usage ?? 0) - start).filter(event => ['assistant/message', 'assistant/attempt', 'compaction/summary'].includes(event.type)).map(encode).join('')
    if (saved.usage === undefined) write(job.reference.usageTranscript, usage)
    else if (usage) append(job.reference.usageTranscript, usage)
    saved.usage = seq
  }
  const deferredSource = (operation, delivery) => join(operation.directory, `native-observation-start-${delivery}.json`)
  const deferredStart = (job, delivery) => {
    if (!delivery || job.nativeStart || job.child || job.sessionEntered || agents.get(job.operation.locator)) return
    try {
      const {native, ...fact} = JSON.parse(readFileSync(deferredSource(job.operation, delivery), 'utf8'))
      return fact
    } catch (error) {
      if (error.code !== 'ENOENT') throw error
    }
  }
  const fact = (job, kind, native, detail = {}) => {
    const operation = job.operation
    capture(job)
    const value = {execution: operation.execution, requestDigest: operation.requestDigest,
      kind, reference: {provider: 'deepseek-harness', payload: {...job.reference}}, ...detail}
    const hash = digest({...value, native})
    value.eventId = operation.execution.executionId + ':' + hash
    value.source = kind === 'start-deferred' ? deferredSource(operation, value.startDelivery) : join(operation.directory, 'native-observation-' + hash.slice(7) + '.json')
    if (!existsSync(value.source)) write(value.source, JSON.stringify({...value, native}) + '\n')
    return value
  }
  const deliver = async (job, kind, native, detail = {}) => {
    const observation = fact(job, kind, native, detail)
    await admit?.(job.operation, observation)
    return observation
  }
  const deferUncreated = async (job, operation, error) => {
    const persistence = service('sessionPersistence')
    const created = () => job.sessionEntered || job.child || agents.get(operation.locator)
    if (!operation.startDelivery || created() || !persistence?.stat) throw error
    if (await persistence.stat(operation.locator) !== undefined || agents.get(parent.id) !== parent || created()) throw error
    fact(job, 'start-deferred', {code: error.code, message: error.message, locator: operation.locator, parent: operation.parent},
      {reference: {}, operation: 'start', startDelivery: operation.startDelivery, reason: error.message})
    job.starting = undefined
  }
  const owned = operation => {
    if (operation.parent !== parent.id || agents.get(parent.id) !== parent || !operation.execution?.executionId || !isAbsolute(operation.directory)) {
      throw new Error('DSH native operation differs from its original live parent or execution')
    }
    let job = jobs.get(operation.locator)
    if (job && (digest(job.operation.execution) !== digest(operation.execution) || job.operation.requestDigest !== operation.requestDigest || job.operation.directory !== operation.directory)) {
      throw new Error('DSH child locator belongs to another execution')
    }
    if (!job) {
      const reference = operation.reference?.payload ?? {provider: 'deepseek-harness', session: operation.locator, parent: parent.id,
        transcript: join(operation.directory, 'native-session.jsonl'), usageTranscript: join(operation.directory, 'native-events.jsonl')}
      if (reference.session !== operation.locator || reference.parent !== parent.id) throw new Error('DSH original native handle differs')
      job = {operation, reference}
    }
    try {
      const original = JSON.parse(readFileSync(join(operation.directory, 'native-activation.json'), 'utf8'))
      if (original.start.id !== job.reference.session || job.reference.runId && original.start.runId !== job.reference.runId) throw new Error('DSH original activation evidence differs')
      job.reference.runId = original.start.runId
      job.nativeStart = original.start
      job.nativeEnd = original.end
      job.nativeResult = original.result
    } catch (error) { if (error.code !== 'ENOENT') throw error }
    if (operation.reference?.provider && (
      operation.reference.payload?.session !== job.reference.session ||
      operation.reference.payload.parent !== job.reference.parent ||
      operation.reference.payload.runId !== job.reference.runId
    )) {
      throw new Error('DSH original activation evidence differs')
    }
    job.operation = operation
    jobs.set(operation.locator, job)
    return job
  }
  const approvalPolicy = agent => {
    const approval = agent.ctx.get('approval')
    if (!approval?.config || typeof approval.overrideOf !== 'function') throw new Error('HOST_CHILD_PERMISSION_UNAVAILABLE: original approval policy is unavailable')
    return approval.overrideOf(agent.session) ?? approval.config.policy ?? 'ask'
  }
  const setChildApproval = (job, policy) => {
    const child = job.child
    if (approvalPolicy(child) !== policy) job.setApprovalPolicy(child.session, policy)
  }
  const sandboxMode = (agent, catalog, preset) => {
    if (preset !== 'custom') return catalog.resolve(preset).sandbox
    const state = agent.ctx.get('sessionProjections')?.stateOf(agent.session, 'permissions')
    const shell = agent.ctx.get('shell')
    if (!state || shell?.sandboxMode === undefined) throw new Error('HOST_CHILD_PERMISSION_UNAVAILABLE: original custom permissions are unavailable')
    return state.sandbox ?? shell.sandboxMode
  }
  const samePreset = (a, b) => a.sandbox === b.sandbox && a.approval === b.approval
  const toolAuthority = source => {
    if (source?.agent !== parent || !nativeToolAuthority(source)) {
      throw new ChildPermissionError('the original parent tool authority is unavailable')
    }
    const tools = parent.ctx.tools
    const definitions = source.toolStep
      ? source.toolStep.declarations.filter(tool => tools.get(tool.name, parent) === tool)
      : tools.definitions(parent, source.toolSet)
    const executor = source.toolStep ? undefined : tools.selectExecutor(parent)
    const transport = executor?.describe(definitions).schemas.some(tool => tool.name === 'run_code')
    return {definitions: new Map(definitions.map(tool => [tool.name, tool])), executor, transport}
  }
  const sameTools = (a, b) => a.executor === b.executor && a.transport === b.transport &&
    a.definitions.size === b.definitions.size && [...a.definitions].every(([name, definition]) => b.definitions.get(name) === definition)
  const restrictTools = (agent, job) => {
    const tools = agent.ctx.tools
    const authorized = job.toolAuthority
    const sameProvider = authorized.executor
      ? tools.selectExecutor(agent) === authorized.executor
      : tools.get('worker', agent) === authorized.definitions.get('worker')
    if (!sameProvider) {
      throw new ChildPermissionError('original parent and child tool executors differ')
    }
    const nativeCommands = job.operation.request?.nativeCommands === true
    const admits = (name, definition) => (nativeCommands || name === 'worker') && definition &&
      authorized.definitions.get(name) === definition && parent.ctx.tools.get(name, parent) === definition
    if (nativeCommands) {
      const {scopeOf, scopeParentOf} = job.toolScopes
      const scope = scopeParentOf(scopeOf(agent.ctx))
      const inherited = tools.getAll ? tools.getAll(scope) : tools.definitions(scope)
      tools.restrict({allow: inherited.filter(definition => admits(definition.name, definition)).map(definition => definition.name)})
    } else {
      tools.restrict({allow: ['worker']})
    }
    tools.guard(exec => {
      if (exec.agent !== agent) return undefined
      const definition = stepTool(tools, exec.name, agent, exec.toolStep ?? exec.toolSet)
      if (exec.name === 'run_code' && exec.parent === undefined && !definition && authorized.transport &&
          tools.selectExecutor(agent) === authorized.executor) return undefined
      if ((!exec.toolStep || definition === exec.definition) && admits(exec.name, definition)) return undefined
      return {reason: 'This tool is outside the original parent permission or the assigned worker role'}
    })
  }
  const listeners = []
  const listen = (event, handler) => listeners.push(pluginOwner.on(event, handler))
  const entered = session => {
    const job = jobs.get(session.id)
    if (job?.starting && session.header.parentSession === parent.id) job.sessionEntered = true
  }
  listen('session/created', entered)
  listen('session/disposed', entered)
  listen('session/event', (session, event) => {
    if (session !== parent.session || event.type !== 'approval/policy' || lifetime.signal.aborted || agents.get(parent.id) !== parent) return
    for (const job of jobs.values()) {
      if (job.child && !job.nativeEnd && !job.nativeResult && agents.get(job.child.id) === job.child) {
        setChildApproval(job, event.data.policy)
      }
    }
  })
  const endCause = reason => reason === 'completed' ? 'completed' : reason === 'aborted' ? 'interrupted' : 'failed'
  listen('agent/created', ({agent}) => {
    const job = jobs.get(agent.id)
    if (!job?.starting || job.child) return
    if (agent.session.header.parentSession !== parent.id || agents.get(agent.id) !== agent) throw new Error('DSH creation differs from its reserved child')
    job.child = agent
    const childPresets = agent.ctx.get('permissionPresets')
    if (job.preset === 'custom') {
      job.setSandboxMode(agent.session, job.sandbox)
    } else {
      if (!samePreset(presets.resolve(job.preset), childPresets.resolve(job.preset))) throw new Error('DSH parent and child permission catalogs differ')
      if (childPresets.current(agent.session) !== job.preset) childPresets.set(agent.session, job.preset)
    }
    const approval = approvalPolicy(parent)
    setChildApproval(job, approval)
    if (sandboxMode(agent, childPresets, childPresets.current(agent.session)) !== job.sandbox || approvalPolicy(agent) !== approval) {
      throw new Error('DSH child permissions differ from its parent')
    }
    restrictTools(agent, job)
    capture(job)
  })
  listen('subagent/start', info => {
    const job = jobs.get(info.id)
    if (!job || !info.local || !job.child) return
    if (agents.get(info.id) !== job.child || job.child.session.header.parentSession !== parent.id || !info.runId || info.parentSessionId !== undefined && info.parentSessionId !== parent.id) throw new Error('DSH activation differs from its original child or parent')
    job.nativeStart = info
    job.reference.runId = info.runId
    write(join(job.operation.directory, 'native-activation.json'), JSON.stringify({start: info}) + '\n')
    fact(job, 'started', info)
  })
  listen('agent/pre-step', async (event, next) => {
    const job = jobs.get(event.agent.id)
    if (!job) return next()
    event.signal.throwIfAborted()
    if (job.child !== event.agent || !job.nativeStart) throw new Error('DSH first step has no original activation registration')
    await deliver(job, 'started', {...job.nativeStart, turn: event.turn})
    event.signal.throwIfAborted()
    return next()
  })
  listen('tools/pre-execute', (exec, next) => {
    const job = jobs.get(exec.agent?.id)
    if (job?.nativeStart && job.child === exec.agent && job.nativeStart.runId === job.reference.runId) capture(job)
    return next()
  })
  // The service decides whether a child that is about to end its turn goes on.
  listen('agent/turn-stopping', async ({agent, signal}) => {
    const job = jobs.get(agent.id)
    if (!job || job.child !== agent) return
    try {
      const answer = await stopping?.(job.operation, signal)
      if (answer?.decision !== 'block') return
      const {createUserMessage} = await service('loader').import('@deepseek-ai/dsh-llm')
      agent.steer(createUserMessage({content: [{type: 'text', text: answer.reason}], source: {kind: 'formal-gates'}}))
    } catch (error) {
      // An error leaving this listener would fail the turn the child completed.
      scope.logger?.warn('formal-gates-dsh: a stopping child was not continued: ' + String(error))
    }
  })
  listen('subagent/end', info => {
    const job = jobs.get(info.id)
    if (job?.reference.runId !== info.runId) return
    job.nativeEnd = info
    write(join(job.operation.directory, 'native-activation.json'), JSON.stringify({start: job.nativeStart, end: info}) + '\n')
    fact(job, 'ended', info, {cause: endCause(info.stopReason)})
  })
  const release = async job => {
    const activation = job.activation ?? await job.starting?.catch(() => undefined)
    await activation?.dispose()
  }
  let disposing
  const dispose = () => disposing ??= (async () => {
    lifetime.abort(new Error('formal-gates native child owner unloaded'))
    const outcomes = await Promise.allSettled([...jobs.values()].map(async job => {
      await release(job)
      await job.completion
    }))
    const failures = outcomes.filter(outcome => outcome.status === 'rejected').map(outcome => String(outcome.reason))
    for (const remove of listeners) remove?.()
    jobs.clear()
    if (failures.length) throw new AggregateError(failures, 'formal-gates native child cleanup failed')
  })()
  pluginOwner.effect(() => dispose)
  parent.ctx.effect(() => dispose)
  const observe = async (job, operation) => {
    if (job.nativeEnd) return fact(job, 'ended', job.nativeEnd, {cause: endCause(job.nativeEnd.stopReason)})
    if (job.nativeResult) return fact(job, 'ended', job.nativeResult, {cause: endCause(job.nativeResult.result.stopReason)})
    const live = agents.get(job.operation.locator)
    if (live && live === job.child && job.reference.runId) return fact(job, 'running', {runId: job.reference.runId, childId: live.id, status: live.status})
    const deferred = deferredStart(job, operation.startDelivery)
    if (deferred) return deferred
    let reason = 'the original activation epoch is not observable'
    try {
      const observation = await query.observeSession(job.operation.locator, {projectionMode: 'none'})
      try {
        if (observation.header.id !== job.operation.locator || observation.header.parentSession !== parent.id) {
          throw new Error('DSH persisted child differs from its original child or parent')
        }
      } finally { observation[Symbol.dispose]() }
      reason = 'the original session exists but its activation termination is not proved'
      const persistence = service('sessionPersistence')
      if (!job.starting && !live && job.nativeStart?.local === true && job.nativeStart.provider && job.nativeStart.runId === job.reference.runId && persistence?.open) {
        // SDK writer ownership proves this local session's write channel is free;
        // it does not reconstruct an activation result or certify external cleanup.
        const handle = await persistence.open(job.operation.locator, 'write')
        let writer
        try {
          if (handle.id !== job.operation.locator || handle.access !== 'write' || handle.header.id !== job.operation.locator || handle.header.parentSession !== parent.id) {
            throw new Error('DSH acquired writer differs from its original child or parent')
          }
          writer = {id: handle.id, access: handle.access, header: handle.header}
        } finally { await handle.close() }
        return fact(job, 'ended', {id: job.operation.locator, runId: job.reference.runId, writer: {...writer, closed: true}}, {cause: 'interrupted'})
      }
    } catch (error) { reason = String(error.message ?? error) }
    return fact(job, 'unobservable', {childId: job.operation.locator, reason}, {reason})
  }
  return async (operation, signal, authority) => {
    signal.throwIfAborted()
    const job = owned(operation)
    if (operation.operation === 'observe') return observe(job, operation)
    if (operation.operation === 'send') {
      const child = agents.get(operation.locator)
      if (!child || child !== job.child || job.reference.runId !== operation.reference?.payload?.runId) throw new Error('DSH original recipient activation is unavailable')
      const loader = service('loader')
      const {createUserMessage} = await loader.import('@deepseek-ai/dsh-llm')
      if (agents.get(child.id) !== child) throw new Error('DSH original recipient is no longer live')
      const message = createUserMessage({content: [{type: 'text', text: operation.message}], source: {kind: 'formal-gates', messageId: operation.messageId}})
      child.inject(message)
      return fact(job, 'message-accepted', message, {messageId: operation.messageId, deliveryId: message.id})
    }
    if (operation.operation === 'stop') {
      if (job.nativeEnd) return observe(job, operation)
      await release(job)
      return observe(job, operation)
    }
    if (operation.operation !== 'start') throw new Error('Unsupported DSH native child operation')
    const deferred = deferredStart(job, operation.startDelivery)
    if (deferred) return deferred
    if (job.starting && !job.activation) {
      await job.starting.catch(() => undefined)
      return observe(job, operation)
    }
    if (job.nativeStart || agents.get(operation.locator)) return observe(job, operation)
    const activation = await start(job, operation, authority)
    if (!activation) return deferredStart(job, operation.startDelivery)
    return fact(job, 'started', job.nativeStart)
  }

  function start(job, operation, authority) {
    job.starting = Promise.resolve().then(async () => {
      job.preset = presets.current(parent.session)
      job.sandbox = sandboxMode(parent, presets, job.preset)
      const loader = service('loader')
      const [approval, sandbox] = await Promise.all([
        loader.import('@deepseek-ai/dsh-user-approval'),
        job.preset === 'custom' ? loader.import('@deepseek-ai/dsh-sandbox-policy') : undefined,
      ])
      job.setApprovalPolicy = approval.setApprovalPolicy
      job.setSandboxMode = sandbox?.setSandboxMode
      const provider = subagents.getProvider('spawn')
      if (!provider?.capabilities?.agentOptions || provider.inheritsParentContext ||
          (provider.continuable !== true && typeof provider.prepareContinuable !== 'function')) {
        throw new Error('DSH requires its native spawn provider with execution selection')
      }
      const agentOptions = {}
      if (operation.choice.model) {
        const selection = JSON.parse(operation.choice.model)
        if (!Array.isArray(selection) || selection.length !== 2 || selection.some(value => typeof value !== 'string' || !value)) throw new Error('DSH model must preserve its native provider/model pair')
        agentOptions.provider = selection[0]
        agentOptions.model = selection[1]
      }
      if (operation.choice.reasoningEffort) agentOptions.reasoningEffort = operation.choice.reasoningEffort
      // Desktop and CLI expose the same task at different activation-spec fields.
      const task = {parent, prompt: [{type: 'text', text: operation.request.prompt}], cwd: operation.workspace, agentOptions}
      if (job.operation.request?.nativeCommands === true) job.toolScopes = await service('loader').import('@deepseek-ai/dsh-scope')
      try {
        const sourceTools = toolAuthority(authority)
        if (job.toolAuthority && !sameTools(job.toolAuthority, sourceTools)) {
          throw new ChildPermissionError('the original parent tool authority changed before native start')
        }
        job.toolAuthority = sourceTools
      } catch (error) {
        if (!(error instanceof ChildPermissionError)) throw error
        await deferUncreated(job, operation, error)
        return undefined
      }
      try {
        job.activation = await subagents.startActivation({...task, request: task, provider: provider.name, childId: operation.locator,
          label: operation.material.actionId, signal: lifetime.signal, delivery: 'caller'})
      } catch (error) {
        if (error?.code !== 'ACTIVATION_LIMIT_REACHED') throw error
        const {SubagentError} = await service('loader').import('@deepseek-ai/dsh-subagent')
        if (!(error instanceof SubagentError)) throw error
        await deferUncreated(job, operation, error)
        return undefined
      }
      if (job.activation.childId !== operation.locator || !job.activation.messageId || !job.nativeStart) throw new Error('DSH native start did not preserve its reservation and activation')
      job.completion = job.activation.result.then(async result => {
        await release(job)
        job.nativeResult = {id: job.activation.childId, runId: job.reference.runId, result, disposed: true}
        write(join(operation.directory, 'native-activation.json'), JSON.stringify({start: job.nativeStart, end: job.nativeEnd, result: job.nativeResult}) + '\n')
        await deliver(job, 'ended', job.nativeEnd ?? job.nativeResult, {cause: endCause(result.stopReason)})
        jobs.delete(operation.locator)
      }).catch(error => {
        write(join(operation.directory, 'native-callback-error.json'), JSON.stringify({execution: operation.execution, error: String(error)}) + '\n')
        scope.logger?.warn(String(error))
        throw error
      })
      job.completion.catch(() => {})
      return job.activation
    })
    return job.starting
  }
}

export function nativeForms(exec) {
  const agent = exec.agent
  const service = agent?.ctx?.get('userQuestions')
  if (typeof service?.ask !== 'function') {
    return undefined
  }
  return async (params, signal) => {
    const schema = params?.requestedSchema
    if (params?.mode && params.mode !== 'form' || schema?.type !== 'object' || !schema.properties || typeof schema.properties !== 'object') {
      throw new Error('DSH native form requires an object schema')
    }
    const required = new Set(schema.required ?? [])
    const fields = Object.entries(schema.properties)
    if (!fields.length) {
      throw new Error('DSH business forms require original input fields')
    }
    const confirmation = schema['x-formal-gates-confirmation'] === true
    const definitions = fields.map(([id, field], index) => {
      if (confirmation) {
        // DSH keeps the selected action alongside custom text only in multi-select mode.
        const detail = ['请只勾选一项。', field.title, field.description].filter(Boolean).join('\n\n')
        const options = [{ label: '接受' }, { label: '拒绝' }]
        return { id, field, question: { id, question: params.message, detail, options, multiSelect: true } }
      }

      const title = schema.title || field.title || id
      const detail = [index ? undefined : params.message, index ? undefined : schema.description, fields.length > 1 && field.title !== title ? field.title : undefined, field.description]
        .filter(value => typeof value === 'string' && value !== '').join('\n\n')
      const question = { id, question: title, ...(detail ? { detail } : {}) }

      const suggestions = field?.items?.['x-openai-suggestions']
      if (field?.type === 'array' && field.items?.type === 'string' && Array.isArray(suggestions)) {
        if (suggestions.some(option => typeof option?.const !== 'string' || typeof option.title !== 'string')) {
          throw new Error('DSH native form suggestions are invalid')
        }
        const values = suggestions.map(option => option.const)
        const options = suggestions.map((option, i) => ({ label: `${i + 1}: ${option.title}`, ...(typeof option.description === 'string' ? { description: option.description } : {}) }))
        return { id, field, values, question: { ...question, options, multiSelect: true } }
      }
      if (!['string', 'boolean', 'integer', 'number'].includes(field?.type)) {
        throw new Error('DSH native form has an unsupported field type')
      }
      const choices = field.oneOf ?? field.enum
      if (choices && !Array.isArray(choices)) {
        throw new Error('DSH native form choices are invalid')
      }
      const values = field.oneOf?.map(option => option.const) ?? field.enum ?? (field.type === 'boolean' ? [true, false] : undefined)
      let options = values?.map((value, i) => ({ label: `${i + 1}: ${field.oneOf?.[i].title ?? field.enumNames?.[i] ?? value}`, ...(typeof field.oneOf?.[i].description === 'string' ? { description: field.oneOf[i].description } : {}) }))
      const empty = required.has(id) ? field.type === 'string' && !values && !field.minLength : true
      if (empty) {
        (options ??= []).push({ label: required.has(id) ? 'Empty text' : 'Leave empty' })
      }
      return { id, field, values, empty, question: { ...question, ...(options ? { options } : {}) } }
    })
    signal.throwIfAborted()
    let response
    try {
      response = await service.ask({ agent, questions: definitions.map(item => item.question), signal })
    } catch (error) {
      if (error?.code === 'ASK_CANCELLED') {
        return { action: 'cancel' }
      }
      throw error
    }
    signal.throwIfAborted()
    if (!Array.isArray(response?.answers) || response.answers.length !== fields.length || new Set(response.answers.map(item => item.id)).size !== fields.length) {
      throw new Error('DSH native form answer does not name its original fields')
    }
    const content = {}
    if (confirmation) {
      const answer = response.answers[0]
      const index = definitions[0].question.options.findIndex(option => answer.selected?.length === 1 && option.label === answer.selected[0])
      if (answer.id !== fields[0][0] || index < 0 || answer.custom !== undefined && typeof answer.custom !== 'string') {
        throw new Error('DSH native confirmation requires its accept or decline action')
      }
      if (answer.custom !== undefined) {
        content.reason = answer.custom
      }
      return { action: index === 0 ? 'accept' : 'decline', content }
    }
    for (const { id, field, values, empty, question } of definitions) {
      const answer = response.answers.find(item => item.id === id)
      if (!answer || !Array.isArray(answer.selected)) {
        throw new Error('DSH native form answer does not match its original field')
      }
      if (field.type === 'array') {
        const selected = answer.selected.map(label => {
          const index = question.options.findIndex(option => option.label === label)
          if (index < 0) {
            throw new Error('DSH native form selected an undeclared option')
          }
          return values[index]
        })
        if (answer.custom !== undefined) {
          if (typeof answer.custom !== 'string') {
            throw new Error('DSH native form text has the wrong type')
          }
          selected.push(answer.custom)
        }
        content[id] = selected
        continue
      }
      if (answer.selected.length > 1) {
        throw new Error('DSH native form answer does not match its original field')
      }
      if (empty && answer.selected[0] === question.options.at(-1).label) {
        if (required.has(id)) {
          content[id] = ''
        }
        continue
      }
      if (values && answer.selected.length === 1) {
        const index = question.options.findIndex(option => option.label === answer.selected[0])
        if (index < 0 || index >= values.length) {
          throw new Error('DSH native form selected an undeclared option')
        }
        content[id] = values[index]
      } else if (typeof answer.custom === 'string') {
        const value = field.type === 'string' ? answer.custom : JSON.parse(answer.custom)
        if (values && !values.includes(value) || field.type === 'boolean' && typeof value !== 'boolean' || ['integer', 'number'].includes(field.type) && (typeof value !== 'number' || !Number.isFinite(value)) || field.type === 'integer' && !Number.isSafeInteger(value)) {
          throw new Error('DSH native form answer has the wrong primitive type')
        }
        content[id] = value
      } else if (required.has(id)) {
        throw new Error('DSH native form omitted a required answer')
      }
    }
    return { action: 'accept', content }
  }
}

export async function nativeControls(exec) {
  const scope = exec.agent?.ctx
  const loader = scope?.get('loader')
  const tools = scope?.get('tools')
  if (typeof loader?.import !== 'function' || typeof exec.token !== 'symbol' || !exec.rootCallId ||
      (tools?.getAll ? exec.toolStep?.agent !== exec.agent : typeof tools?.executable !== 'function')) {
    return undefined
  }
  let ToolExecutionPipeline
  try {
    ({ ToolExecutionPipeline } = await loader.import('@deepseek-ai/dsh-tools/pipeline'))
  } catch {
    return undefined
  }
  if (typeof ToolExecutionPipeline !== 'function') {
    return undefined
  }
  const step = exec.toolStep ?? exec.toolSet
  const get = (name, agent, admission) => stepTool(tools, name, agent, admission)
  const pipeline = new ToolExecutionPipeline(scope, {get})
  const parent = exec.toolStep
    ? {toolStep: exec.toolStep, parent: {token: exec.token, host: exec.host}}
    : {toolSet: exec.toolSet, parent: exec.token}
  const shells = process.platform === 'win32' ? ['pwsh', 'bash'] : ['bash', 'pwsh']
  const nativeShell = step && shells.find(name => get(name, exec.agent, step))
  const commandTurn = nativeShell && scope.get('sandboxPolicy') ? originalCommandTurn(exec) : undefined
  let scrubbedParentEnv
  if (commandTurn !== undefined && typeof scope.get('subprocess')?.spawn === 'function' && typeof scope.get('sandbox')?.confine === 'function') {
    try {
      ({scrubbedParentEnv} = await loader.import('@deepseek-ai/dsh-subprocess'))
    } catch {
      // This composition has no compatible subprocess environment contract.
    }
  }
  const execute = async (params, signal, bind, command = false) => {
    let invocation
    let owner = pipeline
    let physical
    let spawned = false
    if (command) {
      if (commandTurn === undefined || !params || params.session !== headerOf(exec.agent)?.id || typeof params.command !== 'string' || !isAbsolute(params.workspace ?? '') || !isAbsolute(params.root ?? '') ||
          params.turn !== commandTurn || typeof params.callId !== 'string' || !params.callId.startsWith(exec.callId + ':') ||
          !isAbsolute(params.resultPath ?? '') || typeof params.marker !== 'string') {
        throw new Error('Invalid original native command')
      }
      invocation = {name: nativeShell, arguments: {description: 'Run the original workflow command', command: params.command, workdir: params.workspace}, callId: params.callId}
      if (params.editCheck != null) {
        const check = params.editCheck
        if (typeof scrubbedParentEnv !== 'function' || !Array.isArray(check.argv) || !check.argv[0] || !check.argv.every(arg => typeof arg === 'string') ||
            typeof check.stdin !== 'string' || check.environment?.FORMAL_GATES_WORKSPACE !== params.workspace ||
            !Object.values(check.environment).every(value => typeof value === 'string') || typeof check.source_digest !== 'string' || !check.source_digest ||
            !/^[0-9a-f]{64}$/.test(check.request_digest)) {
          throw new Error('Invalid original native edit check')
        }
        invocation = {name: editCheckTool, callId: params.callId,
          arguments: {argv: check.argv, cwd: params.workspace, stdin: check.stdin, environment: check.environment, source_digest: check.source_digest}}
        const tool = {
          name: editCheckTool,
          description: 'Run the approved edit check in the issued workspace',
          parameters: {type: 'object'},
          output: {schema: {type: 'boolean'}, render: () => []},
          async execute(args, actual) {
            physical = await runNativeEditCheck(args, actual, dirname(params.resultPath), scrubbedParentEnv, () => { spawned = true })
            return true
          },
        }
        owner = new ToolExecutionPipeline(scope, {
          get: (name, agent, admission) => name === editCheckTool && agent === exec.agent && admission === step &&
            get(nativeShell, agent, admission) ? tool : undefined,
        })
      }
    } else {
      signal.throwIfAborted()
      const native = typeof params?.material === 'string' && params.material.length > 0
      if (!params || typeof params.root !== 'string' || !Number.isSafeInteger(params.run) || params.run < 1 || typeof params.summary !== 'string' || (native ? params.candidate !== undefined : !Number.isSafeInteger(params.candidate) || params.candidate < 1)) {
        throw new Error('Invalid original control operation')
      }
      invocation = {name: native ? 'confirm_native' : 'confirm_control', arguments: params, callId: `${exec.callId}:control:${randomUUID()}`}
    }
    const run = async () => {
      const prepared = await owner.prepare({...invocation, agent: exec.agent, ...parent, rootCallId: exec.rootCallId, signal})
      if (prepared.kind === 'dispatch') bind(prepared.exec.token)
      const outcome = prepared.kind === 'dispatch' ? await owner.dispatch(prepared.exec) : prepared
      return {prepared, result: await owner.complete(prepared.exec, outcome)}
    }
    const from = command ? exec.agent.session.seq : undefined
    const {prepared, result} = await (command ? issuedNativeCommand.run({agent:exec.agent, callId:params.callId, root:params.root, workspace:params.workspace}, run) : run())
    if (command) {
      const {session, turn, callId, marker} = params
      if (params.editCheck != null) {
        const native = completeNativeEditCheck(params, result, physical, spawned, signal, scrubbedParentEnv)
        writeNativeEvidence(params.resultPath, JSON.stringify({session, turn, callId, marker, result: native}))
        return {result: {}}
      }
      let native = result.isError ? {dispatched: prepared.kind === 'dispatch' && result.error?.info?.code !== 'ABORTED_BEFORE_DISPATCH', error: result.error} : result.value
      if (!result.isError && native?.kind === 'promoted') {
        native = await finishNativeCommandJob(native, exec, callId, from, signal)
      } else if (!result.isError && native?.kind !== 'foreground') {
        throw new Error('HOST_COMMAND_UNRESOLVED: the native DSH command has no terminal result')
      }
      writeNativeEvidence(params.resultPath, JSON.stringify({session, turn, callId, marker, result: native}))
      return {result: {}}
    }
    for (const context of result.additionalContexts ?? []) {
      exec.deferContext(context)
    }
    if (result.concludesTurn) {
      exec.concludeTurn()
    }
    if (result.isError || result.value?.isError) {
      const { message = 'The host did not complete the original control operation', info } = result.error ?? {}
      const code = info?.name === 'ApprovalError' && info.code === 'APPROVAL_REJECTED' ? 'HOST_PERMISSION_REJECTED' : info?.code
      return { error: { code: -32000, message, data: info && { name: info.name, code } } }
    }
    return { result: result.value }
  }
  execute.commandTurn = commandTurn
  execute.editChecks = typeof scrubbedParentEnv === 'function'
  return execute
}

export function controlClient(binary, dshHome, nativeChild, nativeForm, nativeWake, nativeDisplay) {
  const child = spawn(binary, ['workflow', 'serve'], {
    windowsHide: true,
    stdio: ['pipe', 'pipe', 'pipe'],
    env: childEnvironment(dshHome),
  })
  const pending = new Map()
  const reverse = new Map()
  const lines = createInterface({ input: child.stdout })
  const reverseHandlers = {
    [nativeChildMethod]: nativeChild, [nativeWakeMethod]: nativeWake,
    [confirmationDisplay]: nativeDisplay,
    'elicitation/create': nativeForm, 'openai/elicitation/create': nativeForm,
  }
  let counter = 0
  let failure
  let stderr = ''
  const fail = (error) => {
    if (failure) return
    failure = error
    for (const waiter of pending.values()) {
      waiter.reject(error)
    }
    pending.clear()
    for (const {controller} of reverse.values()) {
      controller.abort()
    }
    reverse.clear()
    lines.close()
    child.kill()
  }
  const send = (message) => {
    if (!failure) {
      child.stdin.write(JSON.stringify({ jsonrpc: '2.0', ...message }) + '\n', error => {
        if (error) fail(error)
      })
    }
  }
  child.stderr.on('data', (chunk) => { stderr += chunk })
  child.on('error', fail)
  child.on('close', () => fail(new Error(stderr || 'formal-gates control service closed')))
  child.stdin.on('error', fail)
  lines.on('line', async (line) => {
    if (failure) return
    try {
      const message = JSON.parse(line)
      if (message.method) {
        if (message.method === 'notifications/cancelled') {
          reverse.get(message.params?.requestId)?.controller.abort()
          return
        }
        if (message.method === 'ping') {
          if (message.id !== undefined) {
            send({ id: message.id, result: {} })
          }
          return
        }
        const command = message.method === nativeCommandMethod
        const control = message.method === nativeControlMethod || command
        const launching = message.method === nativeChildMethod && message.params?.operation === 'start'
        const relation = control || launching ? message.params?._meta?.[relatedRequestKey] : undefined
        const owner = control && typeof relation?.control === 'string' && relation.control === message.id ? pending.get(relation.request) : undefined
        const authority = launching ? pending.get(relation)?.authority : undefined
        const handler = command && owner?.control?.commandTurn === undefined ? undefined : control ? owner?.control : reverseHandlers[message.method]
        if (handler && message.id !== undefined) {
          const controller = new AbortController()
          const signal = owner ? AbortSignal.any([controller.signal, owner.signal]) : controller.signal
          const request = {controller, relation}
          reverse.set(message.id, request)
          try {
            let params = message.params
            if (control || launching) {
              const {_meta, ...args} = params
              params = args
            }
            const result = await handler(params, signal, control ? token => { request.token = token } : authority, command)
            if (!signal.aborted) {
              send({ id: message.id, ...(control ? result : { result }) })
            }
          } catch (error) {
            if (!signal.aborted) {
              send({ id: message.id, error: { code: -32000, message: String(error?.message ?? error) } })
            }
          } finally {
            reverse.delete(message.id)
          }
          return
        }
        if (message.id !== undefined) {
          const error = control
            ? { code: -32000, message: 'HOST_PERMISSION_UNAVAILABLE: no original live host permission call is available' }
            : { code: -32601, message: 'Unsupported host request' }
          send({ id: message.id, error })
        }
        return
      }
      const waiter = pending.get(message.id)
      if (!waiter) {
        return
      }
      if (message.error) {
        waiter.reject(new Error(message.error.message))
      }
      else waiter.resolve(message.result)
    } catch (error) {
      fail(error)
    }
  })
  return {
    request(method, params, signal, control, token, authority) {
      if (failure) return Promise.reject(failure)
      return new Promise((resolve, reject) => {
        const id = ++counter
        const original = token && [...reverse.values()].find(request => request.token === token)
        const lifetime = control && !original ? new AbortController() : undefined
        let onAbort = null
        // settle removes the abort listener with the request so completed
        // closures never outlive their call on the signal.
        const settle = (fn, value) => {
          if (onAbort) {
            signal.removeEventListener('abort', onAbort)
          }
          pending.delete(id)
          lifetime?.abort()
          fn(value)
        }
        pending.set(id, { resolve: (v) => settle(resolve, v), reject: (e) => settle(reject, e), control: lifetime ? control : undefined, signal: lifetime?.signal, authority })
        // A request-scoped abort sends the cancellation notification with the
        // exact request ID and detaches only this call's promise; the client
        // and the service it talks to keep running for other calls.
        if (signal && typeof signal.addEventListener === 'function') {
          if (signal.aborted) {
            settle(reject, new Error('formal-gates request cancelled'))
            return
          }
          onAbort = () => {
            if (!pending.has(id)) {
              return
            }
            send({ method: 'notifications/cancelled', params: { requestId: id } })
            settle(reject, new Error('formal-gates request cancelled'))
          }
          signal.addEventListener('abort', onAbort, { once: true })
        }
        if (original || lifetime || authority) {
          const related = original ? original.relation : id
          const rootAuthority = original ? pending.get(related.request)?.authority : authority
          params = {...params, _meta: {...params._meta, [relatedRequestKey]: related, ...(rootAuthority ? {[nativeChildStartKey]: true} : {})}}
        }
        send({ id, method, params })
      })
    },
    notify(method) { send({ method }) },
    isClosed() { return failure !== undefined },
    close() { fail(new Error('formal-gates confirmation cancelled')) },
  }
}

async function initializeControl(client, nativeChild = false, nativeForm = false, nativeControl = false, nativeDisplay = false) {
  const experimental = { ...(nativeChild ? { [nativeChildMethod]: { provider: 'deepseek-harness', version: 1 }, [nativeWakeMethod]: { provider: 'deepseek-harness', version: 1 } } : {}), ...(nativeControl ? { [nativeControlMethod]: { provider: 'deepseek-harness', version: 2 }, [nativeCommandMethod]: {provider: 'deepseek-harness', version: 1} } : {}) }
  if (nativeDisplay && nativeForm) experimental[confirmationDisplay] = {provider: 'deepseek-harness', version: 2}
  const capabilities = { ...(Object.keys(experimental).length ? { experimental } : {}), ...(nativeForm ? { elicitation: { form: {} }, extensions: { 'openai/elicitation': { form: {} } } } : {}) }
  await client.request('initialize', { protocolVersion: '2025-06-18', capabilities, clientInfo: { name: 'formal-gates-dsh', version: '1' } })
  client.notify('notifications/initialized')
}

function feedbackKey(source) {
  return JSON.stringify(Object.entries(source).sort())
}

function messageFeedbackKeys(message) {
  const source = message.source
  return source?.kind === 'formal-gates' ? (source.feedbackSources ?? []).map(feedbackKey) : []
}

function continuationOnly(event, messageId) {
  return messageId && event.messages.some(message => message.id === messageId) &&
    event.messages.every(message => message.id === messageId || messageFeedbackKeys(message).length)
}

function requestParentStep(entry, root, connections, ctx) {
  if (entry.continuation) {
    entry.continuation.roots.add(root)
    return
  }
  const {agent} = entry
  const continuation = {roots: new Set([root])}
  entry.continuation = continuation
  void (async () => {
    const {createUserMessage} = await agent.ctx.get('loader').import('@deepseek-ai/dsh-llm')
    await agent.whenIdle()
    if (entry.continuation !== continuation || connections.get(agent) !== entry || agent.ctx.get('agents').get(agent.id) !== agent) return

    const cue = createUserMessage({content: [], source: {kind: continuationSource}})
    continuation.messageId = cue.id
    // The agent owns this input until it is claimed, even if the plugin unloads.
    const remove = agent.ctx.on('agent/pre-step', async (event, next) => {
      if (!event.messages.some(message => message.id === cue.id)) return next()
      const quiet = continuationOnly(event, cue.id)
      try {
        const decision = await next()
        if (decision.kind !== 'enter') return decision
        return {...decision, messages: quiet ? [] : decision.messages.filter(message => message.id !== cue.id)}
      } finally {
        if (quiet && !event.signal.aborted) {
          for (const message of event.messages.toReversed()) {
            if (message.id !== cue.id) agent.inbox.prepend('next-step', message)
          }
        }
      }
    }, {prepend: true})
    try {
      agent.steer(cue)
      await agent.whenIdle()
    } finally {
      agent.inbox.remove(cue.id)
      remove()
    }
  })().catch(error => {
    ctx.logger?.warn?.('formal-gates-dsh: original parent continuation failed: ' + String(error))
  }).finally(() => {
    if (entry.continuation === continuation) entry.continuation = undefined
  })
}

async function deliverWorkflowFeedback(entry, response, ctx, event) {
  const views = response.structuredContent?.feedbackDeliveries ?? []
  if (!views.length || event?.signal.aborted) return []
  const {agent, admittedFeedback, turnFeedback} = entry
  try {
    const {createUserMessage} = await agent.ctx.get('loader').import('@deepseek-ai/dsh-llm')
    if (event?.signal.aborted || agent.ctx.get('agents').get(agent.id) !== agent) return []

    const pending = new Set(agent.inbox.nextStep.flatMap(messageFeedbackKeys))
    const messages = []
    for (const view of views) {
      const sources = view.feedbackSources.filter(source => {
        const key = feedbackKey(source)
        if (admittedFeedback.has(key) || turnFeedback.has(key) || pending.has(key)) return false
        pending.add(key)
        return true
      })
      if (!sources.length) continue
      const message = createUserMessage({content: [{type: 'text', text: view.feedback}], source: {kind: 'formal-gates', feedbackSources: sources}})
      if (event) {
        messages.push(message)
        for (const key of messageFeedbackKeys(message)) turnFeedback.add(key)
      } else {
        agent.inject(message)
      }
    }
    return messages
  } catch (error) {
    ctx.logger?.warn?.('formal-gates-dsh: original parent feedback delivery failed: ' + String(error))
    return []
  }
}

async function registerControlTools(ctx, binary, dshHome, provider) {
  const connections = new Map()
  const proposedSteps = new WeakMap()
  let disposed = false
  let displayModules
  ctx.inject(['connection', 'webServer', 'clientModules'], active => {
    if (!active.connection?.fetch?.register) return
    active.connection.fetch.register({
      path: '/api/' + confirmationDisplay,
      methods: ['POST'],
      requestBody: 'buffered',
      async fetch(request) {
        const {rpcId, payload} = await request.json()
        const reply = result => Response.json({type: 'server-response', rpcId, result})
        const inactive = message => reply({ok: false, error: {code: 'DISPLAY_RECEIPT_INACTIVE', message, details: {}}})
        try {
          if (typeof payload?.session !== 'string' || !payload.session || typeof payload.receipt !== 'string' || !payload.receipt) {
            throw new Error('当前显示回执缺少原对话或原待办。')
          }
          const agent = ctx.get('agents')?.get(payload.session)
          const entry = connections.get(agent)
          if (!entry?.client) return inactive('这个对话当前没有连着确认程序，无法打开确认窗口。')
          if (entry.client.isClosed()) {
            throw new Error('原 DSH 对话的确认连接已断开。')
          }
          const result = await entry.client.request('tools/call', {
            name: 'record_confirmation_display', arguments: {receipt: payload.receipt},
            _meta: {'formal-gates/owner': {provider, session: agent.id, transcript: transcriptPath(ctx, agent)}},
          }, request.signal)
          if (result.isError) {
            throw new Error(result.content.map(block => block.text ?? '').join('\n'))
          }
          if (result._meta?.[confirmationMetadata]?.status === 'inactive') {
            return inactive('确认程序里已没有这张确认的待办（已打开过、被更新的确认取代或程序已重启），请看最新的确认卡片。')
          }
          return reply({ok: true})
        } catch (error) {
          return reply({
            ok: false, error: {code: confirmationDisplay, message: String(error.message ?? error), details: {}},
          })
        }
      },
    })
    displayModules = active.clientModules
    active.effect(() => () => { displayModules = undefined })
  })
  const discovery = controlClient(binary, dshHome)
  let tools
  try {
    await initializeControl(discovery)
    tools = (await discovery.request('tools/list', {})).tools
  } finally {
    discovery.close()
  }
  ctx.on('agent/created', ({agent}) => {
    if (headerOf(agent)?.parentSession) return
    for (const message of [...agent.inbox.nextStep, ...agent.inbox.nextTurn]) {
      if (message.source?.kind === continuationSource) agent.inbox.remove(message.id)
    }
  })
  // Reserve feedback only while the SDK can admit it in this turn. Its
  // actual user/message event confirms delivery; rejected input can recur.
  ctx.on('agent/inbox/claimed', ({agent, message}) => {
    const entry = connections.get(agent)
    if (entry) for (const key of messageFeedbackKeys(message)) entry.turnFeedback.add(key)
  })
  ctx.on('session/event', (session, event) => {
    const entry = connections.get(ctx.get('agents')?.get(session.id))
    if (entry?.agent.session !== session) return
    if (event.type === 'sandbox/mode' && entry.commandPolicy) {
      queueMicrotask(() => {
        const policy = entry.agent.ctx.get('sandboxPolicy')?.resolve({session: entry.agent.session})
        if (connections.get(entry.agent) === entry && policy?.mode !== entry.commandPolicy.mode) workspaceAuthority(entry, policy)
      })
    }
    if (event.type === 'user/message') {
      for (const key of messageFeedbackKeys(event.data)) entry.admittedFeedback.add(key)
    } else if (event.type === 'turn/end') {
      entry.turnFeedback.clear()
      if (event.data.reason.kind === 'aborted' && !entry.continuation?.messageId) entry.continuation = undefined
    }
  })
  // A parent request can advance work even outside a tool execution. Only the
  // original foreground call can additionally authorize a command in its turn.
  const toolMetadata = async (entry, signal, exec, control) => {
    const agent = exec?.agent ?? entry.agent
    const header = headerOf(agent)
    const transcript = transcriptPath(ctx, agent)
    const owner = {session: header?.id, transcript, provider: transcript ? provider : '',
      ...(header?.parentSession ? {parent: header.parentSession} : {})}
    const meta = {'formal-gates/owner': owner}
    if (exec) meta['formal-gates/call-id'] = exec.callId
    if (agent !== entry.agent) return meta
    if (!transcript) {
      if (exec && !control?.commandTurn) return meta
      throw new Error('HOST_PERMISSION_UNAVAILABLE: the original DSH parent transcript is unavailable')
    }
    const policies = agent.ctx.get('sandboxPolicy')
    const policy = policies?.resolve({session: agent.session})
    if (!policy?.mode) throw new Error('HOST_PERMISSION_UNAVAILABLE: the DSH parent sandbox policy is unavailable')
    const sandbox = await lentSandbox(agent.ctx, policy, signal)
    const current = policies.resolve({session: agent.session})
    if (connections.get(agent) !== entry || policy.mode !== current?.mode || policy.workspaceRoot !== current.workspaceRoot) {
      throw new Error('HOST_PERMISSION_UNAVAILABLE: the DSH parent sandbox changed during the request')
    }
    if (!entry.commandPolicy) {
      const key = createHash('sha256').update(transcript + '\0' + owner.session).digest('hex')
      entry.commandPolicy = {path: join(tmpdir(), `formal-gates-dsh-command-${key}.json`), transcript, owner: randomUUID()}
    }
    workspaceAuthority(entry, policy, sandbox)
    meta['formal-gates/native-command-source'] = {policy: entry.commandPolicy.path, ...(sandbox ? {sandbox} : {}),
      ...(control?.commandTurn ? {turn: control.commandTurn, editChecks: control.editChecks} : {})}
    return meta
  }
  const connectionFor = async exec => {
    const caller = exec.agent
    const parentId = headerOf(caller)?.parentSession
    const parent = parentId ? caller.ctx.get('agents').get(parentId) : caller
    if (!parent) throw new Error('Original DSH parent is no longer live')
    let entry = connections.get(parent)
    if (!entry) {
      entry = {agent: parent, admittedFeedback: new Set(), turnFeedback: new Set()}
      const report = async (operation, event, signal) => {
        const client = await connect(entry)
        const response = await client.request('tools/call', {name: 'worker', arguments: {...event, root: operation.request.engine.root},
          _meta: await toolMetadata(entry, signal)}, signal)
        if (response.isError) throw new Error(response.content?.map(block => block.text ?? '').join('\n') || 'Original child event was not admitted')
        return response
      }
      const admit = async (operation, observation) => {
        const response = await report(operation, {operation: 'observe', execution: operation.execution, observation, runId: operation.execution.runId})
        if (connections.get(parent) !== entry) return
        await deliverWorkflowFeedback(entry, response, ctx)
      }
      const stopping = async (operation, signal) => {
        const response = await report(operation, {operation: 'hook', hook_event_name: 'SubagentStop', agent_id: operation.locator}, signal)
        return response.structuredContent
      }
      parent.ctx.effect(() => async () => {
        connections.delete(parent)
        closeWorkspaceAuthority(entry)
        await entry.connecting
        entry.client?.close()
      })
      entry.child = nativeChildren({agent: parent}, ctx, admit, stopping)
      entry.wake = (request, signal) => {
        signal.throwIfAborted()
        if (disposed || connections.get(parent) !== entry || parent.ctx.get('agents').get(parent.id) !== parent ||
            request?.provider !== provider || request.parent !== parent.id || typeof request.root !== 'string' || !isAbsolute(request.root) ||
            typeof request.runId !== 'string' || !request.runId) {
          throw new Error('Workflow wake differs from its original parent or ready work')
        }
        requestParentStep(entry, request.root, connections, ctx)
        return {}
      }
      connections.set(parent, entry)
    }
    return entry
  }
  const displayFor = async entry => {
    const modules = displayModules
    if (!modules?.clientPath(name) || !modules.clientPath('@deepseek-ai/dsh-client-ui-user-questions')) return
    const {agent} = entry
    const loader = agent.ctx.get('loader')
    if (!loader?.import) return
    let appendPluginRecord
    try {
      const session = await loader.import('@deepseek-ai/dsh-session')
      appendPluginRecord = session.appendPluginRecord ?? (await loader.import('@deepseek-ai/dsh-session-store')).appendPluginRecord
    } catch (error) {
      ctx.logger?.warn?.('formal-gates-dsh: session records unavailable: ' + String(error))
      return
    }
    if (typeof appendPluginRecord !== 'function') return
    return ({session, body, receipt}, signal) => {
      signal.throwIfAborted()
      if (disposed || displayModules !== modules || connections.get(agent) !== entry ||
          session !== agent.id || ctx.get('agents')?.get(session) !== agent) {
        throw new Error('当前确认已经失去原 DSH 主对话连接。')
      }
      if (typeof body !== 'string' || !body || typeof receipt !== 'string' || !receipt) {
        throw new Error('当前确认缺少原正文或回执。')
      }
      // Only the visible Web component returns the receipt. The record stays off the model surface.
      appendPluginRecord(agent.session, 'plugin:' + confirmationMetadata, {session, body, receipt})
      return {ok: true}
    }
  }
  const open = async entry => {
    const form = nativeForms(entry)
    const display = form && await displayFor(entry)
    const client = controlClient(binary, dshHome, entry.child, form, entry.wake, display)
    try {
      await initializeControl(client, Boolean(entry.child), Boolean(form), true, display)
      entry.client = client
      return client
    } catch (error) {
      client.close()
      throw error
    }
  }
  const connect = async entry => {
    if (entry.client && !entry.client.isClosed()) return entry.client
    entry.connecting ??= open(entry).finally(() => { entry.connecting = undefined })
    return entry.connecting
  }
  ctx.effect(() => async () => {
    disposed = true
    const entries = [...connections.values()]
    connections.clear()
    await Promise.allSettled(entries.map(async entry => {
      closeWorkspaceAuthority(entry)
      await entry.connecting
      entry.client?.close()
    }))
  })
  ctx.on('system-prompt/assemble', (assembly, context, next) => {
    const authority = nativeToolAuthority(context)
    if (authority) proposedSteps.set(authority.agent, authority)
    else if (context.agent && (context.toolStep || context.toolSet)) proposedSteps.delete(context.agent)
    return next()
  })
  ctx.on('agent/pre-step', async (event, next) => {
    if (headerOf(event.agent)?.parentSession) return next()
    const proposed = proposedSteps.get(event.agent)
    proposedSteps.delete(event.agent)
    const decision = await next()
    if (decision?.kind !== 'enter' || event.signal.aborted || disposed) return decision
    const authority = proposed?.signal === event.signal ? nativeToolAuthority(proposed) : undefined
    const entry = await connectionFor({agent: event.agent})
    const continuation = entry.continuation
    const claimed = continuation?.messageId && event.messages.some(message => message.id === continuation.messageId)
    const quiet = claimed && continuationOnly(event, continuation.messageId)
    if (quiet && !authority) return decision
    const roots = new Set(quiet ? [] : [headerOf(event.agent)?.cwd])
    if (authority && continuation && (!continuation.messageId || claimed)) {
      for (const root of continuation.roots) roots.add(root)
      entry.continuation = undefined
    }
    const client = await connect(entry)
    const meta = await toolMetadata(entry, event.signal)
    const responses = await Promise.all([...roots].map(root => client.request('tools/call', {name: 'worker', arguments: {operation: 'operations', root, parent: event.agent.id},
      _meta: meta}, event.signal, undefined, undefined, authority)))
    const feedback = []
    for (const response of responses) {
      if (response.isError) throw new Error(response.content?.map(block => block.text ?? '').join('\n') || 'Original execution projection failed')
      if (quiet || decision.messages.length) {
        feedback.push(...await deliverWorkflowFeedback(entry, response, ctx, quiet ? undefined : event))
      }
    }
    return feedback.length ? {...decision, messages: [...decision.messages, ...feedback]} : decision
  }, {prepend: true})
  tools = tools.map(tool => {
    const definition = {
      name: tool.name,
      description: tool.description,
      parameters: tool.inputSchema,
      output: {
        schema: { type: 'object' },
        render(_args, result) {
          return result.content
        },
        presentationMeta(_args, result) {
          return {content: result.content}
        },
      },
      presentResult(_args, result) {
        return Array.isArray(result.meta?.content) ? { card: 'generic', content: result.meta.content } : undefined
      },
      async execute(args, exec) {
        if (!exec.agent) {
          throw new Error('formal-gates confirmation requires the live root agent')
        }
        const root = tool.name !== 'worker' && tool.inputSchema.properties?.root ? headerOf(exec.agent)?.cwd : undefined
        exec.signal?.throwIfAborted()
        const entry = await connectionFor(exec)
        const control = exec.agent === entry.agent ? await nativeControls(exec) : undefined
        const client = await connect(entry)
        const meta = await toolMetadata(entry, exec.signal, exec, control)
        return client.request('tools/call', {name: tool.name, arguments: {...(root && !args?.material ? {root} : {}), ...args}, _meta: meta}, exec.signal, control, exec.token, nativeToolAuthority(exec))
      },
    }
    const remove = ctx.tools.register(definition)
    ctx.effect(() => remove)
    return definition
  })
  ctx.on('tools/execute', async (exec, next) => {
    const owned = tools.includes(ctx.tools.getAll ? exec.definition : ctx.tools.get(exec.name, exec.agent, exec.toolSet))
    const result = await next()
    if (!owned || result.isError || result.value?.isError !== true) return result
    return {
      isError: true,
      error: {message: result.value.content.map(block => block.text ?? '').join('\n')},
      content: result.content,
      meta: result.value,
      ...(result.additionalContexts === undefined ? {} : {additionalContexts: result.additionalContexts}),
    }
  })
}

export function apply(ctx, config = {}) {
  const warn = typeof ctx.logger && typeof ctx.logger.warn === 'function'
    ? (message) => ctx.logger.warn(message)
    : () => {}
  const binary = JSON.parse(readFileSync(new URL('./launcher.json', import.meta.url), 'utf8'))
  const timeoutMs = Number(config.timeoutMs) || DEFAULT_TIMEOUT_MS
  const dshHome = typeof config.dshHome === 'string' && config.dshHome.trim() !== '' ? config.dshHome : undefined

  ctx.on('tools/pre-execute', async (exec, next) => {
    try {
      const result = await runBinary(binary, ['hook', 'decide', '--provider', config.provider], payloadFor(ctx, exec), exec.signal, timeoutMs, dshHome)
      const decision = parseDecision(result)
      if (denyDecision(decision)) {
        return { kind: 'deny', reason: denyReason(decision) }
      }
      if (result.error || (typeof result.code === 'number' && result.code !== 0)) {
        warn('formal-gates-dsh: PreToolUse hook failed: ' + (result.error || result.stderr || result.code))
      }
    } catch (error) {
      warn('formal-gates-dsh: PreToolUse hook failed: ' + String(error))
    }
    return next()
  })
  ctx.inject(['tools'], (control) => registerControlTools(control, binary, dshHome, config.provider))
}
