import { spawn } from 'node:child_process'
import { join } from 'node:path'
import { homedir } from 'node:os'
import { createInterface } from 'node:readline'
import { writeFileSync, renameSync } from 'node:fs'
import { isAbsolute } from 'node:path'
import { createHash, randomUUID } from 'node:crypto'

export const name = 'formal-gates-dsh'

const DEFAULT_TIMEOUT_MS = 30000

function headerOf(agent) {
  return agent && agent.session && agent.session.header ? agent.session.header : undefined
}

function transcriptPath(ctx, agent) {
  const header = headerOf(agent)
  if (!header) return ''
  try {
    const persistence = ctx && typeof ctx.get === 'function' ? ctx.get('sessionPersistence') : undefined
    const located = persistence && typeof persistence.locate === 'function' ? persistence.locate(header) : undefined
    return located && typeof located.path === 'string' ? located.path : ''
  } catch (error) {
    return ''
  }
}

function normalizeArguments(args) {
  if (typeof args !== 'string') return args ?? {}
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
  return {
    session_id: header && typeof header.id === 'string' ? header.id : '',
    transcript_path: transcriptPath(ctx, agent),
    cwd: header && typeof header.cwd === 'string' ? header.cwd : process.cwd(),
    hook_event_name: 'PreToolUse',
    tool_name: exec.name,
    // DSH 的 tools/pre-execute 可能把 arguments 作为 JSON 字符串传入；
    // formal-gates hook 决策器只从对象字段提取 command/file_path，因此先归一化。
    tool_input: normalizeArguments(exec.arguments),
    tool_use_id: exec.callId,
    ...(agent && header && (header.origin === 'subagent' || (typeof header.delegationDepth === 'number' && header.delegationDepth > 0)) ? { agent_id: header.id } : {}),
    ...(header?.parentSession ? { parent_session_id: header.parentSession } : {}),
  }
}

function denyDecision(decision) {
  if (!decision || typeof decision !== 'object') return false
  return decision.permissionDecision === 'deny'
}

function denyReason(decision) {
  if (!decision || typeof decision !== 'object') return ''
  return decision.permissionDecisionReason ||
    decision.reason ||
    'blocked by formal-gates hook'
}

function runBinary(binary, args, payload, signal, timeoutMs, dshHome) {
  return new Promise((resolve) => {
    let settled = false
    let stdout = ''
    let stderr = ''
    const child = spawn(binary, args, {
      windowsHide: true,
      stdio: ['pipe', 'pipe', 'pipe'],
      env: typeof dshHome === 'string' && dshHome !== '' ? { ...process.env, DSH_HOME: dshHome } : process.env,
    })
    const finish = (result) => {
      if (settled) return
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
  if (result.error || result.stdout === undefined) return undefined
  try {
    const text = String(result.stdout).trim()
    if (!text) return undefined
    return JSON.parse(text)
  } catch (error) {
    return undefined
  }
}

function stableLauncherPath() {
  const home = process.env.HOME || process.env.USERPROFILE || homedir()
  if (process.platform === 'win32') {
    const localAppData = process.env.LOCALAPPDATA || join(home, 'AppData', 'Local')
    return join(localAppData, 'formal-gates', 'bin', 'formal-gates.exe')
  }
  return join(home, '.local', 'bin', 'formal-gates')
}

function nativeChildren(exec, pluginOwner) {
  const parent = exec.agent
  const scope = parent?.ctx
  const service = name => scope?.get?.(name)
  const subagents = service('subagents')
  const agents = service('agents')
  const query = service('sessionQuery')
  const persistence = service('sessionPersistence')
  const presets = service('permissionPresets')
  if (!subagents?.startActivation || !subagents.prompt || !subagents.interrupt || !subagents.list || !subagents.getProvider || !agents?.isOwnedBy || !query?.observeSession || !persistence?.stat || !presets?.current || !presets.resolve || !presets.set || agents.get(parent.id) !== parent) return undefined
  const digest = text => 'sha256:' + createHash('sha256').update(text).digest('hex')
  const bundle = (agent, catalog, preset) => {
    if (preset === 'custom') {
      const state = agent.ctx.get('sessionProjections')?.stateOf(agent.session, 'permissions')
      const shell = agent.ctx.get('shell')
      const approval = agent.ctx.get('approval')
      if (!state || shell?.sandboxMode === undefined || !approval?.config) throw new Error('HOST_CHILD_PERMISSION_UNAVAILABLE: the native custom permission bundle is unavailable')
      return { sandbox: state.sandbox ?? shell.sandboxMode, approval: state.approval ?? approval.config.policy ?? 'ask' }
    }
    const value = catalog.resolve(preset)
    return { sandbox: value.sandbox, approval: value.approval }
  }
  const same = (a, b) => a.sandbox === b.sandbox && a.approval === b.approval
  const snapshot = (reference, source) => {
    const header = source.header
    if (header.id !== reference.session || header.parentSession !== parent.id || header.origin !== 'subagent' || header.isSeeded || source.inheritedEventCount !== 0) throw new Error('DSH child native lineage differs from its original reservation')
    const events = source.events ?? source.snapshotEvents()
    const descriptor = events.find(event => event.type === 'subagent/descriptor')
    if (descriptor?.data?.version !== 3 || descriptor.data.mode !== 'continuable') throw new Error('DSH child has no supported native continuable descriptor')
    const inputMatches = message => message?.content?.length === 1 && message.content[0].type === 'text' && digest(message.content[0].text) === reference.inputDigest
    let turn, selected, ended = false, accepted = false, boundary = events.length
    for (const event of events) {
      if (event.type === 'turn/start') turn = event.data.turn
      if (event.type === 'user/message' && inputMatches(event.data)) {
        if (selected !== undefined) throw new Error('DSH original native input was accepted more than once')
        selected = turn
        accepted = true
      }
      if (event.type === 'agent/inbox/spliced' && event.data.inserted?.some(inputMatches)) accepted = true
      if (event.type === 'turn/end' && event.data.turn === selected) { ended = true; boundary = event.seq + 1; break }
    }
    const usage = []
    turn = undefined
    for (const event of events.slice(0, boundary)) {
      if (event.type === 'turn/start') turn = event.data.turn
      if (turn === selected && selected !== undefined && ['assistant/message', 'assistant/attempt', 'compaction/summary'].includes(event.type)) usage.push({ sessionId: header.id, event })
      if (event.type === 'turn/end') turn = undefined
    }
    const records = [{ header, inheritedEventCount: source.inheritedEventCount }, ...events.slice(0, boundary).map(event => ({ sessionId: header.id, event }))]
    const publish = (path, value) => {
      const temporary = path + '.' + randomUUID() + '.tmp'
      writeFileSync(temporary, value.map(record => JSON.stringify(record)).join('\n') + '\n', { mode: 0o600 })
      renameSync(temporary, path)
    }
    publish(reference.usageTranscript, usage)
    publish(reference.transcript, records)
    return { found: true, accepted, turn: selected, terminal: ended }
  }
  const observe = async (reference, signal) => {
    const live = agents.get(reference.session)
    if (live) {
      if (!agents.isOwnedBy(live.id, parent)) throw new Error('DSH child is owned by another actual parent')
      return snapshot(reference, live.session)
    }
    if (await persistence.stat(reference.session, { signal }) === undefined) return { found: false, accepted: false }
    const observation = await query.observeSession(reference.session, { signal, projectionMode: 'none' })
    try { return snapshot(reference, observation) } finally { observation[Symbol.dispose]() }
  }
  return async (params, signal) => {
    signal.throwIfAborted()
    const reference = params.reference
    if (!reference || reference.provider !== 'deepseek-harness' || reference.parent !== parent.id || !isAbsolute(params.directory) || reference.transcript !== join(params.directory, 'native-session.jsonl') || reference.usageTranscript !== join(params.directory, 'native-events.jsonl') || digest(params.prompt) !== reference.inputDigest) throw new Error('DSH native child request differs from its original parent/input/evidence binding')
    if (agents.get(parent.id) !== parent) throw new Error('DSH original parent is no longer live')
    if (params.operation === 'observe') return observe(reference, signal)
    if (params.operation === 'interrupt') {
      subagents.interrupt(reference.session, { kind: 'ancestor', agent: parent })
      return observe(reference, signal)
    }
    if (params.operation !== 'start' && params.operation !== 'continue') throw new Error('Unsupported DSH native child operation')
    const current = await observe(reference, signal)
    if (current.accepted) {
      const live = agents.get(reference.session)
      if (!current.terminal && (!live || live.status === 'idle')) throw new Error('HOST_CHILD_RESUME_UNAVAILABLE: the original native input is already accepted but parked; this DSH runtime has no public resume-without-new-input operation')
      return current
    }
    const preset = presets.current(parent.session)
    const inherited = bundle(parent, presets, preset)
    let setSandboxMode, setApprovalPolicy
    if (preset === 'custom') {
      const loader = service('loader')
      if (!loader?.import) throw new Error('HOST_CHILD_PERMISSION_UNAVAILABLE: the native permission initialization setters are unavailable')
      const [sandbox, approval] = await Promise.all([loader.import('@deepseek-ai/dsh-sandbox-policy'), loader.import('@deepseek-ai/dsh-user-approval')])
      setSandboxMode = sandbox.setSandboxMode
      setApprovalPolicy = approval.setApprovalPolicy
      if (typeof setSandboxMode !== 'function' || typeof setApprovalPolicy !== 'function') throw new Error('HOST_CHILD_PERMISSION_UNAVAILABLE: the native permission initialization setters are unavailable')
    }
    const configure = ({ agent }) => {
      if (agent.id !== reference.session) return
      if (agent.session.header.parentSession !== parent.id || !agents.isOwnedBy(agent.id, parent)) throw new Error('DSH creation scope does not own this native child')
      const childPresets = agent.ctx.get('permissionPresets')
      if (preset === 'custom') {
        const actual = bundle(agent, childPresets, childPresets.current(agent.session))
        if (actual.sandbox !== inherited.sandbox) setSandboxMode(agent.session, inherited.sandbox)
        if (actual.approval !== inherited.approval) setApprovalPolicy(agent.session, inherited.approval)
      } else {
        if (!same(bundle(agent, childPresets, preset), inherited)) throw new Error('DSH parent and child permission catalogs differ')
        childPresets.set(agent.session, preset)
      }
      if (!same(bundle(agent, childPresets, childPresets.current(agent.session)), inherited)) throw new Error('DSH actual child permission differs from its parent')
      agent.ctx.tools.restrict({ allow: ['worker'] })
      // Synchronous native events publish original facts before the next tool.
      const remove = agent.ctx.on('session/event', (session) => {
        if (session.header.id === reference.session && snapshot(reference, session).terminal) remove()
      })
      agent.ctx.effect(() => remove)
      snapshot(reference, agent.session)
    }
    const remove = pluginOwner.on('agent/created', configure)
    try {
      if (current.found) {
        const live = agents.get(reference.session)
        if (live) configure({ agent: live })
        await subagents.prompt({ requestId: reference.inputDigest, parentSessionId: parent.id, childSessionId: reference.session, mode: 'continuable', delivery: 'queue', content: [{ type: 'text', text: params.prompt }] }, signal)
      } else {
        const providers = subagents.list().map(name => subagents.getProvider(name)).filter(provider => provider && !provider.inheritsParentContext && typeof provider.prepareContinuable === 'function' && provider.capabilities?.agentOptions)
        if (providers.length !== 1) throw new Error('DSH requires one native fresh-child provider with model selection support')
        const agentOptions = {}
        if (params.model) {
          const selection = JSON.parse(params.model)
          if (!Array.isArray(selection) || selection.length !== 2 || selection.some(value => typeof value !== 'string' || !value)) throw new Error('DSH model must preserve its native provider/model pair')
          agentOptions.provider = selection[0]; agentOptions.model = selection[1]
        }
        if (params.reasoningEffort) agentOptions.reasoningEffort = params.reasoningEffort
        const activation = await subagents.startActivation({ provider: providers[0].name, childId: reference.session, label: params.label, request: { parent, prompt: [{ type: 'text', text: params.prompt }], cwd: params.workspace, agentOptions }, signal, delivery: 'caller' })
        if (activation.childId !== reference.session || !activation.messageId) throw new Error('DSH native start did not preserve the reserved child and accepted message')
        activation.result.catch(error => scope.logger?.warn(String(error)))
      }
      return await observe(reference, signal)
    } finally { remove() }
  }
}

function nativeForms(exec) {
  const agent = exec.agent
  const service = agent?.ctx?.get('userQuestions')
  if (typeof service?.ask !== 'function') return undefined
  return async (params, signal) => {
    const schema = params?.requestedSchema
    if (params?.mode && params.mode !== 'form' || schema?.type !== 'object' || !schema.properties || typeof schema.properties !== 'object') throw new Error('DSH native form requires an object schema')
    const required = new Set(schema.required ?? [])
    const fields = Object.entries(schema.properties)
    if (!fields.length) throw new Error('DSH business forms require original input fields')
    const definitions = fields.map(([id, field], index) => {
      const suggestions = field?.items?.['x-openai-suggestions']
      if (field?.type === 'array' && field.items?.type === 'string' && Array.isArray(suggestions)) {
        if (suggestions.some(option => typeof option?.const !== 'string' || typeof option.title !== 'string')) throw new Error('DSH native form suggestions are invalid')
        const values = suggestions.map(option => option.const)
        const options = suggestions.map((option, i) => ({ label: `${i + 1}: ${option.title}` }))
        return { id, field, values, question: { id, question: `${index ? '' : params.message + '\n'}${field.title ?? id}`, ...(field.description ? { detail: field.description } : {}), options, multiSelect: true } }
      }
      if (!['string', 'boolean', 'integer', 'number'].includes(field?.type)) throw new Error('DSH native form has an unsupported field type')
      const values = field.enum ?? (field.type === 'boolean' ? [true, false] : undefined)
      if (values && !Array.isArray(values)) throw new Error('DSH native form choices are invalid')
      let options = values?.map((value, i) => ({ label: `${i + 1}: ${field.enumNames?.[i] ?? value}` }))
      const empty = required.has(id) ? field.type === 'string' && !values && !field.minLength : true
      if (empty) (options ??= []).push({ label: required.has(id) ? 'Empty text' : 'Leave empty' })
      return { id, field, values, empty, question: { id, question: `${index ? '' : params.message + '\n'}${field.title ?? id}`, ...(field.description ? { detail: field.description } : {}), ...(options ? { options } : {}) } }
    })
    signal.throwIfAborted()
    let response
    try { response = await service.ask({ agent, questions: definitions.map(item => item.question), signal }) }
    catch (error) { if (error?.code === 'ASK_CANCELLED') return { action: 'cancel' }; throw error }
    signal.throwIfAborted()
    if (!Array.isArray(response?.answers) || response.answers.length !== fields.length || new Set(response.answers.map(item => item.id)).size !== fields.length) throw new Error('DSH native form answer does not name its original fields')
    const content = {}
    for (const { id, field, values, empty, question } of definitions) {
      const answer = response.answers.find(item => item.id === id)
      if (!answer || !Array.isArray(answer.selected)) throw new Error('DSH native form answer does not match its original field')
      if (field.type === 'array') {
        const selected = answer.selected.map(label => {
          const index = question.options.findIndex(option => option.label === label)
          if (index < 0) throw new Error('DSH native form selected an undeclared option')
          return values[index]
        })
        if (answer.custom !== undefined) {
          if (typeof answer.custom !== 'string') throw new Error('DSH native form text has the wrong type')
          selected.push(answer.custom)
        }
        content[id] = selected
        continue
      }
      if (answer.selected.length > 1) throw new Error('DSH native form answer does not match its original field')
      if (empty && answer.selected[0] === question.options.at(-1).label) {
        if (required.has(id)) content[id] = ''
        continue
      }
      if (values && answer.selected.length === 1) {
        const index = question.options.findIndex(option => option.label === answer.selected[0])
        if (index < 0 || index >= values.length) throw new Error('DSH native form selected an undeclared option')
        content[id] = values[index]
      } else if (typeof answer.custom === 'string') {
        const value = field.type === 'string' ? answer.custom : JSON.parse(answer.custom)
        if (values && !values.includes(value) || field.type === 'boolean' && typeof value !== 'boolean' || ['integer', 'number'].includes(field.type) && (typeof value !== 'number' || !Number.isFinite(value)) || field.type === 'integer' && !Number.isSafeInteger(value)) throw new Error('DSH native form answer has the wrong primitive type')
        content[id] = value
      } else if (required.has(id)) throw new Error('DSH native form omitted a required answer')
    }
    return { action: 'accept', content }
  }
}

async function nativeControls(exec) {
  const scope = exec.agent?.ctx
  const loader = scope?.get('loader')
  if (typeof scope?.get('tools')?.executable !== 'function' || typeof loader?.import !== 'function' || typeof exec.token !== 'symbol' || !exec.rootCallId) return undefined
  let ToolExecutionPipeline
  try { ({ ToolExecutionPipeline } = await loader.import('@deepseek-ai/dsh-tools/pipeline')) }
  catch { return undefined }
  if (typeof ToolExecutionPipeline !== 'function') return undefined
  const pipeline = new ToolExecutionPipeline(scope)
  return async (params, signal) => {
    signal.throwIfAborted()
    const native = typeof params?.material === 'string' && params.material.length > 0
    if (!params || typeof params.root !== 'string' || !Number.isSafeInteger(params.run) || params.run < 1 || typeof params.summary !== 'string' || (native ? params.candidate !== undefined : !Number.isSafeInteger(params.candidate) || params.candidate < 1)) throw new Error('Invalid original control operation')
    const prepared = await pipeline.prepare({ name: native ? 'confirm_native' : 'confirm_control', arguments: params, agent: exec.agent, parent: exec.token, rootCallId: exec.rootCallId, callId: `${exec.callId}:control:${randomUUID()}`, ...(exec.toolSet === undefined ? {} : { toolSet: exec.toolSet }), signal })
    const outcome = prepared.kind === 'dispatch' ? await pipeline.dispatch(prepared.exec) : prepared
    const result = await pipeline.complete(prepared.exec, outcome)
    for (const context of result.additionalContexts ?? []) exec.deferContext(context)
    if (result.concludesTurn) exec.concludeTurn()
    if (result.isError || result.value?.isError) throw new Error(result.error?.message ?? 'The host did not complete the original control operation')
    return result.value
  }
}

function controlClient(binary, dshHome, nativeChild, nativeForm, nativeControl) {
  const child = spawn(binary, ['workflow', 'serve'], {
    windowsHide: true,
    stdio: ['pipe', 'pipe', 'pipe'],
    env: dshHome ? { ...process.env, DSH_HOME: dshHome } : process.env,
  })
  const pending = new Map()
  const reverse = new Map()
  let counter = 0
  let closed = false
  let stderr = ''
  const fail = (error) => {
    for (const waiter of pending.values()) waiter.reject(error)
    pending.clear()
    for (const controller of reverse.values()) controller.abort()
    reverse.clear()
  }
  const send = (message) => {
    if (!closed) child.stdin.write(JSON.stringify({ jsonrpc: '2.0', ...message }) + '\n')
  }
  child.stderr.on('data', (chunk) => { stderr += chunk })
  child.on('error', fail)
  child.on('close', () => { closed = true; fail(new Error(stderr || 'formal-gates control service closed')) })
  child.stdin.on('error', fail)
  const lines = createInterface({ input: child.stdout })
  lines.on('line', async (line) => {
    try {
      const message = JSON.parse(line)
      if (message.method) {
        if (message.method === 'notifications/cancelled') {
          reverse.get(message.params?.requestId)?.abort()
          return
        }
        if (message.method === 'ping') {
          if (message.id !== undefined) send({ id: message.id, result: {} })
          return
        }
        if (message.method === 'formal-gates/nativeChild' && nativeChild && message.id !== undefined) {
          const controller = new AbortController()
          reverse.set(message.id, controller)
          try { send({ id: message.id, result: await nativeChild(message.params, controller.signal) }) }
          catch (error) { send({ id: message.id, error: { code: -32000, message: String(error.message ?? error) } }) }
          finally { reverse.delete(message.id) }
          return
        }
        const formMethod = message.method === 'elicitation/create' || message.method === 'openai/elicitation/create'
        if ((formMethod && nativeForm || message.method === 'formal-gates/nativeControl' && nativeControl) && message.id !== undefined) {
          const controller = new AbortController()
          reverse.set(message.id, controller)
          try {
            const callback = formMethod ? nativeForm : nativeControl
            const result = await callback(message.params, controller.signal)
            if (!controller.signal.aborted) send({ id: message.id, result })
          } catch (error) {
            if (!controller.signal.aborted) send({ id: message.id, error: { code: -32000, message: String(error.message ?? error) } })
          } finally { reverse.delete(message.id) }
          return
        }
        if (message.id !== undefined) send({ id: message.id, error: { code: -32601, message: 'Unsupported host request' } })
        return
      }
      const waiter = pending.get(message.id)
      if (!waiter) return
      pending.delete(message.id)
      if (message.error) waiter.reject(new Error(message.error.message))
      else waiter.resolve(message.result)
    } catch (error) {
      fail(error)
    }
  })
  return {
    request(method, params, signal) {
      return new Promise((resolve, reject) => {
        const id = ++counter
        let onAbort = null
        // settle removes the abort listener with the request so completed
        // closures never outlive their call on the signal.
        const settle = (fn, value) => {
          if (onAbort) signal.removeEventListener('abort', onAbort)
          pending.delete(id)
          fn(value)
        }
        pending.set(id, { resolve: (v) => settle(resolve, v), reject: (e) => settle(reject, e) })
        // A request-scoped abort sends the cancellation notification with the
        // exact request ID and detaches only this call's promise; the client
        // and the service it talks to keep running for other calls.
        if (signal && typeof signal.addEventListener === 'function') {
          if (signal.aborted) {
            pending.delete(id)
            reject(new Error('formal-gates request cancelled'))
            return
          }
          onAbort = () => {
            if (!pending.has(id)) return
            pending.delete(id)
            send({ method: 'notifications/cancelled', params: { requestId: id } })
            reject(new Error('formal-gates request cancelled'))
          }
          signal.addEventListener('abort', onAbort, { once: true })
        }
        send({ id, method, params })
      })
    },
    notify(method) { send({ method }) },
    isClosed() { return closed },
    close() { closed = true; fail(new Error('formal-gates confirmation cancelled')); lines.close(); child.kill() },
  }
}

async function initializeControl(client, nativeChild = false, nativeForm = false, nativeControl = false) {
  const experimental = { ...(nativeChild ? { 'formal-gates/nativeChild': { provider: 'deepseek-harness', version: 1 } } : {}), ...(nativeControl ? { 'formal-gates/nativeControl': { provider: 'deepseek-harness', version: 1 } } : {}) }
  const capabilities = { ...(Object.keys(experimental).length ? { experimental } : {}), ...(nativeForm ? { elicitation: { form: {} }, extensions: { 'openai/elicitation': { form: {} } } } : {}) }
  await client.request('initialize', { protocolVersion: '2025-06-18', capabilities, clientInfo: { name: 'formal-gates-dsh', version: '1' } })
  client.notify('notifications/initialized')
}

async function registerControlTools(ctx, binary, dshHome, provider) {
  const discovery = controlClient(binary, dshHome)
  let tools
  try {
    await initializeControl(discovery)
    tools = (await discovery.request('tools/list', {})).tools
  } finally {
    discovery.close()
  }
  // The configure tool owns long-lived panel windows, so its control client
  // is cached per project for the plugin lifetime: a request abort detaches
  // the call without killing the service that owns the user's window.
  const configureClients = new Map()
  const cachedConfigureClient = async (root) => {
    const key = root || ''
    let entry = configureClients.get(key)
    let client = entry ? await entry : null
    if (client && !client.isClosed()) return client
    configureClients.delete(key)
    if (client) client.close()
    client = controlClient(binary, dshHome)
    entry = initializeControl(client)
      .then(() => client)
      .catch((error) => {
        configureClients.delete(key)
        client.close()
        throw error
      })
    configureClients.set(key, entry)
    return entry
  }
  const closeCachedClients = () => {
    for (const entry of configureClients.values()) entry.then((client) => client.close(), () => {})
    configureClients.clear()
  }
  ctx.effect(() => closeCachedClients)
  const presentationRoutes = (result) => {
    const routes = []
    const visit = (view) => {
      if (!view || typeof view !== 'object') return
      if (Array.isArray(view.feedbackSources) && view.feedbackSources.length) {
        routes.push(view.feedbackSources.map(source => ({ source })))
      }
      for (const child of view.children ?? []) visit(child)
    }
    visit(result.structuredContent)
    return routes
  }
  const nativeReplies = (result) => {
    const replies = []
    const visit = (view) => {
      if (!view || typeof view !== 'object') return
      if (view.userReply) replies.push(view.userReply)
      for (const child of Array.isArray(view.children) ? view.children : Object.values(view.children ?? {})) visit(child)
    }
    visit(result.structuredContent)
    return replies
  }
  const replyObservation = async (exec, identity) => {
    try {
      const query = ctx && typeof ctx.get === 'function' ? ctx.get('sessionQuery') : undefined
      if (!identity.session_id || !exec.callId || typeof query?.readSession !== 'function') return undefined
      const source = await query.readSession(identity.session_id)
      if (source.session?.id !== identity.session_id || !Array.isArray(source.events)) return undefined
      const current = source.events.find(event => event.type === 'tool/call' && event.data?.callId === exec.callId && event.data?.name === exec.name)
      if (!current) return undefined
      const calls = new Map(source.events.filter(event => event.type === 'tool/call' && event.seq < current.seq && ['drive', 'confirm_control'].includes(event.data?.name)).map(event => [event.seq, event.data.callId]))
      const results = source.events.filter(event => event.type === 'tool/result' && event.seq < current.seq && event.surfaceOp === 'append' && event.sourceEventSeqs?.some(seq => calls.get(seq) === event.data?.message?.source?.callId)).map(event => event.data.message.content).filter(content => Array.isArray(content) && content.some(block => {
        try { return block.type === 'text' && JSON.parse(block.text)?.structuredContent?.userReply } catch { return false }
      }))
      return { session: identity.session_id, callId: exec.callId, results }
    } catch {
      return undefined
    }
  }
  for (const tool of tools) {
    const remove = ctx.tools.register({
      name: tool.name,
      description: tool.description,
      parameters: tool.inputSchema,
      output: {
        schema: { type: 'object' },
        render(_args, result) {
          const routes = presentationRoutes(result)
          const replies = nativeReplies(result)
          return [...result.content, ...(routes.length ? [{ type: 'text', text: 'After explaining feedback in chat or reading the original reply, select its corresponding presentation for the next call: ' + JSON.stringify(routes) }] : []), ...replies.map(userReply => ({ type: 'text', text: JSON.stringify({ structuredContent: { userReply } }) }))]
        },
        presentationMeta(_args, result) {
          return presentationRoutes(result).length || nativeReplies(result).length ? { content: result.content } : null
        },
      },
      presentResult(_args, result) {
        return Array.isArray(result.meta?.content) ? { card: 'generic', content: result.meta.content } : undefined
      },
      async execute(args, exec) {
        if (!exec.agent) throw new Error('formal-gates confirmation requires the live root agent')
        const identity = payloadFor(ctx, exec)
        const owner = { session: identity.session_id, transcript: identity.transcript_path, provider: identity.transcript_path ? provider : '' }
        const replySource = ['drive', 'confirm_control'].includes(tool.name) ? await replyObservation(exec, identity) : undefined
        const meta = { 'formal-gates/owner': owner, 'formal-gates/call-id': exec.callId, 'formal-gates/provider': provider, ...(replySource ? { 'formal-gates/reply-observation': replySource } : {}) }
        const root = headerOf(exec.agent)?.cwd
        if (tool.name === 'configure') {
          exec.signal?.throwIfAborted()
          const client = await cachedConfigureClient(root)
          return await client.request('tools/call', { name: tool.name, arguments: { ...(root ? { root } : {}), ...args }, _meta: meta }, exec.signal)
        }
        const nativeChild = nativeChildren(exec, ctx)
        const nativeForm = nativeForms(exec)
        const nativeControl = await nativeControls(exec)
        const withSignal = callback => callback && ((params, signal) => callback(params, exec.signal ? AbortSignal.any([exec.signal, signal]) : signal))
        const client = controlClient(binary, dshHome, withSignal(nativeChild), withSignal(nativeForm), withSignal(nativeControl))
        const cancel = () => client.close()
        exec.signal?.addEventListener('abort', cancel, { once: true })
        try {
          exec.signal?.throwIfAborted()
          await initializeControl(client, Boolean(nativeChild), Boolean(nativeForm), Boolean(nativeControl))
          return await client.request('tools/call', { name: tool.name, arguments: { ...(root && !args?.material ? { root } : {}), ...args }, _meta: meta })
        } finally {
          exec.signal?.removeEventListener('abort', cancel)
          client.close()
        }
      },
    })
    ctx.effect(() => remove)
  }
}

export function apply(ctx, config = {}) {
  const warn = typeof ctx.logger && typeof ctx.logger.warn === 'function'
    ? (message) => ctx.logger.warn(message)
    : () => {}
  // DSH resolves the plugin beside its home patch. Hook writes use the
  // registry-admitted stable launcher throughout upgrades and rollbacks.
  const binary = stableLauncherPath()
  const timeoutMs = Number(config.timeoutMs) || DEFAULT_TIMEOUT_MS
  const dshHome = typeof config.dshHome === 'string' && config.dshHome.trim() !== '' ? config.dshHome : undefined

  ctx.on('tools/pre-execute', async (exec, next) => {
    try {
      const result = await runBinary(binary, ['hook', 'decide', '--provider', config.provider], payloadFor(ctx, exec), exec.signal, timeoutMs, dshHome)
      const decision = parseDecision(result)
      if (denyDecision(decision)) return { kind: 'deny', reason: denyReason(decision) }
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
