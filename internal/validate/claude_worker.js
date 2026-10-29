const service = 'mcp__plugin_formal-gates_formal-gates__'
const jobs = new Map()
const children = new Map()

function hasUserReply(view) {
  if (!view || typeof view !== 'object') return false
  if (view.boundary === 'USER_REPLY' || view.userReply) return true
  const children = Array.isArray(view.children) ? view.children : Object.values(view.children ?? {})
  return children.some(hasUserReply)
}

async function value($, result) {
  const failure = result.deny || result.isError || result.result?.isError
  const failureText = result.deny || result.text || String(result.result)
  let original = result.result ?? result.structuredContent ?? result.text
  original = original?.mcpMeta?.structuredContent ?? original?.structuredContent ?? original?.data ?? original
  const text = blocks => blocks.filter(item => item.type === 'text').map(item => item.text).join('\n')
  try {
    if (Array.isArray(original)) original = text(original)
    if (typeof original === 'string') {
      const spill = /^Error: result \(([\d,]+) characters(?: across [\d,]+ lines?)?\) exceeds maximum allowed tokens\. Output has been saved to (.+)\.\r?\nFormat: (?:JSON(?: array)?(?: with schema: [^\r\n]*)?|Plain text)\r?\n/.exec(original)
      if (spill) {
        if (original.includes('saved file contains only the first ')) throw new Error('Original native tool result was truncated')
        original = await $.fs.read(spill[2])
        if (original.length !== Number(spill[1].replaceAll(',', ''))) throw new Error('Original native tool result is incomplete')
      }
      original = JSON.parse(original)
      if (Array.isArray(original)) original = JSON.parse(text(original))
    }
    if (!original || typeof original !== 'object' || Array.isArray(original)) throw new Error('Original workflow result is unavailable')
  } catch (error) {
    if (failure) throw new Error(failureText)
    throw error
  }
  if (failure && !hasUserReply(original)) throw new Error(failureText)
  return original
}

function feedbackPending(view) {
  return view.boundary === 'HOST_FEEDBACK' || view.boundary === 'REVIEW_FEEDBACK' || (view.children ?? []).some(feedbackPending)
}

function replyRoutes(view) {
  return [...(view.feedbackSources ?? []).filter(source => source?.kind === 'native-reply'), ...(view.children ?? []).flatMap(replyRoutes)]
}

function workers(view) {
  return [...(view.hostWorkers ?? []), ...(view.children ?? []).flatMap(workers)]
}

function actions(view) {
  return [...(view.hostActions ?? []), ...(view.children ?? []).flatMap(actions)]
}

async function remember($, worker) {
  let job = jobs.get(worker.native.directory)
  if (job) {
    await job.writes
    return job
  }
  const request = worker.native
  job = {request, material: worker.material, events: [], writes: Promise.resolve()}
  jobs.set(request.directory, job)
  job.writes = (async () => {
    let text = ''
    try { text = await $.fs.read(request.reference.usageTranscript) } catch (error) {
      if (!String(error).includes('ENOENT') && !String(error).includes('not found')) throw error
    }
    job.events = text.split('\n').filter(Boolean).map(line => JSON.parse(line))
  })()
  await job.writes
  return job
}

async function record($, job, type, event) {
  job.events.push({type, event})
  const body = job.events.map(entry => JSON.stringify(entry)).join('\n') + '\n'
  job.writes = job.writes.then(() => $.fs.write(job.request.reference.usageTranscript, body))
  await job.writes
}

async function start($, worker, job) {
  const request = job.request
  let name = 'worker-' + worker.material.digest.replace(/^sha256:/, '').slice(0, 52)
  if (request.reference.session) {
    const sidecar = JSON.parse(await $.fs.read(request.reference.transcript.replace(/\.jsonl$/, '.meta.json')))
    if (!sidecar.agentType?.startsWith('formal-gates:')) throw new Error('Original native child type is unavailable')
    name = sidecar.agentType.slice('formal-gates:'.length)
  }
  const spec = {name, description: 'Execute the original issued workflow action', tools: [service + 'worker'], prompt: 'Read the original formal-gates claim completely and perform that action using the returned managed workspace and submission tools. Submit the required semantic result before completing the native turn.'}
  if (request.model) spec.model = request.model
  if (request.reasoningEffort) spec.effort = request.reasoningEffort
  const registered = await $.agent.register(spec)
  if (!registered.agent) throw new Error(registered.deny || 'Native agent registration failed')
  job.agentType = registered.agent
  if (request.reference.session) {
    const sent = await $.tool.call({tool: 'SendMessage', to: request.reference.session, message: request.prompt})
    if (sent.deny || sent.isError || sent.result?.success !== true) throw new Error(sent.result?.message || sent.deny || sent.text || 'Native continuation failed')
    return
  }
  const result = await $.agent.spawn({prompt: request.prompt, description: request.label, subagentType: registered.agent})
  if (!result.agentId) throw new Error(result.deny || 'Native child dispatch failed')
}

export function register(on) {
  on('agent.spawn', async ($, e, next) => {
    if (next.origin.plugin !== 'formal-gates' || e.resume) return next(e)
    const registered = [...jobs.values()].filter(job => job.agentType === e.subagentType && !job.request.reference.session)
    if (registered.length === 0) return next(e)
    const original = registered.filter(job => job.request.prompt === e.prompt)
    if (original.length !== 1) return {deny: 'Native child has no unique original issued workspace'}
    return next({...e, cwd: original[0].request.workspace})
  })
  for (const door of ['prompt', 'delivery']) on('session.append', {door}, async ($, e, next) => {
    const result = await next(e)
    if (!e.agentId || e.message.type !== 'user' || e.message.content.length !== 1 || e.message.content[0].type !== 'text') return result
    const text = result.message.content[0]?.text
    const job = [...jobs.values()].find(candidate => text === candidate.request.prompt || text === 'The coordinator sent a message while you were working:\n' + candidate.request.prompt + '\n\nAddress this before completing your current task.')
    if (job) {
      children.set(e.agentId, job)
      await record($, job, 'session.append', {...e, message: result.message, uuid: result.uuid})
    }
    return result
  })
  on('turn.step', async function* ($, e, next) {
    const job = children.get(e.agentId)
    if (job) await record($, job, 'turn.step', e)
    return yield* next(e)
  })
  on('turn.complete', async ($, e, next) => {
    const job = children.get(e.agentId)
    if (job) await record($, job, 'turn.complete', e)
    return next(e)
  })
  on('tool.call', {tool: /^mcp__plugin_formal-gates_formal-gates__/}, async ($, e, next) => {
    if (e.agentId) {
      const job = children.get(e.agentId)
      if (!job || job.material.path !== e.material) return {deny: 'Native child has no original issued material'}
      await job.writes
    }
    const forwarded = {...e, source: {session: await $.session.id(), ...(e.agentId ? {agent: e.agentId} : {})}}
    return next(forwarded)
  })
  on('tool.call', {tool: /^mcp__plugin_formal-gates_formal-gates__drive$/}, async ($, e, next) => {
    if (e.agentId) return {deny: 'Managed children must use their original worker tool'}
    let response = await next(e)
    let carriedReplies = []
    const callDrive = async () => {
      const sources = []
      for (const source of carriedReplies) if (!sources.some(item => JSON.stringify(item.source) === JSON.stringify(source))) sources.push({source})
      return $.tool.call({tool: service + 'drive', ...(e.root ? {root: e.root} : {}), ...(e.run ? {run: e.run} : {}), ...(sources.length ? {presentation: sources} : {}), source: {session: await $.session.id()}})
    }
    for (;;) {
      const view = await value($, response)
      if (hasUserReply(view)) return response
      carriedReplies = replyRoutes(view)
      const issued = workers(view).filter(worker => worker.native)
      const interrupted = actions(view).filter(action => action.native)
      if (interrupted.length === 0 && feedbackPending(view)) return response
      if (issued.length === 0 && interrupted.length === 0) return response
      if (interrupted.length === 0) {
        const prepared = await Promise.all(issued.map(async worker => ({worker, job: await remember($, worker)})))
        await Promise.all(prepared.filter(({worker}) => worker.native.operation === 'start').map(({worker, job}) => start($, worker, job)))
      }
      for (const action of interrupted) {
        const request = action.native
        const job = await remember($, {material: request.material, native: request})
        const terminal = () => job.events.some(entry => entry.type === 'turn.complete' && entry.event.agentId === request.reference.session && entry.event.turnId === request.reference.turn)
        if (!terminal()) {
          const input = {tool: 'TaskStop', task_id: request.reference.session}
          // agentId associates evidence with this job; source identifies the caller.
          const evidence = {agentId: request.reference.session, turnId: request.reference.turn, source: {session: await $.session.id()}, actionId: action.actionId, payloadDigest: action.payloadDigest, input}
          let stopped
          try { stopped = await $.tool.call(input) } catch (error) {
            await record($, job, 'tool.call', {...evidence, error: {name: error.name, message: error.message, ...(error.deny ? {deny: error.deny} : {})}})
            if (error.deny || !terminal()) throw error
            continue
          }
          await record($, job, 'tool.call', {...evidence, result: stopped})
          if (stopped.deny || (stopped.isError && !terminal())) throw new Error(stopped.deny || stopped.text || 'Native interruption failed')
        }
      }
      response = await callDrive()
    }
  })
}
