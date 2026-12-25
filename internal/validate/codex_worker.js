const {sourceTool, candidate, confirmationTool = 'confirm_control', ...selection} = input
const prefix = sourceTool.slice(0, -'program_source'.length)
const available = name => ALL_TOOLS.some(entry => entry.name === name) && typeof tools[name] === 'function'
const namespaces = ALL_TOOLS.filter(entry => !entry.name.startsWith('mcp__') && (entry.name === 'spawn_agent' || entry.name.endsWith('__spawn_agent'))).map(entry => entry.name.slice(0, -'spawn_agent'.length))
const native = namespaces.filter(prefix => ['spawn_agent', 'interrupt_agent', 'send_message'].every(name => available(prefix + name)))
const canDispatch = native.length === 1
const source = {transport: 'codex-code-mode', ...(!canDispatch ? {childOperationsUnavailable: true} : {})}
const canWait = canDispatch && available(native[0] + 'wait_agent')
function value(response) {
  if (response?.isError || response?.deny) {
    const message = response.deny || response.content?.map(block => block.text ?? '').join('\n') || JSON.stringify(response)
    throw new Error(message, {cause: response})
  }
  if (response.structuredContent) return response.structuredContent
  if (!response?.content) return response
  const text = response.content.filter(block => block.type === 'text').map(block => block.text).join('\n')
  return text === '' ? '' : JSON.parse(text)
}
async function invoke(name, arguments_) {
  if (!available(name)) throw new Error('Original callable operation channel is unavailable: ' + name)
  return tools[name](arguments_)
}
async function nativeCall(name, arguments_) {
  const send = name === 'send_message'
  if (!canDispatch) throw new Error(send ? 'Original native message channel is unavailable' :
    'HOST_SUBAGENT_UNAVAILABLE: original native child namespace is unavailable')
  const response = await invoke(native[0] + name, arguments_)
  if (send && response == null) return null
  const decoded = value(response)
  return send ? response : decoded
}
async function observe(root, execution, observation) {
  return invoke(prefix + 'worker', {operation: 'observe', root, runId: execution.runId, execution,
    ...(observation ? {observation} : {}), source})
}
async function perform(operation) {
  const {operation: kind, execution, requestDigest, reference, controlRequestId, stopDelivery} = operation
  if (kind === 'start') {
    const spec = {task_name: operation.locator, message: operation.request.prompt, fork_turns: 'none'}
    if (operation.choice.model) spec.model = operation.choice.model
    if (operation.choice.reasoningEffort) spec.reasoning_effort = operation.choice.reasoningEffort
    await nativeCall('spawn_agent', spec)
    return
  }
  if (kind === 'observe' && sourceTool !== 'gates__dispatch') return
  if (!['observe', 'send', 'stop'].includes(kind)) throw new Error('Unsupported original Codex operation')
  const target = reference?.payload?.agentPath
  const send = kind === 'send'
  if (!target) throw new Error(send ? 'Original registered Codex recipient is unavailable' :
    'Original registered Codex child path is unavailable')
  if (kind === 'observe') {
    await nativeCall('followup_task', {target, message: operation.request.prompt})
    return
  }
  const method = send ? 'send_message' : 'interrupt_agent'
  const args = send ? {target, message: operation.message} : {target}
  const result = await nativeCall(method, args)
  const delivery = send ? {messageId: operation.messageId} : {controlRequestId, stopDelivery}
  const source = JSON.stringify({method, arguments: args, returned: true, result, ...delivery})
  return {execution, requestDigest, source, reference,
    kind: send ? 'message-accepted' : 'stop-accepted', ...delivery}
}
async function performAndReport(operation) {
  let observation
  try { observation = await perform(operation) }
  catch (error) {
    const reason = String(error)
    observation = {execution: operation.execution, requestDigest: operation.requestDigest, reason,
      operation: operation.operation, messageId: operation.messageId, controlRequestId: operation.controlRequestId,
      ...(operation.stopDelivery === undefined ? {} : {stopDelivery: operation.stopDelivery}),
      reference: operation.reference ?? {provider: '', payload: null},
      source: JSON.stringify({operation: operation.operation, error: reason,
        startDelivery: operation.operation === 'start' ? operation.startDelivery : undefined, stopDelivery: operation.stopDelivery})}
  }
  if (sourceTool === 'gates__dispatch') {
    return invoke(sourceTool, {receipt: JSON.stringify({...observation, reference: undefined})})
  }
  return observe(operation.request.engine.root, operation.execution, observation)
}
if (sourceTool === 'gates__dispatch') return performAndReport(input.operation)

const reason = error => error?.message ?? String(error)
// What the conversation reads. A later reply about the same runs replaces the
// text of an earlier one; a user's answer is told once and is kept.
const told = new Map()
const answers = new Set()
const printed = new Set()
let latest = ''
// The runs a reply answers, each with its child runs.
const answeredRuns = payload => Object.entries(payload?.runs ?? {}).flat(2)
function tell(message, runs) {
  for (const [earlier, covered] of told) {
    if (covered?.every(run => runs?.includes(run))) told.delete(earlier)
  }
  if (!message) return
  latest = message
  told.set(message, runs)
}
function print(message) {
  printed.add(message)
  text(message)
  yield_control()
}
if (candidate !== undefined && (!Number.isInteger(candidate) || candidate < 1)) throw new Error('Select an original candidate position')
if (!['confirm_control', 'confirm_conversation'].includes(confirmationTool)) throw new Error('Unsupported original confirmation tool')
const response = await invoke(prefix + (candidate === undefined ? 'drive' : confirmationTool), {...selection,
  ...(candidate === undefined ? {} : {candidate}), source})
const failures = new Set()
const waits = new Map()
const pending = new Map()
const confirmations = new Set()
const preparedDisplays = new Set()
const errors = []
let interaction
let confirmation
let checkingConfirmation = false
let driving = false
let driveRequested = false
let driveRunID = Object.keys(value(response).runs ?? {})[0]
let driveRoot = selection.root
const childRuns = new Set()
let parentRead
let parentFailure
let childWake
let reading = false
let reported = false
let presented = false
let presentedInteraction = false
let notify
const progress = () => new Promise(resolve => { notify = resolve })
let changed = progress()

function receive(reply, payload, fromWorker = false) {
  const message = reply.content?.find(item => item.type === 'text')?.text
  const runs = Object.keys(payload.runs ?? {})
  tell(message, answeredRuns(payload))
  for (const answer of payload.answers ?? []) answers.add(answer)
  for (const child of payload.runs?.[driveRunID] ?? []) childRuns.add(child)
  const continuation = payload.nativeContinuation
  const display = continuation?.confirmation
  if (display && !confirmations.has(display.token)) {
    confirmations.add(display.token)
    confirmation = display
    driveRoot = display.root
    driveRunID = display.runId
    interaction = {message}
    presentedInteraction = false
  } else if (!confirmation && continuation?.returnToCaller) {
    interaction = {message}
    if (driveRunID) {
      const owner = !runs.includes(driveRunID) && runs.find(run => childRuns.has(run)) || driveRunID
      const prepared = payload.feedbackDeliveries?.find(item => item.resumeRunId === owner)?.confirmationMarker
      if (prepared && !preparedDisplays.has(prepared)) {
        preparedDisplays.add(prepared)
        if (fromWorker) driveRequested = true
      }
    }
  }
  const wait = continuation?.wait
  for (const execution of wait?.executions ?? []) waits.set(JSON.stringify(execution), wait)
  if (canWait && !presented && !interaction && wait?.executions?.length && message) {
    presented = true
    print(message)
  }
  const issued = (payload.operations ?? []).filter(operation => operation.provider === 'codex' &&
    (canDispatch || operation.operation === 'observe')).map(operation => ({
    target: {root: operation.request.engine.root, execution: operation.execution, operation: operation.operation,
      messageId: operation.messageId, controlRequestId: operation.controlRequestId},
    report: () => performAndReport(operation),
  }))
  return issued
}

async function checkConfirmation(display) {
  checkingConfirmation = true
  try {
    const reply = await invoke(prefix + 'worker', {operation: 'record', root: display.root, runId: display.runId,
      arguments: {confirmationContinuation: display.token}, source})
    const {confirmationStatus, text: message, result} = value(reply)
    if (confirmationStatus === 'waiting') return
    confirmation = undefined
    if (confirmationStatus === 'accepted' || confirmationStatus === 'resume') driveRequested = true
    if (confirmationStatus === 'pending') tell(message, answeredRuns(result))
  } catch (error) {
    confirmation = undefined
    tell(reason(error))
  } finally {
    checkingConfirmation = false
    notify()
  }
}

async function driveAgain() {
  driving = true
  driveRequested = false
  try {
    const reply = await invoke(prefix + 'drive', {root: driveRoot, continuation: driveRunID, source})
    const payload = value(reply)
    interaction = undefined
    presentedInteraction = false
    dispatch(receive(reply, payload))
  } catch (error) {
    tell(reason(error))
  } finally {
    driving = false
    notify()
  }
}

function dispatch(issued) {
  for (const {target, report} of issued) {
    const execution = JSON.stringify(target.execution)
    const key = JSON.stringify(target)
    const active = pending.get(execution) ?? new Set()
    if (failures.has(execution) || active.has(key)) continue
    active.add(key)
    pending.set(execution, active)
    void settle(target, report, execution, key)
  }
}

async function settle(target, report, execution, key) {
  let issued = []
  try {
    const reply = await report()
    const payload = value(reply)
    reported = true
    waits.delete(execution)
    issued = receive(reply, payload, true)
  } catch (error) {
    waits.delete(execution)
    failures.add(execution)
    tell('宿主操作 ' + target.operation + ' 的结果没有送达程序：' + reason(error))
    errors.push(new Error(target.execution.runId + ' / ' + target.execution.executionId +
      ' / ' + target.operation + ': ' + String(error), {cause: error}))
  } finally {
    const active = pending.get(execution)
    active.delete(key)
    if (!active.size) pending.delete(execution)
    dispatch(issued)
    notify()
  }
}

// The parent's native wait shares the original call with its operation replies.
// Each wait uses only executions with no report already in flight.
const eligible = execution => !pending.has(execution) && !failures.has(execution)
function waitForChildren(wait) {
  const current = {wait}
  const ready = wait.startDelayMillis ?
    new Promise(resolve => setTimeout(resolve, wait.startDelayMillis)) :
    nativeCall('wait_agent', {timeout_ms: 30000})
  void ready.then(
    result => { current.outcome = {result} },
    error => { current.outcome = {error} },
  ).then(() => notify())
  return current
}

async function readParent(wait) {
  reading = true
  const {root, parent} = wait
  try {
    let wake
    if (childWake?.outcome && 'result' in childWake.outcome) {
      const {result} = childWake.outcome
      if (typeof result?.timed_out === 'boolean') {
        wake = {executions: childWake.wait.executions, unavailable: [...pending.keys(), ...failures].map(key => JSON.parse(key)), result}
      }
      childWake = undefined
    }
    const reply = await invoke(prefix + 'worker', {operation: 'operations', root, parent, ...(wake ? {wake} : {}), source})
    const payload = value(reply)
    parentRead = wait
    waits.clear()
    if (!confirmation && !driveRequested && !driving && !payload.nativeContinuation?.returnToCaller) {
      interaction = undefined
      presentedInteraction = false
    }
    dispatch(receive(reply, payload, true))
  } catch (error) {
    parentFailure = error
    tell(reason(error))
  } finally {
    reading = false
    notify()
  }
}

dispatch(receive(response, value(response)))
for (;;) {
  let waitingForChildren = false
  let next
  const childOutcome = childWake?.outcome
  if (childOutcome && 'error' in childOutcome) {
    const {error} = childOutcome
    if (!parentFailure) {
      parentFailure = error
      tell(reason(error))
    }
  }
  if (!reading && !parentFailure) {
    const eligibleWaits = [...waits].filter(([execution]) => eligible(execution))
    const children = eligibleWaits.find(([, wait]) => canWait || wait.startDelayMillis)?.[1]
    const knownParent = children && parentRead?.root === children.root && parentRead.parent === children.parent
    if (knownParent && !childWake) childWake = waitForChildren(children)
    waitingForChildren = children && childWake && !childOutcome
    const childReady = childOutcome && 'result' in childOutcome
    next = children && (!knownParent || childReady) ? children : undefined
  }
  if (!pending.size && !reading && !waitingForChildren && !next && !confirmation && !driveRequested && !driving) break
  if (interaction && !presentedInteraction && !driveRequested) {
    presentedInteraction = true
    print(interaction.message)
  }
  if (next) void readParent(next)
  if (confirmation && !checkingConfirmation) void checkConfirmation(confirmation)
  if (driveRequested && !driving) void driveAgain()
  await changed
  changed = progress()
}
if (parentFailure && !interaction) throw parentFailure
if (!reported && !interaction && errors.length) {
  throw new AggregateError(errors, 'Native execution operations failed: ' + errors.map(error => error.message).join('; '))
}
const unread = [...told.keys()].filter(message => !printed.has(message))
const kept = [...answers].filter(answer => ![...printed, ...unread].some(message => message.includes(answer)))
return [...kept, ...unread].join('\n\n') || latest
