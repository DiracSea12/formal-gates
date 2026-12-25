import { once } from 'node:events'
import { copyFileSync, existsSync, mkdtempSync, writeFileSync } from 'node:fs'
import { createInterface } from 'node:readline'
import assert from 'node:assert/strict'
import { dirname, isAbsolute, join } from 'node:path'
import { pathToFileURL } from 'node:url'

// Stage the unchanged driver next to the fixture's installation binding.
export function loadDshPlugin() {
  const launcher = process.env.FORMAL_GATES_TEST_DSH_LAUNCHER
  if (!launcher || !isAbsolute(launcher)) throw new Error('The fixture requires an absolute DSH launcher path')
  const dir = mkdtempSync(join(dirname(launcher), 'dsh-plugin-'))
  const driver = join(dir, 'formal-gates.mjs')
  copyFileSync(new URL('../dsh_plugin.mjs', import.meta.url), driver)
  writeFileSync(join(dir, 'launcher.json'), JSON.stringify(launcher))
  return import(pathToFileURL(driver).href)
}

export function nativeChildFixtureLoader(scope, createUserMessage) {
  return {
    async import(name) {
      if (name === '@deepseek-ai/dsh-scope') return {scopeOf: () => scope, scopeParentOf: () => undefined}
      if (name === '@deepseek-ai/dsh-user-approval') return {setApprovalPolicy: (session, policy) => session.append('approval/policy', {policy})}
      assert.equal(name, '@deepseek-ai/dsh-llm')
      assert.equal(typeof createUserMessage, 'function')
      return {createUserMessage}
    },
  }
}

export async function mountDshSessions(ctx, load) {
  const {SessionStore} = await load('dsh-session')
  if (SessionStore) return new SessionStore(ctx)
  const {PersistedSessionDataService} = await load('dsh-session-data-persisted')
  const {SessionStore: Store} = await load('dsh-session-store')
  new PersistedSessionDataService(ctx)
  return new Store(ctx)
}

export async function createDshSession(ctx, id, meta) {
  if (ctx.sessions.create) return ctx.sessions.create(id, {meta})
  const session = ctx.sessions.prepare(await ctx.sessionData.create(id, meta), {mode: 'create'})
  ctx.sessions.enter(session)
  ctx.sessions.announce(session)
  return session
}

// The run belongs to the persisted SDK session before it issues a review.
export async function waitForDshReview(ctx, session) {
  const transcript = ctx.sessionPersistence.locate(session.header).path
  assert(existsSync(transcript), 'original SDK did not persist its session')
  const input = createInterface({input: process.stdin})
  const ready = once(input, 'line')
  console.log(JSON.stringify({session: session.id, provider: 'deepseek-harness', transcript}))
  const [requestId] = await ready
  assert(requestId)
  input.close()
  return {transcript, requestId}
}

// dshReplyText is what the conversation reads from one tool response. The model
// sees all of a response, so nothing else may stand beside that text.
export function dshReplyText(response) {
  assert.equal(response.structuredContent, undefined, JSON.stringify(response))
  return response.content.map(block => block.text).join('\n')
}

// dshReplyWork lists the work a reply hands to the conversation.
export function dshReplyWork(text) {
  const headings = [...text.matchAll(/^工作项 (\w+)：(.*)\nitem = (\S+)$/gm)]
  return headings.map((heading, index) => {
    const body = text.slice(heading.index + heading[0].length, headings[index + 1]?.index)
    return {kind: heading[1], message: heading[2], item: heading[3], body: body.trim(),
      quoted: body.match(/----- 正文开始 -----\n([^]*?)\n----- 正文结束 -----/)?.[1]}
  })
}

// assertNoDshAnswer checks that a reply reports no answer from the user.
export function assertNoDshAnswer(text) {
  assert(!text.includes('用户在表单中的回答：'), text)
  assert(!dshReplyWork(text).some(task => task.kind === 'SHOW'), text)
}

export function reopenDshReview(text, runId) {
  assertNoDshAnswer(text)
  assert(text.startsWith(`流程：${runId}\n流程正在等待决定。`), text)
  const [work, ...rest] = dshReplyWork(text)
  assert.deepEqual([work?.kind, rest.length], ['DECISION', 0], text)
  assert(work.item.startsWith(runId + '/DECISION/'))
  assert.match(work.message, /reply\.choice 选择 reopen，重新打开原题。/)
  assert.equal(work.body, '')
  return {item: work.item, choice: 'reopen'}
}

export async function mountDshSDKTools(ctx, load) {
  const {ToolRuntime} = await load('dsh-tools')
  const tools = new ToolRuntime(ctx)
  if (typeof tools.setRoot === 'function') {
    const registry = await load('dsh-tool-registry-native')
    registry.apply(ctx)
    return {tools, batchAPI: true}
  }
  const batchAPI = typeof tools.setExecutor === 'function'
  if (batchAPI) {
    const executor = await load('dsh-tool-executor-native')
    executor.apply(ctx)
  }
  return {tools, batchAPI}
}

export async function captureDshStep(agent, signal) {
  const tools = agent.ctx.tools
  if (typeof tools.getAll === 'function') {
    const {ToolStep} = await agent.ctx.get('loader').import('@deepseek-ai/dsh-tools/pipeline')
    return {toolStep: ToolStep.capture(tools, agent)}
  }
  return {toolSet: await tools.resolve({agent, modelSelection: agent.model.current(), signal})}
}

export function dshWebServices(register) {
  const bundles = new Map([
    ['formal-gates-dsh', '/plugins/formal-gates-dsh/client.js'],
    ['@deepseek-ai/dsh-client-ui-user-questions', '/plugins/user-questions/client.js'],
  ])
  return {
    connection: {fetch: {register}},
    webServer: {},
    clientModules: {clientPath: id => bundles.get(id)},
  }
}

export function mountDshDisplay(ctx, register) {
  for (const [key, service] of Object.entries(dshWebServices(register))) ctx.reflect.provide(key, service)
}

export function captureDshRecords(ctx) {
  const records = []
  ctx.on('session/event', (session, event) => {
    if (event.type === 'plugin:formal-gates/confirmation') records.push({session, event})
  })
  return (session, result) => {
    assert.equal(records.length, 1, 'expected one original session display')
    const record = records.shift()
    assert.equal(record.session, session)
    assert.equal(record.event.ignorable, true)
    assert.equal(record.event.surfaceOp, undefined)
    const card = record.event.data
    assert.equal(card.session, session.id)
    assert(card.body && card.receipt)
    assert.equal(result.meta?.['formal-gates/confirmation'], undefined)
    assert(!JSON.stringify(result.content).includes(card.receipt))
    return card
  }
}

// Exercise the registered callback with the card in the original SDK session.
export function captureDshConfirmationDisplay(ctx) {
  let route
  mountDshDisplay(ctx, registered => { route = registered })
  return async (session, display) => {
    assert.equal(route?.path, '/api/formal-gates/confirmation-display')
    assert.deepEqual(route.methods, ['POST'])
    assert.equal(typeof display.receipt, 'string')
    assert(display.receipt)
    const rpcId = 'original-confirmation-display'
    const response = await route.fetch(new Request('http://localhost' + route.path, {
      method: 'POST', body: JSON.stringify({rpcId, payload: {session, receipt: display.receipt}}),
    }))
    const reply = await response.json()
    assert.equal(reply.rpcId, rpcId)
    return reply.result
  }
}
