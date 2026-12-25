// Verify current parent-scope waiting decisions while retaining original run feedback.
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'

const source = readFileSync(new URL('../codex_worker.js', import.meta.url), 'utf8')
const run = new (Object.getPrototypeOf(async function(){}).constructor)('tools', 'ALL_TOOLS', 'text', 'yield_control', 'input', source)
const prefix = 'mcp__original__'
const root = 'original-root'
const locator = 'a'.repeat(64)

async function check({entry = 'drive', parentSnapshot = false, starting = false, siblingBlocked = false}) {
  const execution = {runId:'child-run', task:{step:'work',scope:'root'}, generation:1, attemptId:'original-attempt', executionId:'original-execution'}
  const operation = {execution, operation:starting ? 'start' : 'observe', requestDigest:'sha256:original', provider:'codex', parent:'original-parent', locator, choice:{}, request:{engine:{root},prompt:'original'}, reference:{provider:'codex',payload:{agentPath:'/root/'+locator}}}
  const nativeContinuation = {wait:{root,parent:operation.parent,executions:[execution]}}
  const owner = parentSnapshot ? 'master-run' : execution.runId
  const reply = (text, facts) => ({content:[{type:'text',text:text.join('\n\n')}],structuredContent:facts})
  const family = {[owner]:parentSnapshot ? [execution.runId,'sibling-run'] : []}
  const siblingBlock = siblingBlocked ? ['sibling source remains unavailable'] : []
  const notes = ['用户说明：original parent note','用户说明：original child note']
  const initial = reply([notes[0],...(starting ? [] : ['temporary native source unavailable']),...siblingBlock],{runs:family,answers:[notes[0]],operations:[operation]})
  const child = reply([notes[1]],{runs:{[execution.runId]:[]},answers:[notes[1]],operations:[],nativeContinuation})
  let starts = 0, lists = 0, waits = 0, reads = 0
  const tools = {
    native__spawn_agent:async input => {
      starts++
      assert.equal(starting, true)
      assert.deepEqual(input, {task_name:locator,message:'original',fork_turns:'none'})
      return {task_name:'/root/'+locator}
    },
    native__interrupt_agent:async () => { throw Error('waiting must not stop the original child') },
    native__send_message:async () => { throw Error('no original message was issued') },
    native__list_agents:async input => {
      lists++
      throw Error('Observation must read original signed creation evidence')
    },
    native__wait_agent:async input => {
      waits++
      assert.equal(reads, 1, 'wait requires the current parent scope')
      assert.deepEqual(input, {timeout_ms:30000})
      return {message:'Wait timed out.',timed_out:true}
    },
    [prefix+entry]:async input => {
      assert.deepEqual(input, {root,...(entry === 'drive' ? {} : {candidate:1}),source:{transport:'codex-code-mode'}})
      return initial
    },
    [prefix+'worker']:async input => {
      if (input.operation === 'operations') {
        reads++
        const {wake, ...original} = input
        assert.deepEqual(original, {operation:'operations',root,parent:operation.parent,source:{transport:'codex-code-mode'}})
        assert.deepEqual(wake, waits ? {executions:[execution],unavailable:[],result:{message:'Wait timed out.',timed_out:true}} : undefined)
        return reply(['流程进行中。',...siblingBlock],{operations:[],runs:family,...(waits ? {} : {nativeContinuation})})
      }
      assert.deepEqual(input, {operation:'observe',root,runId:execution.runId,execution,source:{transport:'codex-code-mode'}})
      return child
    },
  }
  const shown = []
  const result = await run(tools, Object.keys(tools).map(name => ({name})), text => shown.push(text), () => {}, {sourceTool:prefix+'program_source',root,...(entry === 'drive' ? {} : {candidate:1,confirmationTool:entry})})
  assert.equal(starts, starting ? 1 : 0)
  assert.equal(lists, 0)
  assert.equal(waits, 1)
  assert.equal(reads, 2)
  // Each answer is read once; the last text says what still stops the run.
  const read = [...shown,result].join('\n\n')
  for (const note of notes) assert.equal(read.split(note).length, 2, note)
  assert(result.endsWith(['流程进行中。',...siblingBlock].join('\n\n')), result)
  assert(!result.includes('temporary native source unavailable'))
}

for (const entry of ['drive', 'confirm_control', 'confirm_conversation']) {
  await check({entry,parentSnapshot:true})
}
await check({starting:true})
await check({})
await check({parentSnapshot:true,siblingBlocked:true})
await check({siblingBlocked:true})
console.log('Codex current parent scope, original feedback and native dispatch ownership passed')
