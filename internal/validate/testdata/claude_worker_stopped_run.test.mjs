// A child keeps working while its run cannot go on, and the parent hears the reason once.
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'

const input = JSON.parse(readFileSync(process.argv[2], 'utf8'))
const source = readFileSync(new URL('../claude_worker.js', import.meta.url), 'utf8')
const driver = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'))
const hooks = []
driver.register((event, filter, handler) => hooks.push({event, filter: handler ? filter : {}, handler: handler ?? filter}))
function dispatch(name, event, next) {
  const matching = hooks.filter(hook => hook.event === name &&
    Object.entries(hook.filter).every(([key, pattern]) => pattern.test(event[key] ?? '')))
  const invoke = (index, value) => index === matching.length ? next(value) : matching[index].handler($, value, forwarded => invoke(index + 1, forwarded))
  return invoke(0, event)
}

const child = input.reference
const agent = {id: child.session, type: child.agentType, spawnedBy: 'formal-gates', status: 'running'}
const told = []
const $ = {
  state: {get: async () => ({value: 'bypassPermissions', version: 1})},
  env: {get: async () => undefined},
  session: {id: async () => input.parent, cwd: async () => input.root,
    append: async ({message}) => (told.push(message.content[0].text), {uuid: 'fed-back', message: {type: 'user', isMeta: true}})},
  prompt: {submit: async ({text}) => (told.push(text), {})},
  agent: {list: async () => [agent], register: async spec => ({agent: 'formal-gates:' + spec.name})},
  fs: {read: async path => readFileSync(path, 'utf8')},
  mcp: {connect: async () => ({server: 'formal-gates'}), call: async (_, name, args) => {
    const response = await (await fetch(input.url, {method: 'POST', body: JSON.stringify({method: 'tools/call', params: {name, arguments: args}})})).json()
    return response.error ? {isError: true, text: response.error} : {text: JSON.stringify(response.result)}
  }},
}

await dispatch('session.start', {cwd: input.root}, async () => {})
assert.deepEqual(told, [], 'a run that goes on has nothing to report')
await fetch(input.url + '/stop', {method: 'POST'})
async function step(event) {
  let sent = 0
  for await (const _ of dispatch('turn.step', {turnId: child.turn, model: 'claude-opus-model', effort: 'max', ...event}, async function* () { sent++ }));
  assert.equal(sent, 1, 'a model request was withheld: ' + JSON.stringify({event, told}))
}
// The host does not send a request whose hook failed, so the child would stop there.
for (const index of [1, 2]) {
  await step({agentId: child.session, index})
  await step({index: 0})
}
agent.status = 'completed'
await dispatch('turn.complete', {agentId: child.session, turnId: child.turn, reason: 'answer', isAborted: false}, async () => {})
assert.equal(told.length, 1, 'the parent was not told once: ' + JSON.stringify(told))
assert.equal(told[0].split(input.reason).length, 2, told[0])
