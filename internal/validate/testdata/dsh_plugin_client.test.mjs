// Drives the DSH plugin's control-client path against a fake MCP control
// service (the Go test helper installed at the stable launcher path). Proves
// that aborting one configure call sends notifications/cancelled for that
// exact request ID, detaches only that promise, keeps the cached client alive
// for the next call, and that pings remain independent of held control calls.
// Cancellation discards late RPC success; teardown closes every service.
// Usage: node dsh_plugin_client.test.mjs <log-file>
import { readFileSync } from 'node:fs'
import { basename, isAbsolute } from 'node:path'
import assert from 'node:assert/strict'
import { displayDshRecord } from './dsh_display_client.mjs'
import { dshWebServices, loadDshPlugin } from './dsh_plugin_fixture.mjs'

const {apply, nativeControls} = await loadDshPlugin()

const [, , logFile] = process.argv
let failures = 0
const ok = (name, cond) => { console.log((cond ? 'PASS ' : 'FAIL ') + name); if (!cond) failures++ }
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
const waitFor = async (what, fn, timeoutMs = 10000) => {
  const deadline = Date.now() + timeoutMs
  while (Date.now() < deadline) {
    if (fn()) { ok(what, true); return true }
    await sleep(25)
  }
  ok(what, false)
  return false
}
const logNow = () => { try { return readFileSync(logFile, 'utf8') } catch { return '' } }
const pidAlive = (pid) => { try { process.kill(pid, 0); return true } catch { return false } }

const registered = []
const effects = []
let askCount = 0
let recordSessions = false
let confirmationRoute
let mountServices
let preStep
const web = dshWebServices(route => { confirmationRoute = route })
const ctx = {
  logger: { warn() {} },
  on(name, callback) {
    if (name === 'agent/pre-step') preStep = callback
  },
  get(name) {
    if (name === 'agents') return {get: id => id === 'session-1' ? agent : undefined}
    if (recordSessions && name === 'sessionPersistence') return {locate: header => ({path: '/native/' + header.id})}
  },
  inject(deps, fn) {
    if (deps.includes('connection')) {
      let unmount
      mountServices = services => {
        unmount?.()
        confirmationRoute = undefined
        if (deps.every(name => services[name])) fn({...ctx, ...services, effect(start) { unmount = start() }})
      }
      mountServices(web)
      return
    }
    fn({
      ...ctx,
      tools: { register(spec) { registered.push(spec); return () => {} } },
      userQuestions: { ask: () => { askCount++; throw new Error('extra confirmation question') } },
      effect(fn) { effects.push(fn) },
    })
  },
  effect(fn) { effects.push(fn) },
}

apply(ctx, {provider: 'deepseek-harness'})
assert.equal(confirmationRoute.path, '/api/formal-gates/confirmation-display')
assert.deepEqual(confirmationRoute.methods, ['POST'])
const acknowledge = async (session, receipt = 'original-receipt') => {
  const request = new Request('http://localhost' + confirmationRoute.path, {
    method: 'POST', body: JSON.stringify({rpcId: 'display-response', payload: {session, receipt}}),
  })
  return (await confirmationRoute.fetch(request)).json()
}
const history = await acknowledge('closed-session')
assert.equal(history.result.ok, false)
assert.equal(history.result.error.code, 'DISPLAY_RECEIPT_INACTIVE')
assert.match(history.result.error.message, /这个对话当前没有连着确认程序/)
assert(!logNow().includes('name=record_confirmation_display'))
// Registration completes only after the discovery round-trip; wait for the
// actual tool list, not a fixed delay.
if (!await waitFor('tools registered after discovery', () => registered.length === 5)) {
  throw new Error('control discovery did not finish:\n' + logNow())
}

const configure = registered.find((t) => t.name === 'configure')
const confirmControl = registered.find((t) => t.name === 'confirm_control')
const programSource = registered.find((t) => t.name === 'program_source')
const confirmNative = registered.find((t) => t.name === 'confirm_native')
ok('configure registered alongside confirmation tools', !!configure && !!confirmControl)
ok('discovery ping completed without user input', /PING_OK ping-discovery/.test(logNow()) && askCount === 0)

let userQuestions = {ask() { askCount++; throw new Error('extra confirmation question') }}
const records = []
let recordsAvailable = true
const loader = {async import(name) {
  if (name === '@deepseek-ai/dsh-session') return {}
  assert.equal(name, '@deepseek-ai/dsh-session-store')
  if (!recordsAvailable) throw new Error('no session record service')
  return {appendPluginRecord(session, type, data) {
    assert.equal(session, agent.session)
    assert.equal(type, 'plugin:formal-gates/confirmation')
    records.push(data)
  }}
}}
const agent = {id: 'session-1', session: {header: {id: 'session-1', cwd: '/project'}},
  ctx: {get(name) { return {userQuestions, loader}[name] }, effect(fn) { effects.push(fn) }}}
const execFor = (name = 'configure') => {
  const controller = new AbortController()
  return {
    name, callId: 'call-1', arguments: {},
    agent,
    signal: controller.signal,
    abort: () => controller.abort(),
  }
}

// First configure call: abort mid-flight; the client must send the cancel
// notification for that exact request id and reject only this promise.
const first = execFor()
const firstResult = configure.execute({ force: true, hold: true }, first).then(
  () => ({ resolved: true }),
  (error) => ({ error: String(error) }),
)
// The cached client's initialize is request id 1, so its first tools/call is
// id 2; wait until the service actually holds it before aborting.
await waitFor('first call reached the service', () => /CALL 2\b/.test(logNow()))
await waitFor('cached configure answers ping without user input', () => /PING_OK ping-held-configure/.test(logNow()))
ok('configure did not invoke user input', askCount === 0)
first.abort()
const outcome = await firstResult
ok('aborted configure rejects without running', !!outcome.error && /cancelled/.test(outcome.error))
await waitFor('cancel notification reached the service', () => /CANCELLED 2\b/.test(logNow()))
await waitFor('service replied late to the cancelled RPC', () => /LATE_REPLY 2\b/.test(logNow()))
ok('late successful RPC does not resolve the cancelled promise', !!outcome.error && !outcome.resolved)

// The same cached client must serve the next call: a second spawn or a dead
// client would both fail this. Request id 3 is the second tools/call.
const secondResult = await configure.execute({ force: true }, execFor())
let reply = {}
try { reply = JSON.parse(secondResult?.content?.[0]?.text ?? '') } catch {}
ok('second configure reply is exact', reply.status === 'selected' && reply.name === 'configure' && reply.root === '/project' && reply.requestId === 3)
ok('reused configure client answers ping', /PING_OK ping-configure-3/.test(logNow()))

const confirmation = execFor()
const confirmationResult = confirmControl.execute({ candidate: 3 }, confirmation).then(
  () => ({ resolved: true }),
  (error) => ({ error: String(error) }),
)
await waitFor('original control RPC is held with its identity', () => /HELD_CONTROL 4 candidate=3 session=session-1/.test(logNow()))
ok('granted control does not ask for confirmation again', askCount === 0)
await waitFor('held control answers ping independently', () => /PING_OK ping-held-control/.test(logNow()))
await waitFor('unknown request stays rejected', () => /UNKNOWN_REPLY -32601/.test(logNow()))
const confirmationPID = Number([...logNow().matchAll(/SPAWN (\d+)/g)].at(-1)?.[1])
confirmation.abort()
const cancelledConfirmation = await confirmationResult
ok('cancelled confirmation rejects', !!cancelledConfirmation.error && /cancelled/.test(cancelledConfirmation.error))
await waitFor('original control cancellation received', () => /CANCELLED 4\b/.test(logNow()))
ok('cancelled control preserves shared service', pidAlive(confirmationPID))
await new Promise((resolve) => setImmediate(resolve))
ok('cancelled control cannot resolve its held RPC', !cancelledConfirmation.resolved && askCount === 0)

// Teardown through ctx.effect closes the cached connection; every spawned
// service process must be dead afterwards.
const spawns = (logNow().match(/SPAWN (\d+)/g) || []).map((m) => Number(m.split(' ')[1]))
// Discovery and the live parent connection each own one service.
ok('single cached service process reused', spawns.length === 2)
const afterControl = JSON.parse((await configure.execute({force: true}, execFor())).content[0].text)
ok('shared connection remains usable after control cancellation', afterControl.requestId === 5 && afterControl.status === 'selected')

const sourceResult = await programSource.execute({}, execFor('program_source')).then(result => ({result}), error => ({error: String(error)}))
ok('rootless tool receives no undeclared session root', sourceResult.result?.content?.[0]?.text === 'original program source')
if (sourceResult.error) console.log(sourceResult.error)
await assert.rejects(programSource.execute({root: '/explicit'}, execFor('program_source')), /unknown field "root"/)
ok('caller arguments retain server validation', true)
const [repeatedSource, explicitRoot, sessionRoot] = await Promise.all([
  programSource.execute({}, execFor('program_source')).catch(error => ({error: String(error)})),
  configure.execute({force: true, root: '/selected project'}, execFor()),
  configure.execute({force: true}, execFor()),
])
ok('parallel rootless call preserves its arguments', repeatedSource.content?.[0]?.text === 'original program source')
ok('explicit project root is retained', JSON.parse(explicitRoot.content[0].text).root === '/selected project')
ok('parallel default root uses the original session cwd', JSON.parse(sessionRoot.content[0].text).root === agent.session.header.cwd)
for (const args of [{material: '/original saved/原决定.json'}, {root: '/material project', material: '/original saved/原决定.json'}]) {
  const result = await confirmNative.execute(args, execFor('confirm_native'))
  assert.deepEqual(JSON.parse(result.content[0].text), args)
}
ok('native material path and explicit root are forwarded verbatim', true)

const pendingDisplay = await confirmControl.execute({candidate: 8}, execFor('confirm_control'))
const body = '完整正文。\n\n下一段。'
const card = receipt => ({session: agent.id, body, receipt})
assert.deepEqual(records.splice(0), [card('disconnected-receipt')])
assert.equal(pendingDisplay._meta, undefined)
const disconnect = async pid => {
  const heldPings = (logNow().match(/PING_OK ping-held-configure/g) ?? []).length
  const interrupted = configure.execute({force: true, hold: true}, execFor()).then(() => ({}), error => ({error: String(error)}))
  await waitFor('service holds the call before disconnection', () => (logNow().match(/PING_OK ping-held-configure/g) ?? []).length > heldPings)
  process.kill(pid)
  ok('disconnected service rejects its pending call', /control service closed/.test((await interrupted).error))
}
await disconnect(confirmationPID)
const disconnected = await acknowledge(agent.id, 'disconnected-receipt')
assert.equal(disconnected.result.ok, false)
assert.match(disconnected.result.error.message, /原 DSH 对话的确认连接已断开/)
assert.notEqual(disconnected.result.error.code, 'DISPLAY_RECEIPT_INACTIVE')
const questions = userQuestions
const displays = () => (logNow().match(/NATIVE_DISPLAY advertised/g) ?? []).length
assert.equal(displays(), 1)
for (const absent of ['web', 'formal-gates-dsh', '@deepseek-ai/dsh-client-ui-user-questions', 'userQuestions', 'records']) {
  userQuestions = absent === 'userQuestions' ? undefined : questions
  recordsAvailable = absent !== 'records'
  const clientModules = {clientPath: id => id === absent ? undefined : web.clientModules.clientPath(id)}
  mountServices(absent === 'web' ? {connection: web.connection} : {...web, clientModules})
  const result = await programSource.execute({}, execFor('program_source'))
  assert.equal(result.content[0].text, 'original program source')
  ok('reconnection without ' + absent + ' does not advertise a display', displays() === 1)
  const pid = Number([...logNow().matchAll(/SPAWN (\d+)/g)].at(-1)?.[1])
  spawns.push(pid)
  await disconnect(pid)
}
userQuestions = questions
recordsAvailable = true
mountServices(web)
const restoredSource = await programSource.execute({}, execFor('program_source')).catch(error => ({error: String(error)}))
ok('reconnected rootless call preserves its arguments', restoredSource.content?.[0]?.text === 'original program source')
const restoredRoot = JSON.parse((await configure.execute({force: true}, execFor())).content[0].text)
ok('reconnected project call retains the session cwd', restoredRoot.root === agent.session.header.cwd)
const restoredPID = Number([...logNow().matchAll(/SPAWN (\d+)/g)].at(-1)?.[1])
spawns.push(restoredPID)
ok('reconnection owns a new service', restoredPID !== confirmationPID)
recordSessions = true
const worker = registered.find(tool => tool.name === 'worker')
for (const childId of ['first-child', 'sibling-child']) {
  const child = {id: childId, session: {header: {id: childId, parentSession: agent.id, origin: 'subagent', cwd: '/child-workspace/' + childId}},
    ctx: {get(name) { return name === 'agents' ? {get: id => id === agent.id ? agent : undefined} : undefined }}}
  for (const operation of ['input', 'workspace', 'submit']) {
    const args = {operation, arguments: {original: operation + ':' + childId}}
    const exec = {...execFor('worker'), agent: child, callId: operation + ':' + childId}
    const wire = JSON.parse((await worker.execute(args, exec)).content[0].text)
    assert.deepEqual(wire.arguments, args, 'a child workspace must not become an explicit engine root or copy a binding')
    assert.deepEqual(wire._meta, {'formal-gates/owner': {session: childId, parent: agent.id, transcript: '/native/' + childId, provider: 'deepseek-harness'},
      'formal-gates/call-id': exec.callId})
  }
  const explicit = {operation: 'workspace', arguments: {action: 'context'}, root: '/explicit-original-project'}
  const wire = JSON.parse((await worker.execute(explicit, {...execFor('worker'), agent: child})).content[0].text)
  assert.deepEqual(wire.arguments, explicit)
}
ok('registered native workers preserve exact semantic arguments and actual caller scope across child workspaces and reconnection', true)

const dispatches = []
const payload = mode => ({root: '/same-project', run: 1, candidate: 7, summary: mode})
const permissions = [
  ['ApprovalError', 'APPROVAL_REJECTED', 'HOST_PERMISSION_REJECTED'],
  ['ApprovalError', 'APPROVAL_CANCELLED'],
  ['ApprovalError', 'APPROVAL_UNAVAILABLE'],
  ['AbortError', 'ABORTED'],
  ['AbortError', 'ABORTED_BEFORE_DISPATCH'],
  ['AutoReviewDeniedError', 'AUTO_REVIEW_DENIED'],
  ['AutoReviewFailedError', 'AUTO_REVIEW_FAILED'],
  ['PolicyError', 'APPROVAL_REJECTED'],
].map(([name, code, expected = code]) => ({
  params: {root: '/same-project', run: 1, material: '/decisions/' + name + '-' + code, summary: 'original permission'},
  failure: {message: 'original ' + code, info: {name, code}},
  expected,
}))
const nativeScope = agent.ctx
nativeScope.get = name => {
  if (name === 'sandboxPolicy') return {resolve: ({session}) => ({mode: 'danger-full-access', workspaceRoot: session.header.cwd})}
  if (name === 'tools') return {executable() {}, get: tool => registered.find(entry => entry.name === tool)}
  if (name === 'userQuestions') return userQuestions
  if (name === 'loader') return {async import(name) {
    assert.equal(name, '@deepseek-ai/dsh-tools/pipeline')
    return {ToolExecutionPipeline: class {
      constructor(scope) { assert.equal(scope, nativeScope) }
      async prepare(input) {
        if (input.name === 'confirm_native') {
          const {params, failure} = permissions.find(test => test.params.material === input.arguments.material)
          assert.deepEqual(input.arguments, params)
          return {kind: 'post-result', exec: input, result: {isError: true, error: failure}}
        }
        dispatches.push(input)
        return {kind: 'dispatch', exec: input}
      }
      async dispatch(input) { return {kind: 'post-result', result: {value: {arguments: input.arguments}}} }
      async complete(_input, outcome) { return outcome.result }
    }}
  }}
}
const requestPermission = await nativeControls({...execFor('drive'), rootCallId: 'original-root', token: Symbol('drive'), toolSet: {}})
for (const {params, failure, expected} of permissions) {
  const reply = await requestPermission(params, new AbortController().signal)
  assert.deepEqual(reply, {error: {code: -32000, message: failure.message, data: {name: failure.info.name, code: expected}}})
}
console.log('PASS nativeControl translates only the explicit approval rejection')
for (const mode of ['parallel', 'parallel-finished', 'completed', 'cancelled']) {
  const makeExecution = subject => ({...execFor('worker'), callId: 'same-provider-call', rootCallId: 'same-dsh-root', token: Symbol(subject), toolSet: {}})
  const original = makeExecution('original')
  const parallel = makeExecution('parallel')
  const invoke = (subject, execution) => worker.execute({root: '/same-project', operation: 'control-routing', arguments: {mode, subject}}, execution)
  const first = invoke('original', original).catch(error => ({error}))
  await waitFor('original route established for ' + mode, () => logNow().includes('ORIGINAL ' + mode + '\n'))
  if (mode === 'completed') assert.equal((await first).content[0].text, 'original complete')
  const second = invoke('parallel', parallel)
  await waitFor('parallel route established for ' + mode, () => logNow().includes('PARALLEL ' + mode + '\n'))
  if (mode === 'cancelled') original.abort()
  const reply = await first
  if (mode === 'cancelled') assert.match(String(reply.error), /request cancelled/)
  else assert.equal(reply.content[0].text, 'original complete')
  assert.equal((await second).content[0].text, 'parallel complete')
  const prefix = 'REVERSE ' + mode + ' '
  const response = JSON.parse(logNow().split('\n').find(line => line.startsWith(prefix)).slice(prefix.length))
  if (mode === 'completed' || mode === 'cancelled') {
    assert.match(response.error?.message, /HOST_PERMISSION_UNAVAILABLE/)
    assert(!dispatches.some(input => input.arguments.summary === mode))
  } else {
    assert.deepEqual(response.result, {arguments: payload(mode)})
    const current = dispatches.find(input => input.arguments.summary === mode)
    assert.equal(current.parent, original.token)
    assert.equal(current.agent, original.agent)
    assert.equal(current.rootCallId, original.rootCallId)
    assert.equal(current.toolSet, original.toolSet)
    assert.match(current.callId, /^same-provider-call:control:/)
  }
}
assert.equal(dispatches.length, 2)
console.log('PASS nativeControl routes concurrent and late frames by the original RPC request')

// A root call under a confined mode lends the parent's command-independent
// sandbox shell with its command source and records it with the mode it was
// lent under; a danger-full-access call lends none.
let sandboxMode = 'read-only'
let sandboxAvailable = true
let changeMode
const lent = []
Object.assign(agent.session, {seq: 2, inheritedEventCount: 0, snapshotEvents: () =>
  ['lending-confined', 'lending-full'].map(callId => ({type: 'tool/call', data: {callId, turn: 4}}))})
const shell = process.platform === 'win32' ? 'pwsh' : 'bash'
nativeScope.get = name => {
  if (name === 'tools') return {executable: tool => tool === shell ? {} : undefined, get: tool => registered.find(entry => entry.name === tool)}
  if (name === 'loader') return {async import() { return {ToolExecutionPipeline: class {}} }}
  if (name === 'sandboxPolicy') return {resolve: ({session}) => ({mode: sandboxMode, workspaceRoot: '/project', sessionId: session.header.id})}
  if (name === 'sandbox' && sandboxAvailable) return {async confine(argv, policy) {
    lent.push({argv, policy})
    if (changeMode) sandboxMode = changeMode
    return {argv: [basename(process.execPath), '--workspace', policy.workspaceRoot, '--mode', policy.mode, '--', ...argv]}
  }}
  if (name === 'userQuestions') return userQuestions
}
const commandSource = async callId => {
  await configure.execute({force: true}, {...execFor(), callId, rootCallId: callId, token: Symbol(callId), toolSet: {}})
  const frame = logNow().split('\n').filter(line => line.startsWith('RPC ') && line.includes(callId)).at(-1)
  const source = JSON.parse(frame.slice('RPC '.length)).params._meta['formal-gates/native-command-source']
  return {source, record: JSON.parse(readFileSync(source.policy, 'utf8'))}
}
const confined = await commandSource('lending-confined')
assert.equal(confined.source.turn, '4')
assert(isAbsolute(confined.source.sandbox.argv[0]) && basename(confined.source.sandbox.argv[0]) === basename(process.execPath))
assert.deepEqual(confined.source.sandbox, {argv: [confined.source.sandbox.argv[0], '--workspace', '/project', '--mode', 'read-only', '--']})
assert.deepEqual(lent, [{argv: [], policy: {mode: 'read-only', workspaceRoot: '/project', sessionId: undefined}}])
assert.equal(confined.record.mode, 'read-only')
assert.deepEqual(confined.record.sandbox, confined.source.sandbox)
sandboxMode = 'danger-full-access'
const unconfined = await commandSource('lending-full')
assert.equal(unconfined.source.turn, '4')
assert(!('sandbox' in unconfined.source) && !('sandbox' in unconfined.record))
assert.equal(unconfined.record.mode, 'danger-full-access')
assert.equal(lent.length, 1)
sandboxMode = 'workspace-write'
sandboxAvailable = false
await assert.rejects(commandSource('missing-launcher'), /HOST_PERMISSION_UNAVAILABLE.*sandbox launcher/)
sandboxMode = undefined
await assert.rejects(commandSource('missing-policy'), /HOST_PERMISSION_UNAVAILABLE.*sandbox policy/)
sandboxMode = 'workspace-write'
sandboxAvailable = true
changeMode = 'danger-full-access'
await assert.rejects(commandSource('changed-policy'), /HOST_PERMISSION_UNAVAILABLE.*sandbox changed/)
assert(!logNow().includes('changed-policy'))
console.log('PASS a confined root call lends its sandbox shell with the command source and its sandbox record')

const step = {kind: 'enter', messages: []}
const [preparation, decision] = await Promise.all([
  confirmControl.execute({candidate: 9}, execFor('confirm_control')),
  preStep({agent, messages: [], signal: new AbortController().signal}, async () => step),
])
assert.equal(decision, step)
await assert.rejects(confirmControl.execute({candidate: 10}, execFor('confirm_control')), /原 DSH 主对话/)
const preparedCards = records.splice(0).sort((a, b) => a.receipt.localeCompare(b.receipt))
assert.deepEqual(preparedCards, [card('automatic-receipt'), card('original-receipt')])
assert(!JSON.stringify(confirmControl.output.render({}, preparation)).includes('original-receipt'))
assert(!JSON.stringify(confirmControl.output.render({}, preparation)).includes(body))
assert.deepEqual(confirmControl.output.presentationMeta({}, preparation), {content: preparation.content})
assert.equal(displays(), 2)
const foreign = await acknowledge('foreign')
assert.equal(foreign.result.ok, false)
assert.equal(foreign.result.error.code, 'DISPLAY_RECEIPT_INACTIVE')
assert.match(foreign.result.error.message, /这个对话当前没有连着确认程序/)
assert(!logNow().includes('name=record_confirmation_display'))
const stale = await acknowledge(agent.id, 'disconnected-receipt')
assert.equal(stale.result.error.code, 'DISPLAY_RECEIPT_INACTIVE')
const received = await displayDshRecord(preparedCards[1], acknowledge)
assert.equal(received.rpcId, 'display-response')
assert.equal(received.result.ok, true)
assert.deepEqual(records.splice(0), [card('next-receipt')])
assert.equal(logNow().match(/name=record_confirmation_display/g)?.length, 2)
const replayed = await acknowledge(agent.id)
assert.equal(replayed.result.ok, false)
assert.equal(replayed.result.error.code, 'DISPLAY_RECEIPT_INACTIVE')
assert.equal(records.length, 0)
assert.match(replayed.result.error.message, /确认程序里已没有这张确认的待办/)
const invalid = await acknowledge(agent.id, '')
assert.equal(invalid.result.ok, false)
assert.notEqual(invalid.result.error.code, 'DISPLAY_RECEIPT_INACTIVE')
console.log('PASS the native display route carries its private receipt back on the original root control connection')

for (const fn of [...effects].reverse()) {
  // effect callbacks return the actual teardown; invoke both.
  const cleanup = fn()
  if (typeof cleanup === 'function') await cleanup()
}
await waitFor('cached service process exited', () => spawns.every((pid) => !pidAlive(pid)), 5000)
ok('all spawned service processes are dead', spawns.length > 0 && spawns.every((pid) => !pidAlive(pid)))

const log = logNow()
ok('exact request id cancelled', /CANCELLED 2\b/.test(log))
ok('second call reached the service', /CALL 3 name=configure root=\/project/.test(log))
ok('all operations avoided extra questions', askCount === 0)

console.log(failures === 0 ? 'ALL OK' : failures + ' FAILURES')
process.exit(failures === 0 ? 0 : 1)
