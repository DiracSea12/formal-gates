const service = 'mcp__plugin_formal-gates_formal-gates__'
const jobs = new Map()
const children = new Map()
// Each run waiting for the main conversation's next drive, with its reason.
const wakes = new Map()
let parentIdle = true
let server
let loading

function replyText(result) {
  return result.text ?? result.content.filter(block => block.type === 'text').map(block => block.text).join('\n')
}

async function value($, result) {
  if (result.deny || result.isError) throw new Error(result.deny || result.text || JSON.stringify(result.content))
  const {payloads} = JSON.parse(replyText(result))
  if (!Array.isArray(payloads) || !payloads.length) throw new Error('Original workflow response payloads are missing')
  const parts = []
  for (const path of payloads) parts.push(await $.fs.read(path))
  const original = JSON.parse(parts.join(''))
  return {...original, payloads}
}

// The engine keeps the main conversation's permission mode in force.
async function parentSource($, parent) {
  const {value: permissionMode} = await $.state.get({plugin: 'engine', key: 'mode'})
  return {session: parent, permissionMode}
}

async function call($, arguments_, parent) {
  if (!server) {
    const connected = await $.mcp.connect('formal-gates')
    if (!connected.server) throw new Error(connected.reason || 'Original formal-gates MCP connection is unavailable')
    server = connected.server
  }
  return value($, await $.mcp.call(server, 'worker', {...arguments_, source: await parentSource($, parent)}))
}

async function registry($, job, id) {
  if (job.operation.parent !== await $.session.id()) throw new Error('Claude operation belongs to another original parent')
  const acknowledged = job.events.find(entry => entry.type === 'agent.spawn')?.event.agentId
  const identities = new Set([id, job.reference?.session, ...job.events.filter(entry => ['classic.SubagentStart', 'agent.spawn'].includes(entry.type)).map(entry => entry.event.agentId)].filter(Boolean))
  if (identities.size > 1) throw new Error('Claude creation acknowledgement names another child')
  id = [...identities][0]
  const waiting = acknowledged !== undefined && acknowledged === id && !job.reference && !job.events.some(entry => entry.type === 'turn.step' || entry.type === 'turn.complete')
  const all = await $.agent.list()
  if (id && all.some(agent => agent.id === id && agent.type !== job.agentType)) throw new Error('Original Claude child registry differs from its issued creation')
  const matches = all.filter(agent => agent.type === job.agentType)
  if (!matches.length && (!id || waiting)) return
  if (matches.length !== 1) throw new Error('Original registered Claude child is not uniquely observable')
  if (!matches[0].id || id && matches[0].id !== id || matches[0].parentId || matches[0].spawnedBy && matches[0].spawnedBy !== 'formal-gates') {
    throw new Error('Original Claude child registry differs from its issued creation')
  }
  if (!matches[0].spawnedBy) {
    if (waiting) return
    throw new Error('Original Claude child provenance is not observable')
  }
  return matches[0]
}

async function loadedJob(find) {
  const initial = await loading
  const job = await find()
  if (job || !initial) return job
  await initial.registrations
  return find()
}

async function childJob($, id) {
  if (!id) return
  const job = await loadedJob(async () => {
    const known = children.get(id) ?? [...jobs.values()].find(job => job.events.some(entry => entry.type === 'classic.SubagentStart' && entry.event.agentId === id))
    if (known) return known
    const agent = (await $.agent.list()).find(agent => agent.id === id)
    return [...jobs.values()].find(job => job.agentType === agent?.type)
  })
  if (job) {
    if (job.operation.parent !== await $.session.id()) throw new Error('Claude operation belongs to another original parent')
    await job.writes
  }
  return job
}

function reference(job, agent) {
  const known = job.reference
  const starts = job.events.filter(entry => entry.type === 'classic.SubagentStart')
  let original
  if (starts.length) {
    if (starts.length !== 1) throw new Error('Original Claude creation hook is not unique')
    original = starts[0].event.hook
    if (original.session_id !== job.operation.parent || original.agent_id !== agent.id || original.agent_type !== job.agentType) {
      throw new Error('Claude creation hook differs from its original parent and child')
    }
  }
  if (known) {
    if (known.provider !== 'claude-code' || known.session !== agent.id || known.parent !== job.operation.parent || known.agentType !== job.agentType) {
      throw new Error('Claude handle differs from its original registered child')
    }
    return known
  }
  if (!original) return {}
  const transcript = original.transcript_path.endsWith('/agent-' + agent.id + '.jsonl') || original.transcript_path.endsWith('\\agent-' + agent.id + '.jsonl')
    ? original.transcript_path : original.transcript_path.replace(/\.jsonl$/, '') + '/subagents/agent-' + agent.id + '.jsonl'
  return {provider: 'claude-code', session: agent.id, parent: job.operation.parent, transcript,
    usageTranscript: job.operation.directory + '/native-events.jsonl', agentType: job.agentType}
}

async function record($, job, type, event) {
  const row = JSON.parse(JSON.stringify({type, event}))
  job.events.push(row)
  job.writes = job.writes.then(async () => {
    const saved = await nativeEvidence($, job, {event: row, offset: job.eventOffset}, job.operation.directory + '/native-events.jsonl')
    job.eventOffset = saved.offset
  })
  await job.writes
}

async function nativeEvidence($, job, evidence, source) {
  const operation = job.operation
  const response = await call($, {operation: 'record', root: operation.request.engine.root,
    runId: operation.execution.runId, execution: operation.execution,
    arguments: {requestDigest: operation.requestDigest, ...evidence}}, operation.parent)
  if (response.error) throw new Error(response.error)
  if (response.result?.source !== source) throw new Error('Original Claude evidence source differs from its issued location')
  return response.result
}

async function fact($, job, kind, agent, event = {}, detail = {}) {
  const native = {session: await $.session.id(), agent, event, ...detail.native}
  const observation = {execution: job.operation.execution, requestDigest: job.operation.requestDigest,
    kind, reference: detail.reference ?? {provider: 'claude-code', payload: reference(job, agent)}, ...detail}
  delete observation.native
  const bytes = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(JSON.stringify({observation, native})))
  const hash = [...new Uint8Array(bytes)].map(value => value.toString(16).padStart(2, '0')).join('')
  observation.eventId = job.operation.execution.executionId + ':sha256:' + hash
  const sourceId = kind === 'start-failed' ? 'start' :
    kind === 'stop-accepted' && detail.stopDelivery ? 'stop-' + detail.stopDelivery : hash
  observation.source = job.operation.directory + '/native-observation-' + sourceId + '.json'
  await nativeEvidence($, job, {observation: {...observation, native}}, observation.source)
  return observation
}

async function report($, operation, observation, delivery = {}) {
  if (observation?.kind !== 'ended') return reportObservation($, operation, observation, delivery)
  const job = jobs.get(operation.locator)
  if (!job) return {result: {}}
  const reports = job.terminalReports ??= new Map()
  const pending = reports.get(observation.eventId)
  if (pending) {
    // The original consumer owns the application's operations and error feedback.
    await Promise.allSettled([pending])
    return {result: {}}
  }
  const promise = reportObservation($, operation, observation, delivery)
  reports.set(observation.eventId, promise)
  try {
    return await promise
  } finally {
    reports.delete(observation.eventId)
    if (!reports.size) delete job.terminalReports
  }
}

async function reportObservation($, operation, observation, delivery) {
  const response = await call($, {operation: 'observe', execution: operation.execution,
    observation, root: operation.request.engine.root, runId: operation.execution.runId,
    ...delivery}, operation.parent)
  const job = jobs.get(operation.locator)
  const binding = response.result?.binding
  if (job && !response.error && binding) {
    if (binding.released) {
      for (const [id, child] of children) if (child === job) children.delete(id)
      jobs.delete(operation.locator)
    } else {
      if (binding.reference?.provider) await remember($, {...operation, reference: binding.reference})
      if (binding.running && job.reference?.session) children.set(job.reference.session, job)
    }
  }
  return response
}

async function remember($, operation, parent) {
  if (operation.parent !== (parent ?? await $.session.id())) throw new Error('Claude operation belongs to another original parent')
  let job = jobs.get(operation.locator)
  if (job && job.operation.execution.executionId !== operation.execution.executionId) throw new Error('Claude native locator belongs to another execution')
  if (!job) {
    job = {operation, agentType: 'formal-gates:' + operation.locator,
      events: [], commands: new Set(), writes: Promise.resolve()}
    jobs.set(operation.locator, job)
    job.writes = (async () => {
      const path = operation.directory + '/native-events.jsonl'
      const original = await nativeEvidence($, job, {read: 'events'}, path)
      if (original.text !== undefined) job.events = original.text.split('\n').filter(Boolean).map(line => JSON.parse(line))
      job.eventOffset = original.offset ?? 0
      const spec = {name: operation.locator, description: 'Execute the issued workflow action',
        prompt: 'Perform the workflow action issued in the first message. Managed worker tools bind automatically to the registered native caller.',
        background: true, omitClaudeMd: true}
      if (!operation.request.nativeCommands) spec.tools = [service + 'worker']
      if (operation.choice.model) spec.model = operation.choice.model
      if (operation.choice.reasoningEffort) spec.effort = operation.choice.reasoningEffort
      const registered = await $.agent.register(spec)
      if (registered.agent !== job.agentType) throw new Error(registered.deny || 'Claude registration differs from its issued native type')
    })()
  }
  await job.writes
  const original = operation.reference
  if (original?.provider) {
    const known = original.payload
    if (original.provider !== 'claude-code' || known?.provider !== 'claude-code' || !known.session ||
        known.parent !== operation.parent || known.agentType !== job.agentType || job.reference && JSON.stringify(job.reference) !== JSON.stringify(known)) {
      throw new Error('Claude operation changes its original registered child')
    }
    job.reference = known
  }
  job.operation = operation
  return job
}

async function observe($, job) {
  if (!job.reference) {
    const rejected = await nativeEvidence($, job, {read: 'start-failed'}, job.operation.directory + '/native-observation-start.json')
    if (rejected.text !== undefined) {
      const {native, ...observation} = JSON.parse(rejected.text)
      return observation
    }
  }
  const agent = await registry($, job)
  if (!agent) return
  const cause = {completed: 'completed', failed: 'failed', killed: 'interrupted'}[agent.status]
  if (cause) {
    return fact($, job, 'ended', agent, {}, {cause})
  }
  if (!['running', 'waiting'].includes(agent.status)) throw new Error('Original Claude child termination is not observable')
  const stepped = job.events.some(entry => entry.type === 'turn.step' && entry.event.agentId === agent.id)
  return fact($, job, stepped ? 'running' : 'started', agent)
}

async function observeOrControl($, operation) {
  const job = await remember($, operation)
  if (operation.operation === 'observe' || operation.operation === 'start') {
    return observe($, job)
  }
  if (operation.operation === 'stop') {
    const agent = await registry($, job, job.reference?.session)
    if (!agent) return
    if (!['completed', 'failed', 'killed'].includes(agent.status)) {
      const turns = new Set(job.events.filter(({type, event}) => (type === 'turn.step' || type === 'turn.complete') &&
        event.agentId === agent.id && event.turnId).map(({event}) => event.turnId))
      if (turns.size > 1) throw new Error('Claude stop target has a subsequent native turn')
      const request = {tool: 'TaskStop', task_id: agent.id}
      const result = await $.tool.call(request)
      if (result.deny || result.isError) throw new Error(result.deny || result.text || 'Native TaskStop failed')
      return fact($, job, 'stop-accepted', agent, {}, {controlRequestId: operation.controlRequestId,
        stopDelivery: operation.stopDelivery, native: {request, result}})
    }
    return observe($, job)
  }
  if (operation.operation === 'send') {
    const agent = await registry($, job, job.reference?.session)
    if (!agent) return
    if (!['running', 'waiting'].includes(agent.status)) throw new Error('Original Claude recipient is not live')
    const request = {to: {agentId: agent.id}, text: operation.message}
    const result = await $.session.send(request)
    if (result.isDelivered !== true) throw new Error(result.reason || 'Native SendMessage was not accepted')
    return fact($, job, 'message-accepted', agent, {}, {messageId: operation.messageId,
      native: {request, result}})
  }
  throw new Error('Unsupported native Claude operation')
}

async function start($, job) {
  const operation = job.operation
  const request = {subagentType: job.agentType, prompt: operation.request.prompt,
    description: operation.material.actionId, cwd: operation.workspace}
  const started = await $.agent.spawn(request)
  if (typeof started.deny === 'string' && started.agentId === undefined && started.model === undefined && started.teammateId === undefined && !job.reference) {
    return fact($, job, 'start-failed', undefined, {}, {operation: 'start',
      reference: {provider: '', payload: null}, reason: started.deny || 'Native Claude creation was denied',
      native: {request, result: started}})
  }
  if (!started.agentId || typeof started.deny === 'string') throw new Error('Claude creation did not return its original child')
  await record($, job, 'agent.spawn', {agentId: started.agentId, request, result: started})
  const created = job.events.find(entry => entry.type === 'classic.SubagentStart')?.event.agentId
  if (created && created !== started.agentId) throw new Error('Claude creation acknowledgement names another child')
  return observe($, job)
}

async function operationOutcome(operation, result) {
  try {
    return await result
  } catch (error) {
    const reason = String(error)
    return {execution: operation.execution, requestDigest: operation.requestDigest, reason,
      operation: operation.operation, messageId: operation.messageId, controlRequestId: operation.controlRequestId,
      ...(operation.stopDelivery === undefined ? {} : {stopDelivery: operation.stopDelivery}),
      reference: operation.reference ?? {provider: '', payload: null},
      source: JSON.stringify({operation: operation.operation, error: reason, stopDelivery: operation.stopDelivery})}
  }
}

async function executeAndReport($, operation, receive) {
  const observation = await operationOutcome(operation, observeOrControl($, operation))
  const job = jobs.get(operation.locator)
  const uncreated = () => job && !job.reference && !job.events.length && !job.starting
  if (observation || !['start', 'observe'].includes(operation.operation) || operation.controlRequestId || !uncreated()) {
    return receive(await report($, operation, observation))
  }
  // An empty observation asks the service to recover persisted evidence.
  // Only an unfulfilled claim from a backgrounded drive still needs creation.
  if (operation.operation === 'observe') {
    const reply = await report($, operation)
    await receive(reply)
    if (reply.error || reply.result?.binding || reply.result?.acceptance || !uncreated()) return
    operation = {...operation, operation: 'start'}
  }
  job.starting = start($, job)
  const created = await operationOutcome(operation, job.starting)
  await receive(await report($, operation, created))
}

// The pump executes only operations issued by the application. It does not
// inspect workflow tasks, questions, recovery, or child runs.
async function pump($, parent, read, {activate = false} = {}) {
  if (parent !== await $.session.id()) throw new Error('Workflow response belongs to another original parent')
  const context = new Set()
  const failures = []
  async function receive(original) {
    if (original.text) {
      if (activate) wake($, Object.keys(original.result.runs), '流程有需要处理的进展。')
      else context.add(original.text)
    }
    if (original.error) failures.push(new Error(original.error))
    const issued = (original.result?.operations ?? []).filter(operation => operation.provider === 'claude-code')
    await Promise.all(issued.map(async operation => {
      try {
        await executeAndReport($, operation, receive)
      } catch (error) {
        failures.push(error)
      }
    }))
  }
  try {
    await receive(await read())
  } catch (error) {
    failures.push(error)
  }
  const text = [...context, ...failures.map(String)].join('\n\n')
  if (text) {
    try {
      await feedback($, text)
    } catch (error) {
      failures.push(error)
    }
  }
  if (failures.length) throw new AggregateError(failures, [...failures.map(String), ...context].join('\n\n'))
}

function wake($, runs, reason) {
  for (const id of runs) wakes.set(id, reason)
  void sendWakes($)
}

// One prompt asks for the next drive of every waiting run. It opens the turn
// that later wakes wait for. A refused prompt is submitted once more.
async function sendWakes($) {
  if (!parentIdle || !wakes.size) return
  const calls = [...wakes.keys()].map(continuation => 'drive ' + JSON.stringify({continuation}))
  const text = [...new Set(wakes.values()), ...calls].join('\n')
  wakes.clear()
  parentIdle = false
  const submit = async () => $.prompt.submit({text})
  const result = await submit().catch(submit).catch(() => undefined)
  if (result && result.drop === undefined) return
  parentIdle = true
  if (result) await feedback($, result.drop + '\n\n' + text)
}

// A returned drive already answers its run and that run's children.
function clearWakes(runs) {
  for (const id of Object.entries(runs).flat(2)) wakes.delete(id)
}

async function feedback($, text) {
  const accepted = await $.session.append({message: {type: 'user', content: [{type: 'text', text}]}})
  if (accepted.deny) throw new Error(accepted.deny)
  if (!accepted.uuid || accepted.message?.type !== 'user' || accepted.message.isMeta !== true) {
    throw new Error('Original parent feedback append was not accepted')
  }
}

async function isRunner($) {
  return (await $.env.get('FORMAL_GATES_CLAUDE_RUNNER')) === '1'
}

// Native children retain their spawning hook's origin and skip that registration.
export function register(on) {
  const placements = new Map()
  on('ui.render', {component: 'Placed'}, async ($, event, next) => {
    const placement = placements.get(event.props.id)
    if (!placement || event.props.plugin !== $.plugin.name || placement.session !== await $.session.id()) return next(event)
    const {Text} = await $.ui.resolve(event)
    return Text({children: placement.body})
  })
  on('classic.PostCompact', async ($, event, next) => {
    if (placements.size) {
      const live = new Set((await $.ui.panes()).map(pane => pane.id))
      for (const id of placements.keys()) if (!live.has(id)) placements.delete(id)
    }
    return next(event)
  })
  on('session.start', async ($, event, next) => {
    if (await isRunner($)) return next(event)
    const parent = $.session.id()
    const ready = (async () => {
      const identity = await parent
      const original = await call($, {operation: 'operations', root: event.cwd, parent: identity}, identity)
      const registrations = Promise.allSettled((original.result?.operations ?? [])
        .filter(operation => operation.provider === 'claude-code').map(operation => remember($, operation, identity)))
      return {original, registrations}
    })()
    loading = ready
    try {
      await pump($, await parent, async () => {
        const {original, registrations} = await ready
        await registrations
        return original
      }, {activate: true})
    } catch {
      // The parent receives the pump's feedback and remains able to recover.
    } finally {
      if (loading === ready) loading = undefined
    }
    return next(event)
  })
  on('classic.SubagentStart', async ($, event, next) => {
    const job = await loadedJob(() => [...jobs.values()].find(job => job.agentType === event.agent_type))
    if (!job) return next(event)
    await job.writes
    if (!job.events.some(entry => entry.type === 'classic.SubagentStart' && JSON.stringify(entry.event.hook) === JSON.stringify(event))) {
      await record($, job, 'classic.SubagentStart', {agentId: event.agent_id, hook: event})
    }
    if (event.session_id !== job.operation.parent || event.session_id !== await $.session.id() || !event.agent_id) {
      throw new Error('Claude creation hook belongs to another original parent or has no child')
    }
    return next(event)
  })
  on('turn.start', async ($, event, next) => {
    if (!event.agentId) parentIdle = false
    const job = await childJob($, event.agentId)
    if (job) await record($, job, 'turn.start', event)
    return next(event)
  })
  on('turn.step', async function* ($, event, next) {
    if (!event.agentId && event.index === 0 && !(await isRunner($))) {
      const parent = await $.session.id()
      try {
        await pump($, parent, async () => call($, {operation: 'operations', root: await $.session.cwd(), parent}, parent))
      } catch {
        // The parent receives the pump's feedback and remains able to recover.
      }
    }
    return yield* next(event)
  })
  on('turn.step', {agentId: /.+/}, async function* ($, event, next) {
    const parent = await $.session.id()
    let job
    try {
      await pump($, parent, async () => {
        job = await childJob($, event.agentId)
        if (!job) return {result: {}}
        children.delete(event.agentId)
        await record($, job, 'turn.step', event)
        const agent = await registry($, job, event.agentId)
        return report($, job.operation, await fact($, job, 'running', agent, event), {observeOnly: true})
      })
    } catch {
      // A failed stream hook is skipped by the host; returning keeps the request unsent.
      return
    }
    if (job && children.get(event.agentId) !== job) return
    return yield* next(event)
  })
  on('tool.call', {agentId: /.+/}, async ($, event, next) => {
    const response = await next(event)
    const command = response.result?.backgroundTaskId
    if (command) (await childJob($, event.agentId))?.commands.add(command)
    return response
  })
  // The service decides whether a child that is about to stop goes on. The host
  // wakes a child whose own command still runs, so that pause is not a stop.
  on('classic.SubagentStop', async ($, event, next) => {
    const result = await next(event)
    const job = await childJob($, event.agent_id)
    if (!job || event.background_tasks?.some(task => job.commands.has(task.id))) return result
    const {result: answer} = await call($, {operation: 'hook', hook_event_name: 'SubagentStop',
      root: job.operation.request.engine.root, agent_id: event.agent_id}, job.operation.parent)
    return answer?.decision === 'block' ? {...result, block: answer.reason} : result
  })
  on('turn.complete', async ($, event, next) => {
    if (!event.agentId) {
      parentIdle = true
      void sendWakes($)
      return next(event)
    }
    let job = await childJob($, event.agentId)
    while (job?.completing) {
      const completing = job.completing
      if (completing.turnId === event.turnId) return next(event)
      try { await completing.promise } catch {
        // The original callback owns its observation and error feedback.
      }
      job = await childJob($, event.agentId)
    }
    if (!job) return next(event)
    let result
    const promise = pump($, job.operation.parent, async () => {
      await record($, job, 'turn.complete', event)
      result = await next(event)
      const observation = await observe($, job)
      return report($, job.operation, observation)
    }, {activate: true})
    job.completing = {turnId: event.turnId, promise}
    try {
      await promise
      return result
    } finally {
      delete job.completing
    }
  })
  on('tool.call', {tool: /^mcp__plugin_formal-gates_formal-gates__/}, async ($, event, next) => {
    const parent = await $.session.id()
    const reply = next({...event, source: event.agentId ? {session: parent, agent: event.agentId} : await parentSource($, parent)})
    if (event.agentId && event.tool === service + 'worker' && event.operation === 'input') {
      // The parent may be idle, and only its own drive can show the question.
      const job = await childJob($, event.agentId)
      if (job) wake($, [job.operation.execution.runId], '一位开发者正在等待回答提问。请调用下方工具展示题面并打开表单。')
    }
    return reply
  })
  on('tool.call', async ($, event, next) => {
    let response = await next(event)
    const failed = () => response.deny || response.isError
    if (!event.tool.startsWith(service) || event.agentId || next.origin?.plugin !== 'engine' || failed()) return response
    const parent = await $.session.id()
    // The conversation reads the reply. The service hands over what the plugin
    // acts on; a call the host moved to the background has nothing to hand over.
    const read = async () => {
      const original = await call($, {operation: 'operations', arguments: {call: event.tool_use_id}}, parent)
      if (event.tool === service + 'drive') clearWakes(original.result?.runs ?? {})
      return original
    }
    try {
      let displayed = false
      let resumes
      await pump($, parent, async () => {
        const original = await read()
        if (!/^[A-Za-z0-9_-]{1,60}$/.test(event.tool_use_id ?? '')) return original
        // The text a reply asks the host to show before a form can open.
        const deliveries = (original.result?.feedbackDeliveries ?? []).filter(item => item.confirmationMarker)
        resumes = deliveries.find(item => item.resumeRunId)?.resumeRunId
        const bodies = new Map(deliveries.map(item => [item.confirmationMarker, item.feedback]))
        let index = 0
        for (const [marker, body] of bodies) {
          const id = `${event.tool_use_id}-${index++}`
          placements.set(id, {session: parent, body})
          const result = await $.ui.place({id})
          if (!result.isPlaced) {
            placements.delete(id)
            continue
          }
          const path = original.payloads[0].replace(/[^\\/]+$/, `${event.tool_use_id}.${marker.replace(':', '-')}.json`)
          await $.fs.write(path, JSON.stringify({session: parent, marker, requestId: result.requestId}))
          displayed = true
        }
        return original
      })
      if (displayed) {
        // The displayed run continues; its original reply was already handled.
        response = await next(resumes ? {...event, source: {...event.source, resumes}} : event)
        if (!failed()) await pump($, parent, read)
      }
    } catch (error) {
      return {deny: String(error)}
    }
    return response
  })
}
