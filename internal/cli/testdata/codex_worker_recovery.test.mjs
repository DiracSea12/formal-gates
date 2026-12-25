// Consume the original program through a live local MCP service. No model or
// native user decision participates in this boundary check.
import assert from 'node:assert/strict'

const [endpoint, root] = process.argv.slice(2)
const calls = []
async function invoke(name, arguments_) {
  calls.push({name, arguments: arguments_})
  const response = await fetch(endpoint, {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({name,arguments:arguments_})})
  const body = await response.text()
  assert.equal(response.ok, true, body)
  const frame = JSON.parse(body)
  assert.equal(frame.error, undefined, JSON.stringify(frame.error))
  return frame.result
}
const guide = (await invoke('program_source', {})).content[0].text
const [, code] = guide.match(/```js\n([^]*?)\n```/)
const prefix = 'mcp__local_peer__'
const unavailable = async () => { throw Error('A terminal recovery boundary issued an unexpected native operation') }
let waits = 0
const tools = {
  [prefix+'program_source']:input => invoke('program_source',input),
  [prefix+'drive']:input => invoke('drive',input),
  [prefix+'worker']:input => invoke('worker',input),
  native__spawn_agent:unavailable,
  native__interrupt_agent:unavailable,
  native__send_message:unavailable,
  native__wait_agent:async () => { waits++; throw Error('The original driver waited after the actual recovery Ask') },
}
// The cell is the code program_source shows with only its input placeholder filled.
const cell = code.replace('<JSON string containing the input object>', JSON.stringify(JSON.stringify({root})))
let result, failure
// The loader and the driver it constructs share the Code Mode globals.
globalThis.tools = tools
globalThis.ALL_TOOLS = Object.keys(tools).map(name => ({name}))
globalThis.text = value => { result = value }
const run = new (Object.getPrototypeOf(async function(){}).constructor)(cell)
try { await run() }
catch(error) { failure = String(error) }
console.log(JSON.stringify({calls,waits,result,failure}))
assert.equal(failure,undefined)
assert.equal(waits,0)
assert.equal(typeof result,'string')
assert.match(result, /Reading the review document failed: access denied/)
assert.match(result, /choice = fresh[^\n]+\n[^\n]*choice = abort/)
