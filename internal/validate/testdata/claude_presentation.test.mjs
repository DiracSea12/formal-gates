import assert from 'node:assert/strict'
import {readFile} from 'node:fs/promises'

const source = await readFile(new URL('../claude_worker.js', import.meta.url), 'utf8')
const {register} = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'))
const hooks = new Map()
register((name, matcher, callback) => hooks.set(name === 'tool.call' && callback ? 'tool.scope' : name, callback ?? matcher))
const tool = 'mcp__plugin_formal-gates_formal-gates__confirm_control'
const marker = 'confirmation:' + 'a'.repeat(43)
const body = '发生了什么\n\n原问题。\n\n这次怎么改\n\n保留原候选及其材料。\n\n会重做什么\n\n只处理受影响的节点。'
const delivery = {confirmationMarker: marker, feedback: body, feedbackSources: [{kind: 'native-reply'}, {confirmationPresentation: marker}]}
const originalRequest = {tool, tool_use_id: 'toolu_current', candidate: 3, presentation: {fixes: ['保留原候选及其材料。']}}
const moved = {result: [], text: `MCP tool "plugin:formal-gates:formal-gates/drive" is still running after 120s. It was moved to the background as task k1 and keeps running; you'll receive a notification with the result when it completes.`}

// resumes is the run that the repeated call continues instead of replaying its arguments.
function fixture({placeable = true, origin = 'engine', resumes} = {}) {
  const requests = []
  const writes = []
  const notices = []
  const noticesPlaced = []
  const renders = []
  const files = new Map()
  // The service keeps the facts of a finished call until the plugin asks for them.
  const held = new Map()
  const $ = {
    plugin: {name: 'formal-gates'},
    state: {get: async ref => (assert.deepEqual(ref, {plugin: 'engine', key: 'mode'}), {value: 'bypassPermissions', version: 1})},
    session: {id: async () => 'main', append: async ({message}) => {
      notices.push(message.content[0].text)
      return {uuid: 'notice', message: {type: 'user', isMeta: true}}
    }},
    mcp: {connect: async () => ({server: 'formal-gates'}), call: async (server, name, input) => {
      assert.deepEqual([server, name, input.operation, input.source.session], ['formal-gates', 'worker', 'operations', 'main'])
      const facts = held.get(input.arguments.call) ?? null
      held.delete(input.arguments.call)
      return publish(`C:\\Temp\\connection-1\\facts-${files.size}.json`, facts)
    }},
    fs: {read: async path => files.get(path), write: async (path, value) => writes.push([path, JSON.parse(value)])},
    ui: {
      place: async ({id}) => {
        if (!placeable) return {isPlaced: false}
        const props = {id, plugin: 'formal-gates'}
        const requestId = `render-${id}`
        // The host draws the row after place has returned.
        renders.push(new Promise(resolve => setImmediate(resolve)).then(async () => {
          const text = await hooks.get('ui.render')($, {props, requestId, surface: 'terminal'}, async () => undefined)
          if (text) noticesPlaced.push(text)
        }))
        return {isPlaced: true, requestId}
      },
      panes: async () => [],
      resolve: async () => ({Text: ({children}) => children}),
    },
  }
  const publish = (name, result, text) => {
    assert(!files.has(name))
    files.set(name, JSON.stringify({result, text}))
    return {text: JSON.stringify({payloads: [name]})}
  }
  const answer = (input, text, facts) => {
    held.set(input.tool_use_id, facts)
    return {result: {}, text}
  }
  const invoke = (event, first, replies = []) => hooks.get('tool.scope')($, event, scoped =>
    hooks.get('tool.call')($, scoped, Object.assign(async input => {
      requests.push(input)
      const reply = replies[requests.length - 1]
      if (reply) return reply
      if (requests.length === 1) return answer(input, '原准备正文', first)
      assert.deepEqual(input, resumes ? {...requests[0], source: {...requests[0].source, resumes}} : requests[0])
      await Promise.all(renders)
      assert.equal(noticesPlaced[0], body, 'the exact original body is drawn while the same native tool request is open')
      return answer(input, '原窗口已取消', {})
    }, {origin: {plugin: origin}})))
  return {requests, writes, notices, noticesPlaced, invoke, publish, $}
}

const actual = fixture()
const result = await actual.invoke(originalRequest, {feedbackDeliveries: [delivery]})
assert.equal(actual.requests.length, 2)
assert.deepEqual(actual.writes, [[`C:\\Temp\\connection-1\\toolu_current.confirmation-${'a'.repeat(43)}.json`,
  {session: 'main', marker, requestId: 'render-toolu_current-0'}]])
assert.deepEqual(actual.noticesPlaced, [body])
assert.deepEqual(actual.notices, [], 'the reply reaches the model once, as the result of its call')
assert.equal(result.text, '原窗口已取消')
assert.equal(await hooks.get('ui.render')(actual.$, {props: {id: 'toolu_current-0', plugin: 'different-plugin'}, requestId: 'render-toolu_current-0'}, async () => 'foreign'), 'foreign')
await hooks.get('classic.PostCompact')(actual.$, {}, async () => ({}))
assert.equal(await hooks.get('ui.render')(actual.$, {props: {id: 'toolu_current-0', plugin: 'formal-gates'}, requestId: 'render-toolu_current-0'}, async () => 'retired'), 'retired')

// The service decides what an observation reported during the drive still tells.
for (const told of ['', '另一项工作停在新的问题']) {
  const observing = fixture()
  const operation = {provider: 'claude-code', operation: 'observe', parent: 'another-parent', execution: {runId: 'run'}, request: {engine: {root: 'C:\\project'}}}
  const service = observing.$.mcp.call
  observing.$.mcp.call = async (server, name, input) => {
    if (input.operation === 'operations') return service(server, name, input)
    assert.deepEqual([name, input.operation], ['worker', 'observe'])
    return observing.publish('C:\\Temp\\connection-1\\observed.json', {}, told)
  }
  await observing.invoke(originalRequest, {operations: [operation], feedbackDeliveries: [delivery]})
  assert.deepEqual(observing.notices, told ? [told] : [])
  assert.deepEqual(observing.noticesPlaced, [body])
}

const replied = fixture({resumes: 'run-parent'})
await replied.invoke({tool: 'mcp__plugin_formal-gates_formal-gates__drive', tool_use_id: 'toolu_reply', reply: {item: 'run-child/VERIFY/digest', findings: []}},
  {feedbackDeliveries: [{...delivery, resumeRunId: 'run-parent'}]})
assert.equal(replied.requests.length, 2, 'an accepted reply is not handled again after its run asks the user')
assert.equal(replied.requests[0].source.resumes, undefined)

const children = fixture({resumes: 'run-parent'})
const drive = {tool: 'mcp__plugin_formal-gates_formal-gates__drive', tool_use_id: 'toolu_children'}
const secondMarker = 'confirmation:' + 'b'.repeat(43)
const second = {confirmationMarker: secondMarker, feedback: '第二个子运行的原生问题', feedbackSources: [{confirmationPresentation: secondMarker}]}
await children.invoke(drive, {feedbackDeliveries: [{...delivery, resumeRunId: 'run-parent'}, second]})
assert.deepEqual(children.noticesPlaced, [body, second.feedback])
assert.deepEqual(children.writes.map(([, receipt]) => receipt), [
  {session: 'main', marker, requestId: 'render-toolu_children-0'},
  {session: 'main', marker: secondMarker, requestId: 'render-toolu_children-1'},
])
assert.equal(children.requests.length, 2)

const ordinary = fixture()
await ordinary.invoke(originalRequest, {feedbackDeliveries: [{feedbackSources: [{kind: 'pending-ask'}], feedback: '正文里的 confirmation: 不是展示来源'}]})
assert.equal(ordinary.requests.length, 1)
assert.deepEqual(ordinary.noticesPlaced, [])
assert.deepEqual(ordinary.writes, [])

for (const missing of [
  {placeable: false},
  {origin: 'foreign-plugin'},
]) {
  const attempt = fixture(missing)
  assert.equal((await attempt.invoke(originalRequest, {feedbackDeliveries: [delivery]})).text, '原准备正文')
  assert.equal(attempt.requests.length, 1, 'missing native evidence cannot reopen the confirmation tool')
  assert.equal(attempt.writes.length, 0)
}
for (const replies of [[moved], [undefined, moved]]) {
  const background = fixture()
  assert.equal(await background.invoke(originalRequest, {feedbackDeliveries: [delivery]}, replies), moved, 'the host reply reaches the conversation unchanged')
  assert.equal(background.requests.length, replies.length)
  assert.deepEqual(background.notices, [])
}
for (const text of ['{"payloads":', '{}']) {
  const damaged = fixture()
  damaged.$.mcp.call = async () => ({text})
  assert.ok((await damaged.invoke(originalRequest, {})).deny, 'damaged facts still fail')
}
const worker = fixture()
await worker.invoke({...originalRequest, agentId: 'child'}, {feedbackDeliveries: [delivery]})
assert.deepEqual(worker.requests[0].source, {session: 'main', agent: 'child'})
assert.equal(worker.requests.length, 1)
assert.equal(worker.writes.length, 0)
