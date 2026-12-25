// Execute the cell supplied by drive with the installed program and the issued operation.
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'

const {code, served, operation} = JSON.parse(readFileSync(0, 'utf8'))
const {execution, request, choice, locator} = operation
const source = {transport:'codex-code-mode'}
const tools = {
  mcp__formal_gates__program_source: async args => {
    assert.deepEqual(args, {source})
    return served
  },
  mcp__formal_gates__drive: async args => {
    assert.deepEqual(args, {root:request.engine.root,continuation:execution.runId,source})
    return {content:[{type:'text',text:'流程进行中。'}],structuredContent:{runs:{[execution.runId]:[]},operations:[operation]}}
  },
  spawn_agent: async args => {
    assert.deepEqual(args, {task_name:locator,message:request.prompt,model:choice.model,
      reasoning_effort:choice.reasoningEffort,fork_turns:'none'})
    return {task_name:'/root/'+locator}
  },
  interrupt_agent: assert.fail,
  send_message: assert.fail,
  mcp__formal_gates__worker: async args => {
    assert.deepEqual(args, {operation:'observe',root:request.engine.root,runId:execution.runId,execution,source})
    return {content:[{type:'text',text:'流程正在自行推进。'}],structuredContent:{runs:{[execution.runId]:[]},operations:[]}}
  },
}
const calls = []
const callable = Object.fromEntries(Object.entries(tools).map(([name, fn]) => [name, args => {
  calls.push(name)
  return fn(args)
}]))
Object.assign(globalThis, {tools:callable,ALL_TOOLS:Object.keys(tools).map(name => ({name})),text:result => {
  assert.equal(result, '流程正在自行推进。')
}})
await new (Object.getPrototypeOf(async function(){}).constructor)(code)()
assert.deepEqual(calls, ['mcp__formal_gates__program_source','mcp__formal_gates__drive','spawn_agent','mcp__formal_gates__worker'])
