import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'

const source = readFileSync(new URL('../codex_worker.js', import.meta.url), 'utf8')
const run = new (Object.getPrototypeOf(async function(){}).constructor)('tools', 'ALL_TOOLS', 'input', 'text', 'yield_control', source)
const prefix = 'mcp__actual_plugin__'
const reference = name => ({runId:'original-run', task:{step:'work',scope:'root'}, generation:1, attemptId:'attempt-'+name, executionId:'execution-'+name})
const operation = (name, kind) => ({execution:reference(name), operation:kind, requestDigest:'sha256:'+name, provider:'codex', parent:'original-parent', locator:name, choice:{model:'chosen-model',reasoningEffort:'xhigh'}, request:{engine:{root:'original-root'},prompt:'prompt-'+name}, reference:{provider:'codex', payload:{agentPath:'/root/'+name,transcript:'source-'+name}}, messageId:'message-'+name,message:'original text '+name})
// A program reply: the text the conversation reads and the facts the driver uses.
const reply = (text, facts = {}) => ({content:[{type:'text',text}],structuredContent:facts})
const waiting = (...operations) => ({wait:{root:operations[0].request.engine.root,parent:operations[0].parent,executions:operations.map(operation=>operation.execution)}})
function assertOperationFailure(input, original, reason) {
  assert.deepEqual(input, {operation:'observe',root:original.request.engine.root,runId:original.execution.runId,execution:original.execution,
    source:{transport:'codex-code-mode'},observation:{execution:original.execution,requestDigest:original.requestDigest,reason,
      operation:original.operation,messageId:original.messageId,controlRequestId:original.controlRequestId,reference:original.reference,
      source:JSON.stringify({operation:original.operation,error:reason})}})
}
function nativeName(name) {
  if (typeof name !== 'string' || !/^[a-z0-9_]+$/.test(name)) throw Error('agent_name must use only lowercase letters, digits, and underscores')
}
function setup(operations, overrides={}) {
  const calls=[]
  const tools={
    native__spawn_agent:async input=>({task_name:'/root/'+input.task_name}),
    native__interrupt_agent:async()=>({previous_status:'running'}),
    native__send_message:async()=>({content:[{type:'text',text:''}],isError:false}),
    [prefix+'drive']:async input=>{calls.push({tool:'drive',input});return reply('driven',{operations})},
    [prefix+'worker']:async input=>{calls.push({tool:'worker',input});return reply('observed',{operations:[]})},
    ...overrides,
  }
  const spawn = tools.native__spawn_agent
  tools.native__spawn_agent = async input => {
    nativeName(input.task_name)
    assert.equal(input.fork_turns, 'none')
    return spawn(input)
  }
  return {calls, execute:(text = () => {}, yieldControl = () => {})=>run(tools,Object.keys(tools).map(name=>({name})),{sourceTool:prefix+'program_source',root:'original-root'},text,yieldControl)}
}
const observations=[]

// The cell returns the latest text about each run. The user's own answer is
// told once, so it stays when a later reply no longer repeats it.
for (const answered of [true, false]) {
  const observe = operation('reviewer','observe')
  const answer = '用户选择了「继续」。'
  const driver = setup([], {
    [prefix+'drive']:async () => reply((answered ? answer+'\n\n' : '')+'工作项 SHOW：已展示的说明\n\n工作项 VERIFY：核实报告',
      {runs:{'original-run':[]},operations:[observe],...(answered ? {answers:[answer]} : {})}),
    [prefix+'worker']:async input => {
      assert.equal(input.operation, 'observe')
      assert.deepEqual(input.execution, observe.execution)
      return reply('工作项 VERIFY：核实报告',{runs:{'original-run':[]}})
    },
  })
  assert.equal(await driver.execute(), (answered ? answer+'\n\n' : '')+'工作项 VERIFY：核实报告')
}

{
  const observe = operation('core','observe')
  observe.execution.runId = 'core'
  const driver = setup([], {
    [prefix+'drive']:async () => reply('工作项 VERIFY：核实 tools',{runs:{'original-run':['core','tools']},operations:[observe]}),
    [prefix+'worker']:async input => {
      assert.equal(input.operation, 'observe')
      assert.equal(input.runId, 'core')
      assert.deepEqual(input.execution, observe.execution)
      return reply('工作项 VERIFY：核实 core',{runs:{core:[]}})
    },
  })
  assert.equal(await driver.execute(), '工作项 VERIFY：核实 tools\n\n工作项 VERIFY：核实 core')
}

{
  const siblings = ['core', 'tools'].map(name => ({...operation(name, 'observe'),execution:{...reference(name),runId:name}}))
  const driver = setup(siblings, {
    [prefix+'worker']:async input => {
      assert.equal(input.operation, 'observe')
      const index = siblings.findIndex(op => op.execution.executionId === input.execution.executionId)
      assert.equal(input.runId, siblings[index].execution.runId)
      assert.deepEqual(input.execution, siblings[index].execution)
      return reply('工作项 VERIFY：核实 '+input.runId,{runs:{[input.runId]:[]},nativeContinuation:{returnToCaller:true}})
    },
  })
  assert.equal(await driver.execute(), '工作项 VERIFY：核实 core\n\n工作项 VERIFY：核实 tools')
}

function displayedFeedback(runId, confirmationMarker, feedback, resumeRunId = runId) {
  const feedbackSources = [{kind:'native-form',runId,confirmationPresentation:confirmationMarker}]
  return {feedback,feedbackSources,confirmationMarker,resumeRunId}
}

for (const entry of ['first drive', 'child observation', 'parent batch', 'foreign batch']) {
  const run = {runId:'original-run'}
  const child = operation('implementer','observe')
  child.execution.runId = 'child-run'
  const childRun = {runId:child.execution.runId}
  const family = {[run.runId]:[childRun.runId]}
  const original = displayedFeedback(childRun.runId, 'confirmation:' + 'a'.repeat(43), '原问题')
  const foreign = displayedFeedback('another-run', 'confirmation:' + 'b'.repeat(43), '另一运行的问题')
  const calls = []
  const driver = setup([], {
    native__wait_agent:async () => { throw Error('the batch is ready') },
    [prefix+'drive']:async ({continuation}) => {
      calls.push('drive')
      if (entry === 'first drive') return reply(original.feedback,{runs:family,
        operations:[child],feedbackDeliveries:[{...original,resumeRunId:run.runId}],nativeContinuation:{returnToCaller:true}})
      if (!continuation) return reply('流程进行中。',{runs:family,...(entry === 'child observation' ?
        {operations:[child]} : {nativeContinuation:waiting(child)})})
      assert.equal(continuation,run.runId)
      // Re-observing the same child question after a batch must not resume a second time.
      return reply('流程进行中。',{runs:family,operations:entry === 'parent batch' ? [child] : []})
    },
    [prefix+'worker']:async args => {
      calls.push(args.operation)
      const result = {nativeContinuation:{returnToCaller:true}}
      if (args.operation === 'observe') {
        assert.equal(args.runId, childRun.runId)
        assert.deepEqual(args.execution, child.execution)
        return reply(original.feedback,{...result,runs:{[childRun.runId]:[]},feedbackDeliveries:[original]})
      }
      assert.equal(args.operation, 'operations')
      assert.equal(args.parent, child.parent)
      result.runs = {[foreign.resumeRunId]:[]}
      result.feedbackDeliveries = [foreign]
      if (entry === 'parent batch') {
        Object.assign(result.runs,family)
        result.feedbackDeliveries.push({...original,resumeRunId:run.runId})
      }
      return reply(result.feedbackDeliveries.map(item => item.feedback).join('\n\n'),result)
    },
  })
  await driver.execute()
  const expected = {
    'first drive':['drive','observe'],
    'child observation':['drive','observe','drive'],
    'parent batch':['drive','operations','drive','observe'],
    'foreign batch':['drive','operations'],
  }
  assert.deepEqual(calls, expected[entry])
}

for (const status of ['accepted', 'pending']) {
  const stages = []
  const run = {runId:'original-run'}
  const continuation = {token:'controller-only',root:'original-root',runId:run.runId}
  const technical = {...continuation,token:'technical-confirmation'}
  const runs = {[run.runId]:[]}
  const note = '用户说明：notes only'
  const original = operation('technical_reviewer','start')
  const qa = operation('qa','start')
  let resumes = 0
  const driver = setup([], {
    [prefix+'drive']: async args => {
      if (!args.continuation) {
        stages.push('original card')
        return reply('Open the original review decision',{runs,
          nativeContinuation:{returnToCaller:true,confirmation:continuation}})
      }
      assert.deepEqual(args, {root:'original-root',continuation:run.runId,
        source:{transport:'codex-code-mode'}})
      resumes++
      stages.push('resume exact original run ' + resumes)
      if (resumes === 2) {
        return reply('Open the technical review decision',{runs,
          nativeContinuation:{returnToCaller:true,confirmation:technical}})
      }
      return reply('流程进行中。',{runs,operations:[resumes === 1 ? original : qa]})
    },
    [prefix+'worker']: async args => {
      if (args.operation === 'record') {
        assert.equal(stages.at(-1), 'yielded card to desktop')
        assert.deepEqual(args.arguments, {confirmationContinuation:resumes === 0 ? continuation.token : technical.token})
        stages.push('native callback completed')
        return {structuredContent:{confirmationStatus:status,...(status === 'pending' ? {text:note,result:{runs}} : {})}}
      }
      if (args.execution.executionId === original.execution.executionId) {
        stages.push('observe original reviewer')
        const delivery = displayedFeedback(run.runId, 'confirmation:' + 'c'.repeat(43), 'technical body')
        return reply(delivery.feedback,{runs,feedbackDeliveries:[delivery],nativeContinuation:{returnToCaller:true}})
      }
      assert.deepEqual(args.execution, qa.execution)
      stages.push('observe QA')
      return reply('流程已完成。',{runs})
    },
    native__spawn_agent: async args => {
      const expected = resumes === 1 ? original : qa
      assert.equal(args.task_name, expected.locator)
      assert.equal(args.model, expected.choice.model)
      assert.equal(args.reasoning_effort, expected.choice.reasoningEffort)
      stages.push(resumes === 1 ? 'spawn original reviewer' : 'spawn QA')
      return {}
    },
  })
  const result = await driver.execute(() => {}, () => stages.push('yielded card to desktop'))
  const completed = ['original card','yielded card to desktop','native callback completed']
  if (status === 'accepted') {
    assert.deepEqual(stages, [...completed,'resume exact original run 1','spawn original reviewer','observe original reviewer',
      'resume exact original run 2','yielded card to desktop','native callback completed','resume exact original run 3','spawn QA','observe QA'])
    assert.equal(result, '流程已完成。')
  } else {
    assert.deepEqual(stages, completed)
    assert.equal(result, note)
  }
}

// A control candidate's card carries no run projection. Its confirmation
// continuation names the run the controller resumes after the user's answer.
for (const status of ['accepted', 'pending']) {
  const stages = []
  const face = {runId:'original-run'}
  const source = {transport:'codex-code-mode'}
  const continuation = {token:'controller-only',root:'original-root',runId:face.runId}
  const start = operation('product_reviewer','start')
  const tools = {
    native__spawn_agent: async args => {
      assert.equal(args.task_name, start.locator)
      stages.push('spawn product reviewer')
      return {}
    },
    native__interrupt_agent: async () => ({}),
    native__send_message: async () => ({content:[],isError:false}),
    [prefix+'confirm_control']: async args => {
      assert.deepEqual(args, {root:'original-root',run:1,candidate:2,source})
      stages.push('candidate card')
      return reply('Confirm continuing from product review',{nativeContinuation:{returnToCaller:true,confirmation:continuation}})
    },
    [prefix+'worker']: async args => {
      if (args.operation === 'record') {
        assert.deepEqual(args, {operation:'record',root:'original-root',runId:face.runId,
          arguments:{confirmationContinuation:continuation.token},source})
        stages.push('callback answered')
        return {structuredContent:{confirmationStatus:status}}
      }
      assert.deepEqual(args.execution, start.execution)
      stages.push('observe product reviewer')
      return reply('流程正在自行推进。',{runs:{[face.runId]:[]}})
    },
    [prefix+'drive']: async args => {
      assert.deepEqual(args, {root:'original-root',continuation:face.runId,source})
      stages.push('resume original run')
      return reply('流程进行中。',{runs:{[face.runId]:[]},operations:[start]})
    },
  }
  const result = await run(tools, Object.keys(tools).map(name => ({name})),
    {sourceTool:prefix+'program_source',root:'original-root',run:1,candidate:2}, () => {}, () => stages.push('yielded card'))
  const waited = ['candidate card','yielded card','callback answered']
  if (status === 'accepted') {
    assert.deepEqual(stages, [...waited,'resume original run','spawn product reviewer','observe product reviewer'])
  } else {
    assert.deepEqual(stages, waited)
    assert.equal(result, 'Confirm continuing from product review')
  }
}

{
  let calls = 0
  const driver = setup([], {
    [prefix+'drive']: async () => {
      calls++
      return reply('工作项 SHOW：saved note',{runs:{'original-run':[]},nativeContinuation:{returnToCaller:true}})
    },
  })
  assert.equal(await driver.execute(), '工作项 SHOW：saved note')
  assert.equal(calls, 1)
}

const send=setup([operation('recipient','send')])
await send.execute()
const fact=send.calls.find(call=>call.tool==='worker').input.observation
assert.equal(fact.kind,'message-accepted')
assert.equal(fact.deliveryId,undefined)
assert.equal(fact.messageId,'message-recipient')
assert.deepEqual(JSON.parse(fact.source),{method:'send_message',messageId:'message-recipient',arguments:{target:'/root/recipient',message:'original text recipient'},returned:true,result:{content:[{type:'text',text:''}],isError:false}})
observations.push({case:'successful empty native reply',pass:true})
const stop = setup([{...operation('running_child', 'stop'), controlRequestId: 'original-stop', stopDelivery: 42}])
await stop.execute()
const stopped = stop.calls.find(call => call.tool === 'worker').input.observation
assert.equal(stopped.kind, 'stop-accepted')
assert.equal(stopped.controlRequestId, 'original-stop')
assert.equal(stopped.stopDelivery, 42)
assert.equal(stopped.cause, undefined)
assert.deepEqual(JSON.parse(stopped.source), {method: 'interrupt_agent', arguments: {target: '/root/running_child'}, returned: true,
  result: {previous_status: 'running'}, controlRequestId: 'original-stop', stopDelivery: 42})
{
  const calls = [], receipts = []
  const tools = {
    collaboration__spawn_agent: async args => { calls.push(['spawn', args]); return {task_name: '/root/child'} },
    collaboration__followup_task: async args => { calls.push(['resume', args]); return '' },
    collaboration__send_message: async args => { calls.push(['send', args]); return '' },
    collaboration__interrupt_agent: async args => { calls.push(['stop', args]); return {previous_status: 'running'} },
    gates__dispatch: async ({receipt}) => { receipts.push(JSON.parse(receipt)); return 'OK' },
  }
  for (const kind of ['start', 'observe', 'send', 'stop']) {
    const issued = operation('child', kind)
    issued.choice.reasoningEffort = 'low'
    if (kind === 'stop') Object.assign(issued, {controlRequestId: 'original-stop', stopDelivery: 42})
    await run(tools, Object.keys(tools).map(name => ({name})), {sourceTool: 'gates__dispatch', operation: {...issued, reference: {payload: {agentPath: '/root/child'}}}})
  }
  assert.deepEqual(calls, [
    ['spawn', {task_name: 'child', message: 'prompt-child', fork_turns: 'none', model: 'chosen-model', reasoning_effort: 'low'}],
    ['resume', {target: '/root/child', message: 'prompt-child'}],
    ['send', {target: '/root/child', message: 'original text child'}],
    ['stop', {target: '/root/child'}],
  ])
  assert.deepEqual(receipts.slice(0, 2), [{}, {}])
  assert.equal(receipts[2].kind, 'message-accepted')
  assert.equal(JSON.parse(receipts[2].source).result, '')
  assert.equal(JSON.parse(receipts[2].source).messageId, 'message-child')
  assert.equal(receipts[2].reference, undefined)
  assert.deepEqual(receipts[2].execution, reference('child'))
  assert.equal(receipts[3].kind, 'stop-accepted')
  assert.deepEqual(JSON.parse(receipts[3].source).result, {previous_status: 'running'})
  const issued = operation('child', 'send')
  for (const response of [undefined, null, {isError: true, content: [{type: 'text', text: 'original refusal'}]}]) {
    tools.collaboration__send_message = async args => {
      assert.deepEqual(args, {target: '/root/child', message: issued.message})
      return response
    }
    await run(tools, Object.keys(tools).map(name => ({name})), {sourceTool: 'gates__dispatch', operation: {...issued, reference: {payload: {agentPath: '/root/child'}}}})
    const report = receipts.at(-1)
    if (response?.isError) {
      assert.equal(report.kind, undefined)
      assert.equal(report.reason, 'Error: original refusal')
    } else {
      assert.equal(report.kind, 'message-accepted')
      assert.deepEqual(JSON.parse(report.source), {method: 'send_message', messageId: issued.messageId, arguments: {target: '/root/child', message: issued.message},
        returned: true, result: null})
    }
  }
}
const rejectedSend = operation('recipient','send')
const rejected=setup([rejectedSend],{native__send_message:async input=>{
  assert.deepEqual(input,{target:'/root/recipient',message:rejectedSend.message})
  throw Error('native transport rejected')
}})
await rejected.execute()
const rejectedReports = rejected.calls.filter(call=>call.tool==='worker')
assert.equal(rejectedReports.length,1)
assertOperationFailure(rejectedReports[0].input,rejectedSend,'Error: native transport rejected')
observations.push({case:'failed native send has no accepted receipt and retains original error',pass:true})
let release
const barrier=new Promise(resolve=>{release=resolve})
const parallel=setup([operation('failed','start'),operation('sibling','start')],{native__spawn_agent:async input=>{
  if(input.task_name==='failed') throw Error('native creation refused')
  await barrier
  return {task_name:'/root/'+input.task_name}
}})
let finished=false
const pending=parallel.execute().then(()=>{finished=true},error=>{finished=true;return error.message})
await new Promise(resolve=>setImmediate(resolve))
const returnedBeforeSibling=finished
const siblingObservedBeforeReturn=parallel.calls.some(call=>call.tool==='worker' && call.input.execution.executionId==='execution-sibling')
release()
await pending
await new Promise(resolve=>setImmediate(resolve))
observations.push({case:'one native failure retains sibling operation until its observation',pass:!returnedBeforeSibling,returnedBeforeSibling,siblingObservedBeforeReturn,siblingObservedAfterBarrier:parallel.calls.some(call=>call.tool==='worker' && call.input.execution.executionId==='execution-sibling')})
let siblingObservations=0
let originalFailureReported=false
const created=[]
const continued=setup([operation('failed','start'),operation('sibling','start')],{
  native__spawn_agent:async input=>{
    if(input.task_name==='failed') throw Error('original creation refused')
    created.push(input.task_name)
    return {task_name:'/root/'+input.task_name}
  },
  [prefix+'worker']:async input=>{
    assert.equal(input.operation,'observe')
    if(input.execution.executionId==='execution-failed') {
      assertOperationFailure(input,operation('failed','start'),'Error: original creation refused')
      originalFailureReported=true
      return reply(input.observation.reason,{operations:[]})
    }
    if(input.execution.executionId==='execution-sibling') {
      siblingObservations++
      return reply('流程进行中。',{operations:[operation(siblingObservations===1?'sibling':'successor',siblingObservations===1?'observe':'start')]})
    }
    assert.equal(input.execution.executionId,'execution-successor')
    return reply('流程进行中。',{operations:[]})
  },
})
let continueError
try {await continued.execute()} catch(error) {continueError=String(error)}
observations.push({case:'original native rejection does not prevent sibling completion and successor',pass:originalFailureReported && created.join(',')==='sibling,successor' && !continueError,originalFailureReported,created,error:continueError})
for (const transportRejected of [false, true]) {
  const registered = operation('registered','start')
  const reason = 'original admission connection closed'
  let admissionCalls = 0
  const admissionFailure = setup([registered], {
    [prefix+'worker']:async input => {
      admissionCalls++
      assert.deepEqual(input,{operation:'observe',root:registered.request.engine.root,runId:registered.execution.runId,execution:registered.execution,source:{transport:'codex-code-mode'}})
      if (transportRejected) throw Error(reason)
      return {isError:true,content:[{type:'text',text:reason}]}
    },
  })
  await assert.rejects(admissionFailure.execute(), error => {
    assert.match(error.message,/original-run \/ execution-registered \/ start: Error: original admission connection closed/)
    return true
  })
  assert.equal(admissionCalls,1)
}
for (const transportRejected of [false, true]) {
  const sibling = operation('sibling','observe')
  sibling.execution.runId = 'sibling-run'
  const healthy = operation('healthy','observe')
  const successor = operation('successor','start')
  const reason = 'original sibling observation was unavailable'
  const mcpError = {isError:true,content:[{type:'text',text:reason}]}
  const healthyReply = reply('流程进行中。',{runs:{[healthy.execution.runId]:[]},acceptance:'ACCEPTED',operations:[successor]})
  const spawned = []
  const reported = []
  const mixed = setup([sibling,healthy], {
    native__spawn_agent:async input => {
      assert.deepEqual(input, {task_name:successor.locator,message:successor.request.prompt,fork_turns:'none',model:successor.choice.model,reasoning_effort:successor.choice.reasoningEffort})
      spawned.push(input.task_name)
      return {task_name:'/root/'+input.task_name}
    },
    [prefix+'worker']:async input => {
      const original = [sibling,healthy,successor].find(operation => operation.execution.executionId === input.execution?.executionId)
      assert.ok(original)
      assert.deepEqual(input,{operation:'observe',root:original.request.engine.root,runId:original.execution.runId,execution:original.execution,source:{transport:'codex-code-mode'}})
      reported.push(original.locator)
      if (original === sibling) {
        if (transportRejected) throw Error(reason)
        return mcpError
      }
      if (original === healthy) return healthyReply
      return reply('流程正在等待决定。',{runs:{[successor.execution.runId]:[]},operations:[]})
    },
  })
  const result = await mixed.execute()
  assert.deepEqual(spawned, [successor.locator])
  assert.deepEqual(reported, [sibling.locator,healthy.locator,successor.locator])
  assert.equal(result, '宿主操作 observe 的结果没有送达程序：'+reason+'\n\n流程正在等待决定。')
}
{
  const siblings = ['left', 'right'].map(name => operation(name, 'observe'))
  const followups = new Map(siblings.map(sibling => [sibling.execution.executionId, operation(sibling.locator + '_successor', 'start')]))
  const started = []
  const observed = []
  const independent = setup(siblings, {
    native__spawn_agent: async args => {
      const original = [...followups.values()].find(successor => successor.locator === args.task_name)
      assert.ok(original)
      assert.equal(args.message, original.request.prompt)
      started.push(args.task_name)
      return {task_name:'/root/' + args.task_name}
    },
    [prefix+'worker']: async args => {
      assert.equal(args.operation, 'observe')
      const original = [...siblings, ...followups.values()].find(item => item.execution.executionId === args.execution.executionId)
      assert.deepEqual(args.execution, original.execution)
      observed.push(original.locator)
      const successor = followups.get(original.execution.executionId)
      return reply('流程进行中。',{operations:successor ? [successor] : []})
    },
  })
  await independent.execute()
  assert.deepEqual(started.sort(), ['left_successor', 'right_successor'])
  assert.deepEqual(observed.sort(), ['left', 'left_successor', 'right', 'right_successor'])
}
const failedOperation=operation('failed_child','start')
failedOperation.execution.runId='failed-child-run'
const successfulOperation=operation('successful_child','start')
successfulOperation.execution.runId='successful-child-run'
{
  let reads=0
  let successfulReports=0
  const feedback=setup([],{
    [prefix+'drive']:async()=>reply('用户说明：original parent note',{runs:{'master-run':['failed-child-run','successful-child-run']},answers:['用户说明：original parent note'],operations:[failedOperation,successfulOperation]}),
    native__spawn_agent:async input=>{if(input.task_name==='failed_child') throw Error('original refused child');return {task_name:'/root/'+input.task_name}},
    native__wait_agent:async()=>assert.fail('the current question must end the wait'),
    [prefix+'worker']:async input=>{
      if(input.operation==='operations'){
        reads++
        return reply('original refused child\n\n流程正在等待决定。',{nativeContinuation:{returnToCaller:true},operations:[],runs:{'master-run':['failed-child-run','successful-child-run']}})
      }
      if(input.execution.runId==='failed-child-run') return reply('original refused child',{runs:{'failed-child-run':[]},operations:[]})
      assert.equal(input.execution.runId,'successful-child-run')
      return reply('用户说明：original child note',{runs:{'successful-child-run':[]},answers:['用户说明：original child note'],
        operations:++successfulReports === 1 ? [{...successfulOperation,operation:'observe'}] : [],nativeContinuation:waiting(successfulOperation)})
    },
  })
  const shown=[]
  const result=await feedback.execute(value=>shown.push(value))
  assert.equal(reads,1)
  const read=[...shown,result].join('\n')
  for(const fact of ['用户说明：original parent note','用户说明：original child note','original refused child','流程正在等待决定。']) assert(read.includes(fact),fact)
}
for (const [kind, name, reason] of [
  ['start', 'execution-'+'a'.repeat(64), 'agent_name must use only lowercase letters, digits, and underscores'],
  ['start', 'unavailable_child', 'original native creation reply unavailable'],
]) {
  const original = {...operation(name, kind), reference:{provider:'',payload:null}}
  let waits = 0
  const blocked = setup([original], {
    native__spawn_agent:async () => { throw Error(reason) },
    native__wait_agent:async () => { waits++; throw Error('blocked native work must return its original feedback') },
    [prefix+'worker']:async input => {
      assert.equal(input.operation, 'observe')
      if (input.observation === undefined) {
        return reply('Error: '+reason,{runs:{[original.execution.runId]:[]},operations:[]})
      }
      assertOperationFailure(input,original,'Error: '+reason)
      return reply(input.observation.reason,{runs:{[original.execution.runId]:[]},operations:[{...original,operation:'observe'}]})
    },
  })
  let result, error
  try { result = await blocked.execute() } catch (caught) { error = String(caught) }
  assert.equal(error, undefined, kind+': '+error)
  assert.equal(waits, 0)
  assert.equal(result, 'Error: '+reason)
}
{
  const initial = {...operation('deferred_child','start'), reference:undefined, startDelivery:42}
  const retry = {...initial, startDelivery:43}
  const wait = waiting(initial)
  wait.wait.startDelayMillis = 5
  const reason = 'collab spawn failed: agent thread limit reached'
  const events = []
  let reads = 0
  let spawned = false
  const deferred = setup([initial], {
    native__spawn_agent: async args => {
      events.push('start')
      assert.equal(args.task_name, initial.locator)
      if (!spawned) {
        spawned = true
        throw reason
      }
      return {task_name:'/root/'+args.task_name}
    },
    native__wait_agent: async () => assert.fail('a deferred launch has no native child to wait for'),
    [prefix+'worker']: async args => {
      if (args.operation === 'operations') {
        events.push('read')
        assert.equal(args.wake, undefined)
        if (reads++ === 0) return reply('流程进行中。',{operations:[],nativeContinuation:wait})
        return reply('流程进行中。',{operations:[retry]})
      }
      assert.deepEqual(args.execution, initial.execution)
      if (args.observation) {
        events.push('capacity')
        assert.deepEqual(JSON.parse(args.observation.source), {operation:'start',error:reason,startDelivery:42})
        return reply('流程进行中。',{operations:[],nativeContinuation:wait})
      }
      events.push('observe')
      return reply('流程进行中。',{operations:[]})
    },
  })
  await deferred.execute()
  assert.deepEqual(events, ['start','capacity','read','read','start','observe'])
}
for (const completedBeforeWait of [false, true]) {
  const live = operation('live_child', 'observe')
  const successor = operation('cross_platform_successor', 'start')
  const calls = []
  let reads = 0
  let wakes = 0
  let ended = false
  let waitResult
  const expectedWaits = completedBeforeWait ? 1 : 3
  const runs = {[live.execution.runId]:[]}
  const complete = reply('流程已完成。',{runs,operations:[]})
  const polling = setup([live], {
    native__wait_agent: async args => {
      calls.push('wait')
      assert.deepEqual(args, {timeout_ms:30000})
      wakes++
      assert.ok(wakes <= expectedWaits, 'an observed terminal child must end automatic waiting')
      const timedOut = completedBeforeWait || wakes < expectedWaits
      if (!timedOut) ended = true
      waitResult = timedOut ? {message:'Wait timed out.', timed_out:true} : {message:'Wait completed.', timed_out:false}
      return {content:[{type:'text',text:JSON.stringify(waitResult)}]}
    },
    native__spawn_agent: async args => {
      calls.push('spawn successor')
      assert.deepEqual(args,{task_name:successor.locator,message:successor.request.prompt,fork_turns:'none',model:successor.choice.model,reasoning_effort:successor.choice.reasoningEffort})
      return {task_name:'/root/'+successor.locator}
    },
    [prefix+'worker']: async args => {
      if (args.operation === 'operations') {
        calls.push('read parent')
        reads++
        const {wake, ...original} = args
        assert.deepEqual(original,{operation:'operations',root:live.request.engine.root,parent:live.parent,source:{transport:'codex-code-mode'}})
        if (reads === 1) {
          assert.equal(wake, undefined)
          ended = completedBeforeWait
          return reply('流程进行中。',{runs,operations:[],nativeContinuation:waiting(live)})
        }
        assert.deepEqual(wake?.executions, [live.execution])
        assert.deepEqual(wake?.result, waitResult)
        assert(!wake.unavailable.some(ref => ref.executionId === live.execution.executionId))
        const operations = reads === 2 && !completedBeforeWait ? [live,successor] : [live]
        return reply('流程进行中。',{runs,operations,nativeContinuation:waiting(live)})
      }
      assert.equal(args.operation, 'observe')
      const original = args.execution.executionId === live.execution.executionId ? live : successor
      assert.deepEqual(args,{operation:'observe',root:original.request.engine.root,runId:original.execution.runId,execution:original.execution,source:{transport:'codex-code-mode'}})
      calls.push('observe '+original.locator)
      if (original === successor) return reply('流程进行中。',{runs,operations:[]})
      if (ended) return complete
      return reply('流程进行中。',{runs,operations:[],nativeContinuation:waiting(live)})
    },
  })
  const result = await polling.execute()
  assert.deepEqual(calls.filter(call => !call.includes('successor')),
    ['observe live_child','read parent',
      ...Array.from({length:expectedWaits}, () => ['wait','read parent','observe live_child']).flat()])
  if (!completedBeforeWait) {
    assert.deepEqual(calls.filter(call => call.includes('successor')), ['spawn successor','observe cross_platform_successor'])
    assert.deepEqual(calls.slice(0, 5), ['observe live_child','read parent','wait','read parent','spawn successor'])
  }
  assert.equal(result, '流程已完成。')
}
{
  const blocked = operation('pending_message', 'send')
  const finished = operation('finished_sibling', 'observe')
  const running = operation('native_successor', 'start')
  const next = operation('after_native_terminal', 'start')
  const independent = operation('other_platform_followup', 'start')
  const barrier = Promise.withResolvers()
  const received = Promise.withResolvers()
  const trace = []
  let terminal
  let pulls = 0
  let wakes = 0
  const failure = 'pending native error'
  const runs = {'original-run':[]}
  const execution = setup([blocked, finished], {
    native__send_message: async args => {
      assert.deepEqual(args, {target:blocked.reference.payload.agentPath,message:blocked.message})
      throw Error(failure)
    },
    native__spawn_agent: async args => {
      const original = [running, next, independent].find(item => item.locator === args.task_name)
      assert.ok(original)
      assert.deepEqual(args, {task_name:original.locator,message:original.request.prompt,fork_turns:'none',
        model:original.choice.model,reasoning_effort:original.choice.reasoningEffort})
      trace.push('spawn ' + args.task_name)
      return {task_name:'/root/' + args.task_name}
    },
    native__wait_agent: async args => {
      assert.deepEqual(args, {timeout_ms:30000})
      wakes++
      assert.ok(wakes <= 2, 'a genuine native completion must advance without a third wait')
      if (wakes === 1) return {message:'Wait timed out.',timed_out:true}
      terminal = {execution:running.execution,kind:'ended',cause:'completed'}
      trace.push('native completion')
      return {message:'Wait completed.',timed_out:false}
    },
    [prefix+'worker']: async args => {
      if (args.operation === 'operations') {
        const {wake, ...original} = args
        assert.deepEqual(original, {operation:'operations',root:running.request.engine.root,parent:running.parent,source:{transport:'codex-code-mode'}})
        pulls++
        assert.ok(pulls <= 3, 'pull without new native evidence must stay in the current wait')
        if (pulls === 1) {
          assert.equal(wake, undefined)
          return reply('流程进行中。',{runs,operations:[],nativeContinuation:waiting(running, blocked)})
        }
        const result = terminal ? {message:'Wait completed.',timed_out:false} : {message:'Wait timed out.',timed_out:true}
        assert.deepEqual(wake, {executions:[running.execution,blocked.execution],unavailable:[blocked.execution],result})
        const observation = {...running,operation:'observe'}
        return reply('流程进行中。',{runs,operations:terminal ? [observation] : [independent,observation],nativeContinuation:waiting(running, blocked)})
      }
      const original = [blocked, finished, running, next, independent].find(item => item.execution.executionId === args.execution.executionId)
      assert.deepEqual(args.execution, original.execution)
      assert.equal(args.operation, 'observe')
      assert.equal(args.runId, original.execution.runId)
      assert.equal(args.root, original.request.engine.root)
      assert.deepEqual(args.source, {transport:'codex-code-mode'})
      if (original === blocked) {
        assertOperationFailure(args, blocked, 'Error: ' + failure)
        trace.push('pending failure')
        await barrier.promise
        return reply(failure,{runs})
      }
      assert.equal(args.observation, undefined)
      if (original === finished) {
        received.resolve()
        return reply('流程进行中。',{runs,acceptance:'ACCEPTED',operations:[running]})
      }
      if (original === running) {
        if (terminal) {
          trace.push('observe terminal')
          return reply('流程进行中。',{runs,acceptance:'ACCEPTED',operations:[next]})
        }
        trace.push('observe running')
        return reply('流程进行中。',{runs,operations:[],nativeContinuation:waiting(running, blocked)})
      }
      trace.push('observe ' + original.locator)
      return reply('流程进行中。',{runs,operations:[]})
    },
  })
  const completion = execution.execute()
  await received.promise
  await new Promise(resolve => setImmediate(resolve))
  const beforeRelease = [...trace]
  barrier.resolve()
  const result = await completion
  assert.deepEqual(beforeRelease.filter(event => !event.includes(independent.locator)),
    ['pending failure','spawn native_successor','observe running','observe running','native completion','observe terminal',
      'spawn after_native_terminal','observe after_native_terminal'])
  assert.deepEqual(beforeRelease.filter(event => event.includes(independent.locator)),
    ['spawn other_platform_followup','observe other_platform_followup'])
  assert.deepEqual(trace, beforeRelease)
  assert.equal(pulls, 3)
  assert.equal(wakes, 2)
  assert.equal(result, failure)
  console.log(JSON.stringify({case:'native successor terminal while the original message failure reply is pending',beforeRelease,pulls,wakes,failure}))
}
{
  const ready = operation('observable_sibling', 'observe')
  const asking = operation('original_question', 'observe')
  const entered = Promise.withResolvers()
  const release = Promise.withResolvers()
  const runs = {[asking.execution.runId]:[]}
  const replies = {question:reply('流程正在等待决定：保留还是停止。',{runs,nativeContinuation:{returnToCaller:true}}),
    failed:{isError:true,content:[{type:'text',text:'original parent status transport failed'}]}}
  const interleaving = setup([ready,asking], {
    native__wait_agent: async () => assert.fail('the current original question must stop automatic waits'),
    [prefix+'worker']: async args => {
      if (args.operation === 'operations') {
        assert.deepEqual(args,{operation:'operations',root:ready.request.engine.root,parent:ready.parent,source:{transport:'codex-code-mode'}})
        entered.resolve()
        await release.promise
        return replies.failed
      }
      const original = args.execution.executionId === asking.execution.executionId ? asking : ready
      assert.deepEqual(args,{operation:'observe',root:original.request.engine.root,runId:original.execution.runId,
        execution:original.execution,source:{transport:'codex-code-mode'}})
      if (original === asking) {
        await entered.promise
        return replies.question
      }
      return reply('流程进行中。',{runs,operations:[],nativeContinuation:waiting(ready)})
    },
  })
  const shown = []
  const finished = interleaving.execute(value => shown.push(value))
  await entered.promise
  await new Promise(resolve => setImmediate(resolve))
  release.resolve()
  const result = await finished
  assert.deepEqual([...shown,result], ['流程进行中。','流程正在等待决定：保留还是停止。','original parent status transport failed'])
}
{
  const failed = operation('unavailable_observation','observe')
  const healthy = operation('healthy_observation','observe')
  const calls = []
  const healthyReply = reply('流程进行中。',{operations:[],nativeContinuation:waiting(failed,healthy)})
  const groups = setup([failed,healthy], {
    native__wait_agent: async args => {
      assert.deepEqual(args,{timeout_ms:30000})
      calls.push('wait')
      return {timed_out:true}
    },
    [prefix+'worker']: async args => {
      if (args.operation === 'operations') {
        calls.push('read parent')
        const {wake, ...original} = args
        assert.deepEqual(original,{operation:'operations',root:healthy.request.engine.root,parent:healthy.parent,source:{transport:'codex-code-mode'}})
        assert.deepEqual(wake,calls.includes('wait') ? {executions:[failed.execution,healthy.execution],unavailable:[failed.execution],result:{timed_out:true}} : undefined)
        return reply('流程进行中。',{operations:calls.includes('wait') ? [failed] : [],
          nativeContinuation:calls.includes('wait') ? waiting(failed) : waiting(failed,healthy)})
      }
      const original = args.execution.executionId === failed.execution.executionId ? failed : healthy
      assert.deepEqual(args,{operation:'observe',root:original.request.engine.root,runId:original.execution.runId,execution:original.execution,source:{transport:'codex-code-mode'}})
      calls.push(original.locator)
      if (original === failed) return {isError:true,content:[{type:'text',text:'original operation admission failed'}]}
      return healthyReply
    },
  })
  assert.equal(await groups.execute(), '宿主操作 observe 的结果没有送达程序：original operation admission failed')
  assert.deepEqual(calls,[failed.locator,healthy.locator,'read parent','wait','read parent'])
}
for (const recovering of [false, true]) {
  const original = {...operation('b'.repeat(64), recovering ? 'observe' : 'start'), reference:{provider:'',payload:null}}
  let starts = 0, lists = 0, waits = 0, reads = 0, reports = 0
  const active = setup([original], {
    [prefix+'drive']:async () => reply(recovering ? 'original observation unavailable' : '流程进行中。',{runs:{[original.execution.runId]:[]}, operations:[original]}),
    native__spawn_agent:async input => {
      starts++
      assert.deepEqual(input, {task_name:original.locator, message:original.request.prompt, fork_turns:'none', model:original.choice.model, reasoning_effort:original.choice.reasoningEffort})
      return {task_name:'/root/'+original.locator}
    },
    native__list_agents:async input => {
      lists++
      throw Error('An empty reference must not query or guess a native tree')
    },
    native__wait_agent:async input => { waits++; assert.deepEqual(input, {timeout_ms:30000}); return {message:'Wait completed.',timed_out:false} },
    [prefix+'worker']:async input => {
      if (input.operation === 'operations') {
        reads++
        assert.deepEqual(input.wake, waits ? {executions:[original.execution],unavailable:[],result:{message:'Wait completed.',timed_out:false}} : undefined)
        return reply('流程进行中。',{runs:{[original.execution.runId]:[]},operations:[],nativeContinuation:waits ? undefined : waiting(original)})
      }
      assert.equal(input.operation, 'observe')
      assert.equal(input.observation, undefined)
      assert.deepEqual(input.execution, original.execution)
      return reply('流程进行中。',{runs:{[original.execution.runId]:[]},operations:!recovering && ++reports === 1 ? [{...original,operation:'observe'}] : [],nativeContinuation:waiting(original)})
    },
  })
  assert.equal(await active.execute(), '流程进行中。')
  assert.equal(starts, recovering ? 0 : 1)
  assert.equal(lists, 0)
  assert.equal(waits, 1)
  assert.equal(reads, 2)
}
{
  const original = operation('long_running_child', 'observe')
  const readable = 'The original child is running.'
  const runs = {[original.execution.runId]:[]}
  const active = reply(readable,{runs,operations:[],nativeContinuation:waiting(original)})
  const questionReply = reply('流程正在等待决定。',{runs,operations:[],nativeContinuation:{returnToCaller:true}})
  const beganWaiting = Promise.withResolvers()
  const complete = Promise.withResolvers()
  const shown = []
  const nativeResult = {message:'Wait completed.',timed_out:false}
  const execution = setup([original], {
    native__wait_agent: async args => {
      assert.deepEqual(args,{timeout_ms:30000})
      beganWaiting.resolve()
      await complete.promise
      return nativeResult
    },
    [prefix+'worker']: async args => {
      if (args.operation === 'observe') {
        assert.deepEqual(args,{operation:'observe',root:original.request.engine.root,runId:original.execution.runId,execution:original.execution,source:{transport:'codex-code-mode'}})
        return active
      }
      const {wake, ...parent} = args
      assert.deepEqual(parent,{operation:'operations',root:original.request.engine.root,parent:original.parent,source:{transport:'codex-code-mode'}})
      if (!wake) return active
      assert.deepEqual(wake,{executions:[original.execution],unavailable:[],result:nativeResult})
      return questionReply
    },
  })
  const background = execution.execute(value=>shown.push(value),()=>shown.push('foreground returned'))
  await beganWaiting.promise
  try {
    assert.deepEqual(shown,[readable,'foreground returned'])
  } finally {
    complete.resolve()
    await background
  }
  const result = await background
  assert.deepEqual(shown,[readable,'foreground returned'])
  assert.equal(result, '流程正在等待决定。')
}
{
  const original = operation('native_only', 'observe')
  const waitError = Error('original native waiter unavailable')
  let reads = 0
  let nativeWaits = 0
  const execution = setup([], {
    [prefix+'drive']: async () => reply('driven',{nativeContinuation:waiting(original)}),
    [prefix+'worker']: async input => {
      reads++
      assert.deepEqual(input,{operation:'operations',root:original.request.engine.root,parent:original.parent,source:{transport:'codex-code-mode'}})
      return reply('流程进行中。',{nativeContinuation:waiting(original)})
    },
    native__wait_agent: async input => {
      nativeWaits++
      assert.deepEqual(input,{timeout_ms:30000})
      throw waitError
    },
  })
  await assert.rejects(execution.execute(), error => error === waitError)
  assert.deepEqual([reads,nativeWaits],[1,1])
}
for (const result of observations) assert.equal(result.pass, true, JSON.stringify(result))
console.log('Codex native operations and original callback ownership passed')
