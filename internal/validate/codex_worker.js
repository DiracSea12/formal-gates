const nativeNames = ['spawn_agent', 'followup_task', 'list_agents', 'interrupt_agent']
const prefixes = ALL_TOOLS.filter(entry => !entry.name.startsWith('mcp__') && (entry.name === 'spawn_agent' || entry.name.endsWith('__spawn_agent'))).map(entry => entry.name.slice(0, -'spawn_agent'.length))
const native = prefixes.filter(prefix => nativeNames.every(name => ALL_TOOLS.some(entry => entry.name === prefix + name) && typeof tools[prefix + name] === 'function'))
const {sourceTool, candidate, feedback, presentation, ...selection} = input
if (typeof sourceTool !== 'string' || !sourceTool.startsWith('mcp__') || !sourceTool.endsWith('__program_source')) throw new Error('Original program source tool identity is required')
const driveName = sourceTool.slice(0, -'program_source'.length) + 'drive'
if (!ALL_TOOLS.some(entry => entry.name === driveName) || typeof tools[driveName] !== 'function') throw new Error('HOST_SUBAGENT_UNAVAILABLE: original workflow consumer is unavailable')
const sources = []
function collectSources(view) {
  sources.push(...(view.feedbackSources ?? []))
  for (const child of view.children ?? []) collectSources(child)
}
if (feedback?.structuredContent) collectSources(feedback.structuredContent)
let continuation = Array.isArray(presentation) ? presentation.flatMap(item => {
  const source = Number.isInteger(item?.source) ? sources[item.source - 1] : item?.source
  return source && typeof source === 'object' && !Array.isArray(source) ? [{source}] : []
}) : []
async function drive(request, name = driveName) {
  const original = continuation.length ? {...request, presentation: continuation} : request
  let reconnecting = false
  for (;;) {
    try {
      const response = await tools[name](original)
      if (response.isError && !userReplyResponse(response)) throw new Error(response.content?.map(block => block.text ?? '').join('\n') || 'Original workflow consumer failed')
      return response
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error)
      const timeout = message.includes('timed out awaiting tools/call after ')
      const occupied = message.includes('a native confirmation is pending; retry this request after it finishes')
      if (!message.startsWith('tool call error:') || (!timeout && !(reconnecting && occupied))) throw error
      reconnecting = true
      original.replyRecoveryOnly = true
      await new Promise(resolve => setTimeout(resolve, 1000))
    }
  }
}
function value(response) {
  if (response.structuredContent) return response.structuredContent
  return JSON.parse(response.content.filter(block => block.type === 'text').map(block => block.text).join('\n'))
}
function entries(view, key) {
  return [...(view[key] ?? []), ...(view.children ?? []).flatMap(child => entries(child, key))]
}
const requestedConfirmations = new Set()
const requestedInterruptions = new Set()
function feedbackPending(view) {
  return view.boundary === 'REVIEW_FEEDBACK' || view.boundary === 'HOST_FEEDBACK' || (view.children ?? []).some(feedbackPending)
}
function userReplyPending(view) {
  return view.boundary === 'USER_REPLY' || Boolean(view.userReply) || (view.children ?? []).some(userReplyPending)
}
function userReplyResponse(response) {
  try { return userReplyPending(value(response)) } catch { return false }
}
async function confirm(tool, arguments_) {
  if (!['confirm_control', 'confirm_native'].includes(tool)) throw new Error('Original workflow confirmation tool is unsupported')
  const name = sourceTool.slice(0, -'program_source'.length) + tool
  if (!ALL_TOOLS.some(entry => entry.name === name) || typeof tools[name] !== 'function') throw new Error('HOST_PERMISSION_UNAVAILABLE: original registered confirmation tool is unavailable')
  const outcome = tool === 'confirm_control' ? await drive(arguments_, name) : await tools[name](arguments_)
  if (outcome?.isError && !userReplyResponse(outcome)) throw new Error(outcome.content?.map(block => block.text ?? '').join('\n') || 'Original workflow confirmation failed')
  return outcome
}
if (candidate !== undefined && (!Number.isInteger(candidate) || candidate < 1)) throw new Error('Select an original control candidate position')
let response = candidate === undefined ? await drive({...selection, source: {transport: 'codex-code-mode'}}) : await confirm('confirm_control', {...selection, candidate})
if (candidate !== undefined && !feedbackPending(value(response))) continuation = continuation.filter(item => item.source?.kind === 'native-reply')
for (;;) {
  const view = value(response)
  if (userReplyPending(view)) return response
  const actions = entries(view, 'hostActions').filter(action => action.native && (!action.native.reference.provider || action.native.reference.provider === 'codex'))
  if (actions.length) {
    if (native.length !== 1) throw new Error('HOST_SUBAGENT_UNAVAILABLE: current Code Mode requires one callable native child tool namespace; original workflow remains recoverable')
    let attempted = false
    for (const action of actions) {
      const identity = JSON.stringify([action.actionId, action.payloadDigest, action.native])
      if (requestedInterruptions.has(identity)) continue
      requestedInterruptions.add(identity)
      attempted = true
      const outcome = await tools[native[0] + 'interrupt_agent']({target: action.native.target})
      if (outcome?.isError) throw new Error(outcome.content?.map(block => block.text ?? '').join('\n') || 'Original native interruption failed')
    }
    if (!attempted) return response
    await tools[native[0] + 'list_agents']({})
    const observeInterruptions = actions.map(action => ({actionId: action.actionId, payloadDigest: action.payloadDigest, reference: action.native.reference}))
    response = await drive({...selection, source: {transport: 'codex-code-mode', observeInterruptions}})
    continue
  }
  if (feedbackPending(view)) return response
  const confirmations = entries(view, 'hostConfirmations')
  if (confirmations.length) {
    for (const confirmation of confirmations) {
      const name = sourceTool.slice(0, -'program_source'.length) + confirmation.tool
      const identity = JSON.stringify([name, confirmation.arguments])
      if (requestedConfirmations.has(identity)) return response
      requestedConfirmations.add(identity)
      const outcome = await confirm(confirmation.tool, confirmation.arguments)
      if (feedbackPending(value(outcome)) || userReplyPending(value(outcome))) return outcome
    }
    continuation = continuation.filter(item => item.source?.kind === 'native-reply')
    response = await drive({...selection, source: {transport: 'codex-code-mode'}})
    continue
  }
  const workers = entries(view, 'hostWorkers').filter(worker => worker.provider === 'codex' && worker.native)
  if (workers.length === 0) return response
  if (native.length !== 1) throw new Error('HOST_SUBAGENT_UNAVAILABLE: current Code Mode requires one callable native child tool namespace; original workflow remains recoverable')
  const starts = workers.filter(worker => worker.native.operation === 'start')
  const outcomes = await Promise.allSettled(starts.map(async worker => {
    const request = worker.native
    const operation = request.reference.session ? 'followup_task' : 'spawn_agent'
    const spec = operation === 'followup_task' ? {target: request.target, message: request.prompt} : {task_name: request.taskName, message: request.prompt, fork_turns: 'none'}
    if (operation === 'spawn_agent') {
      if (request.model) spec.model = request.model
      if (request.reasoningEffort) spec.reasoning_effort = request.reasoningEffort
    }
    try {
      const outcome = await tools[native[0] + operation](spec)
      if (outcome?.isError) throw new Error(outcome.content?.map(block => block.text ?? '').join('\n') || JSON.stringify(outcome))
    } catch (error) {
      throw {material: worker.material, resumeActionId: worker.resumeActionId ?? '', afterTurn: request.reference.afterTurn ?? '', operation, input: spec, error: error instanceof Error ? error.message : String(error)}
    }
  }))
  const dispatchErrors = outcomes.filter(outcome => outcome.status === 'rejected').map(outcome => outcome.reason)
  if (dispatchErrors.length) {
    response = await drive({...selection, source: {transport: 'codex-code-mode'}, dispatchErrors})
    continue
  }
  await tools[native[0] + 'list_agents']({})
  response = await drive({...selection, source: {transport: 'codex-code-mode'}})
}
