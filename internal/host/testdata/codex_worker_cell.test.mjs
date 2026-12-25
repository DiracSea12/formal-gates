// Run the Codex controller cell against local tool doubles. No host, plugin
// service, or model participates.
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'

const cell = readFileSync(process.argv[2], 'utf8')
const run = new (Object.getPrototypeOf(async function () {}).constructor)('tools', 'ALL_TOOLS', 'text', cell)
const served = {content: [{type: 'text', text: 'how to use the program'}], structuredContent: {source: 'return {input, served: true}'}}

async function execute(names, reply = served) {
  const calls = []
  const shown = []
  const tools = Object.fromEntries(names.map(name => [name, async arguments_ => {
    calls.push({name, arguments: arguments_})
    return reply
  }]))
  let failure
  try {
    await run(tools, names.map(name => ({name})), value => shown.push(value))
  } catch (error) {
    failure = error
  }
  return {calls, shown, failure}
}

for (const names of [
  ['mcp__formal_gates__drive', 'program_source', 'native__program_source'],
  ['mcp__formal_gates__program_source', 'mcp__formal_gates_copy__program_source'],
]) {
  const {calls, shown, failure} = await execute(names)
  assert.match(String(failure), /Exactly one formal-gates program_source tool is required/, names.join())
  assert.deepEqual(calls, [], names.join())
  assert.deepEqual(shown, [], names.join())
}

{
  const {calls, shown, failure} = await execute(['native__program_source', 'mcp__formal_gates__program_source', 'mcp__formal_gates__drive'])
  assert.equal(failure, undefined)
  assert.deepEqual(calls, [{name: 'mcp__formal_gates__program_source', arguments: {source: {transport: 'codex-code-mode'}}}])
  assert.deepEqual(shown, [{input: {root: 'original-root', sourceTool: 'mcp__formal_gates__program_source'}, served: true}])
}

{
  const {calls, shown, failure} = await execute(['mcp__formal_gates__program_source'], {isError: true, content: [{type: 'text', text: 'installed source unavailable'}]})
  assert.match(String(failure), /installed source unavailable/)
  assert.equal(calls.length, 1)
  assert.deepEqual(shown, [])
}
